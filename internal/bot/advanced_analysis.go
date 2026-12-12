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
	"formawatch/internal/metrics"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

func (i *interaction) opportunity(ctx context.Context, r domain.Rule, side string, sample market.Snapshot, reference storage.ReferenceQuote, now time.Time) (domain.Opportunity, []domain.PricePoint, error) {
	var referencePrice int
	if reference.At.After(sample.At) && (reference.Source == market.Scheduled || reference.Source == market.Manual) {
		sample = market.Snapshot{At: reference.At, Source: reference.Source}
		if reference.Price != nil {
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
		return domain.Opportunity{}, nil, err
	}
	depth := domain.VisibleDepth(r, sample.Orders)
	return domain.ScoreOpportunity(r, side, sample.SampleSource(), sample.At, now, depth, points, quality, referencePrice), points, nil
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
	o, _, err := i.opportunity(ctx, r, side, sample, storage.ReferenceQuote{}, now)
	if err != nil {
		i.bot.Log.Warn("opportunity_failed", "error", err)
		i.analysisText = "机会分析失败。"
		return
	}
	i.opportunityScore = &o
	label := map[string]string{"buy": "🔵 出售机会 · 最高买价", "sell": "🟢 买入机会 · 最低卖价"}[side]
	hero := fmt.Sprintf("<b>%s</b> · <code>评分 v%s</code>\n<i>每笔 %d 件 · %s</i>", label, esc(o.Version), r.TradeUnit(), esc(sourceLabel(r.Query().Source)))
	var scoreCard []string
	if o.Score == nil {
		scoreCard = append(scoreCard, "⚪ <b>综合评分不可用</b>（需新鲜报价与较充分的可比历史）")
	} else {
		tierIcon, tierLabel := "⚪", "价格吸引力较低"
		switch {
		case *o.Score >= 85:
			tierIcon, tierLabel = "🔥", "价格吸引力较高"
		case *o.Score >= 70:
			tierIcon, tierLabel = "✨", "值得关注"
		case *o.Score >= 50:
			tierIcon, tierLabel = "⚖️", "普通机会"
		}
		scoreLine := fmt.Sprintf("%s <b>综合 %.1f/100 · %s</b> · 有效权重 <code>%d/100</code>", tierIcon, *o.Score, tierLabel, o.EffectiveWeight)
		if o.EffectiveWeight < 100 {
			scoreLine += " · <i>部分评分</i>"
		}
		scoreCard = append(scoreCard, scoreLine)
	}
	if o.Price > 0 {
		priceLine := fmt.Sprintf("💰 REST 确认 <b>%d p/笔</b> · <code>%s</code> · %s", o.Price, esc(o.QuoteSource), esc(i.time(ctx, o.QuoteAt)))
		if !o.Fresh && !o.QuoteAt.IsZero() {
			priceLine += " · ⚠️ 已过期"
		}
		scoreCard = append(scoreCard, priceLine)
	} else {
		scoreCard = append(scoreCard, "💰 暂无可用的合格报价。")
	}
	if o.Advantage != nil {
		scoreCard = append(scoreCard, fmt.Sprintf("📊 较中位数有利方向 <b>%+.1f%%</b> · 价格分位 <code>%.1f%%</code>", 100**o.Advantage, 100**o.Percentile))
	}
	scoreParts := []string{"<b>🎯 评分分项</b>"}
	for _, part := range o.Components {
		if part.Score == nil {
			scoreParts = append(scoreParts, fmt.Sprintf("• %s（%d%%）：<i>未知</i>", esc(part.Name), part.Weight))
		} else {
			scoreParts = append(scoreParts, fmt.Sprintf("• %s（基础权重 %d%%）：<code>%.1f/100</code>", esc(part.Name), part.Weight, *part.Score))
		}
	}

	q, h := o.Quality, o.History
	var histCard []string
	histCard = append(histCard,
		fmt.Sprintf("数据质量 <b>%s</b> · <code>%d</code> 个有效样本 · <code>%d/%d</code> 桶（<code>%.1f%%</code>）", esc(q.Grade.String()), q.Samples, q.Buckets, q.ExpectedBuckets, 100*q.Coverage),
		fmt.Sprintf("参考窗 %s 至 %s · 跨度 %s · 最长缺口 %s", esc(i.time(ctx, q.From)), esc(i.time(ctx, q.To)), q.Span.Round(time.Minute), q.LongestGap.Round(time.Minute)),
		fmt.Sprintf("最近有效 %s · <code>%s</code>", esc(i.time(ctx, q.Last)), esc(q.Policy)))
	if q.Legacy {
		histCard = append(histCard, "<i>参考窗内存在已排除的来源不明旧样本。</i>")
	}
	if h.Count > 0 {
		histCard = append(histCard,
			fmt.Sprintf("P10 <code>%.1f</code> · P25 <code>%.1f</code> · 中位数 <b>%.1f</b> · P75 <code>%.1f</code> · P90 <code>%.1f</code> p", h.P10, h.P25, h.Median, h.P75, h.P90),
			fmt.Sprintf("IQR <code>%.1f</code> · MAD <code>%.1f</code> p", h.IQR, h.MAD))
	}

	buy, sell := o.Depth.Buy, o.Depth.Sell
	var depthCard []string
	depthCard = append(depthCard, fmt.Sprintf("可见卖家 <code>%d</code> · 买家 <code>%d</code> · 最优附近库存/需求 <code>%d/%d</code> 件", sell.Parties, buy.Parties, sell.NearQuantity, buy.NearQuantity))
	book := sell
	if side == "buy" {
		book = buy
	}
	if book.NextPrice > 0 {
		depthCard = append(depthCard, fmt.Sprintf("次优独立报价 <code>%d p</code> · 同价 <code>%d</code> 单", book.NextPrice, book.AtBest))
	}
	if o.Depth.Spread != nil {
		spreadLine := fmt.Sprintf("可见价差 <code>%+d p</code>", *o.Depth.Spread)
		if *o.Depth.Spread < 0 {
			spreadLine += " · ⚠️ <i>挂牌可能无法同时成交。</i>"
		}
		depthCard = append(depthCard, spreadLine)
	}

	i.analysisText = hero +
		"\n\n<blockquote>" + strings.Join(scoreCard, "\n") + "</blockquote>" +
		i.opportunityMarketReference(ctx, r, o, now) +
		"\n\n" + telegram.ExpandableQuote(strings.Join(scoreParts, "\n")) +
		"\n\n" + telegram.ExpandableQuote("<b>📈 历史分布与数据质量</b>\n"+strings.Join(histCard, "\n")) +
		"\n\n" + telegram.ExpandableQuote("<b>📚 盘口深度</b>\n"+strings.Join(depthCard, "\n")) +
		"\n\n<i>评分衡量挂牌条件，交易仍需玩家自行确认。</i>"
	if o.Fresh && book.Orders > 0 {
		item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
		if err == nil {
			i.opportunityCopy = domain.TradeCommand(item.Name("en"), book.Best)
		}
	}
}

func (i *interaction) opportunityMarketReference(ctx context.Context, r domain.Rule, o domain.Opportunity, now time.Time) string {
	q := r.Query()
	// A historical reference is optional. Keep time for the live quote and page.
	if cached, ok := i.bot.Market.LastHistory(q); !ok || now.Sub(cached.FetchedAt) >= market.HistoryFreshness {
		work, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := i.bot.Market.History(work, q)
		cancel()
		if err != nil && ctx.Err() == nil {
			i.bot.Log.Warn("opportunity_statistics_failed", "slug", q.Slug, "error", err)
		}
	}
	ref := "\n\n<b>🌐 市场参考价</b>\n"
	history, ok := i.bot.Market.LastHistory(q)
	if !ok {
		return ref + "<i>Warframe Market Statistics 暂不可用。</i>"
	}
	variant, found := selectHistoryVariant(history, r)
	window := statisticsPeriod("7d")
	at := now
	if o.Fresh {
		at = o.QuoteAt
	}
	from, end := window.bounds(at)
	closed := statisticsRows(history.Closed[window.key], variant, "", from, end)
	if !found || len(closed) == 0 {
		return ref + "<i>近 7 天无匹配的站内关单数据。</i>"
	}
	price := statisticsMedian(closed)
	ref += fmt.Sprintf("<blockquote>Warframe Market Statistics · %s\n近 7 天关单参考价 <b>%.2f p</b> · %d/%d 桶\n最新关单桶 %s",
		esc(statisticsVariantLabel(variant)), price, len(closed), window.count, closed[len(closed)-1].At.In(i.location(ctx)).Format("01-02 15:04 MST"))
	if time.Since(history.FetchedAt) >= market.HistoryFreshness {
		ref += " · 缓存过期"
	} else if o.Fresh && o.Price > 0 && len(closed) >= window.minimum() && r.TradeUnit() == 1 && r.Charges == nil &&
		(r.Rank != nil || variant.Rank == -1) && (r.AmberStars != nil || variant.AmberStars == -1) &&
		(r.CyanStars != nil || variant.CyanStars == -1) && r.Subtype == variant.Subtype {
		ref += fmt.Sprintf("\n当前挂牌较关单参考价 <b>%+.1f%%</b>", 100*(float64(o.Price)/price-1))
	}
	return ref + "\n<i>以各桶中位价的中位数为参考，独立于机会评分。</i></blockquote>"
}

func (i *interaction) replayMenu() error {
	r := i.session.Replay
	policy := "仅周期"
	if i.session.ReplayManual {
		policy = "周期与手动"
	}
	meta := fmt.Sprintf("模式 <b>%s</b> · %s · 周期 <code>%s</code>", esc(modeLabel(r)), sideLabel(r.Side), esc(i.session.ReplayPeriod))
	if r.WatchMode() == domain.Threshold {
		meta += fmt.Sprintf(" · 目标 <code>%d p</code>", r.Target)
	}
	if r.WatchMode() == domain.RollingLow || r.WatchMode() == domain.SmartLow {
		meta += fmt.Sprintf("\n窗口 <code>%d 天</code> · 冷却 <code>%s</code>", r.SignalSettings().Days, esc(r.Cooldown.String()))
	}
	meta += "\n样本政策 <code>" + policy + "</code>"
	text := fmt.Sprintf("🧪 <b>策略回测</b> · <code>%s</code>\n<blockquote>%s</blockquote>\n\n<i>回放已结束的 UTC 半小时桶的末次有效最优挂牌价。</i>", esc(r.Slug), meta)
	mode := r.WatchMode()
	return i.view(text, "replay-menu",
		[]choice{button(markSelected(mode == domain.Threshold, "固定阈值"), "replay-mode threshold"),
			button(markSelected(mode == domain.NewLow, "历史新低"), "replay-mode new_low"),
			button(markSelected(mode == domain.NewHigh, "历史新高"), "replay-mode new_high")},
		[]choice{button(markSelected(mode == domain.RollingLow, "滚动低价"), "replay-mode rolling_low"),
			button(markSelected(mode == domain.SmartLow, "智能低价"), "replay-mode smart_low")},
		[]choice{button(markSelected(i.session.ReplayPeriod == "7d", "7 天"), "replay-period 7d"),
			button(markSelected(i.session.ReplayPeriod == "30d", "30 天"), "replay-period 30d"),
			button(markSelected(i.session.ReplayPeriod == "90d", "90 天"), "replay-period 90d")},
		[]choice{button("⚙️ 参数设置", "replay-edit"), button("🔀 切换样本政策", "replay-source")},
		[]choice{button("▶ 开始回测", "replay-run replay"), button("⚖️ 比较参数", "replay-run replay-compare")}, i.replayBack())
}

func (i *interaction) replayBack() []choice {
	if back := i.session.AnalysisReturn; back != "" {
		return []choice{button("⬅ 返回监控", back)}
	}
	return []choice{button("📊 市场分析", "analysis-menu"), button("⬅ 返回商品", "item")}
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
	if r.Side != "buy" && r.Side != "sell" || r.Cooldown < 0 || r.Cooldown > 365*24*time.Hour ||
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
		return i.view("✏️ <b>回测参数设置</b>\n<blockquote>"+esc(signalHelp)+"\n额外支持 target、side、cooldown（例如 30m）、min_bucket_coverage（0–100%）。</blockquote>", "replay-edit", []choice{button("⬅ 返回回测", "replay-options")})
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
			return i.view("⚠️ <b>确认修改监控参数？</b>\n<blockquote><b>当前</b>："+esc(replayParams(rule))+"\n<b>拟应用</b>："+esc(replayParams(picked))+"</blockquote>", "replay-apply",
				[]choice{button("✅ 确认应用", "replay-apply-confirm "+arg), button("⬅ 返回回测", "replay-options")})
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
	defer metrics.Time(ctx, metrics.Replay)()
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
	headerMeta := fmt.Sprintf("评估 %s 至 %s · 预热从 %s\n<code>%s</code> · <code>%d/%d</code> 有效桶（<code>%.1f%%</code>） · 最长缺口 %s",
		esc(i.time(ctx, from)), esc(i.time(ctx, to)), esc(i.time(ctx, warm)), esc(q.Policy), primary.Quality.Buckets, primary.Quality.ExpectedBuckets, 100*primary.Quality.Coverage, primary.Quality.LongestGap.Round(time.Minute))
	if q.Legacy {
		headerMeta += "\n<i>已排除来源不明的旧样本。</i>"
	}
	i.analysisText = fmt.Sprintf("<code>%s</code> · <b>%s</b>\n<blockquote>%s</blockquote>\n<i>挂牌信号回放，价格变化为后续挂牌观察。</i>",
		esc(r.Slug), esc(modeLabel(r)), headerMeta)
	if primary.Evaluated == 0 {
		i.analysisText += "\n\n<i>数据不足，未取得有效挂牌。</i>"
		return
	}
	for n, result := range results {
		i.session.ReplayChoices = append(i.session.ReplayChoices, result.Options.Rule)
		card := fmt.Sprintf("评估 <code>%d</code> · 基准就绪 <code>%d</code> · <b>信号 %d</b>（<code>%.2f/天</code>）\n抑制：冷却 <code>%d</code> · 同状态 <code>%d</code>",
			result.Evaluated, result.Ready, len(result.Signals), result.DailyFrequency, result.CooldownSuppressed, result.StateSuppressed)
		if result.FirstWait != nil {
			card += fmt.Sprintf("\n首个等待 <code>%s</code> · 均值 <code>%.1f</code> · 中位数 <code>%.1f</code> · 最优 <b>%d p</b>",
				result.FirstWait.Round(time.Minute), result.Average, result.Median, result.Best)
			if result.AverageDeviation != nil {
				card += fmt.Sprintf(" · 较基准 <b>%+.1f%%</b>", 100**result.AverageDeviation)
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
					card += fmt.Sprintf("\n• %s 后挂牌 <code>%+.1f%%</code>（%d/%d）", horizon, 100*sum/float64(count), count, len(result.Signals))
				} else {
					card += fmt.Sprintf("\n• %s 后挂牌观察不足（0/%d）", horizon, len(result.Signals))
				}
			}
		}
		i.analysisText += fmt.Sprintf("\n\n<b>方案 %d</b> · <code>%s</code>\n<blockquote>%s</blockquote>", n+1, esc(replayParams(result.Options.Rule)), card)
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
		i.analysisMedia, err = chart.Render(ctx, r.Slug+" | signal replay", string(r.WatchMode()), from.In(i.location(ctx)), to, data)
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
	text := "🧪 <b>策略回测</b>\n\n⏳ <i>" + esc(notice) + "</i>"
	if notice == "" {
		text = "🧪 <b>策略回测</b> · " + i.analysisText
	}
	rows := [][]choice{{button("⚙️ 调整回测设置", "replay-options"), button("✖ 取消", "replay-cancel")}}
	if notice == "" {
		rows = append(rows, []choice{button("⚖️ 比较参数", "replay-run replay-compare"), button("🖼 图表", "replay-run replay-chart"), button("📥 信号 CSV", "replay-run replay-export")})
		if i.session.ReplayRevision > 0 {
			for n, r := range i.session.ReplayChoices {
				rows = append(rows, []choice{button(fmt.Sprintf("✅ 应用方案 %d · %s", n+1, replayParams(r)), "replay-apply "+strconv.Itoa(n))})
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
	row := []choice{button("📋 查看订单", "analysis-orders "+r.Query().Source+" 0")}
	if copy, ok := copyContact("📋 复制联系指令", i.opportunityCopy); ok {
		row = append(row, copy)
	}
	return row
}
