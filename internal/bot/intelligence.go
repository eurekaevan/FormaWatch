package bot

import (
	"context"
	"fmt"
	"strconv"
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
	return i.view("智能监控 · "+i.session.Item.Slug+"\n创建监控时沿用当前交易属性。", "intelligence-menu",
		[]choice{button(fmt.Sprintf("滚动低价 · %d 天", days), "signal-start rolling_low"), button("智能低价", "signal-start smart_low")},
		[]choice{button("历史新高 · 买单", "signal-start new_high"), button("高级设置", "signal-settings")},
		[]choice{button("返回商品", "item")})
}

func (i *interaction) intelligenceSettings(ctx context.Context) error {
	r := i.session.Draft
	if !r.WatchMode().Intelligent() {
		return i.view("选择监控类型", "intelligence-settings",
			[]choice{button("滚动低价", "signal-config rolling_low"), button("智能低价", "signal-config smart_low"),
				button("历史新高", "signal-config new_high")},
			[]choice{button("返回", "intelligence-menu")})
	}
	text := modeLabel(r) + "\n" + filterDescription(r) + fmt.Sprintf(" · 每笔 %d 件", r.TradeUnit())
	var rows [][]choice
	if r.WatchMode() != domain.NewHigh {
		p := r.SignalSettings()
		text += fmt.Sprintf("\n窗口 %d 天 · 至少 %d 个样本", p.Days, p.MinSamples)
		if r.WatchMode() == domain.SmartLow {
			text += fmt.Sprintf(" · 中位数折价 %d%% · P%d · 最小降价 %d p", p.Discount, p.Percentile, p.MinChange)
			rows = append(rows, []choice{button("Conservative 25%", "signal-field discount_percent=25"),
				button("Balanced 15%", "signal-field discount_percent=15"), button("Sensitive 10%", "signal-field discount_percent=10")})
		}
		var windows []choice
		for _, days := range []int{1, 7, 30} {
			if days <= i.bot.Config.Database.RetentionDays {
				windows = append(windows, button(fmt.Sprintf("%d 天", days), fmt.Sprintf("signal-field window_days=%d", days)))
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
			units = append(units, button(fmt.Sprintf("%d 件/笔", unit), fmt.Sprintf("signal-field per_trade=%d", unit)))
		}
		rows = append(rows, units)
	}
	rows = append(rows, []choice{button("创建监控", "signal-save"), button("输入参数", "signal-input"), button("返回", "intelligence-menu")})
	return i.view(text, "intelligence-settings", rows...)
}

const signalHelp = "参数使用 字段=值。窗口 window_days，样本数 min_samples，滚动时间覆盖 coverage_percent，智能覆盖小时 coverage_hours，折价 discount_percent，分位 percentile，最小降价 min_change，每笔件数 per_trade。"

func (i *interaction) signalAction(ctx context.Context, kind, arg string) error {
	switch kind {
	case "intelligence-menu":
		i.session.Draft = domain.Rule{}
		return i.intelligenceMenu()
	case "signal-settings":
		i.session.Draft = domain.Rule{}
		return i.intelligenceSettings(ctx)
	case "signal-config-back":
		return i.intelligenceSettings(ctx)
	case "signal-start", "signal-config":
		r, err := i.quickRule(ctx, "sell", 0)
		if err != nil {
			return i.say(err.Error())
		}
		r.Mode = domain.WatchMode(arg)
		if !r.Mode.Intelligent() {
			return i.say("监控类型无效。")
		}
		r.ID, r.PerTrade = "w-"+strings.ToLower(token()), i.analysisRule().PerTrade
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
		i.session.Draft = r
		if kind == "signal-start" {
			return i.saveSignal(ctx)
		}
		return i.intelligenceSettings(ctx)
	case "signal-input":
		return i.view(signalHelp, "signal-input", backCancel("signal-config-back"))
	case "signal-field":
		return i.signalFields(ctx, []string{arg})
	case "signal-save":
		return i.saveSignal(ctx)
	}
	return nil
}

func (i *interaction) signalFields(ctx context.Context, fields []string) error {
	r, err := i.patch(ctx, i.session.Draft, fields)
	if err != nil {
		return i.say(err.Error())
	}
	i.session.Draft = r
	return i.intelligenceSettings(ctx)
}

func (i *interaction) saveSignal(ctx context.Context) error {
	r := i.session.Draft
	if !r.WatchMode().Intelligent() || r.ID == "" || r.Revision != 0 {
		return i.say("请重新选择监控类型。")
	}
	if _, err := i.patch(ctx, r, []string{"per_trade=" + strconv.Itoa(r.PerTrade)}); err != nil {
		return i.say(err.Error())
	}
	r = i.withDefaultExecution(ctx, r)
	i.change = &storage.RuleChange{Rule: r, Unique: true, Limit: i.bot.Config.Telegram.MaxRules}
	fresh := r
	fresh.Revision = 1
	i.resolveRule = func(existing domain.Rule) {
		_ = i.ruleConfirmation(existing, "已有等价监控 · "+lifecycleLabel(existing), false)
	}
	return i.ruleConfirmation(fresh, modeLabel(r)+"监控已创建。\n"+signalStatus(r, storage.StrategyState{}), true)
}

func (i *interaction) signalDetails(ctx context.Context, r domain.Rule, state storage.StrategyState) string {
	text := signalStatus(r, state)
	if state.Current > 0 {
		text += fmt.Sprintf("\n最近有效 %d p · %s", state.Current, i.time(ctx, state.ValidAt))
	}
	if state.Collected.After(state.ValidAt) {
		text += "\n最近一次成功采集无合格订单。"
	}
	if r.Enabled && !state.Collected.IsZero() && i.now.Sub(state.Collected) > max(2*r.Interval, time.Minute) {
		text += "\n最近观测已过期。"
	}
	return text
}

func signalStatus(r domain.Rule, state storage.StrategyState) string {
	switch r.WatchMode() {
	case domain.NewHigh:
		if state.Baseline == 0 {
			return "等待首个有效买单建立基准。"
		}
		return fmt.Sprintf("历史最高买价 %.0f p", state.Baseline)
	case domain.RollingLow, domain.SmartLow:
		p := r.SignalSettings()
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
