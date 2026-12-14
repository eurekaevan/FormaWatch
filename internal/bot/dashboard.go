package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

func modeLabel(r domain.Rule) string {
	switch {
	case r.WatchMode() == domain.RollingLow:
		return "滚动低价"
	case r.WatchMode() == domain.SmartLow:
		return "智能低价"
	case r.WatchMode() == domain.NewHigh:
		return "历史新高"
	case r.WatchMode() == domain.NewLow:
		return "新低价"
	case r.Side == "buy":
		return "出售目标价"
	default:
		return "买入目标价"
	}
}

func lifecycleLabel(r domain.Rule) string {
	return map[string]string{"active": "运行中", "paused": "已暂停", "completed": "已完成", "deleted": "已删除"}[r.Lifecycle()]
}

func (i *interaction) menu(ctx context.Context) error {
	h, err := i.bot.Store.Health(ctx)
	if err != nil {
		return err
	}
	local := i.now.In(i.location(ctx))
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	count, err := i.bot.Store.PriceAlertCount(ctx, day)
	if err != nil {
		return err
	}
	marketHealth := i.bot.Market.Health()
	statusIcon, status := "🟡", "等待采样"
	if marketHealth.Error != "" {
		statusIcon, status = "🔴", "暂不可用"
	} else if !marketHealth.LastSuccess.IsZero() {
		statusIcon, status = "🟢", "可用"
	}
	summary := fmt.Sprintf("%s <b>市场 API</b>：%s · 最近有效数据 <code>%s</code>\n📡 <b>监控规则</b>：<code>%d</code> 运行中 · <code>%d</code> 已暂停\n🔔 <b>今日价格预警</b>：<code>%d</code> 条",
		statusIcon, status, esc(i.time(ctx, marketHealth.LastData)), h.Active, h.Paused, count)
	text := fmt.Sprintf("📊 <b>FormaWatch v%s</b>\n\n<blockquote>%s</blockquote>\n\n<i>直接发送商品中英文名称或 slug 即可搜索行情。</i>",
		esc(i.bot.Version), summary)
	if i.english {
		status = "Available"
		if marketHealth.Error != "" {
			status = "Unavailable"
		} else if marketHealth.LastSuccess.IsZero() {
			status = "Waiting for data"
		}
		text = fmt.Sprintf("📊 <b>FormaWatch v%s</b>\n\n<blockquote>%s <b>Market API</b> %s · Last data <code>%s</code>\n📡 <b>Watches</b> %d active · %d paused\n🔔 <b>Price alerts today</b> %d</blockquote>\n\n<i>Send an item name or slug to check prices.</i>", esc(i.bot.Version), statusIcon, status, esc(i.time(ctx, marketHealth.LastData)), h.Active, h.Paused, count)
	}
	return i.view(text, "menu",
		[]choice{button("🔍 搜索商品", "cmd search"), button("📋 我的监控", "cmd list")},
		[]choice{button("🔥 市场机会", "screener"), button("📰 市场简报", "digest")},
		[]choice{button("⭐ 收藏商品", "collection favorite 0"), button("🔔 最近预警", "alerts all 7d 0")},
		[]choice{button("⚙️ 偏好设置", "cmd settings"), button("🩺 系统状态", "cmd status")})
}

func snapshotLabelLocalized(w storage.WatchSummary, now time.Time, english bool) string {
	if !english {
		return snapshotLabel(w, now)
	}
	switch {
	case w.Outcome == "error" || w.Outcome == "paused":
		if w.Price != nil {
			return "Check failed · last " + priceValue(w.Price)
		}
		return "Check failed · no quote"
	case w.Sample.IsZero():
		return "Waiting for valid sample"
	case w.Price == nil:
		return "No matching orders"
	case now.Sub(w.Sample) > max(2*w.Rule.Interval, time.Minute):
		return "Last quote " + priceValue(w.Price) + " (stale)"
	default:
		return "Latest quote " + priceValue(w.Price)
	}
}

func snapshotLabel(w storage.WatchSummary, now time.Time) string {
	switch {
	case w.Outcome == "error" || w.Outcome == "paused":
		if w.Price != nil {
			return "采样失败 · 上次 " + priceValue(w.Price)
		}
		return "采样失败 · 暂无报价"
	case w.Sample.IsZero():
		return "等待有效采样"
	case w.Price == nil:
		return "最近无合格订单"
	case now.Sub(w.Sample) > max(2*w.Rule.Interval, time.Minute):
		return "上次报价 " + priceValue(w.Price) + "（已过期）"
	default:
		return "最近报价 " + priceValue(w.Price)
	}
}

func displaySummaryName(w storage.WatchSummary, locale string) string {
	var item market.CatalogItem
	if json.Unmarshal([]byte(w.Name), &item) == nil && item.Slug != "" {
		return displayName(item, locale)
	}
	return w.Rule.Slug
}

func (i *interaction) dashboard(ctx context.Context, page int) error {
	size := max(1, min(6, i.bot.Config.Telegram.WatchPageSize))
	page = max(0, page)
	list, total, err := i.bot.Store.WatchDashboard(ctx, i.session.Filter, i.session.Sort, "", page*size, size)
	if err != nil {
		return err
	}
	if i.change != nil {
		filtered := list[:0]
		for _, w := range list {
			if w.Rule.ID == i.change.Rule.ID {
				w.Rule.Enabled = i.change.Rule.Enabled
				w.Rule.Revision++
				if i.change.Reactivate {
					w.Rule.CompletedAt, w.Rule.TradePrice = time.Time{}, nil
				}
				if (i.session.Filter == "active" && !w.Rule.Enabled) ||
					(i.session.Filter == "paused" && w.Rule.Lifecycle() != "paused") ||
					(i.session.Filter == "completed" && w.Rule.Lifecycle() != "completed") {
					total = max(0, total-1)
					continue
				}
			}
			filtered = append(filtered, w)
		}
		list = filtered
	}
	last := max(total-1, 0) / size
	if page > last {
		return i.dashboard(ctx, last)
	}
	i.session.ListPage = page
	f := i.session.Filter
	filterName := map[string]string{"": "全部", "all": "全部", "active": "运行中", "paused": "已暂停", "completed": "已完成", "new_low": "新低价", "threshold": "固定目标价", "intelligent": "智能监控"}[f]
	sortName := map[string]string{"": "最近预警", "warning": "最近预警", "created": "最近创建", "price": "当前价格", "drop": "纪录跌幅", "state": "运行状态"}[i.session.Sort]
	text := fmt.Sprintf("📋 <b>我的监控</b> · <code>%d</code> 条 · 第 <code>%d/%d</code> 页\n<i>筛选：%s · 排序：%s</i>",
		total, page+1, last+1, filterName, sortName)
	if i.english {
		text = fmt.Sprintf("📋 <b>My watches</b> · %d · Page %d/%d\n<i>Filter: %s · Sort: %s</i>", total, page+1, last+1, i.ui(filterName), i.ui(sortName))
	}
	rows := [][]choice{
		{button(markSelected(f == "" || f == "all", "全部"), "watch-filter all"),
			button(markSelected(f == "active", "运行中"), "watch-filter active"),
			button(markSelected(f == "paused", "已暂停"), "watch-filter paused"),
			button(markSelected(f == "completed", "已完成"), "watch-filter completed")},
		{button(markSelected(f == "new_low", "新低价"), "watch-filter new_low"),
			button(markSelected(f == "threshold", "固定目标价"), "watch-filter threshold"),
			button(markSelected(f == "intelligent", "智能监控"), "watch-filter intelligent"),
			button("↕️ 排序", "watch-sort-menu")},
	}
	locale := i.locale(ctx)
	for _, w := range list {
		r := w.Rule
		name := displaySummaryName(w, locale)
		header := fmt.Sprintf("%s <b>%s</b> · <code>%s</code>", lifecycleIcon(r), esc(name), esc(i.ui(modeLabel(r))))
		if attr := i.attributes(r); attr != "" {
			header += " · <code>" + esc(attr) + "</code>"
		}
		var body []string
		if r.WatchMode().Intelligent() {
			state, err := i.bot.Store.StrategyState(ctx, r.ID)
			if err != nil {
				return err
			}
			if w.Outcome == "error" || w.Outcome == "paused" {
				body = append(body, i.tr("⚠️ 检查失败 · ", "⚠️ Check failed · ")+esc(i.time(ctx, w.Task)))
			}
			body = append(body, esc(i.signalDetails(ctx, r, state)))
		} else {
			line := esc(snapshotLabelLocalized(w, i.now, i.english)) + i.tr(" · 采样 ", " · Sampled ") + esc(i.time(ctx, w.Sample))
			if r.WatchMode() == domain.Threshold {
				line += fmt.Sprintf(i.tr(" · <b>目标 %d p</b>", " · <b>Target %d p</b>"), r.Target)
			}
			body = append(body, line)
		}
		if r.WatchMode() == domain.NewLow && w.Low.Initial > 0 {
			body = append(body, fmt.Sprintf(i.tr("初始 <code>%d p</code> · 最近有效 <code>%d p</code> · <b>历史最低 %d p</b>", "Initial <code>%d p</code> · Latest valid <code>%d p</code> · <b>Record low %d p</b>"), w.Low.Initial, w.Low.Current, w.Low.Lowest))
			body = append(body, fmt.Sprintf(i.tr("相对初始 %s · 纪录跌幅 %s · 突破 <code>%d</code> 次", "Vs initial %s · Record drop %s · Breaks <code>%d</code>"), esc(i.priceDrop(w.Low.Initial, w.Low.Current)), esc(i.priceDrop(w.Low.Initial, w.Low.Lowest)), w.Low.Breaks))
		}
		if !w.Warning.IsZero() {
			body = append(body, i.tr("🔔 最近预警 ", "🔔 Last alert ")+esc(i.time(ctx, w.Warning)))
		}
		text += "\n\n" + header + "\n<blockquote>" + strings.Join(body, "\n") + "</blockquote>"
		row := []choice{ruleChoice(r, name, "detail")}
		switch r.Lifecycle() {
		case "active":
			row = append(row, ruleChoice(r, "⏸ 暂停", "pause"))
		case "paused":
			row = append(row, ruleChoice(r, "▶ 恢复", "resume"))
		case "completed":
			row = append(row, ruleChoice(r, "🔄 重新激活", "reactivate"))
		}
		rows = append(rows, row)
	}
	if len(list) == 0 {
		text += "\n\n<i>" + i.ui("暂无符合条件的监控。") + "</i>"
	}
	rows = append(rows, pager(page, last, "watch-page "), []choice{button("🧰 批量管理", "batch-menu"), button("🔍 搜索商品", "cmd search"), button("🏠 主菜单", "cmd start")})
	return i.view(text, "watchlist", rows...)
}

func (i *interaction) complete(ctx context.Context, r domain.Rule) error {
	if r.Lifecycle() == "completed" {
		return i.detail(ctx, r)
	}
	if r.ID == "" || r.Revision == 0 || r.Removed {
		return i.say(i.tr("该监控已经变更。", "This watch has changed."))
	}
	i.change = &storage.RuleChange{Rule: r, Complete: true}
	done := r
	done.Enabled, done.CompletedAt, done.TradePrice, done.Revision = false, i.now, nil, r.Revision+1
	return i.detail(ctx, done)
}

func (i *interaction) changeLifecycle(ctx context.Context, r domain.Rule, op string) error {
	if r.Lifecycle() == "completed" && op != "reactivate" || op == "reactivate" && r.Lifecycle() != "completed" {
		return i.say(i.tr("该监控状态已变更。", "Watch status has changed."))
	}
	if r.Enabled == (op != "pause") {
		return i.say(i.tr("该监控已处于所选状态。", "Watch is already in that state."))
	}
	r.Enabled = op != "pause"
	i.change = &storage.RuleChange{Rule: r, Reactivate: op == "reactivate"}
	r.Revision++
	if op == "reactivate" {
		r.CompletedAt, r.TradePrice = time.Time{}, nil
	}
	if i.session.Step == "watchlist" {
		if i.english {
			i.result.Toast = map[string]string{"pause": "Watch paused", "resume": "Watch resumed", "reactivate": "Watch reactivated"}[op]
		} else {
			i.result.Toast = map[string]string{"pause": "已暂停监控", "resume": "已恢复监控", "reactivate": "已重新激活监控"}[op]
		}
		return i.dashboard(ctx, i.session.ListPage)
	}
	return i.detail(ctx, r)
}

func (i *interaction) alertPage(ctx context.Context, arg string) error {
	fields := strings.Fields(arg)
	if len(fields) != 3 {
		return i.say(i.tr("预警筛选无效。", "Invalid alert filter."))
	}
	filter, period := fields[0], fields[1]
	page, _ := parseInt(fields[2])
	page = max(0, page)
	since := i.now.Add(-7 * 24 * time.Hour)
	if period == "24h" {
		since = i.now.Add(-24 * time.Hour)
	}
	size := max(1, min(6, i.bot.Config.Telegram.WatchPageSize))
	list, more, err := i.bot.Store.Alerts(ctx, filter, since, page*size, size)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("🔔 <b>最近预警</b> · <i>历史采样（%s）</i>", esc(period))
	if i.english {
		text = fmt.Sprintf("🔔 <b>Recent alerts</b> · %s", esc(period))
	}
	rows := [][]choice{
		{button(markSelected(filter == "all", "全部"), "alerts all "+period+" 0"),
			button(markSelected(filter == "new_low", "新低价"), "alerts new_low "+period+" 0"),
			button(markSelected(filter == "threshold", "固定阈值"), "alerts threshold "+period+" 0"),
			button(markSelected(filter == "intelligent", "智能监控"), "alerts intelligent "+period+" 0")},
		{button(markSelected(period == "24h", "24 小时"), "alerts "+filter+" 24h 0"),
			button(markSelected(period != "24h", "7 天"), "alerts "+filter+" 7d 0")},
	}
	i.session.Alerts = list
	i.session.Return = "alerts " + arg
	for n, a := range list {
		kindText := "固定阈值"
		if a.Kind != "threshold" {
			kindText = modeLabel(domain.Rule{Mode: domain.WatchMode(a.Kind)})
		}
		label := a.Slug
		item, err := i.bot.Store.CatalogItem(ctx, a.Slug)
		if err != nil {
			return err
		}
		if item.ID != "" {
			label = displayName(item, i.locale(ctx))
		}
		text += fmt.Sprintf("\n\n<b>%s</b> · <code>%s</code> · <b>%s</b>\n<blockquote>🕒 %s · %s</blockquote>",
			esc(label), esc(i.ui(kindText)), esc(priceValue(alertPrice(a))), esc(i.time(ctx, a.At)), esc(alertStatus(a, i.english)))
		rows = append(rows, []choice{button(label, "alert-detail "+strconv.Itoa(n))})
	}
	if len(list) == 0 {
		if i.english {
			text += "\n\n<i>No alerts yet.</i>"
		} else {
			text += "\n\n<i>暂无预警记录。</i>"
		}
	}
	last := page
	if more {
		last++
	}
	rows = append(rows, pager(page, last, "alerts "+filter+" "+period+" "), []choice{button("🏠 主菜单", "cmd start")})
	return i.view(text, "alerts", rows...)
}

func alertPrice(a storage.Alert) *int {
	if a.Price != nil {
		return a.Price
	}
	for _, line := range strings.Split(a.Text, "\n") {
		plain := strings.TrimSpace(telegram.StripHTML(line))
		for _, prefix := range []string{"挂牌价：", "本轮最低挂牌价：", "当前挂牌价："} {
			if _, raw, ok := strings.Cut(plain, prefix); ok {
				if f := strings.Fields(raw); len(f) > 0 {
					if n, ok := parseInt(f[0]); ok {
						return &n
					}
				}
			}
		}
	}
	return nil
}

func alertStatus(a storage.Alert, english bool) string {
	if english {
		label := map[string]string{"queued": "Queued", "sending": "Sending", "sent": "Sent", "failed": "Failed", "cancelled": "Cancelled", "uncertain": "Delivery uncertain", "none": "Not delivered"}[a.State]
		if label == "" {
			label = map[string]string{"disabled": "Notifications disabled", "preview": "Preview", "cooldown": "Recorded during cooldown", "capacity": "Recorded (queue full)"}[a.State]
		}
		unit := "attempts"
		if a.Attempts == 1 {
			unit = "attempt"
		}
		return fmt.Sprintf("%s · %d %s", label, a.Attempts, unit)
	}
	label := map[string]string{"queued": "等待发送", "sending": "发送中", "sent": "已送达", "failed": "发送失败", "cancelled": "已取消", "uncertain": "送达不确定", "none": "无投递记录"}[a.State]
	if label == "" {
		label = map[string]string{"disabled": "通知已停用", "preview": "预览", "cooldown": "冷却期间记录", "capacity": "队列满，已记录"}[a.State]
	}
	return fmt.Sprintf("%s · 尝试 %d 次", label, a.Attempts)
}

func (i *interaction) alertDetail(ctx context.Context, index int) error {
	if index < 0 || index >= len(i.session.Alerts) {
		return i.say(i.tr("预警记录已失效。", "Alert record expired."))
	}
	a := i.session.Alerts[index]
	r, err := i.findRule(ctx, a.RuleID, true)
	if err != nil {
		return err
	}
	text := fmt.Sprintf(i.tr(
		"🔔 <b>预警详情</b> · <code>%s</code>\n<blockquote>🕒 <b>采集</b>：%s · %s\n💰 <b>触发价格</b>：<code>%s</code></blockquote>",
		"🔔 <b>Alert details</b> · <code>%s</code>\n<blockquote>🕒 <b>Collected</b>: %s · %s\n💰 <b>Triggered price</b>: <code>%s</code></blockquote>",
	), esc(a.Slug), esc(i.time(ctx, a.At)), esc(alertStatus(a, i.english)), esc(priceValue(alertPrice(a))))
	if a.Text != "" {
		text += "\n\n" + safeStoredNotice(i.localizedNotice(ctx, a.Text))
	}
	rows := [][]choice{{button("🔄 重新查询市场价格", "item-open "+a.Slug), link("🌐 打开市场", itemURL(a.Slug))}}
	if r.ID != "" {
		text += fmt.Sprintf(i.tr("\n\n📌 <b>关联监控</b> · <code>%s</code> · %s", "\n\n📌 <b>Linked watch</b> · <code>%s</code> · %s"), esc(i.ui(modeLabel(r))), esc(i.ui(lifecycleLabel(r))))
		if r.Slug == a.Slug {
			rows[0][0] = ruleChoice(r, "🔄 重新查询市场价格", "price")
		}
		if !r.Removed {
			rows = append(rows, []choice{ruleChoice(r, "📋 查看监控", "detail")})
		}
	}
	rows = append(rows, []choice{button("⬅ 返回预警", i.session.Return), button("🏠 主菜单", "cmd start")})
	return i.view(text, "alert-detail", rows...)
}
