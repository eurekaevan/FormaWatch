package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/storage"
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
	days := 1
	if p.Cadence == "weekly" {
		days = 7
	}
	for _, offset := range []int{0, -1} {
		day := local.AddDate(0, 0, offset)
		if p.Cadence == "weekly" && day.Weekday() != time.Monday {
			continue
		}
		elapsed := minute - p.Minute - offset*24*60
		if elapsed >= 0 && elapsed < 120 {
			return p.Cadence + "/" + day.Format(time.DateOnly), day.AddDate(0, 0, -days)
		}
	}
	return "", time.Time{}
}

func (i *interaction) digestAction(ctx context.Context, kind, arg string) error {
	p, err := i.bot.Store.DigestPreference(ctx, i.key)
	if err != nil {
		return err
	}
	switch kind {
	case "digest-toggle":
		p.Enabled = !p.Enabled
		i.digest = &p
	case "digest-config":
		return i.view("发送 频率 时间 时区 商品池。\n例如 daily 19:30 Asia/Taipei favorite。\n频率 daily 或 weekly（周一），商品池 favorite、active、holdings 或 custom/池名称。", "digest-config", []choice{button("取消", "digest")})
	case "digest-run":
		i.analysisKind = "digest"
		if i.bot.quotes == nil {
			i.loadDigest(ctx)
			return i.renderDigest("")
		}
		return i.renderDigest("正在汇总本地数据…")
	}
	return i.digestSettings(p)
}

func (i *interaction) digestSettings(p storage.DigestPreference) error {
	state, toggle := "已关闭", "启用"
	if p.Enabled {
		state, toggle = "已启用", "暂停"
	}
	return i.view(fmt.Sprintf("市场简报 · %s\n%s · %02d:%02d · %s · %s\n简报只读取所选商品池的本地数据。", state, p.Cadence, p.Minute/60, p.Minute%60, p.Zone, p.Pool), "digest",
		[]choice{button(toggle, "digest-toggle"), button("修改时间和商品池", "digest-config"), button("立即查看", "digest-run")}, []choice{button("市场机会", "screener"), button("主菜单", "cmd start")})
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
	} else if !slices.Contains([]string{"favorite", "active", "holdings", "visit"}, pool) {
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
		days := 1
		if p.Cadence == "weekly" {
			days = 7
		}
		i.analysisText, err = i.digestText(ctx, p, i.now.AddDate(0, 0, -days))
	}
	if err != nil {
		i.bot.Log.Warn("digest_failed", "error", err)
		i.analysisText = "简报生成失败。"
	}
}

func (i *interaction) renderDigest(notice string) error {
	if notice == "" {
		notice = i.analysisText
	}
	return i.view(notice, "digest-result", []choice{button("简报设置", "digest"), button("市场机会", "screener")})
}

func (i *interaction) digestText(ctx context.Context, p storage.DigestPreference, from time.Time) (string, error) {
	rules, _, err := i.poolRules(ctx, p.Pool)
	if err != nil {
		return "", err
	}
	text := fmt.Sprintf("FormaWatch · 市场简报\n商品池 %s · %d 个变体\n统计自 %s", p.Pool, len(rules), from.UTC().Format(time.RFC3339))
	for _, side := range []string{"sell", "buy"} {
		rows, err := i.localScreen(ctx, rules, side, screenFilter{Sort: "score"}, i.now)
		if err != nil {
			return "", err
		}
		label := "买入机会"
		if side == "buy" {
			label = "出售机会"
		}
		var high, stale, unscored int
		text += "\n" + label
		for _, r := range rows {
			o := r.Score
			if !o.Fresh || o.Price <= 0 {
				stale++
			}
			if o.Score == nil || o.EffectiveWeight < 100 {
				unscored++
				continue
			}
			if *o.Score >= 70 && high < 3 {
				text += fmt.Sprintf("\n%s · %d p/笔 · %.0f/100 · %s", r.Rule.Slug, o.Price, *o.Score, o.QuoteAt.UTC().Format("01-02 15:04Z"))
				high++
			}
		}
		if high == 0 {
			text += " · 暂无完整高分结果"
		}
		text += fmt.Sprintf("\n缺少新鲜报价 %d · 无完整评分 %d", stale, unscored)
		if side == "sell" {
			slices.SortFunc(rows, func(a, b screenRow) int { return screenCompare(a, b, "change") })
			var changed int
			for _, row := range rows {
				if row.Change != nil && changed < 3 && row.Score.Fresh {
					if changed == 0 {
						text += "\n近期卖价变化（约 24h）"
					}
					text += fmt.Sprintf("\n%s · %+.1f%%", row.Rule.Slug, 100**row.Change)
					changed++
				}
			}
		}
	}
	trades, err := i.bot.Store.Trades(ctx, i.key)
	if err != nil {
		return "", err
	}
	book, err := domain.RebuildLedger(trades, true)
	if err != nil {
		return "", err
	}
	var pnl, sales int64
	unknown := 0
	for _, r := range book.Sales {
		if r.Trade.At.Before(from) {
			continue
		}
		sales += *r.Trade.Platinum
		if r.PnL == nil {
			unknown++
		} else {
			pnl += *r.PnL
		}
	}
	text += fmt.Sprintf("\n实际出售 %d p · 已实现收益 %+d p · 未知成本出售 %d 笔", sales, pnl, unknown)
	health, err := i.bot.Store.Health(ctx)
	if err != nil {
		return "", err
	}
	text += fmt.Sprintf("\n监控运行中 %d · 暂停 %d", health.Active, health.Paused)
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
			period, from := digestPeriod(p, now)
			if period == "" {
				continue
			}
			key := storage.BotKey{Bot: b.Out.BotID(), User: p.User, Chat: p.User}
			has, err := b.Store.DigestExists(ctx, key, period)
			if err != nil {
				b.Log.Warn("digest_check_failed", "error", err)
				continue
			}
			if has {
				continue
			}
			work, cancel := context.WithTimeout(ctx, 12*time.Second)
			i := interaction{bot: b, key: key, now: now}
			text, err := i.digestText(work, p, from)
			if err == nil {
				err = b.Store.QueueDigest(work, key, p, period, text, now)
			}
			cancel()
			if err != nil && ctx.Err() == nil {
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

func (b *Bot) DigestAllowed(user int64) bool {
	t := b.Config.Telegram
	return user > 0 && slices.Contains(t.AllowedUserIDs, user) && (len(t.AllowedChatIDs) == 0 || slices.Contains(t.AllowedChatIDs, user))
}
