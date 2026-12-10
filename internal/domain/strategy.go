package domain

import (
	"fmt"
	"time"
)

type SignalPolicy struct {
	Days, MinSamples, CoveragePercent, CoverageHours, Discount, MinChange, Percentile int
}

func (r Rule) SignalSettings() SignalPolicy {
	p := r.Signal
	if r.WatchMode() != RollingLow && r.WatchMode() != SmartLow {
		return p
	}
	if p.Days == 0 {
		p.Days = 7
	}
	if r.WatchMode() == RollingLow {
		if p.MinSamples == 0 {
			p.MinSamples = 20
		}
		if p.CoveragePercent == 0 {
			p.CoveragePercent = 50
		}
	}
	if r.WatchMode() == SmartLow {
		if p.MinSamples == 0 {
			p.MinSamples = 30
		}
		if p.CoverageHours == 0 {
			p.CoverageHours = min(24, 24*p.Days-1)
		}
		if p.Discount == 0 {
			p.Discount = 15
		}
		if p.MinChange == 0 {
			p.MinChange = 1
		}
		if p.Percentile == 0 {
			p.Percentile = 10
		}
	}
	return p
}

func (p SignalPolicy) Window() time.Duration { return time.Duration(p.Days) * 24 * time.Hour }

func (p SignalPolicy) Ready(count int, covered time.Duration, mode WatchMode) bool {
	minimum := time.Duration(p.CoverageHours) * time.Hour
	if mode == RollingLow {
		minimum = p.Window() * time.Duration(p.CoveragePercent) / 100
	}
	return count >= p.MinSamples && covered >= minimum
}

func (p SignalPolicy) Validate(mode WatchMode, retention int) error {
	if mode == RollingLow || mode == SmartLow {
		if (p.Days != 1 && p.Days != 7 && p.Days != 30) || p.Days > retention || p.MinSamples < 1 || p.MinSamples > 100000 {
			return fmt.Errorf("signal window must be 1, 7 or 30 days within retention (%d days), and min_samples must be 1–100000", retention)
		}
	}
	switch mode {
	case RollingLow:
		if p.CoveragePercent < 1 || p.CoveragePercent > 99 || p.CoverageHours != 0 || p.Discount != 0 || p.MinChange != 0 || p.Percentile != 0 {
			return fmt.Errorf("rolling_low accepts window_days, min_samples and coverage_percent (1–99)")
		}
	case SmartLow:
		if p.CoverageHours < 1 || p.CoverageHours >= p.Days*24 || p.Discount < 1 || p.Discount > 99 ||
			p.MinChange < 1 || p.MinChange > 900000 || p.CoveragePercent != 0 || p.MinSamples > 48*p.Days+1 ||
			p.Percentile < 1 || p.Percentile > 50 {
			return fmt.Errorf("smart_low needs achievable coverage and sample count, discount_percent (1–99), min_change (1–900000) and percentile (1–50)")
		}
	default:
		if p != (SignalPolicy{}) {
			return fmt.Errorf("statistical policy applies to rolling_low or smart_low")
		}
	}
	return nil
}

func (p SignalPolicy) SmartSignal(price, anomaly int, median, cutoff float64) (next int, reason string) {
	if price <= 0 || median <= 0 {
		return anomaly, ""
	}
	deviation := 100 * (median - float64(price)) / median
	threshold := float64(p.Discount)
	if anomaly != 0 && deviation <= threshold-min(5, threshold/2) {
		return 0, ""
	}
	if deviation < threshold || float64(price) > cutoff || median-float64(price) < float64(p.MinChange) {
		return anomaly, ""
	}
	if anomaly == 0 {
		return price, "entered_discount_zone"
	}
	if anomaly-price >= p.MinChange {
		return price, "further_drop"
	}
	return anomaly, ""
}

func IntelligenceNotification(item Item, r Rule, order Order, at time.Time, baseline float64, count int, coverage time.Duration, stats Distribution, cutoff float64, reason string) string {
	icon := map[WatchMode]string{NewHigh: "📈", RollingLow: "📉", SmartLow: "🎯"}[r.WatchMode()]
	label := map[WatchMode]string{NewHigh: "历史新高", RollingLow: "滚动低价", SmartLow: "智能低价"}[r.WatchMode()]
	why := map[string]string{
		"higher_bid": "高于此前记录的最高买价", "window_low": "严格低于窗口内最低卖价",
		"entered_discount_zone": "首次进入异常低价区间", "further_drop": "异常区间内进一步降价",
	}[reason]
	meta := fmt.Sprintf("📊 <b>此前基准</b>：<code>%.2f p</code>", baseline)
	if r.WatchMode() == SmartLow {
		dropPct := 0.0
		if stats.Median > 0 {
			dropPct = 100 * (stats.Median - float64(order.Platinum)) / stats.Median
		}
		meta += fmt.Sprintf("\n📈 <b>历史分布</b>：历史中位数 <code>%.2f p</code> · P10 <code>%.2f p</code> · 低于中位数 <b>%.1f%%</b>", stats.Median, stats.P10, dropPct)
		if p := r.SignalSettings(); p.Percentile != 10 {
			meta += fmt.Sprintf("\n🎚 <b>触发分位 P%d</b>：<code>%.2f p</code>", p.Percentile, cutoff)
		}
	}
	if r.WatchMode() != NewHigh {
		p := r.SignalSettings()
		coveragePct := 0.0
		if w := p.Window(); w > 0 {
			coveragePct = 100 * float64(coverage) / float64(w)
		}
		meta += fmt.Sprintf("\n🗂 <b>样本覆盖</b>：%d 天 · 有效样本 <code>%d</code> · 时间覆盖 <code>%.1f%%</code>", p.Days, count, coveragePct)
	}
	meta += fmt.Sprintf("\n👤 <b>玩家</b>：%s（%s）· 可见库存 <code>%d</code>\n🕒 <b>采集时间</b>：%s",
		escapeHTML(singleLine(order.User.Name, 100)), escapeHTML(playerStatusLabel(order.User.Status)), order.Quantity, at.UTC().Format(time.RFC3339))
	link := "https://warframe.market/items/" + escapeHTML(r.Slug)
	return fmt.Sprintf("%s <b>%s · %s</b>\n💰 <b>当前挂牌价：%d p</b> / 笔（<code>%d</code> 件）\n💡 <i>%s</i>\n\n<blockquote>%s</blockquote>\n\n🔗 <a href=\"%s\">Warframe Market</a>",
		icon, label, escapeHTML(singleLine(item.Name, 160)), order.Platinum, r.TradeUnit(), escapeHTML(why), meta, link)
}
