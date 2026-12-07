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

func stamp(t time.Time) string {
	if t.IsZero() {
		return "暂无"
	}
	return t.UTC().Format(time.RFC3339)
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
func medianValue(n *float64) string {
	if n == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f p", *n)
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

func (i *interaction) price(ctx context.Context, r domain.Rule) error {
	item, err := i.item(ctx, r.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	if err := validateItem(item, r); err != nil {
		return i.say(err.Error())
	}
	i.session.Draft = r
	queryCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	sample, err := i.bot.Market.Snapshot(queryCtx, r.Query())
	if err != nil {
		i.bot.marketError(ctx, err)
		i.result.Toast = "刷新失败"
		return i.view("市场暂时不可用，请稍后重试。", "price", []choice{button("刷新价格", "quote"), button("返回", i.searchBack())})
	}
	q := domain.Summarize(r, sample.Orders)
	var best []domain.Order
	for _, order := range sample.Orders {
		if r.Eligible(order) {
			best = append(best, order)
		}
	}
	slices.SortFunc(best, func(a, b domain.Order) int {
		if a.Side != b.Side {
			return strings.Compare(b.Side, a.Side)
		}
		if a.Side == "sell" {
			return a.Platinum - b.Platinum
		}
		return b.Platinum - a.Platinum
	})
	mode := "完整可见订单接口"
	if r.Source == "top" {
		mode = "/top 有限订单样本"
	}
	locale := i.locale(ctx)
	text := fmt.Sprintf("%s\n%s · %s · 状态 %s · 库存 ≥%d\n最低卖价 %s · 最高买价 %s\n卖单中位数 %s · 有效返回 卖 %d / 买 %d\n采集 %s",
		displayName(item, locale), profile(r), mode, filterStatus(r.Status), r.MinQuantity, priceValue(q.Sell.Min),
		priceValue(q.Buy.Max), medianValue(q.Sell.Median), q.Sell.Count, q.Buy.Count, stamp(sample.At))
	if locale == "en" {
		mode = "visible orders endpoint"
		if r.Source == "top" {
			mode = "/top limited sample"
		}
		text = fmt.Sprintf("%s\n%s · %s · %s · Stock ≥%d\nLowest ask %s · Highest bid %s\nAsk median %s · Returned sells %d / buys %d\nCollected %s",
			displayName(item, locale), profile(r), mode, r.Status, r.MinQuantity, priceValue(q.Sell.Min), priceValue(q.Buy.Max),
			medianValue(q.Sell.Median), q.Sell.Count, q.Buy.Count, stamp(sample.At))
	}
	if sample.Cached {
		if locale == "en" {
			text += " · cache"
		} else {
			text += " · 缓存"
		}
	}
	counts := map[string]int{}
	for _, o := range best {
		if counts[o.Side] >= 3 {
			continue
		}
		counts[o.Side]++
		text += fmt.Sprintf("\n%s %d p · %s · %s · 库存 %d", sideLabel(o.Side), o.Platinum, trim(o.User.Name, 80), statusLabel(o.User.Status), o.Quantity)
	}
	i.session.Draft = r
	return i.view(text, "price", []choice{button("刷新价格", "quote"), button("添加监控", "from-price")},
		[]choice{button("历史行情", "item-history"), link("Warframe Market", itemURL(r.Slug))},
		[]choice{button("返回搜索结果", i.searchBack()), button("主菜单", "cmd start")})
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
	if r.WatchMode() == domain.NewLow {
		return fmt.Sprintf("%s · %s · 新低价监控\n%s · 完整可见卖单\n%s · 库存 ≥%d · 周期 %s",
			r.Slug, active, profile(r), filterStatus(r.Status), r.MinQuantity, r.Interval)
	}
	direction := "≤"
	if r.Side == "buy" {
		direction = "≥"
	}
	return fmt.Sprintf("%s · %s · 固定目标价格 · %s %s %d p\n%s · %s\n%s · 库存 ≥%d · 周期 %s · 冷却 %s",
		r.Slug, active, sideLabel(r.Side), direction, r.Target, profile(r), r.Source, filterStatus(r.Status), r.MinQuantity, r.Interval, r.Cooldown)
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
	if mode == "item-history" {
		r := i.session.Draft
		rules = slices.DeleteFunc(rules, func(other domain.Rule) bool { return !sameVariant(r, other) })
	}
	if len(rules) == 0 {
		return i.view("没有符合条件的监控。", "menu", []choice{button("添加监控", "cmd watch"), button("主菜单", "cmd start")})
	}
	start, end, last := pageBounds(len(rules), page, i.bot.Config.Telegram.WatchPageSize)
	rows := make([][]choice, 0, 12)
	var lines []string
	for _, r := range rules[start:end] {
		label := r.Slug + " · " + sideLabel(r.Side)
		if r.WatchMode() == domain.NewLow {
			label = r.Slug + " · 新低价"
		}
		if !r.Enabled {
			label += " · 暂停"
		}
		lines = append(lines, label+" · "+r.ID)
		op := mode
		if mode == "item-history" || mode == "slug-history" {
			op = "history"
		}
		if mode == "slug-history" && i.session.Mode != "" {
			op = "history-" + i.session.Mode
		}
		rows = append(rows, []choice{ruleChoice(r, label, op)})
	}
	rows = append(rows, pager(page, last, "rules "+mode+" "), []choice{button("主菜单", "cmd start")})
	return i.view(fmt.Sprintf("监控列表 · %d 条 · 第 %d/%d 页\n%s", len(rules), page+1, last+1, strings.Join(lines, "\n")), "rules", rows...)
}
func ruleChoice(r domain.Rule, label, op string) choice {
	return button(label, "pick-rule "+r.ID+" "+strconv.FormatInt(r.Revision, 10)+" "+op)
}
func (i *interaction) detail(ctx context.Context, r domain.Rule) error {
	outcome, at, err := i.bot.Store.RuleOutcome(ctx, r.ID)
	if err != nil {
		return err
	}
	operation, label := "resume", "恢复"
	if r.Enabled {
		operation, label = "pause", "暂停"
	}
	text := fmt.Sprintf("规则 %s · 修订 %d\n%s\n最近执行 %s · %s", r.ID, r.Revision, ruleSummary(r), outcome, stamp(at))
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
			text += fmt.Sprintf("\n初始价格 %d p · 当前最低 %d p\n历史观测最低 %d p · 累计跌幅 %s\n累计突破 %d 次 · 最近突破 %s\n首次采样 %s · 最近有效采样 %s",
				state.Initial, state.Current, state.Lowest, domain.PriceDrop(state.Initial, state.Lowest), state.Breaks,
				stamp(state.Broken), stamp(state.Initialized), stamp(state.Checked))
			if state.Previous > 0 {
				text += fmt.Sprintf("\n上次被突破的最低价 %d p", state.Previous)
			}
		}
	}
	return i.view(text, "detail",
		[]choice{ruleChoice(r, "当前价格", "price"), ruleChoice(r, "历史行情", "history")},
		[]choice{edit, ruleChoice(r, "修改规则", "edit")},
		[]choice{ruleChoice(r, label, operation), ruleChoice(r, "删除", "unwatch")},
		[]choice{button("返回列表", "cmd list")})
}

func sameVariant(a, b domain.Rule) bool {
	eq := func(a, b *int) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
	return a.Slug == b.Slug && a.Platform == b.Platform && a.Crossplay == b.Crossplay && a.Subtype == b.Subtype &&
		eq(a.Rank, b.Rank) && eq(a.Charges, b.Charges) && eq(a.AmberStars, b.AmberStars) && eq(a.CyanStars, b.CyanStars)
}
func (i *interaction) itemHistory(ctx context.Context) error { return i.rules(ctx, 0, "item-history") }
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
	text := fmt.Sprintf("%s · %s · %s\n%s\n挂牌价格快照 · %s", r.Slug, sideLabel(r.Side), r.Source, profile(r), period)
	switch h.Count {
	case 0:
		text += "\n当前查询条件下没有有效采样。"
	default:
		change := fmt.Sprintf("%+d p（%+.1f%%）", h.Last-h.First, 100*float64(h.Last-h.First)/float64(h.First))
		if h.Count == 1 {
			change = "采样不足"
		}
		text += fmt.Sprintf("\n最低 %d p · 最高 %d p\n每次采样最优价：均值 %.2f p · 中位数 %.2f p\n首末变化 %s\n有效采样 %d\n覆盖 %s 至 %s",
			h.Min, h.Max, h.Mean, h.Median, change, h.Count, stamp(h.From), stamp(h.To))
	}
	i.session = session{Draft: r, Revision: r.Revision}
	return i.view(text, "history", []choice{button("24 小时", "period 24h"), button("7 天", "period 7d"), button("30 天", "period 30d"), button("90 天", "period 90d")},
		[]choice{ruleChoice(r, "返回规则", "detail"), button("监控列表", "cmd list")})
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
	return i.view(fmt.Sprintf("FormaWatch v%s · 进程运行\n启动 %s · 已运行 %s\n规则 %d 启用 / %d 暂停\n市场 %s · 最近请求 %s\n最近有效响应 %s · 市场失败 %d\nTelegram %s %s\n通知 %d 成功 / %d 失败或送达不确定（保留周期内）\n目录 %s\n数据库 %s",
		i.bot.Version, stamp(i.bot.Started), time.Since(i.bot.Started).Truncate(time.Second), h.Active, h.Paused, last,
		stamp(market.LastRequest), stamp(market.LastData), market.Failures, polling, recent, h.Sent, h.Failed, stamp(at), db), "menu",
		[]choice{button("刷新", "cmd status"), button("主菜单", "cmd start")})
}

func (i *interaction) settings(ctx context.Context, args []string) error {
	locale := i.locale(ctx)
	if len(args) == 2 && args[0] == "locale" && (args[1] == "zh-hans" || args[1] == "en") {
		locale = args[1]
		i.pref = []byte(locale)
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
	text := "偏好设置 · 名称与查询结果语言 " + locale
	if locale == "en" {
		text = "Settings · Catalog and quote language: English"
	}
	return i.view(text, "settings", []choice{button("简体中文", "locale zh-hans"), button("English", "locale en")},
		[]choice{button("刷新目录", "refresh"), button("主菜单", "cmd start")})
}
