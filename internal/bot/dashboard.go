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
	status := "等待采样"
	if marketHealth.Error != "" {
		status = "暂不可用"
	} else if !marketHealth.LastSuccess.IsZero() {
		status = "可用"
	}
	text := fmt.Sprintf("FormaWatch v%s\n市场 API %s · 最近有效数据 %s\n监控 %d 运行中 · %d 已暂停\n今日价格预警 %d 条\n\n直接发送商品名称即可搜索。",
		i.bot.Version, status, i.time(ctx, marketHealth.LastData), h.Active, h.Paused, count)
	return i.view(text, "menu",
		[]choice{button("搜索商品", "cmd search"), button("我的监控", "cmd list")},
		[]choice{button("我的交易", "cmd trade"), button("市场机会", "screener")},
		[]choice{button("收藏商品", "collection favorite 0"), button("最近预警", "alerts all 7d 0")},
		[]choice{button("偏好设置", "cmd settings"), button("系统状态", "cmd status")})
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
	last := max(total-1, 0) / size
	if page > last {
		return i.dashboard(ctx, last)
	}
	i.session.ListPage = page
	text := fmt.Sprintf("我的监控 · %d 条 · 第 %d/%d 页", total, page+1, last+1)
	rows := [][]choice{
		{button("全部", "watch-filter all"), button("运行中", "watch-filter active"), button("已暂停", "watch-filter paused"), button("已完成", "watch-filter completed")},
		{button("新低价", "watch-filter new_low"), button("固定目标价", "watch-filter threshold"), button("排序", "watch-sort-menu")},
		{button("智能监控", "watch-filter intelligent")},
	}
	locale := i.locale(ctx)
	for _, w := range list {
		r := w.Rule
		name := displaySummaryName(w, locale)
		text += "\n\n" + name + " · " + modeLabel(r) + " · " + lifecycleLabel(r)
		if attr := attributes(r); attr != "" {
			text += " · " + attr
		}
		if r.WatchMode().Intelligent() {
			state, err := i.bot.Store.StrategyState(ctx, r.ID)
			if err != nil {
				return err
			}
			if w.Outcome == "error" || w.Outcome == "paused" {
				text += "\n检查失败 · " + i.time(ctx, w.Task)
			}
			text += "\n" + i.signalDetails(ctx, r, state)
		} else {
			text += "\n" + snapshotLabel(w, i.now) + " · 采样 " + i.time(ctx, w.Sample)
		}
		if r.WatchMode() == domain.NewLow && w.Low.Initial > 0 {
			text += fmt.Sprintf("\n初始 %d p · 最近有效 %d p · 历史最低 %d p\n相对初始 %s · 纪录跌幅 %s · 突破 %d 次",
				w.Low.Initial, w.Low.Current, w.Low.Lowest, domain.PriceDrop(w.Low.Initial, w.Low.Current), domain.PriceDrop(w.Low.Initial, w.Low.Lowest), w.Low.Breaks)
		} else if r.WatchMode() == domain.Threshold {
			text += fmt.Sprintf(" · 目标 %d p", r.Target)
		}
		if !w.Warning.IsZero() {
			text += "\n最近预警 " + i.time(ctx, w.Warning)
		}
		row := []choice{ruleChoice(r, name, "detail")}
		switch r.Lifecycle() {
		case "active":
			row = append(row, ruleChoice(r, "暂停", "pause"))
		case "paused":
			row = append(row, ruleChoice(r, "恢复", "resume"))
		case "completed":
			row = append(row, ruleChoice(r, "重新激活", "reactivate"))
		}
		rows = append(rows, row)
	}
	if len(list) == 0 {
		text += "\n暂无符合条件的监控。"
	}
	rows = append(rows, pager(page, last, "watch-page "), []choice{button("批量管理", "batch-menu"), button("搜索商品", "cmd search"), button("主菜单", "cmd start")})
	return i.view(text, "watchlist", rows...)
}

func (i *interaction) complete(ctx context.Context, r domain.Rule, price *int) error {
	if r.Lifecycle() == "completed" {
		return i.detail(ctx, r)
	}
	if r.ID == "" || r.Revision == 0 || r.Removed {
		return i.say("该监控已经变更。")
	}
	i.change = &storage.RuleChange{Rule: r, Complete: true, TradePrice: price}
	done := r
	done.Enabled, done.CompletedAt, done.TradePrice, done.Revision = false, i.now, price, r.Revision+1
	return i.detail(ctx, done)
}

func (i *interaction) changeLifecycle(ctx context.Context, r domain.Rule, op string) error {
	if r.Lifecycle() == "completed" && op != "reactivate" || op == "reactivate" && r.Lifecycle() != "completed" {
		return i.say("该监控状态已变更。")
	}
	if r.Enabled == (op != "pause") {
		return i.say("该监控已处于所选状态。")
	}
	r.Enabled = op != "pause"
	i.change = &storage.RuleChange{Rule: r, Reactivate: op == "reactivate"}
	r.Revision++
	if op == "reactivate" {
		r.CompletedAt, r.TradePrice = time.Time{}, nil
	}
	return i.detail(ctx, r)
}

func (i *interaction) alertPage(ctx context.Context, arg string) error {
	fields := strings.Fields(arg)
	if len(fields) != 3 {
		return i.say("预警筛选无效。")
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
	text := "最近预警 · 历史采样"
	rows := [][]choice{
		{button("全部", "alerts all "+period+" 0"), button("新低价", "alerts new_low "+period+" 0"), button("固定阈值", "alerts threshold "+period+" 0")},
		{button("智能监控", "alerts intelligent "+period+" 0")},
		{button("24 小时", "alerts "+filter+" 24h 0"), button("7 天", "alerts "+filter+" 7d 0")},
	}
	i.session.Alerts = list
	i.session.Return = "alerts " + arg
	for n, a := range list {
		if a.Kind == "threshold" {
			text += "\n\n固定阈值"
		} else {
			text += "\n\n" + modeLabel(domain.Rule{Mode: domain.WatchMode(a.Kind)})
		}
		label := a.Slug
		item, err := i.bot.Store.CatalogItem(ctx, a.Slug)
		if err != nil {
			return err
		}
		if item.ID != "" {
			label = displayName(item, i.locale(ctx))
		}
		text += " · " + label + " · " + priceValue(alertPrice(a)) + "\n" + i.time(ctx, a.At) + " · " + alertStatus(a)
		rows = append(rows, []choice{button(label, "alert-detail "+strconv.Itoa(n))})
	}
	if len(list) == 0 {
		text += "\n暂无预警。"
	}
	last := page
	if more {
		last++
	}
	rows = append(rows, pager(page, last, "alerts "+filter+" "+period+" "), []choice{button("主菜单", "cmd start")})
	return i.view(text, "alerts", rows...)
}

func alertPrice(a storage.Alert) *int {
	if a.Price != nil {
		return a.Price
	}
	for _, line := range strings.Split(a.Text, "\n") {
		if raw, ok := strings.CutPrefix(line, "挂牌价："); ok {
			if f := strings.Fields(raw); len(f) > 0 {
				if n, ok := parseInt(f[0]); ok {
					return &n
				}
			}
		}
	}
	return nil
}

func alertStatus(a storage.Alert) string {
	label := map[string]string{"queued": "等待发送", "sending": "发送中", "sent": "已送达", "failed": "发送失败", "cancelled": "已取消", "uncertain": "送达不确定", "none": "无投递记录"}[a.State]
	if label == "" {
		label = map[string]string{"disabled": "通知已停用", "preview": "预览", "cooldown": "冷却期间记录", "capacity": "队列满，已记录"}[a.State]
	}
	return fmt.Sprintf("%s · 尝试 %d 次", label, a.Attempts)
}

func (i *interaction) alertDetail(ctx context.Context, index int) error {
	if index < 0 || index >= len(i.session.Alerts) {
		return i.say("预警记录已失效。")
	}
	a := i.session.Alerts[index]
	r, err := i.findRule(ctx, a.RuleID, true)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("历史采样 · %s\n采集 %s · %s\n触发价格 %s", a.Slug, i.time(ctx, a.At), alertStatus(a), priceValue(alertPrice(a)))
	if a.Text != "" {
		text += "\n\n" + i.localizedNotice(ctx, a.Text)
	}
	rows := [][]choice{{button("重新查询市场价格", "item-open "+a.Slug), link("打开市场", itemURL(a.Slug))}}
	if r.ID != "" {
		text += "\n关联监控 · " + modeLabel(r) + " · " + lifecycleLabel(r)
		if r.Slug == a.Slug {
			rows[0][0] = ruleChoice(r, "重新查询市场价格", "price")
		}
		if !r.Removed {
			rows = append(rows, []choice{ruleChoice(r, "查看监控", "detail")})
		}
	}
	rows = append(rows, []choice{button("返回预警", i.session.Return), button("主菜单", "cmd start")})
	return i.view(text, "alert-detail", rows...)
}

func (i *interaction) batchSelection(ctx context.Context, mode string, page int) error {
	size := max(1, i.bot.Config.Telegram.WatchPageSize)
	page = max(0, page)
	rules, total, err := i.bot.Store.WatchDashboard(ctx, mode, "created", "", page*size, size)
	if err != nil {
		return err
	}
	last := max(total-1, 0) / size
	if page > last {
		return i.batchSelection(ctx, mode, last)
	}
	i.session.ListPage = page
	var rows [][]choice
	for _, w := range rules {
		label := displaySummaryName(w, i.locale(ctx))
		if attr := attributes(w.Rule); attr != "" {
			label += " · " + attr
		}
		if i.session.Selection[w.Rule.ID] > 0 {
			label = "✓ " + label
		}
		rows = append(rows, []choice{ruleChoice(w.Rule, label, "batch-select")})
	}
	text := fmt.Sprintf("选择监控 · 已选 %d 条", len(i.session.Selection))
	rows = append(rows, pager(page, max(total-1, 0)/size, "batch-page "), []choice{button("继续确认", "batch-confirm"), button("返回", "batch-menu")})
	return i.view(text, "batch-select", rows...)
}

func (i *interaction) batchConfirm() error {
	if len(i.session.Selection) == 0 {
		return i.say("请至少选择一条监控。")
	}
	verb := "暂停"
	if i.session.BatchMode == "paused" {
		verb = "恢复"
	}
	return i.view(fmt.Sprintf("确认%s选中的 %d 条监控？", verb, len(i.session.Selection)), "batch-confirm",
		[]choice{button("确认"+verb, "batch-apply"), button("返回", "batch-menu")})
}

func (i *interaction) batchAction(ctx context.Context, kind, arg string) error {
	switch kind {
	case "batch-menu":
		return i.view("批量管理", "batch-menu", []choice{button("选择要暂停的监控", "batch-open active"), button("选择要恢复的监控", "batch-open paused")},
			[]choice{button("暂停全部运行中规则", "batch-all"), button("返回监控", "watch-page "+strconv.Itoa(i.session.ListPage))})
	case "batch-open":
		i.session.BatchMode, i.session.Selection = arg, map[string]int64{}
		return i.batchSelection(ctx, arg, 0)
	case "batch-page":
		page, _ := parseInt(arg)
		return i.batchSelection(ctx, i.session.BatchMode, page)
	case "batch-all":
		i.session.BatchMode, i.session.Selection = "active", map[string]int64{}
		rules, err := i.bot.Store.Rules(ctx)
		if err != nil {
			return err
		}
		for _, r := range rules {
			if r.Enabled {
				i.session.Selection[r.ID] = r.Revision
			}
		}
		if len(i.session.Selection) == 0 {
			return i.say("当前没有运行中的监控。")
		}
		return i.batchConfirm()
	case "batch-confirm":
		return i.batchConfirm()
	case "batch-apply":
		if i.session.Step != "batch-confirm" {
			return i.say("请重新确认批量操作。")
		}
		rules, err := i.bot.Store.Rules(ctx)
		if err != nil {
			return err
		}
		current := make(map[string]domain.Rule, len(rules))
		for _, r := range rules {
			current[r.ID] = r
		}
		for id, revision := range i.session.Selection {
			r := current[id]
			if r.Revision != revision || r.Lifecycle() != i.session.BatchMode {
				r = domain.Rule{ID: id, Revision: revision}
			}
			r.Enabled = i.session.BatchMode == "paused"
			i.batch = append(i.batch, storage.RuleChange{Rule: r, BatchState: i.session.BatchMode})
		}

		i.resolveBatch = func(ok, conflict int) {
			_ = i.view(fmt.Sprintf("批量操作完成 · 成功 %d 条 · 状态已变更 %d 条", ok, conflict), "batch-done",
				[]choice{button("返回监控", "watch-page 0"), button("主菜单", "cmd start")})
		}
		i.resolveBatch(0, 0)
		return nil
	}
	return nil
}
