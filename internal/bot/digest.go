package bot

import (
	"context"
	"fmt"
	"slices"
	"strconv"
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

func validDigestZone(zone string) bool {
	if zone == "" || zone == "Local" || len(zone) > 64 {
		return false
	}
	_, err := time.LoadLocation(zone)
	return err == nil
}

func parseDigestTime(raw string) (int, bool) {
	digits := func(s string) bool {
		return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' })
	}
	s := strings.ReplaceAll(strings.TrimSpace(raw), "：", ":")
	if hStr, mStr, ok := strings.Cut(s, ":"); ok {
		if len(hStr) < 1 || len(hStr) > 2 || len(mStr) != 2 || !digits(hStr) || !digits(mStr) {
			return 0, false
		}
		h, _ := strconv.Atoi(hStr)
		m, _ := strconv.Atoi(mStr)
		if h > 23 || m > 59 {
			return 0, false
		}
		return h*60 + m, true
	}
	if len(s) < 1 || len(s) > 2 || !digits(s) {
		return 0, false
	}
	h, _ := strconv.Atoi(s)
	if h > 23 {
		return 0, false
	}
	return h * 60, true
}

func (i *interaction) effectiveDigest(ctx context.Context) (storage.DigestPreference, bool, error) {
	p, err := i.bot.Store.DigestPreference(ctx, i.key)
	if err != nil {
		return p, false, err
	}
	if p.Revision > 0 {
		return p, true, nil
	}
	p.Zone = i.location(ctx).String()
	for _, pool := range []string{"favorite", "active", "visit"} {
		_, empty, err := i.digestPoolCount(ctx, pool)
		if err != nil {
			return p, false, err
		}
		if !empty {
			p.Pool = pool
			return p, false, nil
		}
	}
	custom, _, err := i.bot.Store.Collection(ctx, i.key, "pools", 0, 12)
	if err != nil {
		return p, false, err
	}
	for _, entry := range custom {
		pool := "custom/" + entry.Entry
		_, empty, err := i.digestPoolCount(ctx, pool)
		if err != nil {
			return p, false, err
		}
		if !empty {
			p.Pool = pool
			return p, false, nil
		}
	}
	return p, false, nil
}

func (i *interaction) resolveDigestPool(ctx context.Context, raw string) (string, bool, error) {
	switch raw {
	case "favorite", "active", "visit":
		return raw, true, nil
	case "", "holdings":
		return "", false, nil
	}
	name, hasPrefix := strings.CutPrefix(raw, "custom/")
	if hasPrefix && name == "" {
		return "", false, nil
	}
	if !hasPrefix {
		name = raw
	}
	exists, err := i.bot.Store.HasCollection(ctx, i.key, "pools", name)
	if err != nil || !exists {
		return "", false, err
	}
	return "custom/" + name, true, nil
}

func (i *interaction) digestError(text string) error {
	_ = i.say(text)
	if i.result.Callback == "" {
		i.result.Keys = telegram.Keyboard{{
			{Text: i.ui("⬅ 返回简报"), Data: "nav:new:digest"},
			{Text: i.ui("🏠 主菜单"), Data: "nav:new:cmd start"},
		}}
	}
	return nil
}

func (i *interaction) digestAction(ctx context.Context, kind, arg string) error {
	saved, hasSaved, err := i.effectiveDigest(ctx)
	if err != nil {
		return err
	}
	p := saved
	back := []choice{button("⬅ 返回简报", "digest")}
	mutated := false
	switch kind {
	case "digest":
	case "digest-edit":
		return i.digestOptions(ctx, p, arg, back)
	case "digest-config":
		fields := strings.Fields(arg)
		if (len(fields) != 3 && len(fields) != 4) || !slices.Contains([]string{"daily", "weekly"}, fields[0]) {
			return i.digestError("用法：/digest daily|weekly 时间 [时区] 商品池，如 /digest daily 19:30 favorite")
		}
		minute, ok := parseDigestTime(fields[1])
		if !ok {
			return i.digestError("发送时间格式须为 HH:MM（如 9:30 或 19:30）或整点小时（如 19）。")
		}
		poolRaw := fields[2]
		if len(fields) == 4 {
			p.Zone = fields[2]
			poolRaw = fields[3]
			if !validDigestZone(p.Zone) {
				return i.digestError("请输入 IANA 时区，如 Asia/Taipei。")
			}
		}
		pool, ok, err := i.resolveDigestPool(ctx, poolRaw)
		if err != nil {
			return err
		}
		if !ok {
			return i.digestError("找不到该商品池，可使用 favorite、active、visit 或已有自定义池名称。")
		}
		p.Cadence, p.Minute, p.Pool = fields[0], minute, pool
		mutated = true
	case "digest-time":
		minute, ok := parseDigestTime(arg)
		if !ok {
			return i.digestError("发送时间格式须为 HH:MM（如 9:30 或 19:30）或整点小时（如 19）。")
		}
		p.Minute = minute
		mutated = true
	case "digest-zone":
		p.Zone = strings.TrimSpace(arg)
		if !validDigestZone(p.Zone) {
			return i.digestError("请输入 IANA 时区，如 Asia/Taipei。")
		}
		mutated = true
	case "digest-set":
		field, value, _ := strings.Cut(arg, " ")
		switch field {
		case "cadence":
			if !slices.Contains([]string{"daily", "weekly"}, value) {
				return i.digestError("请选择每日或每周一。")
			}
			p.Cadence = value
		case "pool":
			pool, ok, err := i.resolveDigestPool(ctx, value)
			if err != nil {
				return err
			}
			if !ok {
				return i.digestError("找不到该商品池，请重新选择。")
			}
			p.Pool = pool
		case "zone":
			if !validDigestZone(value) {
				return i.digestError("请输入 IANA 时区，如 Asia/Taipei。")
			}
			p.Zone = value
		case "time":
			minute, ok := parseInt(value)
			if !ok || minute < 0 || minute >= 24*60 {
				return i.digestError("发送时间无效。")
			}
			p.Minute = minute
		default:
			return i.digestError("无效的简报设置项。")
		}
		mutated = true
	case "digest-toggle":
		p.Enabled = !p.Enabled
		mutated = true
	case "digest-enable":
		p.Enabled = true
		mutated = true
	case "digest-disable":
		p.Enabled = false
		if hasSaved && saved.Enabled {
			mutated = true
		}
	case "digest-run":
	default:
		return i.digestError("无效的简报操作。")
	}
	missing := p.Pool == "holdings"
	if name, custom := strings.CutPrefix(p.Pool, "custom/"); custom {
		exists, err := i.bot.Store.HasCollection(ctx, i.key, "pools", name)
		if err != nil {
			return err
		}
		missing = !exists
	}
	if !validDigestZone(p.Zone) {
		p.Zone = i.location(ctx).String()
	}
	count, empty, err := i.digestPoolCount(ctx, p.Pool)
	if err != nil {
		return err
	}
	if kind == "digest-run" {
		if missing || empty {
			return i.digestError("商品池为空，请先选择有商品的池。")
		}
		preview := p
		i.digestPreview = &preview
		i.analysisKind = "digest"
		if i.bot.quotes == nil {
			i.loadDigest(ctx)
			return i.renderDigest("")
		}
		return i.renderDigest("正在汇总 Warframe Market Statistics…")
	}
	if mutated {
		if missing && (p.Enabled || (kind != "digest-toggle" && kind != "digest-disable")) {
			return i.digestError("原商品池已停用或删除，请重新选择。")
		}
		if p.Enabled && empty && (kind == "digest-toggle" || kind == "digest-enable" || p.Pool != saved.Pool) {
			if kind == "digest-toggle" || kind == "digest-enable" {
				return i.digestError("商品池为空，请先选择有商品的池。")
			}
			return i.digestError("已启用简报不能切换为空商品池，请先添加商品或暂停推送。")
		}
		if !hasSaved || p != saved {
			i.digest = &p
		}
	}
	return i.digestSettings(ctx, p, !hasSaved && i.digest == nil, count, empty, missing)
}

func (i *interaction) digestPoolCount(ctx context.Context, pool string) (string, bool, error) {
	rules, truncated, err := i.poolRules(ctx, pool)
	if err != nil {
		return "", false, err
	}
	count := fmt.Sprint(len(rules))
	if truncated {
		count += "+"
	}
	return count, len(rules) == 0, nil
}

func (i *interaction) digestOptions(ctx context.Context, p storage.DigestPreference, field string, back []choice) error {
	var rows [][]choice
	step := "digest-options"
	title := ""
	switch field {
	case "cadence":
		title = i.ui("推送频率")
		rows = append(rows, []choice{button(markSelected(p.Cadence == "daily", "每日"), "digest-set cadence daily"), button(markSelected(p.Cadence == "weekly", "每周一"), "digest-set cadence weekly")})
	case "time":
		title = i.ui("选择推送时间，或直接发送 9:30、19:30 或 19。") + " · " + esc(p.Zone)
		step = "digest-time"
		for _, hours := range [][]int{{7, 8, 9}, {12, 13, 18}, {19, 20, 21}, {22, 23, 0}} {
			var row []choice
			for _, h := range hours {
				row = append(row, button(markSelected(p.Minute == h*60, fmt.Sprintf("%02d:00", h)), fmt.Sprintf("digest-set time %d", h*60)))
			}
			rows = append(rows, row)
		}
	case "zone":
		title = i.ui("选择推送时区，或直接发送 IANA 时区名。")
		step = "digest-zone"
		zone := i.location(ctx).String()
		rows = append(rows, []choice{button(i.ui("使用偏好时区")+" · "+zone, "digest-set zone "+zone)})
		for _, zones := range [][]string{{"Asia/Taipei", "Asia/Shanghai"}, {"Asia/Hong_Kong", "Asia/Tokyo"}, {"Asia/Singapore", "UTC"}} {
			var row []choice
			for _, z := range zones {
				row = append(row, button(markSelected(z == p.Zone, z), "digest-set zone "+z))
			}
			rows = append(rows, row)
		}
		return i.view("📰 <b>"+title+"</b>\n<i>"+i.ui("简报时区独立保存，更改偏好时区后不会自动同步。")+"</i>", step, append(rows, back)...)
	case "pool":
		title = i.ui("选择简报商品池")
		custom, _, err := i.bot.Store.Collection(ctx, i.key, "pools", 0, 12)
		if err != nil {
			return err
		}
		pools := []string{"favorite", "active", "visit"}
		for _, entry := range custom {
			pools = append(pools, "custom/"+entry.Entry)
		}
		for _, pool := range pools {
			count, _, err := i.digestPoolCount(ctx, pool)
			if err != nil {
				return err
			}
			rows = append(rows, []choice{button(markSelected(pool == p.Pool, i.digestPoolLabel(pool)+" · "+count), "digest-set pool "+pool)})
		}
		rows = append(rows, []choice{button("🗂 管理商品池", "screener")})
	default:
		return i.digestError("无效的简报设置项。")
	}
	return i.view("📰 <b>"+title+"</b>", step, append(rows, back)...)
}

func (i *interaction) digestPoolLabel(pool string) string {
	if name, ok := strings.CutPrefix(pool, "custom/"); ok {
		return "📁 " + name
	}
	return i.ui(poolLabel(pool))
}

func (i *interaction) digestSummary(p storage.DigestPreference) string {
	cadence := i.ui("每日") + " · 24h"
	if p.Cadence == "weekly" {
		cadence = i.ui("每周一") + " · 7d"
	}
	return fmt.Sprintf("📅 %s\n🕒 %02d:%02d · %s\n📦 %s", cadence, p.Minute/60, p.Minute%60, esc(p.Zone), esc(i.digestPoolLabel(p.Pool)))
}

func (i *interaction) digestLastDeliveryLine(ctx context.Context, p storage.DigestPreference, last storage.DigestDelivery) string {
	zone := i.location(ctx)
	if validDigestZone(p.Zone) {
		if configured, err := time.LoadLocation(p.Zone); err == nil {
			zone = configured
		}
	}
	at := last.UpdatedAt.In(zone).Format("01-02 15:04")
	switch last.State {
	case "sent":
		return "✅ " + i.ui("已发送") + " · " + at
	case "queued":
		return "⏳ " + i.ui("排队中") + " · " + esc(last.Period)
	case "sending":
		return "📤 " + i.ui("发送中") + " · " + esc(last.Period)
	case "failed":
		return "❌ " + i.ui("发送失败") + " · " + at
	case "uncertain":
		return "⚠️ " + i.ui("状态不确定") + " · " + at
	case "cancelled":
		if last.Error == "expired" {
			return "⏹ " + i.ui("已过期未发送") + " · " + at
		}
		return "⏹ " + i.ui("已取消") + " · " + at
	default:
		return esc(last.State) + " · " + at
	}
}

func (i *interaction) digestSettings(ctx context.Context, p storage.DigestPreference, first bool, count string, empty, missing bool) error {
	available := !missing && !empty
	state, toggle := "已关闭", "▶ 启用"
	if p.Enabled {
		state, toggle = "已启用", "⏸ 暂停"
	}
	text := "📰 <b>" + i.ui("市场简报") + "</b> · " + i.ui(state)
	if i.digest != nil {
		text += " · ✅ " + i.ui("已保存")
	} else if first {
		text += "\n" + i.ui("推荐设置")
	}
	text += "\n<blockquote>" + i.digestSummary(p) + " · " + count + "</blockquote>"
	if missing {
		text += "\n⚠️ " + i.ui("原商品池已停用或删除，请重新选择。")
	} else if empty {
		text += "\n⚠️ " + i.ui("商品池为空，请添加商品或更换商品池。")
	}
	if available || p.Enabled && !missing {
		next, err := i.nextDigest(ctx, p, i.digest != nil)
		if err != nil {
			return err
		}
		label := "下次计划"
		if !p.Enabled {
			label = "启用后预计"
		}
		text += "\n⏳ " + i.ui(label) + " · " + next
		if i.digest != nil && p.Enabled && next == i.ui("本期在补发窗口内") {
			text += "\n<i>" + i.ui("当前处于本期两小时补发窗口，若暂不需要可先暂停或调整时间。") + "</i>"
		}
	}
	last, hasLast, err := i.bot.Store.LastDigestDelivery(ctx, i.key, i.digest != nil)
	if err != nil {
		return err
	}
	if hasLast {
		text += "\n📬 " + i.ui("最近投递") + " · " + i.digestLastDeliveryLine(ctx, p, last)
	}
	var rows [][]choice
	if !missing {
		rows = append(rows,
			[]choice{button("📅 推送频率", "digest-edit cadence"), button("🕒 推送时间", "digest-edit time")},
			[]choice{button("📦 商品池", "digest-edit pool"), button("🌐 推送时区", "digest-edit zone")},
		)
	} else {
		rows = append(rows, []choice{button("📦 商品池", "digest-edit pool")})
	}
	var actions []choice
	if first && available {
		actions = append(actions, button("▶ 使用推荐配置并启用", "digest-enable"))
	} else if p.Enabled || available {
		actions = append(actions, button(toggle, "digest-toggle"))
	}
	if available {
		actions = append(actions, button("👁 立即预览", "digest-run"))
	}
	if len(actions) > 0 {
		rows = append(rows, actions)
	}
	rows = append(rows, []choice{button("🔥 市场机会", "screener"), button("🏠 主菜单", "cmd start")})
	return i.view(text, "digest", rows...)
}

// Use the scheduler's local catch-up window and one-delivery-per-period key.
func (i *interaction) nextDigest(ctx context.Context, p storage.DigestPreference, reschedule bool) (string, error) {
	zone, err := time.LoadLocation(p.Zone)
	if err != nil {
		return "", err
	}
	now := i.now.In(zone)
	if period, _ := digestPeriod(p, now); period != "" {
		state, err := i.bot.Store.DigestPeriodState(ctx, i.key, period)
		if err != nil {
			return "", err
		}
		if state == "queued" && !reschedule {
			return i.ui("本期已排队"), nil
		}
		if state == "" || state == "queued" {
			return i.ui("本期在补发窗口内"), nil
		}
	}
	day := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, zone)
	if now.Hour()*60+now.Minute() >= p.Minute {
		day = day.AddDate(0, 0, 1)
	}
	step := 1
	if p.Cadence == "weekly" {
		day = day.AddDate(0, 0, (7+int(time.Monday)-int(day.Weekday()))%7)
		step = 7
	}
	for {
		period := p.Cadence + "/" + day.Format(time.DateOnly)
		state, err := i.bot.Store.DigestPeriodState(ctx, i.key, period)
		if err != nil {
			return "", err
		}
		if state == "" || reschedule && state == "queued" {
			return fmt.Sprintf("%s %02d:%02d", day.Format(time.DateOnly), p.Minute/60, p.Minute%60), nil
		}
		day = day.AddDate(0, 0, step)
	}
}

func (i *interaction) loadDigest(ctx context.Context) {
	var p storage.DigestPreference
	var err error
	if i.digestPreview != nil {
		p = *i.digestPreview
	} else {
		p, _, err = i.effectiveDigest(ctx)
	}
	var rules []domain.Rule
	var truncated bool
	if err == nil {
		rules, truncated, err = i.poolRules(ctx, p.Pool)
	}
	if err == nil {
		i.refreshMarketPool(ctx, rules)
		i.analysisText, err = i.digestText(ctx, p, rules, truncated, i.now)
	}
	if err != nil {
		i.bot.Log.Warn("digest_failed", "error", err)
		i.analysisText = i.tr("简报生成失败。", "Failed to generate digest.")
	}
}

func (i *interaction) renderDigest(notice string) error {
	loading := notice != ""
	if loading {
		notice = "📰 <b>" + i.ui("市场简报") + "</b>\n\n⏳ <i>" + esc(i.ui(notice)) + "</i>"
	} else {
		notice = i.analysisText
	}
	var rows [][]choice
	if !loading && i.digestPreview != nil && !i.digestPreview.Enabled {
		rows = append(rows, []choice{button("▶ 启用简报", "digest-enable")})
	}
	rows = append(rows, []choice{button("⚙️ 简报设置", "digest"), button("🔥 市场机会", "screener")})
	return i.view(notice, "digest-result", rows...)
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
	poolName := i.ui(poolLabel(p.Pool))
	var text string
	if i.english {
		text = fmt.Sprintf("📰 <b>FormaWatch · Market digest</b>\n<i>Warframe Market Statistics · %s · %s\n%s to %s (%s)</i>\n%s",
			esc(poolName), period, from.In(zone).Format("01-02 15:04"), to.In(zone).Format("01-02 15:04"), esc(zone.String()), marketCoverage(rows, window, now, true))
		if truncated {
			text += " · Pool capped at 100 items."
		}
	} else {
		text = fmt.Sprintf("📰 <b>FormaWatch · 市场简报</b>\n<i>Warframe Market Statistics · %s · %s\n%s 至 %s（%s）</i>\n%s",
			esc(poolName), period, from.In(zone).Format("01-02 15:04"), to.In(zone).Format("01-02 15:04"), esc(zone.String()), marketCoverage(rows, window, now, false))
		if truncated {
			text += " · 商品池读取上限 100。"
		}
	}
	var headlines, details []string
	groups := []struct{ sort, label string }{
		{"rise", i.tr("📈 关单参考价上涨", "📈 Top gainers")},
		{"fall", i.tr("📉 关单参考价下跌", "📉 Top losers")},
		{"volume", i.tr("📊 站内关单量", "📊 Top closed volume")},
	}
	for _, group := range groups {
		ranked := marketRank(rows, window, now, group.sort)
		if len(ranked) == 0 {
			continue
		}
		top := ranked[0]
		lead := fmt.Sprintf(i.tr("关单量 <code>%d</code>", "Closed vol <code>%d</code>"), top.volume)
		if group.sort != "volume" {
			lead = fmt.Sprintf("<b>%+.1f%%</b>", 100**top.change)
		}
		headlines = append(headlines, "<b>"+group.label+"</b> · "+
			telegram.Link(top.rule.Slug, itemURL(top.rule.Slug)+"/statistics")+" · "+lead)
		lines := make([]string, 0, 3)
		for _, row := range ranked[:min(3, len(ranked))] {
			line := row.line(window, zone, i.english)
			if snapshot, ok := i.bot.Market.LastSnapshot(row.rule.Query()); ok &&
				!snapshot.At.After(now) && now.Sub(snapshot.At) <= domain.QuoteFreshness {
				buy, sell := row.rule.BestListings(snapshot.Orders)
				var quotes []string
				if buy.Count > 0 {
					quotes = append(quotes, fmt.Sprintf(i.tr("买 %d p", "Bid %d p"), buy.Order.Platinum))
				}
				if sell.Count > 0 {
					quotes = append(quotes, fmt.Sprintf(i.tr("卖 %d p", "Ask %d p"), sell.Order.Platinum))
				}
				if len(quotes) > 0 {
					line += fmt.Sprintf(i.tr("\n本机盘口 %s · %s", "\nLocal book %s · %s"), strings.Join(quotes, " / "), snapshot.At.In(zone).Format("01-02 15:04 MST"))
				}
			}
			lines = append(lines, line)
		}
		details = append(details, "<b>"+group.label+"</b>\n"+strings.Join(lines, "\n\n"))
	}
	if len(headlines) == 0 {
		text += "\n\n<i>" + i.tr("本期关单数据覆盖不足，暂无排行。", "Insufficient closed-order coverage for rankings.") + "</i>"
	} else {
		text += "\n\n" + strings.Join(headlines, "\n") + "\n\n" +
			telegram.ExpandableQuote("<b>"+i.tr("排行详情", "Rankings detail")+"</b>\n"+strings.Join(details, "\n\n"))
	}
	health, err := i.bot.Store.Health(ctx)
	if err != nil {
		return "", err
	}
	text += fmt.Sprintf(i.tr("\n\n<b>📡 监控</b> · 运行中 %d · 暂停 %d", "\n\n<b>📡 Watches</b> · %d active · %d paused"), health.Active, health.Paused)
	if len(headlines) > 0 {
		text += "\n<i>" + i.tr("涨跌比较相邻等长窗口；关单量为站内汇总。", "Changes compare adjacent equal windows; volume is site-reported closed volume.") + "</i>"
	}
	return fitMessageLocalized(text, i.english), nil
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
	i.english = i.locale(work) == "en"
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
