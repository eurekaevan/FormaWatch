package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/httpx"
	"formawatch/internal/market/ws"
	"formawatch/internal/storage"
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
	return i.view("请选择监控模式。", "watch-mode",
		[]choice{button("固定目标价格", "choose-threshold"), button("新低价监控", "choose-low")}, backCancel("attribute-back"))
}
func (i *interaction) side() error {
	back := "watch-mode"
	return i.view("请选择要监控的挂牌方向。", "side", []choice{button("卖单 ≤ 目标价", "side sell"), button("买单 ≥ 目标价", "side buy")}, backCancel(back))
}
func (i *interaction) target() error {
	return i.view("请输入目标价格（白金，1–900000）。", "target", backCancel("side-view"))
}
func (i *interaction) filters() error {
	back := "target-view"
	if i.session.Draft.WatchMode() == domain.NewLow {
		back = "watch-mode"
	}
	return i.view("继续使用当前过滤条件，或输入 字段=值。\n"+ruleSummary(i.session.Draft)+"\n"+editHelp,
		"filters", []choice{button("使用当前条件", "confirm-create")}, backCancel(back))
}
func (i *interaction) confirmCreate() error {
	return i.view("确认创建以下监控？\n"+ruleSummary(i.session.Draft), "confirm-create", []choice{button("保存监控", "save")}, backCancel("filters-view"))
}

func ruleSummary(r domain.Rule) string {
	active := "已启用"
	if !r.Enabled {
		active = "已暂停"
	}
	switch r.WatchMode() {
	case domain.NewLow:
		return fmt.Sprintf("%s · %s · 新低价监控\n%s · 完整可见卖单\n%s · 库存 ≥%d · 周期 %s",
			r.Slug, active, profile(r), filterStatus(r.Status), r.MinQuantity, r.Interval)
	case domain.NewHigh, domain.RollingLow, domain.SmartLow:
		return fmt.Sprintf("%s · %s · %s · %s\n%s · %s · 每笔 %d 件\n%s · 库存 ≥%d · 周期 %s · %s",
			r.Slug, active, modeLabel(r), sideLabel(r.Side), profile(r), r.Source, r.TradeUnit(), filterStatus(r.Status), r.MinQuantity, r.Interval, replayParams(r))
	default:
		direction := "≤"
		if r.Side == "buy" {
			direction = "≥"
		}
		return fmt.Sprintf("%s · %s · 固定目标价格 · %s %s %d p\n%s · %s\n%s · 库存 ≥%d · 周期 %s · 冷却 %s",
			r.Slug, active, sideLabel(r.Side), direction, r.Target, profile(r), r.Source, filterStatus(r.Status), r.MinQuantity, r.Interval, r.Cooldown)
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
		back := button("搜索商品", "cmd search")
		if i.session.Item.Slug != "" {
			back = button("返回商品", "item")
		}
		empty := "当前没有符合条件的监控规则。"
		if mode == "history" || mode == "slug-history" || mode == "item-history" {
			empty = "没有可查看的监控历史。"
		}
		return i.view(empty, "menu", []choice{back, button("主菜单", "cmd start")})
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
		lines = append(lines, label+" · "+lifecycleLabel(r))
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
		rows = append(rows, []choice{button("返回商品", "item")})
	}
	rows = append(rows, []choice{button("主菜单", "cmd start")})
	return i.view(fmt.Sprintf("监控列表 · %d 条 · 第 %d/%d 页\n%s", len(rules), page+1, last+1, strings.Join(lines, "\n")), mode, rows...)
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
	text := name + " · " + modeLabel(r) + " · " + lifecycleLabel(r)
	if attr := attributes(r); attr != "" {
		text += "\n" + attr
	}
	text += "\n" + filterDescription(r) + " · 周期 " + r.Interval.String()
	scheduled, event, source, err := i.bot.Store.ObservationTimes(ctx, r.ID)
	if err != nil {
		return err
	}
	sourceLabel := map[string]string{"scheduled": "周期检查", "realtime": "实时触发 REST", "reconciliation": "连接恢复校准", "manual": "手动检查"}[source]
	if sourceLabel == "" {
		sourceLabel = "暂无来源记录"
	}
	text += fmt.Sprintf("\n执行 %s · %s\n最近有效周期采样 %s\n最近提前确认 %s · 最近价格事件 %s",
		r.ExecutionMode(), i.bot.Realtime.RuleStatus(r), i.time(ctx, scheduled), i.time(ctx, event), sourceLabel)
	if i.bot.Realtime != nil {
		p, err := i.preferences(ctx)
		if err != nil {
			return err
		}
		if o, ok := i.bot.Realtime.Preview(r); p.RealtimePreview && ok {
			text += fmt.Sprintf("\n候选机会 %d p / 笔 · 尚未确认", o.Price)
		}
	}
	status := map[string]string{"ok": "成功", "error": "失败", "paused": "等待市场恢复", "running": "采样中", "interrupted": "已中断"}[outcome]
	if status != "" {
		text += "\n最近检查 " + status + " · " + i.time(ctx, at)
	}
	if !r.CompletedAt.IsZero() {
		text += "\n完成时间 " + i.time(ctx, r.CompletedAt)
		if r.TradePrice != nil {
			text += " · 旧版成交价记录 " + priceValue(r.TradePrice)
		}
	}
	edit := ruleChoice(r, "修改目标价", "target")
	if r.WatchMode() == domain.NewLow {
		edit = ruleChoice(r, "重置最低纪录", "reset-low")
		state, err := i.bot.Store.LowState(ctx, r.ID)
		if err != nil {
			return err
		}
		if state.Initial == 0 {
			text += "\n等待首次有效价格采样。"
		} else {
			text += fmt.Sprintf("\n初始价格 %d p · 最近有效最低 %d p\n历史观测最低 %d p · 累计跌幅 %s\n当前较初始 %s · 累计突破 %d 次 · 最近突破 %s\n首次采样 %s · 最近有效采样 %s",
				state.Initial, state.Current, state.Lowest, domain.PriceDrop(state.Initial, state.Lowest), domain.PriceDrop(state.Initial, state.Current),
				state.Breaks, i.time(ctx, state.Broken), i.time(ctx, state.Initialized), i.time(ctx, state.Checked))
		}
	} else if r.WatchMode().Intelligent() {
		state, err := i.bot.Store.StrategyState(ctx, r.ID)
		if err != nil {
			return err
		}
		text += "\n" + i.signalDetails(ctx, r, state)
		edit = ruleChoice(r, "高级设置", "edit")
		if r.WatchMode() == domain.NewHigh {
			edit = ruleChoice(r, "重置最高纪录", "reset-high")
		}
	} else {
		summaries, _, err := i.bot.Store.WatchDashboard(ctx, "", "", r.ID, 0, 1)
		if err != nil {
			return err
		}
		text += fmt.Sprintf("\n目标 %s %s %d p", sideLabel(r.Side), map[string]string{"sell": "≤", "buy": "≥"}[r.Side], r.Target)
		if len(summaries) > 0 {
			text += " · " + snapshotLabel(summaries[0], i.now)
		}
	}
	rows := [][]choice{
		{ruleChoice(r, "当前价格", "price"), ruleChoice(r, "历史行情", "history"), ruleChoice(r, "策略回测", "backtest")},
	}
	if r.WatchMode() == domain.RollingLow || r.WatchMode() == domain.SmartLow {
		rows = append(rows, []choice{edit})
	} else {
		rows = append(rows, []choice{edit, ruleChoice(r, "修改规则", "edit")})
	}
	if r.Lifecycle() == "completed" {
		rows = append(rows, []choice{ruleChoice(r, "重新激活", "reactivate"), ruleChoice(r, "删除", "unwatch")})
	} else {
		operation, label := "resume", "恢复"
		if r.Enabled {
			operation, label = "pause", "暂停"
		}
		complete := "已购入"
		if r.Side == "buy" {
			complete = "已售出"
		}
		rows = append(rows, []choice{ruleChoice(r, complete, "complete"), ruleChoice(r, "记录实际交易并完成", "trade")})
		rows = append(rows, []choice{ruleChoice(r, label, operation), ruleChoice(r, "删除", "unwatch")})
	}
	if r.SupportsRealtime() && r.CompletedAt.IsZero() {
		next := "hybrid"
		if r.ExecutionMode() == "hybrid" {
			next = "polling"
		}
		rows = append(rows, []choice{ruleChoice(r, "切换至 "+next, "execution-"+next),
			ruleChoice(r, fmt.Sprintf("实时优先级 %d", r.Priority), "priority")})
	}
	back := i.session.DetailReturn
	if back == "" {
		back = "watch-page " + strconv.Itoa(i.session.ListPage)
	}
	rows = append(rows, []choice{ruleChoice(r, "高级详情", "technical")}, []choice{button("返回", back), button("主菜单", "cmd start")})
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
	text := fmt.Sprintf("%s · %s · %s\n%s\n挂牌价格快照 · %s", r.Slug, sideLabel(r.Side), sourceLabel(r.Source), profile(r), period)
	switch h.Count {
	case 0:
		text += "\n当前查询条件下没有有效采样。"
	default:
		change := fmt.Sprintf("%+d p（%+.1f%%）", h.Last-h.First, 100*float64(h.Last-h.First)/float64(h.First))
		if h.Count == 1 {
			change = "采样不足"
		}
		text += fmt.Sprintf("\n最低 %d p · 最高 %d p\n每次采样最优价：均值 %.2f p · 中位数 %.2f p\n首末变化 %s\n有效采样 %d\n覆盖 %s 至 %s",
			h.Min, h.Max, h.Mean, h.Median, change, h.Count, i.time(ctx, h.From), i.time(ctx, h.To))
	}
	i.session.Draft, i.session.Revision = r, r.Revision
	back := ruleChoice(r, "返回规则", "detail")
	if i.session.HistoryReturn != "" {
		back = button("返回商品历史", i.session.HistoryReturn)
	} else if r.Removed {
		back = button("历史列表", "cmd history")
	}
	return i.view(text, "history", []choice{button("24 小时", "period 24h"), button("7 天", "period 7d"), button("30 天", "period 30d"), button("90 天", "period 90d")},
		[]choice{back, button("监控列表", "cmd list")})
}

func (i *interaction) status(ctx context.Context) error {
	h, err := i.bot.Store.Health(ctx)
	db := "SQLite WAL 可读"
	if err != nil {
		h = storage.Health{}
		db = "SQLite 查询失败"
	}
	at, _ := i.bot.Store.CatalogAt(ctx)
	market := i.bot.Market.Health()
	i.bot.mu.Lock()
	polling, recent := i.bot.polling, i.bot.recent
	i.bot.mu.Unlock()
	last := market.Error
	if last == "" && !market.LastSuccess.IsZero() {
		last = "OK"
	}
	if last == "" {
		last = "暂无请求"
	}
	text := fmt.Sprintf("FormaWatch v%s · 进程运行\n启动 %s · 已运行 %s\n规则 %d 启用 / %d 暂停\n市场 %s · 最近请求 %s\n最近有效响应 %s · 市场失败 %d\nTelegram %s %s\n通知 %d 成功 / %d 失败或送达不确定（保留周期内）\n目录 %s\n数据库 %s",
		i.bot.Version, i.time(ctx, i.bot.Started), time.Since(i.bot.Started).Truncate(time.Second), h.Active, h.Paused, last,
		i.time(ctx, market.LastRequest), i.time(ctx, market.LastData), market.Failures, polling, recent, h.Sent, h.Failed, i.time(ctx, at), db)
	state := ws.Status{State: ws.Disabled}
	if rt := i.bot.Realtime; rt != nil {
		state = rt.Socket.Status()
		c := rt.Stats()
		text += fmt.Sprintf("\n实时 %s · 订阅 %d · 重连 %d\n握手 %s · 确认订阅 %s · 有效事件 %s\n接收 %d · 匹配 %d · 去重 %d · 合并 %d · REST 确认候选 %d\n过期 %d · 丢弃 %d · 畸形 %d · 未知路线 %d · 待确认 %d\n提前检查 %d · 失败 %d · 排队通知 %d · 投递结果 %d\n最近本地耗时（调度 / 确认 / 通知入队 / 投递结果）%s / %s / %s / %s",
			state.State, state.Subscriptions, state.Reconnects, i.time(ctx, state.LastHandshake), i.time(ctx, state.LastConnected), i.time(ctx, state.LastEvent),
			state.Received, c.Matched, c.Duplicate, c.Coalesced, c.Confirmed, c.Expired, c.Dropped, state.Invalid, state.Unknown, c.QueueDepth, c.Requests, c.Failed, c.Queued, c.DeliveryResults,
			c.ScheduleDelay.Round(time.Millisecond), c.ConfirmDelay.Round(time.Millisecond), c.OutboxDelay.Round(time.Millisecond), c.DeliveryDelay.Round(time.Millisecond))
		if state.Error != "" {
			text += "\n实时故障 " + state.Error
		}
		if state.Subscriptions == 0 {
			text += "\n监控由 REST 周期执行"
		}
	} else {
		text += "\n实时 Disabled · REST 周期监控"
	}
	return i.view(text, "menu", []choice{button("刷新", "cmd status"), button("主菜单", "cmd start")})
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
