package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

// The period uses the local civil date (Monday for weekly). A two-hour wall
// clock grace window can cover skipped DST minutes. Repeated clocks share a key.
func digestPeriod(p storage.DigestPreference, now time.Time) (string, time.Time) {
	zone, err := time.LoadLocation(p.Zone)
	if err != nil {
		return "", time.Time{}
	}
	local := now.In(zone)
	minute := local.Hour()*60 + local.Minute()
	for _, offset := range []int{0, -1} {
		day := local.AddDate(0, 0, offset)
		if p.Cadence == "weekly" && day.Weekday() != time.Monday {
			continue
		}
		elapsed := minute - p.Minute - offset*24*60
		if elapsed >= 0 && elapsed < 120 {
			scheduled := time.Date(day.Year(), day.Month(), day.Day(), p.Minute/60, p.Minute%60, 0, 0, zone)
			return p.Cadence + "/" + day.Format(time.DateOnly), scheduled
		}
	}
	return "", time.Time{}
}

func (i *interaction) digestAction(ctx context.Context, kind, arg string) error {
	p, err := i.bot.Store.DigestPreference(ctx, i.key)
	if err != nil {
		return err
	}
	if p.Pool == "holdings" && kind != "digest-config" {
		return i.view("📰 <b>市场简报</b>\n原持仓商品池已停用。请选择其他商品池。", "digest",
			[]choice{button("✏️ 修改时间和商品池", "digest-config"), button("🏠 主菜单", "cmd start")})
	}
	switch kind {
	case "digest-toggle":
		p.Enabled = !p.Enabled
		i.digest = &p
	case "digest-config":
		return i.view("📰 <b>配置市场简报</b>\n<i>发送：频率 时间 时区 商品池</i>\n<blockquote>示例：<code>daily 19:30 Asia/Taipei favorite</code>\n频率：<code>daily</code> 或 <code>weekly</code>（周一）\n商品池：<code>favorite</code> / <code>active</code> / <code>visit</code> / <code>custom/池名称</code></blockquote>", "digest-config", []choice{button("✖ 取消", "digest")})
	case "digest-run":
		i.analysisKind = "digest"
		if i.bot.quotes == nil {
			i.loadDigest(ctx)
			return i.renderDigest("")
		}
		return i.renderDigest("正在汇总 Warframe Market Statistics…")
	}
	return i.digestSettings(p)
}

func (i *interaction) digestSettings(p storage.DigestPreference) error {
	icon, state, toggle := "⏸", "已关闭", "▶ 启用"
	if p.Enabled {
		icon, state, toggle = "🟢", "已启用", "⏸ 暂停"
	}
	text := fmt.Sprintf("📰 <b>市场简报</b> · %s <code>%s</code>\n<blockquote>频率 <code>%s</code> · 时间 <code>%02d:%02d</code>\n时区 <code>%s</code> · 商品池 <code>%s</code></blockquote>\n\n<i>简报汇总所选商品池的 Warframe Market Statistics。</i>",
		icon, state, esc(p.Cadence), p.Minute/60, p.Minute%60, esc(p.Zone), esc(poolLabel(p.Pool)))
	if i.english {
		pool := poolLabel(p.Pool)
		if !strings.HasPrefix(p.Pool, "custom/") {
			pool = i.ui(pool)
		}
		text = fmt.Sprintf("📰 <b>Market digest</b> · %s %s\n<blockquote>%s at %02d:%02d · %s\nItem pool: %s</blockquote>\n<i>Based on Warframe Market Statistics.</i>", icon, i.ui(state), esc(p.Cadence), p.Minute/60, p.Minute%60, esc(p.Zone), esc(pool))
	}
	return i.view(text, "digest",
		[]choice{button(toggle, "digest-toggle"), button("✏️ 修改时间和商品池", "digest-config"), button("▶ 立即查看", "digest-run")},
		[]choice{button("🔥 市场机会", "screener"), button("🏠 主菜单", "cmd start")})
}

func (i *interaction) digestConfig(ctx context.Context, text string) error {
	fields := strings.Fields(text)
	if len(fields) != 4 || !slices.Contains([]string{"daily", "weekly"}, fields[0]) {
		return i.say("请填写 daily 或 weekly、时间、时区和商品池。")
	}
	at, err := time.Parse("15:04", fields[1])
	if err != nil {
		return i.say("发送时间格式须为 HH:MM。")
	}
	if _, err = time.LoadLocation(fields[2]); err != nil || fields[2] == "Local" {
		return i.say("请输入 IANA 时区，如 Asia/Taipei。")
	}
	pool := fields[3]
	if name, ok := strings.CutPrefix(pool, "custom/"); ok {
		exists, err := i.bot.Store.HasCollection(ctx, i.key, "pools", name)
		if err != nil {
			return err
		}
		if !exists {
			return i.say("找不到该商品池。")
		}
	} else if !slices.Contains([]string{"favorite", "active", "visit"}, pool) {
		return i.say("请选择已有的商品池。")
	}
	p, err := i.bot.Store.DigestPreference(ctx, i.key)
	if err != nil {
		return err
	}
	p.Cadence, p.Minute, p.Zone, p.Pool = fields[0], at.Hour()*60+at.Minute(), fields[2], pool
	i.digest = &p
	return i.digestSettings(p)
}

func (i *interaction) loadDigest(ctx context.Context) {
	p, err := i.bot.Store.DigestPreference(ctx, i.key)
	if err == nil {
		var rules []domain.Rule
		var truncated bool
		rules, truncated, err = i.poolRules(ctx, p.Pool)
		if err == nil {
			i.refreshMarketPool(ctx, rules)
			i.analysisText, err = i.digestText(ctx, p, rules, truncated, i.now)
		}
	}
	if err != nil {
		i.bot.Log.Warn("digest_failed", "error", err)
		i.analysisText = "简报生成失败。"
	}
}

func (i *interaction) renderDigest(notice string) error {
	if notice == "" {
		notice = i.analysisText
	} else {
		notice = "📰 <b>市场简报</b>\n\n⏳ <i>" + esc(notice) + "</i>"
	}
	return i.view(notice, "digest-result", []choice{button("⚙️ 简报设置", "digest"), button("🔥 市场机会", "screener")})
}

func (i *interaction) digestText(ctx context.Context, p storage.DigestPreference, rules []domain.Rule, truncated bool, at time.Time) (string, error) {
	period := "24h"
	if p.Cadence == "weekly" {
		period = "7d"
	}
	zone := i.location(ctx)
	if p.Zone != "" && p.Zone != "Local" {
		if configured, err := time.LoadLocation(p.Zone); err == nil {
			zone = configured
		}
	}
	window := statisticsPeriod(period)
	from, to := window.bounds(at)
	rows := i.marketSummaries(rules, window, at)
	now := time.Now()
	text := fmt.Sprintf("📰 <b>FormaWatch · 市场简报</b>\n<i>Warframe Market Statistics · %s · %s\n%s 至 %s（%s）</i>\n%s",
		esc(poolLabel(p.Pool)), period, from.In(zone).Format("01-02 15:04"), to.In(zone).Format("01-02 15:04"), esc(zone.String()), marketCoverage(rows, window, now))
	if truncated {
		text += " · 商品池读取上限 100。"
	}
	var headlines, details []string
	for _, group := range []struct{ sort, label string }{
		{"rise", "📈 关单参考价上涨"}, {"fall", "📉 关单参考价下跌"}, {"volume", "📊 站内关单量"},
	} {
		ranked := marketRank(rows, window, now, group.sort)
		if len(ranked) == 0 {
			continue
		}
		top := ranked[0]
		lead := fmt.Sprintf("关单量 <code>%d</code>", top.volume)
		if group.sort != "volume" {
			lead = fmt.Sprintf("<b>%+.1f%%</b>", 100**top.change)
		}
		headlines = append(headlines, "<b>"+group.label+"</b> · "+
			telegram.Link(top.rule.Slug, itemURL(top.rule.Slug)+"/statistics")+" · "+lead)
		lines := make([]string, 0, 3)
		for _, row := range ranked[:min(3, len(ranked))] {
			line := row.line(window, zone)
			if snapshot, ok := i.bot.Market.LastSnapshot(row.rule.Query()); ok &&
				!snapshot.At.After(now) && now.Sub(snapshot.At) <= domain.QuoteFreshness {
				buy, sell := row.rule.BestListings(snapshot.Orders)
				var quotes []string
				if buy.Count > 0 {
					quotes = append(quotes, fmt.Sprintf("买 %d p", buy.Order.Platinum))
				}
				if sell.Count > 0 {
					quotes = append(quotes, fmt.Sprintf("卖 %d p", sell.Order.Platinum))
				}
				if len(quotes) > 0 {
					line += fmt.Sprintf("\n本机盘口 %s · %s", strings.Join(quotes, " / "), snapshot.At.In(zone).Format("01-02 15:04 MST"))
				}
			}
			lines = append(lines, line)
		}
		details = append(details, "<b>"+group.label+"</b>\n"+strings.Join(lines, "\n\n"))
	}
	if len(headlines) == 0 {
		text += "\n\n<i>本期关单数据覆盖不足，暂无排行。</i>"
	} else {
		text += "\n\n" + strings.Join(headlines, "\n") + "\n\n" +
			telegram.ExpandableQuote("<b>排行详情</b>\n"+strings.Join(details, "\n\n"))
	}
	health, err := i.bot.Store.Health(ctx)
	if err != nil {
		return "", err
	}
	text += fmt.Sprintf("\n\n<b>📡 监控</b> · 运行中 %d · 暂停 %d", health.Active, health.Paused)
	if len(headlines) > 0 {
		text += "\n<i>涨跌比较相邻等长窗口；关单量为站内汇总。</i>"
	}
	return fitMessage(text), nil
}

func (b *Bot) DigestLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		now := time.Now()
		prefs, err := b.Store.EnabledDigests(ctx, b.Out.BotID())
		if err != nil && ctx.Err() == nil {
			b.Log.Warn("digest_preferences_failed", "error", err)
		}
		for _, p := range prefs {
			if !b.DigestAllowed(p.User) {
				continue
			}
			if err := b.prepareDigest(ctx, p, now); err != nil && ctx.Err() == nil {
				b.Log.Warn("digest_generation_failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// prepareDigest warms the selected pool ahead of delivery and lets a cold pool
// make progress over successive budgeted ticks before sending partial results.
func (b *Bot) prepareDigest(ctx context.Context, p storage.DigestPreference, now time.Time) error {
	period, scheduled := digestPeriod(p, now)
	keyPeriod := period
	if keyPeriod == "" {
		keyPeriod, _ = digestPeriod(p, now.Add(30*time.Minute))
	}
	if keyPeriod == "" {
		return nil
	}
	key := storage.BotKey{Bot: b.Out.BotID(), User: p.User, Chat: p.User}
	has, err := b.Store.DigestExists(ctx, key, keyPeriod)
	if err != nil || has {
		return err
	}
	work, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	i := interaction{bot: b, key: key, now: now}
	rules, truncated, err := i.poolRules(work, p.Pool)
	if err != nil {
		return err
	}
	i.refreshMarketPool(work, rules)
	if period == "" {
		return nil
	}
	if now.Sub(scheduled) < 20*time.Minute && slices.ContainsFunc(rules, func(r domain.Rule) bool {
		return b.Market.HistoryDue(r.Query())
	}) {
		return nil
	}
	body, err := i.digestText(work, p, rules, truncated, scheduled)
	if err != nil {
		return err
	}
	return b.Store.QueueDigest(work, key, p, period, body, now)
}

func (b *Bot) DigestAllowed(user int64) bool {
	t := b.Config.Telegram
	return user > 0 && slices.Contains(t.AllowedUserIDs, user) && (len(t.AllowedChatIDs) == 0 || slices.Contains(t.AllowedChatIDs, user))
}
