package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/httpx"
	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/telegram"
)

func (b *Bot) marketError(ctx context.Context, err error) {
	var failure *httpx.Error
	if errors.As(err, &failure) && failure.Kind == httpx.Forbidden {
		now := time.Now()
		until := now.Add(failure.RetryAfter)
		if save := b.Store.PauseMarket(ctx, until); save != nil {
			b.Log.Warn("market_pause_save_failed", "error", save)
		}
		if save := b.Store.QueueMarketAlert(ctx, b.Destination, now, until); save != nil {
			b.Log.Warn("market_alert_save_failed", "error", save)
		}
	}
}

func sideLabel(side string) string {
	if side == "buy" {
		return "买单"
	}
	return "卖单"
}
func priceValue(n *int) string {
	if n == nil {
		return "—"
	}
	return fmt.Sprintf("%d p", *n)
}
func statusLabel(status string) string {
	switch status {
	case "online":
		return "网站在线"
	case "ingame":
		return "游戏内在线"
	case "offline":
		return "离线"
	case "any":
		return "不限"
	default:
		return trim(status, 24)
	}
}
func filterStatus(status string) string {
	if status == "online" {
		return "网站或游戏内在线"
	}
	return statusLabel(status)
}
func profile(r domain.Rule) string {
	conditions := []string{r.Platform, fmt.Sprintf("Crossplay=%t", r.Crossplay)}
	labels := []struct {
		label string
		n     *int
	}{{"Rank", r.Rank}, {"Charges", r.Charges}, {"Amber", r.AmberStars}, {"Cyan", r.CyanStars}}
	for _, x := range labels {
		if x.n != nil {
			conditions = append(conditions, fmt.Sprintf("%s=%d", x.label, *x.n))
		}
	}
	if r.Subtype != "" {
		conditions = append(conditions, "Subtype="+trim(r.Subtype, 40))
	}
	return strings.Join(conditions, " · ")
}

func (i *interaction) watchMode() error {
	if i.session.ThresholdSource == "" {
		i.session.ThresholdSource = i.session.Draft.Source
	}
	return i.view("🔔 <b>选择监控模式</b>", "watch-mode",
		[]choice{button("🎯 固定目标价格", "choose-threshold"), button("📉 新低价监控", "choose-low")}, backCancel("attribute-back"))
}
func (i *interaction) side() error {
	back := "watch-mode"
	return i.view("↔️ <b>选择挂牌方向</b>", "side", []choice{button("🟢 卖单 ≤ 目标价", "side sell"), button("🔵 买单 ≥ 目标价", "side buy")}, backCancel(back))
}
func (i *interaction) target() error {
	return i.view("🎯 <b>输入目标价格</b>\n<i>请输入目标白金价格（1–900000）。</i>", "target", backCancel("side-view"))
}
func (i *interaction) filters() error {
	back := "target-view"
	if i.session.Draft.WatchMode() == domain.NewLow {
		back = "watch-mode"
	}
	return i.view("🎛 <b>过滤与执行条件</b>\n<blockquote>"+ruleSummary(i.session.Draft)+"</blockquote>\n\n<i>可直接点击下方确认，或发送 字段=值 调整。</i>\n"+esc(editHelp),
		"filters", []choice{button("✅ 使用当前条件", "confirm-create")}, backCancel(back))
}
func (i *interaction) confirmCreate() error {
	return i.view("📋 <b>确认创建监控？</b>\n<blockquote>"+ruleSummary(i.session.Draft)+"</blockquote>", "confirm-create", []choice{button("💾 保存监控", "save")}, backCancel("filters-view"))
}

func ruleSummary(r domain.Rule) string {
	active := "已启用"
	if !r.Enabled {
		active = "已暂停"
	}
	switch r.WatchMode() {
	case domain.NewLow:
		return fmt.Sprintf("<b>%s</b> · %s · <code>新低价监控</code>\n%s · 完整可见卖单\n%s · 库存 ≥%d · 周期 %s",
			esc(r.Slug), active, esc(profile(r)), esc(filterStatus(r.Status)), r.MinQuantity, r.Interval)
	case domain.NewHigh, domain.RollingLow, domain.SmartLow:
		return fmt.Sprintf("<b>%s</b> · %s · <code>%s</code> · %s\n%s · %s · 每笔 %d 件\n%s · 库存 ≥%d · 周期 %s · %s",
			esc(r.Slug), active, esc(modeLabel(r)), sideLabel(r.Side), esc(profile(r)), esc(r.Source), r.TradeUnit(), esc(filterStatus(r.Status)), r.MinQuantity, r.Interval, esc(replayParams(r)))
	default:
		direction := "≤"
		if r.Side == "buy" {
			direction = "≥"
		}
		return fmt.Sprintf("<b>%s</b> · %s · <code>固定目标价格</code> · <b>%s %s %d p</b>\n%s · %s\n%s · 库存 ≥%d · 周期 %s · 冷却 %s",
			esc(r.Slug), active, sideLabel(r.Side), direction, r.Target, esc(profile(r)), esc(r.Source), esc(filterStatus(r.Status)), r.MinQuantity, r.Interval, r.Cooldown)
	}
}
func (i *interaction) rules(ctx context.Context, page int, mode string) error {
	load := i.bot.Store.Rules
	if mode == "history" || mode == "slug-history" || mode == "item-history" {
		load = i.bot.Store.HistoryRules
	}
	rules, err := load(ctx)
	if err != nil {
		return err
	}
	if mode == "slug-history" {
		rules = slices.DeleteFunc(rules, func(r domain.Rule) bool { return r.Slug != i.session.Draft.Slug })
	}
	if mode == "item-history" || mode == "item-watches" {
		r := i.session.Item
		if r.Slug == "" {
			r = i.session.Draft
		}
		rules = slices.DeleteFunc(rules, func(other domain.Rule) bool { return variantKey(r) != variantKey(other) })
	}
	if len(rules) == 0 {
		back := button("🔍 搜索商品", "cmd search")
		if i.session.Item.Slug != "" {
			back = button("⬅ 返回商品", "item")
		}
		empty := "📋 <b>当前没有符合条件的监控规则。</b>"
		if mode == "history" || mode == "slug-history" || mode == "item-history" {
			empty = "📈 <b>没有可查看的监控历史。</b>"
		}
		return i.view(empty, "menu", []choice{back, button("🏠 主菜单", "cmd start")})
	}
	start, end, last := pageBounds(len(rules), page, i.bot.Config.Telegram.WatchPageSize)
	page = min(max(page, 0), last)
	rows := make([][]choice, 0, 12)
	var lines []string
	for _, r := range rules[start:end] {
		label := r.Slug + " · " + sideLabel(r.Side)
		item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
		if err != nil {
			return err
		}
		if item.ID != "" {
			label = displayName(item, i.locale(ctx)) + " · " + modeLabel(r)
		}

		if !r.Enabled {
			label += " · 暂停"
		}
		lines = append(lines, lifecycleIcon(r)+" <b>"+esc(label)+"</b> · <code>"+esc(lifecycleLabel(r))+"</code>")
		op := mode
		if mode == "item-watches" {
			op = "detail"
		}
		if mode == "item-history" || mode == "slug-history" {
			op = "history"
		}
		if mode == "slug-history" && i.session.Mode != "" {
			op = "history-" + i.session.Mode
		}
		rows = append(rows, []choice{ruleChoice(r, label, op)})
	}
	rows = append(rows, pager(page, last, "rules "+mode+" "))
	if i.session.Item.Slug != "" {
		rows = append(rows, []choice{button("⬅ 返回商品", "item")})
	}
	rows = append(rows, []choice{button("🏠 主菜单", "cmd start")})
	return i.view(fmt.Sprintf("📋 <b>监控列表</b> · <code>%d</code> 条 · 第 <code>%d/%d</code> 页\n\n<blockquote>%s</blockquote>", len(rules), page+1, last+1, strings.Join(lines, "\n")), mode, rows...)
}
func ruleChoice(r domain.Rule, label, op string) choice {
	return button(label, "pick-rule "+r.ID+" "+strconv.FormatInt(r.Revision, 10)+" "+op)
}
func (i *interaction) detail(ctx context.Context, r domain.Rule) error {
	outcome, at, err := i.bot.Store.RuleOutcome(ctx, r.ID)
	if err != nil {
		return err
	}
	item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
	if err != nil {
		return err
	}
	name := r.Slug
	if item.ID != "" {
		name = displayName(item, i.locale(ctx))
	}
	header := fmt.Sprintf("%s <b>%s</b>\n<code>%s</code> · <b>%s</b>", lifecycleIcon(r), esc(name), esc(modeLabel(r)), esc(lifecycleLabel(r)))
	if attr := attributes(r); attr != "" {
		header += " · <code>" + esc(attr) + "</code>"
	}

	var priceLines []string
	edit := ruleChoice(r, "🎯 修改目标价", "target")
	if r.WatchMode() == domain.NewLow {
		edit = ruleChoice(r, "🔄 重置最低纪录", "reset-low")
		state, err := i.bot.Store.LowState(ctx, r.ID)
		if err != nil {
			return err
		}
		if state.Initial == 0 {
			priceLines = append(priceLines, "⏳ 等待首次有效价格采样。")
		} else {
			priceLines = append(priceLines,
				fmt.Sprintf("📉 <b>历史观测最低 %d p</b> · 累计跌幅 <code>%s</code>", state.Lowest, esc(domain.PriceDrop(state.Initial, state.Lowest))),
				fmt.Sprintf("初始价格 <code>%d p</code> · 最近有效最低 <code>%d p</code>", state.Initial, state.Current),
				fmt.Sprintf("当前较初始 %s · 累计突破 <code>%d</code> 次 · 最近突破 %s", esc(domain.PriceDrop(state.Initial, state.Current)), state.Breaks, esc(i.time(ctx, state.Broken))),
				fmt.Sprintf("首次采样 %s · 最近有效采样 %s", esc(i.time(ctx, state.Initialized)), esc(i.time(ctx, state.Checked))))
		}
	} else if r.WatchMode().Intelligent() {
		state, err := i.bot.Store.StrategyState(ctx, r.ID)
		if err != nil {
			return err
		}
		priceLines = append(priceLines, esc(i.signalDetails(ctx, r, state)))
		edit = ruleChoice(r, "⚙️ 高级设置", "edit")
		if r.WatchMode() == domain.NewHigh {
			edit = ruleChoice(r, "🔄 重置最高纪录", "reset-high")
		}
	} else {
		summaries, _, err := i.bot.Store.WatchDashboard(ctx, "", "", r.ID, 0, 1)
		if err != nil {
			return err
		}
		targetLine := fmt.Sprintf("🎯 <b>目标 %s %s %d p</b>", sideLabel(r.Side), map[string]string{"sell": "≤", "buy": "≥"}[r.Side], r.Target)
		if len(summaries) > 0 {
			targetLine += " · " + esc(snapshotLabel(summaries[0], i.now))
		}
		priceLines = append(priceLines, targetLine)
	}
	if i.bot.Realtime != nil {
		p, err := i.preferences(ctx)
		if err != nil {
			return err
		}
		if o, ok := i.bot.Realtime.Preview(r); p.RealtimePreview && ok {
			priceLines = append(priceLines, fmt.Sprintf("⚡ 候选机会 <code>%d p / 笔</code> · 尚未确认", o.Price))
		}
	}

	scheduled, event, source, err := i.bot.Store.ObservationTimes(ctx, r.ID)
	if err != nil {
		return err
	}
	sourceLabel := map[string]string{"scheduled": "周期检查", "realtime": "实时触发 REST", "reconciliation": "连接恢复校准", "manual": "手动检查"}[source]
	if sourceLabel == "" {
		sourceLabel = "暂无来源记录"
	}
	metaLines := []string{
		"🎛 " + esc(filterDescription(r)) + " · 周期 <code>" + esc(r.Interval.String()) + "</code>",
		fmt.Sprintf("⚡ 执行 %s · %s", esc(r.ExecutionMode()), esc(i.bot.Realtime.RuleStatus(r))),
		fmt.Sprintf("🕒 最近有效周期采样 %s", esc(i.time(ctx, scheduled))),
		fmt.Sprintf("⚡ 最近提前确认 %s · 最近价格事件 %s", esc(i.time(ctx, event)), esc(sourceLabel)),
	}
	status := map[string]string{"ok": "成功", "error": "失败", "paused": "等待市场恢复", "running": "采样中", "interrupted": "已中断"}[outcome]
	if status != "" {
		metaLines = append(metaLines, "🩺 最近检查 "+esc(status)+" · "+esc(i.time(ctx, at)))
	}
	if !r.CompletedAt.IsZero() {
		doneLine := "✅ 完成时间 " + esc(i.time(ctx, r.CompletedAt))
		if r.TradePrice != nil {
			doneLine += " · 旧版成交价记录 " + esc(priceValue(r.TradePrice))
		}
		metaLines = append(metaLines, doneLine)
	}

	text := header + "\n\n" + telegram.Quote(strings.Join(priceLines, "\n")) +
		"\n\n" + telegram.ExpandableQuote("<b>筛选条件与执行详情</b>\n"+strings.Join(metaLines, "\n"))
	rows := [][]choice{
		{ruleChoice(r, "💰 当前价格", "price"), ruleChoice(r, "📈 历史行情", "history"), ruleChoice(r, "🧪 策略回测", "backtest")},
	}
	if r.WatchMode() == domain.RollingLow || r.WatchMode() == domain.SmartLow {
		rows = append(rows, []choice{edit})
	} else {
		rows = append(rows, []choice{edit, ruleChoice(r, "✏️ 修改规则", "edit")})
	}
	if r.Lifecycle() == "completed" {
		rows = append(rows, []choice{ruleChoice(r, "🔄 重新激活", "reactivate"), ruleChoice(r, "🗑 删除", "unwatch")})
	} else {
		operation, label := "resume", "▶ 恢复"
		if r.Enabled {
			operation, label = "pause", "⏸ 暂停"
		}
		rows = append(rows, []choice{ruleChoice(r, label, operation), ruleChoice(r, "✅ 完成监控", "complete"), ruleChoice(r, "🗑 删除", "unwatch")})
	}
	if r.SupportsRealtime() && r.CompletedAt.IsZero() {
		next := "hybrid"
		if r.ExecutionMode() == "hybrid" {
			next = "polling"
		}
		rows = append(rows, []choice{ruleChoice(r, "⚡ 切换至 "+next, "execution-"+next),
			ruleChoice(r, fmt.Sprintf("🎚 实时优先级 %d", r.Priority), "priority")})
	}
	back := i.session.DetailReturn
	if back == "" {
		back = "watch-page " + strconv.Itoa(i.session.ListPage)
	}
	rows = append(rows, []choice{ruleChoice(r, "🛠 高级详情", "technical"), button("⬅ 返回", back), button("🏠 主菜单", "cmd start")})
	return i.view(text, "detail", rows...)
}

func (i *interaction) history(ctx context.Context, r domain.Rule, period string) error {
	durations := map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour}
	span := durations[period]
	if span == 0 {
		return i.say("请选择 24h、7d、30d 或 90d。")
	}
	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	h, err := i.bot.Store.History(queryCtx, r, i.now.Add(-span))
	if errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
		return i.say("查询超时。请缩短历史范围后再试。")
	}
	if err != nil {
		return err
	}
	text := fmt.Sprintf("📈 <b>挂牌价格快照</b> · <code>%s</code>\n<i>%s · %s · %s · %s</i>",
		esc(r.Slug), sideLabel(r.Side), esc(sourceLabel(r.Source)), esc(profile(r)), esc(period))
	switch h.Count {
	case 0:
		text += "\n\n<i>当前查询条件下没有有效采样。</i>"
	default:
		change := "采样不足"
		if h.Count > 1 && h.First > 0 {
			change = fmt.Sprintf("%+d p（%+.1f%%）", h.Last-h.First, 100*float64(h.Last-h.First)/float64(h.First))
		} else if h.Count > 1 {
			change = fmt.Sprintf("%+d p", h.Last-h.First)
		}
		text += fmt.Sprintf("\n\n<blockquote>💰 <b>最低 %d p</b> · <b>最高 %d p</b>\n📊 每次采样最优价：均值 <code>%.2f p</code> · 中位数 <code>%.2f p</code>\n📈 首末变化 <code>%s</code>\n🗂 有效采样 <code>%d</code> · 覆盖 %s 至 %s</blockquote>",
			h.Min, h.Max, h.Mean, h.Median, esc(change), h.Count, esc(i.time(ctx, h.From)), esc(i.time(ctx, h.To)))
	}
	i.session.Draft, i.session.Revision = r, r.Revision
	back := ruleChoice(r, "⬅ 返回规则", "detail")
	if i.session.HistoryReturn != "" {
		back = button("⬅ 返回商品历史", i.session.HistoryReturn)
	} else if r.Removed {
		back = button("📋 历史列表", "cmd history")
	}
	return i.view(text, "history",
		[]choice{button(markSelected(period == "24h", "24 小时"), "period 24h"),
			button(markSelected(period == "7d", "7 天"), "period 7d"),
			button(markSelected(period == "30d", "30 天"), "period 30d"),
			button(markSelected(period == "90d", "90 天"), "period 90d")},
		[]choice{back, button("📋 监控列表", "cmd list")})
}

func (i *interaction) status(ctx context.Context) error {
	i.preserveJob = true
	h, err := i.bot.Store.Health(ctx)
	dbIcon, db := "🟢", "SQLite 可读"
	if err != nil {
		dbIcon, db = "🔴", "SQLite 查询失败"
	}
	market := i.bot.Market.Health()
	i.bot.mu.Lock()
	polling, recent := i.bot.polling, i.bot.recent
	i.bot.mu.Unlock()
	restIcon, rest := "🟡", "等待响应"
	if market.Error != "" {
		restIcon, rest = "🔴", market.Error
	} else if !market.LastSuccess.IsZero() {
		restIcon, rest = "🟢", "OK"
	}
	state := ws.Status{State: ws.Disabled}
	if rt := i.bot.Realtime; rt != nil {
		state = rt.Socket.Status()
	}
	mem := metrics.ReadRuntime()
	connBlock := fmt.Sprintf("%s <b>本地就绪</b> · %s\n%s <b>Market REST</b>：%s · <b>WebSocket</b>：<code>%s</code>\n💬 Telegram %s %s",
		dbIcon, db, restIcon, esc(rest), esc(string(state.State)), esc(polling), esc(recent))
	runtimeBlock := fmt.Sprintf("📡 <b>监控规则</b>：<code>%d</code> 启用 / <code>%d</code> 暂停\n🕒 最近有效响应 <code>%s</code>\n📬 待发提醒 %d · 💾 RSS <code>%.1f MiB</code>",
		h.Active, h.Paused, esc(i.time(ctx, market.LastData)), h.Pending, float64(mem.RSS)/(1<<20))
	text := fmt.Sprintf("🩺 <b>FormaWatch v%s</b> · 已运行 <code>%s</code>\n\n<blockquote>%s</blockquote>\n\n<blockquote>%s</blockquote>",
		esc(i.bot.Version), esc(time.Since(i.bot.Started).Truncate(time.Second).String()), connBlock, runtimeBlock)
	if i.english {
		text = fmt.Sprintf("🩺 <b>FormaWatch v%s</b> · Uptime <code>%s</code>\n\n<blockquote>%s %s\n%s Market REST: %s · WebSocket: %s\nTelegram %s %s</blockquote>\n\n<blockquote>Watches: %d active / %d paused\nLast data: %s\nPending alerts: %d · RSS %.1f MiB</blockquote>", esc(i.bot.Version), time.Since(i.bot.Started).Truncate(time.Second), dbIcon, i.ui(db), restIcon, esc(i.ui(rest)), esc(string(state.State)), esc(polling), esc(recent), h.Active, h.Paused, esc(i.time(ctx, market.LastData)), h.Pending, float64(mem.RSS)/(1<<20))
	}
	return i.view(text, "menu", []choice{button("⚡ 性能诊断", "ops perf"), button("🗄 存储诊断", "ops storage")},
		[]choice{button("🧮 分析任务", "ops jobs"), button("⚠️ 最近异常", "ops errors")},
		[]choice{button("🔄 刷新", "cmd status"), button("🏠 主菜单", "cmd start")})
}

func latencyLine(s metrics.LatencySummary) string {
	if s.Count == 0 {
		return "暂无样本"
	}
	note := ""
	if s.Count < 100 {
		note = " · 样本较少"
	}
	return fmt.Sprintf("P50 %s / P95 %s / P99 %s / Max %s（%d）%s", s.P50, s.P95, s.P99, s.Max, s.Count, note)
}

func (i *interaction) upgradeBackupTime(ctx context.Context) string {
	path := i.bot.BackupStatusPath
	if path == "" {
		return "未报告"
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "未报告"
	}
	if err != nil {
		return "不可读取"
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() > 64 {
		return "不可读取"
	}
	data, err := io.ReadAll(io.LimitReader(file, 64))
	if err != nil {
		return "不可读取"
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil || at.After(i.now) {
		return "记录无效"
	}
	return i.time(ctx, at)
}

func analysisLabel(kind string) string {
	switch kind {
	case "replay":
		return "策略回测"
	case "replay-compare":
		return "参数比较"
	case "replay-chart", "chart":
		return "历史图表"
	case "market-history", "market-chart":
		return "市场历史"
	case "export", "market-export", "replay-export", "ledger-export":
		return "CSV 导出"
	case "screen-run", "screen-refresh", "screen-market":
		return "市场筛选"
	case "opportunity":
		return "机会评分"
	case "ledger-view":
		return "旧交易历史"
	case "digest":
		return "市场简报"
	default:
		return "历史分析"
	}
}

func (b *Bot) analysisWorkLines(now time.Time) []string {
	b.quoteMu.Lock()
	defer b.quoteMu.Unlock()
	var running, queued []string
	for _, job := range b.quoteJobs {
		if job.kind == "" {
			continue
		}
		if job.startedAt.IsZero() {
			queued = append(queued, fmt.Sprintf("排队 · %s · 已等待 %s", analysisLabel(job.kind), max(now.Sub(job.queuedAt), 0).Truncate(time.Second)))
		} else {
			running = append(running, fmt.Sprintf("运行 · %s · 已执行 %s", analysisLabel(job.kind), max(now.Sub(job.startedAt), 0).Truncate(time.Second)))
		}
	}
	slices.Sort(queued)
	return append(running, queued...)
}

func (i *interaction) operationalPage(ctx context.Context, page string) error {
	m := metrics.Read(ctx)
	var text string
	var actions []choice
	switch page {
	case "perf":
		i.preserveJob = true
		hit, miss := m.Counter["market_cache_hit"], m.Counter["market_cache_miss"]
		cacheLine := fmt.Sprintf("行情缓存命中 <code>%d</code> / 未命中 <code>%d</code> · 合并 <code>%d</code>", hit, miss, m.Counter["market_coalesced"])
		if hit+miss > 0 {
			cacheLine += fmt.Sprintf(" · 缓存命中率 %.1f%%", 100*float64(hit)/float64(hit+miss))
		}
		summary := fmt.Sprintf("REST 平均 <code>%.3f</code> req/s · 全局预算 <code>%.3f</code> req/s\n%s\n启用 <code>%d</code> · 查询组 <code>%d</code> · 已到期规则 %d · 正在检查 <code>%d</code>\n基础轮询估计 <code>%.3f–%.3f</code> req/s（充分共享到独立执行）",
			m.MarketMeanRPS, m.BudgetRPS, cacheLine, m.ActiveRules, m.QueryGroups, m.PendingRules, m.RunningChecks, m.PollingRPS, m.UnsharedRPS)
		warn := ""
		if m.PollingRPS > m.BudgetRPS {
			warn = "\n\n⚠️ <i>基础需求已超过预算，可延长轮询间隔、合并查询条件或降低非必要确认负载。</i>"
		} else if m.UnsharedRPS > m.BudgetRPS {
			warn = "\n\n💡 <i>容量取决于实际能合并的请求。重试、目录和确认也会占用预算。</i>"
		}
		latencies := "调度等待：" + esc(latencyLine(m.Latency["schedule_delay"])) +
			"\n候选进入调度：" + esc(latencyLine(m.Latency["early_schedule"])) +
			"\n实时确认：" + esc(latencyLine(m.Latency["early_confirm"])) +
			"\n通知排队至发送：" + esc(latencyLine(m.Latency["notification_queue"]))
		text = "⚡ <b>性能诊断</b> · <i>本次进程</i>\n\n<blockquote>" + summary + "</blockquote>" + warn + "\n\n<b>⏱ 延迟分布</b>\n<blockquote>" + latencies + "</blockquote>"
	case "storage":
		i.preserveJob = true
		db, err := i.bot.Store.Diagnostics(ctx)
		if err != nil {
			text = "🗄 <b>存储诊断</b>\n<i>存储诊断暂不可用。</i>"
			break
		}
		summary := fmt.Sprintf("SQLite <code>%d B</code> · WAL <code>%d B</code> · <code>%d</code> 页（空闲 <code>%d</code>）\n写连接累计等待 <code>%s</code> · 读连接累计等待 <code>%s</code>\n最近清理 %s\n最近 PASSIVE %s · WAL 页 <code>%d</code> / 已 checkpoint <code>%d</code> / Busy <code>%d</code>",
			db.DatabaseBytes, db.WALBytes, db.Pages, db.FreePages, esc(db.Writer.WaitDuration.String()), esc(db.Reader.WaitDuration.String()),
			esc(i.time(ctx, db.LastRetention)), esc(i.time(ctx, db.Checkpoint.At)), db.Checkpoint.Log, db.Checkpoint.Checkpointed, db.Checkpoint.Busy)
		latencies := "分析查询：" + esc(latencyLine(m.Latency["sqlite_analysis_query"])) +
			"\n事务：" + esc(latencyLine(m.Latency["sqlite_transaction"])) +
			"\n最近确认的升级备份 " + esc(i.upgradeBackupTime(ctx))
		text = "🗄 <b>存储诊断</b>\n\n<blockquote>" + summary + "</blockquote>\n\n<blockquote>" + latencies + "</blockquote>"
	case "jobs":
		i.preserveJob = true
		summary := fmt.Sprintf("运行 <code>%d</code> · 等候 <code>%d</code> · 已取消 <code>%d</code> · 已超时 <code>%d</code> · 队满拒绝 <code>%d</code>",
			m.Gauge["analytics_running"], m.Gauge["analytics_queued"], m.Counter["analytics_cancelled"], m.Counter["analytics_timed_out"], m.Counter["analytics_rejected"])
		for _, work := range i.bot.analysisWorkLines(i.now) {
			summary += "\n• " + esc(work)
		}
		latencies := "分析任务：" + esc(latencyLine(m.Latency["analytics_job"])) +
			"\n回放：" + esc(latencyLine(m.Latency["replay"])) +
			"\n筛选：" + esc(latencyLine(m.Latency["screener"])) +
			"\n图表：" + esc(latencyLine(m.Latency["chart"])) +
			"\n账本重建：" + esc(latencyLine(m.Latency["ledger_rebuild"]))
		text = "🧮 <b>分析任务</b>\n\n<blockquote>" + summary + "</blockquote>\n\n<b>⏱ 耗时分布</b>\n<blockquote>" + latencies + "</blockquote>"
		actions = []choice{button("🛑 取消本会话任务", "ops cancel")}
	case "cancel":
		text = "🛑 <b>已请求取消本会话的分析任务。</b>"
	case "errors":
		i.preserveJob = true
		health := i.bot.Market.Health()
		marketStatus := health.Error
		if marketStatus == "" {
			marketStatus = "正常"
		}
		rt := i.bot.Realtime
		summary := fmt.Sprintf("Market %s · 剩余暂停 <code>%s</code>\n403 / 429 / 5xx：%d / %d / %d\nSQLite Busy / Locked：<code>%d / %d</code>\nTelegram 失败尝试 %d · 重试 %d · Callback 错误 %d",
			esc(marketStatus), esc(i.bot.Market.PauseRemaining().Round(time.Second).String()), m.Counter["market_403"], m.Counter["market_429"],
			m.Counter["market_5xx"], m.Counter["sqlite_busy"], m.Counter["sqlite_locked"], m.Counter["notification_failure"],
			m.Counter["notification_retries"], m.Counter["callback_errors"])
		text = "⚠️ <b>最近异常</b> · <i>本次进程</i>\n\n<blockquote>" + summary + "</blockquote>"
		if rt != nil {
			wsStatus := rt.Socket.Status()
			wsErr := wsStatus.Error
			if wsErr == "" {
				wsErr = "无"
			}
			c := rt.Stats()
			text += fmt.Sprintf("\n\n<b>⚡ 实时通道</b>\n<blockquote>状态 <code>%s</code> · 重连 <code>%d</code> · 最近异常 %s\n接收 <code>%d</code> · 匹配 <code>%d</code> · 去重 <code>%d</code> · 等候 <code>%d</code> · 过期 <code>%d</code> · 丢弃 <code>%d</code></blockquote>",
				esc(string(wsStatus.State)), wsStatus.Reconnects, esc(wsErr), wsStatus.Received, c.Matched, c.Duplicate, c.QueueDepth, c.Expired, c.Dropped)
		}
	default:
		return i.status(ctx)
	}
	back := []choice{button("🩺 运行状态", "cmd status"), button("🏠 主菜单", "cmd start")}
	if len(actions) == 0 {
		return i.view(text, "menu", back)
	}
	return i.view(text, "menu", actions, back)
}

func (i *interaction) settings(ctx context.Context, args []string) error {
	if len(args) == 2 && args[0] == "locale" {
		return i.preferenceValue(ctx, "locale", args[1])
	} else if len(args) == 1 && args[0] == "refresh" {
		i.bot.mu.Lock()
		canRefresh := i.now.Sub(i.bot.requested) >= time.Minute
		if canRefresh {
			i.bot.requested = i.now
		}
		i.bot.mu.Unlock()
		if canRefresh {
			select {
			case i.bot.Refresh <- struct{}{}:
			default:
			}
			return i.say("目录刷新已请求。刷新成功前继续使用现有目录。")
		}
		return i.say("已请求过刷新，请等一分钟再试。")
	} else if len(args) > 0 {
		return i.say("用法 /settings [locale zh-hans|en | refresh]")
	}
	return i.preferenceView(ctx, "")
}
