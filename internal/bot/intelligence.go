package bot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/storage"
)

func (i *interaction) intelligenceMenu() error {
	days := 7
	if i.bot.Config.Database.RetentionDays < 7 {
		days = 1
	}
	subtitle := i.tr("创建监控时沿用当前交易属性与过滤条件。", "Uses current variant attributes and filters.")
	if unit := i.session.Item.TradeUnit(); unit > 1 {
		subtitle += fmt.Sprintf(i.tr("（当前每笔 %d 件）", " (currently %d/trade)"), unit)
	}
	return i.view(fmt.Sprintf(i.tr("🧠 <b>智能监控</b> · <code>%s</code>\n<i>%s</i>", "🧠 <b>Smart watches</b> · <code>%s</code>\n<i>%s</i>"), esc(i.session.Item.Slug), subtitle), "intelligence-menu",
		[]choice{button(fmt.Sprintf(i.tr("📉 滚动低价 · 卖单（%d 天）", "📉 Rolling low · Ask (%dd)"), days), "signal-start rolling_low"), button(i.tr("🎯 智能低价 · 卖单", "🎯 Smart low · Ask"), "signal-start smart_low")},
		[]choice{button("📈 历史新高 · 买单", "signal-start new_high"), button("⚙️ 高级设置", "signal-settings")},
		[]choice{button("⬅ 返回商品", "item")})
}

func signalModeHelpLocalized(mode domain.WatchMode, english bool) string {
	if english {
		switch mode {
		case domain.RollingLow:
			return "Send key=value pairs: window_days, min_samples, coverage_percent, per_trade, interval, cooldown."
		case domain.SmartLow:
			return "Send key=value pairs: window_days, min_samples, coverage_hours, discount_percent, percentile, min_change, per_trade, interval, cooldown."
		case domain.NewHigh:
			return "Send key=value pairs: per_trade, interval, cooldown, platform, crossplay, status, min_quantity."
		default:
			return "Send key=value pairs: window_days, min_samples, coverage_percent, coverage_hours, discount_percent, percentile, min_change, per_trade."
		}
	}
	switch mode {
	case domain.RollingLow:
		return "参数使用 字段=值。窗口 window_days，样本数 min_samples，滚动时间覆盖 coverage_percent，每笔件数 per_trade，周期 interval，冷却 cooldown。"
	case domain.SmartLow:
		return "参数使用 字段=值。窗口 window_days，样本数 min_samples，智能覆盖小时 coverage_hours，折价 discount_percent，分位 percentile，最小降价 min_change，每笔件数 per_trade，周期 interval，冷却 cooldown。"
	case domain.NewHigh:
		return "参数使用 字段=值。可用每笔件数 per_trade，周期 interval，冷却 cooldown，平台 platform，跨平台 crossplay，状态 status，最低库存 min_quantity。"
	default:
		return signalHelp
	}
}

func (i *interaction) intelligenceSettings(ctx context.Context) error {
	r := i.session.Draft
	if !r.WatchMode().Intelligent() {
		return i.view(i.tr("🧠 <b>选择智能监控类型</b>", "🧠 <b>Choose smart watch type</b>"), "intelligence-settings",
			[]choice{button(i.tr("📉 滚动低价 · 卖单", "📉 Rolling low · Ask"), "signal-config rolling_low"), button(i.tr("🎯 智能低价 · 卖单", "🎯 Smart low · Ask"), "signal-config smart_low"),
				button("📈 历史新高 · 买单", "signal-config new_high")},
			[]choice{button("⬅ 返回", "intelligence-menu")})
	}
	editing := r.ID != "" && i.session.Revision > 0
	body := fmt.Sprintf(i.tr("%s · 每笔 <code>%d</code> 件", "%s · <code>%d</code>/trade"), esc(i.filterLabel(r)), r.TradeUnit())
	var rows [][]choice
	if r.WatchMode() != domain.NewHigh {
		p := r.SignalSettings()
		body += fmt.Sprintf(i.tr("\n窗口 <code>%d 天</code> · 至少 <code>%d</code> 个样本", "\nWindow <code>%dd</code> · Min <code>%d</code> samples"), p.Days, p.MinSamples)
		if r.WatchMode() == domain.SmartLow {
			body += fmt.Sprintf(i.tr(" · 中位数折价 <b>%d%%</b> · <code>P%d</code> · 最小降价 <code>%d p</code>", " · Median discount <b>%d%%</b> · <code>P%d</code> · Min drop <code>%d p</code>"), p.Discount, p.Percentile, p.MinChange)
			rows = append(rows, []choice{button(markSelected(p.Discount == 25, "保守 25%"), "signal-field discount_percent=25"),
				button(markSelected(p.Discount == 15, "均衡 15%"), "signal-field discount_percent=15"),
				button(markSelected(p.Discount == 10, "灵敏 10%"), "signal-field discount_percent=10")})
		}
		var windows []choice
		for _, days := range []int{1, 7, 30} {
			if days <= i.bot.Config.Database.RetentionDays {
				windows = append(windows, button(markSelected(p.Days == days, fmt.Sprintf("%d 天", days)), fmt.Sprintf("signal-field window_days=%d", days)))
			}
		}
		if len(windows) > 0 {
			rows = append(rows, windows)
		}
	}
	item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
	if err != nil {
		return err
	}
	if item.BulkTradable != nil && *item.BulkTradable {
		var units []choice
		for unit := 1; unit <= 6; unit++ {
			units = append(units, button(markSelected(r.TradeUnit() == unit, fmt.Sprintf(i.tr("%d 件/笔", "%d/trade"), unit)), fmt.Sprintf("signal-field per_trade=%d", unit)))
		}
		rows = append(rows, units)
	}
	text := "⚙️ <b>" + esc(i.ui(modeLabel(r))) + i.tr(" · 参数配置</b>\n<blockquote>", " · Parameters</b>\n<blockquote>") + body + "</blockquote>"
	saveLabel := "✅ 创建监控"
	backChoice := button("⬅ 返回", "intelligence-menu")
	if editing {
		saveLabel = "✅ 保存策略参数"
		backChoice = button("⬅ 返回监控", "pick-rule "+r.ID+" "+fmt.Sprint(i.session.Revision)+" detail")
	}
	rows = append(rows, []choice{button(saveLabel, "signal-save"), button("✏️ 输入参数", "signal-input"), backChoice})
	return i.view(text, "intelligence-settings", rows...)
}

const signalHelp = "参数使用 字段=值。窗口 window_days，样本数 min_samples，滚动时间覆盖 coverage_percent，智能覆盖小时 coverage_hours，折价 discount_percent，分位 percentile，最小降价 min_change，每笔件数 per_trade。"

func (i *interaction) signalAction(ctx context.Context, kind, arg string) error {
	switch kind {
	case "intelligence-menu":
		i.session.Draft, i.session.Revision = domain.Rule{}, 0
		return i.intelligenceMenu()
	case "signal-settings":
		i.session.Draft, i.session.Revision = domain.Rule{}, 0
		return i.intelligenceSettings(ctx)
	case "signal-config-back":
		return i.intelligenceSettings(ctx)
	case "signal-start", "signal-config":
		r, err := i.quickRule(ctx, "sell", 0)
		if err != nil {
			return i.say(i.formatRuleError(err))
		}
		r.Mode = domain.WatchMode(arg)
		if !r.Mode.Intelligent() {
			return i.say(i.tr("监控类型无效。", "Invalid watch type."))
		}
		r.ID, r.PerTrade = "w-"+strings.ToLower(token()), i.session.Item.PerTrade
		if r.Mode == domain.NewHigh {
			r.Side = "buy"
		}
		if r.Mode != domain.NewHigh && i.bot.Config.Database.RetentionDays < 7 {
			r.Signal.Days = 1
		}
		if r.Mode == domain.SmartLow {
			p, err := i.preferences(ctx)
			if err != nil {
				return err
			}
			r.Signal.Discount = p.SmartDiscount
		}
		i.session.Draft, i.session.Revision = r, 0
		if kind == "signal-start" {
			return i.saveSignal(ctx)
		}
		return i.intelligenceSettings(ctx)
	case "signal-input":
		return i.view(i.tr("✏️ <b>输入智能监控参数</b>\n<blockquote>", "✏️ <b>Enter smart watch parameters</b>\n<blockquote>")+esc(signalModeHelpLocalized(i.session.Draft.WatchMode(), i.english))+"</blockquote>", "signal-input", backCancel("signal-config-back"))
	case "signal-field":
		return i.signalFields(ctx, []string{arg})
	case "signal-save":
		return i.saveSignal(ctx)
	}
	return nil
}

func (i *interaction) signalFields(ctx context.Context, fields []string) error {
	draft := i.session.Draft
	if draft.WatchMode() == domain.SmartLow && len(fields) == 1 && fields[0] == "window_days=1" {
		if draft.Signal.CoverageHours >= 24 {
			draft.Signal.CoverageHours = 0
		}
		if draft.Signal.MinSamples > 49 {
			draft.Signal.MinSamples = 0
		}
	}
	r, err := i.patch(ctx, draft, fields)
	if err != nil {
		return i.say(i.formatRuleError(err))
	}
	i.session.Draft = r
	return i.intelligenceSettings(ctx)
}

func (i *interaction) saveSignal(ctx context.Context) error {
	r := i.session.Draft
	if !r.WatchMode().Intelligent() || r.ID == "" {
		return i.say(i.tr("请重新选择监控类型。", "Choose a watch type again."))
	}
	if i.session.Revision > 0 {
		orig, err := i.rule(ctx, r.ID)
		if err != nil {
			return err
		}
		if orig.ID == "" || orig.Revision != i.session.Revision {
			return i.say(i.tr("规则已更新，请重新打开监控详情。", "Watch was updated. Reopen watch details."))
		}
		if err := i.validateRule(ctx, r); err != nil {
			return i.say(i.formatRuleError(err))
		}
		r.Revision = orig.Revision
		return i.applyRuleEdit(ctx, orig, r)
	}
	if r.Revision != 0 {
		return i.say(i.tr("请重新选择监控类型。", "Choose a watch type again."))
	}
	if err := i.validateRule(ctx, r); err != nil {
		return i.say(i.formatRuleError(err))
	}
	r = i.withDefaultExecution(ctx, r)
	i.change = &storage.RuleChange{Rule: r, Unique: true, Limit: i.bot.Config.Telegram.MaxRules}
	i.session.Draft, i.session.Revision = domain.Rule{}, 0
	fresh := r
	fresh.Revision = 1
	i.resolveRule = func(existing domain.Rule) {
		_ = i.ruleConfirmation(existing, fmt.Sprintf(i.tr("📌 <b>已有等价监控</b> · %s", "📌 <b>Matching watch already exists</b> · %s"), esc(i.ui(lifecycleLabel(existing)))), false)
	}
	return i.ruleConfirmation(fresh, fmt.Sprintf(i.tr("✅ <b>%s监控已创建</b>\n<blockquote>%s</blockquote>", "✅ <b>%s watch created</b>\n<blockquote>%s</blockquote>"), esc(i.ui(modeLabel(r))), esc(signalStatus(r, storage.StrategyState{}, i.english))), true)
}

func (i *interaction) signalDetails(ctx context.Context, r domain.Rule, state storage.StrategyState) string {
	text := signalStatus(r, state, i.english)
	if state.Current > 0 {
		text += fmt.Sprintf(i.tr("\n最近有效 %d p · %s", "\nLatest valid %d p · %s"), state.Current, i.time(ctx, state.ValidAt))
	}
	if state.Collected.After(state.ValidAt) {
		text += i.tr("\n最近一次成功采集无合格订单。", "\nNo matching orders on latest check.")
	}
	if r.Enabled && !state.Collected.IsZero() && i.now.Sub(state.Collected) > max(2*r.Interval, time.Minute) {
		text += i.tr("\n最近观测已过期。", "\nLatest observation is stale.")
	}
	return text
}

func signalStatus(r domain.Rule, state storage.StrategyState, english bool) string {
	switch r.WatchMode() {
	case domain.NewHigh:
		if state.Baseline == 0 {
			if english {
				return "Waiting for the first valid bid to establish a baseline."
			}
			return "等待首个有效买单建立基准。"
		}
		if english {
			return fmt.Sprintf("Record high bid %.0f p", state.Baseline)
		}
		return fmt.Sprintf("历史最高买价 %.0f p", state.Baseline)
	case domain.RollingLow, domain.SmartLow:
		p := r.SignalSettings()
		if english {
			text := fmt.Sprintf("%dd · Samples %d/%d · Coverage %.1f%%", p.Days, state.Count, p.MinSamples, 100*float64(state.Coverage)/float64(p.Window()))
			if !state.Sufficient {
				if r.WatchMode() == domain.RollingLow {
					return "Collecting history; rolling low requirements not met yet.\n" + text
				}
				return "Collecting history; smart low requirements not met yet.\n" + text
			}
			label := "Window low ask"
			if r.WatchMode() == domain.SmartLow {
				label = "Historical median ask"
			}
			return fmt.Sprintf("%s %.2f p · %s", label, state.Baseline, text)
		}
		text := fmt.Sprintf("%d 天 · 样本 %d/%d · 时间覆盖 %.1f%%", p.Days, state.Count, p.MinSamples, 100*float64(state.Coverage)/float64(p.Window()))
		if !state.Sufficient {
			if r.WatchMode() == domain.RollingLow {
				return "正在积累历史数据，暂未达到滚动监控条件。\n" + text
			}
			return "正在积累历史数据，暂未达到智能监控条件。\n" + text
		}
		label := "窗口最低卖价"
		if r.WatchMode() == domain.SmartLow {
			label = "历史卖价中位数"
		}
		return fmt.Sprintf("%s %.2f p · %s", label, state.Baseline, text)
	}
	return ""
}
