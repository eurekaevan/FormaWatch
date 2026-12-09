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
	label := map[WatchMode]string{NewHigh: "历史新高", RollingLow: "滚动低价", SmartLow: "智能低价"}[r.WatchMode()]
	why := map[string]string{
		"higher_bid": "高于此前记录的最高买价", "window_low": "严格低于窗口内最低卖价",
		"entered_discount_zone": "首次进入异常低价区间", "further_drop": "异常区间内进一步降价",
	}[reason]
	detail := fmt.Sprintf("此前基准：%.2f p", baseline)
	if r.WatchMode() != NewHigh {
		p := r.SignalSettings()
		coveragePct := 0.0
		if w := p.Window(); w > 0 {
			coveragePct = 100 * float64(coverage) / float64(w)
		}
		detail += fmt.Sprintf("\n窗口：%d 天 · 有效样本：%d · 时间覆盖：%.1f%%", p.Days, count, coveragePct)
	}
	if r.WatchMode() == SmartLow {
		dropPct := 0.0
		if stats.Median > 0 {
			dropPct = 100 * (stats.Median - float64(order.Platinum)) / stats.Median
		}
		detail += fmt.Sprintf("\n历史中位数：%.2f p · P10：%.2f p · 低于中位数 %.1f%%", stats.Median, stats.P10, dropPct)
		if p := r.SignalSettings(); p.Percentile != 10 {
			detail += fmt.Sprintf("\n配置触发分位 P%d：%.2f p", p.Percentile, cutoff)
		}
	}
	return fmt.Sprintf("%s · %s\n当前挂牌价：%d p / 笔（%d 件）\n%s\n触发原因：%s\n玩家：%s（%s）\n可见库存：%d\n采集时间：%s\nhttps://warframe.market/items/%s",
		label, singleLine(item.Name, 160), order.Platinum, r.TradeUnit(), detail, why,
		singleLine(order.User.Name, 100), singleLine(order.User.Status, 32), order.Quantity, at.UTC().Format(time.RFC3339), r.Slug)
}
