package bot

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"formawatch/internal/chart"
	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

func (i *interaction) opportunity(ctx context.Context, r domain.Rule, side string, sample market.Snapshot, reference storage.ReferenceQuote, now time.Time) (domain.Opportunity, error) {
	var referencePrice int
	if reference.At.After(sample.At) {
		sample = market.Snapshot{At: reference.At, Source: reference.Source}
		if reference.Price != nil && (reference.Source == market.Scheduled || reference.Source == market.Manual) {
			referencePrice = *reference.Price
		}
	}
	end := now.Truncate(domain.PriceBucket)
	if !sample.At.IsZero() {
		end = sample.At.Truncate(domain.PriceBucket)
	}
	span := time.Duration(min(7, i.bot.Config.Database.RetentionDays)) * 24 * time.Hour
	points, quality, err := i.bot.Store.AnalyticalSeries(ctx, r.SeriesKey(side), end.Add(-span), end, false)
	if err != nil {
		return domain.Opportunity{}, err
	}
	depth := domain.VisibleDepth(r, sample.Orders)
	return domain.ScoreOpportunity(r, side, sample.SampleSource(), sample.At, now, depth, points, quality, referencePrice), nil
}

func (i *interaction) loadOpportunity(ctx context.Context, r domain.Rule) {
	side := i.analysisPeriod
	sample, ok := i.bot.Market.LastSnapshot(r.Query())
	if !ok || time.Since(sample.At) > domain.QuoteFreshness {
		fresh, err := i.bot.Market.QuoteSnapshot(ctx, r.Query(), false)
		if err == nil {
			sample = fresh
		} else {
			i.bot.marketError(ctx, err)
		}
	}
	now := time.Now()
	o, err := i.opportunity(ctx, r, side, sample, storage.ReferenceQuote{}, now)
	if err != nil {
		i.bot.Log.Warn("opportunity_failed", "error", err)
		i.analysisText = "机会分析失败。"
		return
	}
	i.opportunityScore = &o
	label := map[string]string{"buy": "出售机会 · 最高买价", "sell": "买入机会 · 最低卖价"}[side]
	text := fmt.Sprintf("%s · 评分 v%s\n每笔 %d 件 · %s", label, o.Version, r.TradeUnit(), sourceLabel(r.Query().Source))
	if o.Price > 0 {
		text += fmt.Sprintf("\nREST 确认 %d p/笔 · %s · %s", o.Price, o.QuoteSource, i.time(ctx, o.QuoteAt))
	} else {
		text += "\n暂无可用的合格报价。"
	}
	if !o.Fresh && !o.QuoteAt.IsZero() {
		text += " · 已过期"
	}
	q, h := o.Quality, o.History
	text += fmt.Sprintf("\n数据质量 %s · %d 个有效原始样本 · %d/%d 桶（%.1f%%）\n参考窗 %s 至 %s · 有效跨度 %s · 最长缺口 %s · 最近有效 %s · %s",
		q.Grade, q.Samples, q.Buckets, q.ExpectedBuckets, 100*q.Coverage, i.time(ctx, q.From), i.time(ctx, q.To), q.Span.Round(time.Minute), q.LongestGap.Round(time.Minute), i.time(ctx, q.Last), q.Policy)
	if q.Legacy {
		text += "\n参考窗内存在已排除的来源不明旧样本。"
	}
	if h.Count > 0 {
		text += fmt.Sprintf("\nP10 %.1f · P25 %.1f · 中位数 %.1f · P75 %.1f · P90 %.1f p\nIQR %.1f · MAD %.1f p", h.P10, h.P25, h.Median, h.P75, h.P90, h.IQR, h.MAD)
	}
	if o.Advantage != nil {
		text += fmt.Sprintf("\n较中位数有利方向 %+.1f%% · 价格分位 %.1f%%", 100**o.Advantage, 100**o.Percentile)
	}
	if o.Score == nil {
		text += "\n综合评分不可用，需新鲜报价与较充分的可比历史。"
	} else {
		label := "价格吸引力较低"
		switch {
		case *o.Score >= 85:
			label = "价格吸引力较高"
		case *o.Score >= 70:
			label = "值得关注"
		case *o.Score >= 50:
			label = "普通机会"
		}
		text += fmt.Sprintf("\n综合 %.1f/100 · %s · 有效权重 %d/100", *o.Score, label, o.EffectiveWeight)
		if o.EffectiveWeight < 100 {
			text += " · 部分评分"
		}
	}
	for _, part := range o.Components {
		if part.Score == nil {
			text += fmt.Sprintf("\n%s · %d%% · 未知", part.Name, part.Weight)
		} else {
			text += fmt.Sprintf("\n%s · %.1f/100 · 基础权重 %d%%", part.Name, *part.Score, part.Weight)
		}
	}
	buy, sell := o.Depth.Buy, o.Depth.Sell
	text += fmt.Sprintf("\n可见卖家 %d · 买家 %d · 最优附近库存/需求 %d/%d 件", sell.Parties, buy.Parties, sell.NearQuantity, buy.NearQuantity)
	book := sell
	if side == "buy" {
		book = buy
	}
	if book.NextPrice > 0 {
		text += fmt.Sprintf("\n次优独立报价 %d p · 同价 %d 单", book.NextPrice, book.AtBest)
	}
	if o.Depth.Spread != nil {
		text += fmt.Sprintf("\n可见价差 %+d p", *o.Depth.Spread)
		if *o.Depth.Spread < 0 {
			text += " · 挂牌可能无法同时成交。"
		}
	}
	i.analysisText = text + "\n评分衡量挂牌条件。交易仍需玩家自行确认。"
	if o.Fresh && book.Orders > 0 {
		item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
		if err == nil {
			i.opportunityCopy = domain.TradeCommand(item.Name("en"), book.Best)
		}
	}
}

func (i *interaction) replayMenu() error {
	r := i.session.Replay
	text := fmt.Sprintf("策略回测 · %s\n%s · %s · %s\n回放已结束的 UTC 半小时桶的末次有效最优挂牌价。", r.Slug, modeLabel(r), sideLabel(r.Side), i.session.ReplayPeriod)
	if r.WatchMode() == domain.Threshold {
		text += fmt.Sprintf(" · 目标 %d p", r.Target)
	}
	if r.WatchMode() == domain.RollingLow || r.WatchMode() == domain.SmartLow {
		text += fmt.Sprintf("\n窗口 %d 天 · 冷却 %s", r.SignalSettings().Days, r.Cooldown)
	}
	policy := "仅周期"
	if i.session.ReplayManual {
		policy = "周期与手动"
	}
	text += "\n样本政策 " + policy
	return i.view(text, "replay-menu", []choice{button("固定阈值", "replay-mode threshold"), button("历史新低", "replay-mode new_low"), button("历史新高", "replay-mode new_high")},
		[]choice{button("滚动低价", "replay-mode rolling_low"), button("智能低价", "replay-mode smart_low")},
		[]choice{button("7 天", "replay-period 7d"), button("30 天", "replay-period 30d"), button("90 天", "replay-period 90d")},
		[]choice{button("参数设置", "replay-edit"), button("切换样本政策", "replay-source")},
		[]choice{button("开始回测", "replay-run replay"), button("比较参数", "replay-run replay-compare")}, i.replayBack())
}

func (i *interaction) replayBack() []choice {
	if back := i.session.AnalysisReturn; back != "" {
		return []choice{button("返回监控", back)}
	}
	return []choice{button("市场分析", "analysis-menu"), button("返回商品", "item")}
}

func (i *interaction) replaySet(ctx context.Context, fields []string) error {
	allowed := []string{"target", "window_days", "min_samples", "coverage_percent", "coverage_hours", "discount_percent", "min_change", "percentile", "cooldown", "side", "min_bucket_coverage"}
	r := i.session.Replay
	coverage := i.session.ReplayCoverage
	var params []string
	for _, field := range fields {
		key, value, ok := strings.Cut(field, "=")
		if !ok || !slices.Contains(allowed, key) {
			return i.say("请选择回测参数。")
		}
		if key == "min_bucket_coverage" {
			n, ok := parseInt(value)
			if !ok || n < 0 || n > 100 {
				return i.say("桶覆盖率须为 0–100 的整数百分比。")
			}
			coverage = float64(n) / 100
		} else {
			params = append(params, field)
		}
	}
	if len(params) > 0 {
		if err := applyFields(&r, params); err != nil {
			return i.say(err.Error())
		}
	}
	if err := r.SignalSettings().Validate(r.WatchMode(), i.bot.Config.Database.RetentionDays); err != nil {
		return i.say(err.Error())
	}
	mode := r.WatchMode()
	if r.Side != "buy" && r.Side != "sell" || r.Cooldown < 0 ||
		mode == domain.Threshold && (r.Target < 1 || r.Target > 900000) ||
		mode == domain.NewHigh && r.Side != "buy" ||
		(mode == domain.NewLow || mode == domain.RollingLow || mode == domain.SmartLow) && r.Side != "sell" {
		return i.say("回测参数无效。")
	}
	i.session.Replay, i.session.ReplayCoverage = r, coverage
	return i.replayMenu()
}

func (i *interaction) replayAction(ctx context.Context, kind, arg string) error {
	switch kind {
	case "replay-menu":
		i.session.Replay = i.analysisRule()
		i.session.ReplayRevision = 0
		i.session.ReplayPeriod = "30d"
		i.session.ReplayCoverage = 0
		i.session.ReplayManual = false
		r := &i.session.Replay
		if r.Side == "" {
			r.Side = "sell"
		}
		if r.WatchMode() == domain.Threshold && r.Target == 0 {
			r.Target = 1
		}
	case "replay-mode":
		r := &i.session.Replay
		r.Mode, r.Signal = domain.WatchMode(arg), domain.SignalPolicy{}
		if r.Mode == domain.NewHigh {
			r.Side = "buy"
		} else if r.Mode != domain.Threshold {
			r.Side = "sell"
		}
		if r.Mode == domain.Threshold && r.Target == 0 {
			r.Target = 1
		}
	case "replay-period":
		i.session.ReplayPeriod = arg
	case "replay-source":
		i.session.ReplayManual = !i.session.ReplayManual
	case "replay-edit":
		return i.view(signalHelp+"\n额外支持 target、side、cooldown（例如 30m）、min_bucket_coverage（0–100%）。", "replay-edit", []choice{button("返回回测", "replay-options")})
	case "replay-run":
		if i.session.Replay.Slug == "" || analysisPeriods[i.session.ReplayPeriod] == 0 {
			return i.say("回测选项已失效。")
		}
		i.analysisKind, i.analysisPeriod = arg, i.session.ReplayPeriod
		if i.bot.quotes == nil {
			i.loadAnalysis(ctx)
			i.sendAnalysisMedia(ctx)
			return i.renderReplay("")
		}
		return i.renderReplay("正在回放挂牌信号…")
	case "replay-apply", "replay-apply-confirm":
		n, ok := parseInt(arg)
		if !ok || n < 0 || n >= len(i.session.ReplayChoices) || i.session.ReplayRevision == 0 {
			return i.say("应用选项已失效。")
		}
		picked := i.session.ReplayChoices[n]
		rule, err := i.rule(ctx, picked.ID)
		if err != nil {
			return err
		}
		if rule.ID == "" || rule.Revision != i.session.ReplayRevision || rule.WatchMode() != picked.WatchMode() || !rule.ComparableTo(picked) {
			return i.say("监控已变更或与此回测参数不同。")
		}
		if kind == "replay-apply" {
			return i.view("确认修改监控参数？\n当前 "+replayParams(rule)+"\n拟应用 "+replayParams(picked), "replay-apply", []choice{button("确认应用", "replay-apply-confirm "+arg), button("返回回测", "replay-options")})
		}
		if i.session.Step != "replay-apply" {
			return i.say("请先确认监控参数变更。")
		}
		rule.Target, rule.Signal, rule.Cooldown = picked.Target, picked.Signal, picked.Cooldown
		if err = i.bot.Config.ValidateRule(rule); err != nil {
			return i.say(err.Error())
		}
		return i.commit(rule, false, "已应用回测参数。")
	}
	return i.replayMenu()
}

func replayParams(r domain.Rule) string {
	p := r.SignalSettings()
	text := "冷却 " + r.Cooldown.String()
	switch r.WatchMode() {
	case domain.Threshold:
		return fmt.Sprintf("目标 %d p · %s", r.Target, text)
	case domain.RollingLow:
		return fmt.Sprintf("窗口 %d 天 · %d 样本 · %d%% 时间跨度 · %s", p.Days, p.MinSamples, p.CoveragePercent, text)
	case domain.SmartLow:
		return fmt.Sprintf("折价 %d%% · P%d · 窗口 %d 天 · %d 桶 / %d 小时 · 最小变化 %d p · %s", p.Discount, p.Percentile, p.Days, p.MinSamples, p.CoverageHours, p.MinChange, text)
	default:
		return text
	}
}

func (i *interaction) loadReplay(ctx context.Context) {
	i.session.ReplayChoices = nil
	r := i.session.Replay
	span := analysisPeriods[i.analysisPeriod]
	to := i.now.UTC().Truncate(domain.PriceBucket)
	from := to.Add(-span)
	retained := to.AddDate(0, 0, -i.bot.Config.Database.RetentionDays)
	if !retained.Before(to) {
		i.analysisText = "配置未保留有效历史。"
		return
	}
	if from.Before(retained) {
		from = retained
	}
	warm := from.Add(-30 * 24 * time.Hour)
	if warm.Before(retained) {
		warm = retained
	}
	points, q, err := i.bot.Store.AnalyticalSeries(ctx, r.SeriesKey(r.Side), warm, to, i.session.ReplayManual)
	if err != nil {
		i.bot.Log.Warn("replay_read_failed", "error", err)
		i.analysisText = "读取回测历史失败。"
		return
	}
	base := domain.ReplayOptions{Rule: r, From: from, To: to, WarmFrom: warm, MinCoverage: i.session.ReplayCoverage}
	variants := []domain.ReplayOptions{base}
	if i.analysisKind == "replay-compare" {
		switch r.WatchMode() {
		case domain.SmartLow:
			for _, discount := range []int{10, 15, 20, 25} {
				v := base
				v.Rule.Signal = v.Rule.SignalSettings()
				if v.Rule.Signal.Discount != discount {
					v.Rule.Signal.Discount = discount
					variants = append(variants, v)
				}
			}
		case domain.RollingLow:
			for _, days := range []int{1, 7, 30} {
				if days > i.bot.Config.Database.RetentionDays {
					continue
				}
				v := base
				v.Rule.Signal = v.Rule.SignalSettings()
				if v.Rule.Signal.Days != days {
					v.Rule.Signal.Days = days
					variants = append(variants, v)
				}
			}
		case domain.Threshold:
			for _, factor := range []int{80, 120} {
				v := base
				v.Rule.Target = max(1, min(900000, r.Target*factor/100))
				if v.Rule.Target != r.Target {
					variants = append(variants, v)
				}
			}
		case domain.NewHigh:
			for _, delay := range []time.Duration{0, time.Hour, 6 * time.Hour} {
				v := base
				v.Rule.Cooldown = delay
				if delay != r.Cooldown {
					variants = append(variants, v)
				}
			}
		}
	}
	results, err := domain.ReplaySignals(ctx, points, variants)
	if err != nil {
		i.bot.Log.Warn("replay_failed", "error", err)
		i.analysisText = "回放失败或超时，请检查参数及时间范围。"
		return
	}
	primary := results[0]
	i.analysisText = fmt.Sprintf("%s · %s\n评估 %s 至 %s · 预热从 %s\n%s · %d/%d 有效桶（%.1f%%） · 最长缺口 %s\n挂牌信号回放，价格变化为后续挂牌观察。",
		r.Slug, modeLabel(r), i.time(ctx, from), i.time(ctx, to), i.time(ctx, warm), q.Policy, primary.Quality.Buckets, primary.Quality.ExpectedBuckets, 100*primary.Quality.Coverage, primary.Quality.LongestGap.Round(time.Minute))
	if q.Legacy {
		i.analysisText += "\n已排除来源不明的旧样本。"
	}
	if primary.Evaluated == 0 {
		i.analysisText += "\n数据不足，未取得有效挂牌。"
		return
	}
	for n, result := range results {
		i.session.ReplayChoices = append(i.session.ReplayChoices, result.Options.Rule)
		i.analysisText += fmt.Sprintf("\n\n%d. %s\n评估 %d · 基准已就绪 %d · 信号 %d（%.2f/天） · 冷却 %d · 同状态 %d", n+1, replayParams(result.Options.Rule), result.Evaluated, result.Ready, len(result.Signals), result.DailyFrequency, result.CooldownSuppressed, result.StateSuppressed)
		if result.FirstWait == nil {
			continue
		}
		i.analysisText += fmt.Sprintf("\n首个等待 %s · 均值 %.1f · 中位数 %.1f · 最优 %d p", result.FirstWait.Round(time.Minute), result.Average, result.Median, result.Best)
		if result.AverageDeviation != nil {
			i.analysisText += fmt.Sprintf(" · 较基准平均 %+.1f%%", 100**result.AverageDeviation)
		}
		for h, horizon := range domain.ReplayHorizons {
			var sum float64
			var count int
			for _, signal := range result.Signals {
				if signal.Later[h] != nil {
					sum += *signal.Later[h]
					count++
				}
			}
			if count > 0 {
				i.analysisText += fmt.Sprintf("\n%s 后挂牌 %+.1f%%（%d/%d）", horizon, 100*sum/float64(count), count, len(result.Signals))
			} else {
				i.analysisText += fmt.Sprintf("\n%s 后挂牌观察不足（0/%d）", horizon, len(result.Signals))
			}
		}
	}
	if i.analysisKind == "replay-chart" {
		var data chart.Series
		for _, point := range points {
			if !point.At.Before(from) && point.At.Before(to) {
				if r.Side == "buy" {
					data.Buy = append(data.Buy, point)
				} else {
					data.Sell = append(data.Sell, point)
				}
			}
		}
		for _, signal := range primary.Signals {
			data.Events = append(data.Events, signal.PricePoint)
		}
		data.Baseline = primary.Baseline
		if data.Baseline == nil {
			data.Baseline = []domain.PricePoint{}
		}
		i.analysisMedia, err = chart.Render(ctx, r.Slug+" | signal replay", string(r.WatchMode()), from, to, data)
		if err != nil {
			i.bot.Log.Warn("replay_chart_failed", "error", err)
			i.analysisText += "\n图表生成失败。"
		}
	}
	if i.analysisKind == "replay-export" {
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		_ = w.Write([]string{"observed_at_utc", "listing_platinum_per_trade", "baseline_platinum_per_trade", "signal", "change_1h_ratio", "change_6h_ratio", "change_24h_ratio", "change_7d_ratio"})
		for _, signal := range primary.Signals {
			row := []string{signal.At.UTC().Format(time.RFC3339Nano), strconv.Itoa(signal.Price), strconv.FormatFloat(signal.Baseline, 'f', 6, 64), signal.Reason}
			for _, change := range signal.Later {
				value := ""
				if change != nil {
					value = strconv.FormatFloat(*change, 'f', 6, 64)
				}
				row = append(row, value)
			}
			_ = w.Write(row)
		}
		w.Flush()
		i.analysisMedia = buf.Bytes()
	}
}

func (i *interaction) renderReplay(notice string) error {
	text := "策略回测\n" + notice
	if notice == "" {
		text = "策略回测\n" + i.analysisText
	}
	rows := [][]choice{{button("调整回测设置", "replay-options"), button("取消", "replay-cancel")}}
	if notice == "" {
		rows = append(rows, []choice{button("比较参数", "replay-run replay-compare"), button("图表", "replay-run replay-chart"), button("信号 CSV", "replay-run replay-export")})
		if i.session.ReplayRevision > 0 {
			for n, r := range i.session.ReplayChoices {
				rows = append(rows, []choice{button(fmt.Sprintf("应用方案 %d · %s", n+1, replayParams(r)), "replay-apply "+strconv.Itoa(n))})
			}
		}
	}
	return i.view(text, "replay-result", append(rows, i.replayBack())...)
}

func (i *interaction) opportunityButtons() []choice {
	if i.opportunityScore == nil {
		return nil
	}
	r := i.analysisRule()
	row := []choice{button("查看订单", "analysis-orders "+r.Query().Source+" 0")}
	if cmd := i.opportunityCopy; cmd != "" && utf16Len(cmd) <= 256 {
		row = append(row, choice{label: "复制联系指令", copy: &telegram.CopyText{Text: cmd}})
	}
	return row
}
