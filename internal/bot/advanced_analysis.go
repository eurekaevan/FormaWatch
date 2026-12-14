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
		i.analysisText = i.tr("机会分析失败。", "Opportunity analysis failed.")
		return
	}
	i.opportunityScore = &o
	label := map[string]string{"buy": i.tr("🔵 出售机会 · 最高买价", "🔵 Sell opportunity · Highest bid"), "sell": i.tr("🟢 买入机会 · 最低卖价", "🟢 Buy opportunity · Lowest ask")}[side]
	var hero string
	if i.english {
		hero = fmt.Sprintf("<b>%s</b> · <code>Score v%s</code>\n<i>%d items/trade · %s</i>", label, esc(o.Version), r.TradeUnit(), esc(i.ui(sourceLabel(r.Query().Source))))
	} else {
		hero = fmt.Sprintf("<b>%s</b> · <code>评分 v%s</code>\n<i>每笔 %d 件 · %s</i>", label, esc(o.Version), r.TradeUnit(), esc(sourceLabel(r.Query().Source)))
	}
	var scoreCard []string
	if o.Score == nil {
		scoreCard = append(scoreCard, i.tr("⚪ <b>综合评分不可用</b>（需新鲜报价与较充分的可比历史）", "⚪ <b>Score unavailable</b> (requires fresh quote and adequate comparable history)"))
	} else {
		tierIcon, tierLabel := "⚪", i.tr("价格吸引力较低", "Low attractiveness")
		switch {
		case *o.Score >= 85:
			tierIcon, tierLabel = "🔥", i.tr("价格吸引力较高", "High attractiveness")
		case *o.Score >= 70:
			tierIcon, tierLabel = "✨", i.tr("值得关注", "Notable")
		case *o.Score >= 50:
			tierIcon, tierLabel = "⚖️", i.tr("普通机会", "Moderate")
		}
		var scoreLine string
		if i.english {
			scoreLine = fmt.Sprintf("%s <b>Score %.1f/100 · %s</b> · Weight <code>%d/100</code>", tierIcon, *o.Score, tierLabel, o.EffectiveWeight)
			if o.EffectiveWeight < 100 {
				scoreLine += " · <i>Partial</i>"
			}
		} else {
			scoreLine = fmt.Sprintf("%s <b>综合 %.1f/100 · %s</b> · 有效权重 <code>%d/100</code>", tierIcon, *o.Score, tierLabel, o.EffectiveWeight)
			if o.EffectiveWeight < 100 {
				scoreLine += " · <i>部分评分</i>"
			}
		}
		scoreCard = append(scoreCard, scoreLine)
	}
	if o.Price > 0 {
		var priceLine string
		if i.english {
			priceLine = fmt.Sprintf("💰 REST confirmed <b>%d p/trade</b> · <code>%s</code> · %s", o.Price, esc(o.QuoteSource), esc(i.time(ctx, o.QuoteAt)))
			if !o.Fresh && !o.QuoteAt.IsZero() {
				priceLine += " · ⚠️ Stale"
			}
		} else {
			priceLine = fmt.Sprintf("💰 REST 确认 <b>%d p/笔</b> · <code>%s</code> · %s", o.Price, esc(o.QuoteSource), esc(i.time(ctx, o.QuoteAt)))
			if !o.Fresh && !o.QuoteAt.IsZero() {
				priceLine += " · ⚠️ 已过期"
			}
		}
		scoreCard = append(scoreCard, priceLine)
	} else {
		scoreCard = append(scoreCard, i.tr("💰 暂无可用的合格报价。", "💰 No eligible quotes available."))
	}
	if o.Advantage != nil {
		if i.english {
			scoreCard = append(scoreCard, fmt.Sprintf("📊 vs median advantage <b>%+.1f%%</b> · Percentile <code>%.1f%%</code>", 100**o.Advantage, 100**o.Percentile))
		} else {
			scoreCard = append(scoreCard, fmt.Sprintf("📊 较中位数有利方向 <b>%+.1f%%</b> · 价格分位 <code>%.1f%%</code>", 100**o.Advantage, 100**o.Percentile))
		}
	}
	scoreParts := []string{"<b>🎯 " + i.tr("评分分项", "Score breakdown") + "</b>"}
	for _, part := range o.Components {
		name := i.ui(part.Name)
		if part.Score == nil {
			if i.english {
				scoreParts = append(scoreParts, fmt.Sprintf("• %s (%d%%): <i>N/A</i>", esc(name), part.Weight))
			} else {
				scoreParts = append(scoreParts, fmt.Sprintf("• %s（%d%%）：<i>未知</i>", esc(name), part.Weight))
			}
		} else {
			if i.english {
				scoreParts = append(scoreParts, fmt.Sprintf("• %s (weight %d%%): <code>%.1f/100</code>", esc(name), part.Weight, *part.Score))
			} else {
				scoreParts = append(scoreParts, fmt.Sprintf("• %s（基础权重 %d%%）：<code>%.1f/100</code>", esc(name), part.Weight, *part.Score))
			}
		}
	}

	q, h := o.Quality, o.History
	var histCard []string
	if i.english {
		histCard = append(histCard,
			fmt.Sprintf("Quality <b>%s</b> · <code>%d</code> samples · <code>%d/%d</code> buckets (<code>%.1f%%</code>)", esc(i.ui(q.Grade.String())), q.Samples, q.Buckets, q.ExpectedBuckets, 100*q.Coverage),
			fmt.Sprintf("Window %s to %s · Span %s · Max gap %s", esc(i.time(ctx, q.From)), esc(i.time(ctx, q.To)), q.Span.Round(time.Minute), q.LongestGap.Round(time.Minute)),
			fmt.Sprintf("Latest valid %s · <code>%s</code>", esc(i.time(ctx, q.Last)), esc(q.Policy)))
	} else {
		histCard = append(histCard,
			fmt.Sprintf("数据质量 <b>%s</b> · <code>%d</code> 个有效样本 · <code>%d/%d</code> 桶（<code>%.1f%%</code>）", esc(q.Grade.String()), q.Samples, q.Buckets, q.ExpectedBuckets, 100*q.Coverage),
			fmt.Sprintf("参考窗 %s 至 %s · 跨度 %s · 最长缺口 %s", esc(i.time(ctx, q.From)), esc(i.time(ctx, q.To)), q.Span.Round(time.Minute), q.LongestGap.Round(time.Minute)),
			fmt.Sprintf("最近有效 %s · <code>%s</code>", esc(i.time(ctx, q.Last)), esc(q.Policy)))
	}
	if q.Legacy {
		histCard = append(histCard, "<i>"+i.tr("参考窗内存在已排除的来源不明旧样本。", "Legacy samples without provenance were excluded.")+"</i>")
	}
	if h.Count > 0 {
		if i.english {
			histCard = append(histCard,
				fmt.Sprintf("P10 <code>%.1f</code> · P25 <code>%.1f</code> · Median <b>%.1f</b> · P75 <code>%.1f</code> · P90 <code>%.1f</code> p", h.P10, h.P25, h.Median, h.P75, h.P90),
				fmt.Sprintf("IQR <code>%.1f</code> · MAD <code>%.1f</code> p", h.IQR, h.MAD))
		} else {
			histCard = append(histCard,
				fmt.Sprintf("P10 <code>%.1f</code> · P25 <code>%.1f</code> · 中位数 <b>%.1f</b> · P75 <code>%.1f</code> · P90 <code>%.1f</code> p", h.P10, h.P25, h.Median, h.P75, h.P90),
				fmt.Sprintf("IQR <code>%.1f</code> · MAD <code>%.1f</code> p", h.IQR, h.MAD))
		}
	}

	buy, sell := o.Depth.Buy, o.Depth.Sell
	var depthCard []string
	if i.english {
		depthCard = append(depthCard, fmt.Sprintf("Sellers <code>%d</code> · Buyers <code>%d</code> · Near-best stock/demand <code>%d/%d</code>", sell.Parties, buy.Parties, sell.NearQuantity, buy.NearQuantity))
	} else {
		depthCard = append(depthCard, fmt.Sprintf("可见卖家 <code>%d</code> · 买家 <code>%d</code> · 最优附近库存/需求 <code>%d/%d</code> 件", sell.Parties, buy.Parties, sell.NearQuantity, buy.NearQuantity))
	}
	book := sell
	if side == "buy" {
		book = buy
	}
	if book.NextPrice > 0 {
		if i.english {
			depthCard = append(depthCard, fmt.Sprintf("Next independent quote <code>%d p</code> · At best <code>%d</code>", book.NextPrice, book.AtBest))
		} else {
			depthCard = append(depthCard, fmt.Sprintf("次优独立报价 <code>%d p</code> · 同价 <code>%d</code> 单", book.NextPrice, book.AtBest))
		}
	}
	if o.Depth.Spread != nil {
		spreadLine := fmt.Sprintf(i.tr("可见价差 <code>%+d p</code>", "Visible spread <code>%+d p</code>"), *o.Depth.Spread)
		if *o.Depth.Spread < 0 {
			spreadLine += " · ⚠️ <i>" + i.tr("挂牌可能无法同时成交。", "Crossing quotes may not fill simultaneously.") + "</i>"
		}
		depthCard = append(depthCard, spreadLine)
	}

	i.analysisText = hero +
		"\n\n<blockquote>" + strings.Join(scoreCard, "\n") + "</blockquote>" +
		i.opportunityMarketReference(ctx, r, o, now) +
		"\n\n" + telegram.ExpandableQuote(strings.Join(scoreParts, "\n")) +
		"\n\n" + telegram.ExpandableQuote("<b>📈 "+i.tr("历史分布与数据质量", "History distribution & quality")+"</b>\n"+strings.Join(histCard, "\n")) +
		"\n\n" + telegram.ExpandableQuote("<b>📚 "+i.tr("盘口深度", "Order book depth")+"</b>\n"+strings.Join(depthCard, "\n")) +
		"\n\n<i>" + i.tr("评分衡量挂牌条件，交易仍需玩家自行确认。", "Score evaluates visible listings; confirm trades in game.") + "</i>"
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
	ref := "\n\n<b>🌐 " + i.tr("市场参考价", "Market reference price") + "</b>\n"
	history, ok := i.bot.Market.LastHistory(q)
	if !ok {
		return ref + "<i>" + i.tr("Warframe Market Statistics 暂不可用。", "Warframe Market Statistics temporarily unavailable.") + "</i>"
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
		return ref + "<i>" + i.tr("近 7 天无匹配的站内关单数据。", "No matching closed-order data in the last 7 days.") + "</i>"
	}
	price := statisticsMedian(closed)
	if i.english {
		ref += fmt.Sprintf("<blockquote>Warframe Market Statistics · %s\n7d closed ref price <b>%.2f p</b> · %d/%d buckets\nLatest bucket %s",
			esc(statisticsVariantTitle(variant, true)), price, len(closed), window.count, closed[len(closed)-1].At.In(i.location(ctx)).Format("01-02 15:04 MST"))
	} else {
		ref += fmt.Sprintf("<blockquote>Warframe Market Statistics · %s\n近 7 天关单参考价 <b>%.2f p</b> · %d/%d 桶\n最新关单桶 %s",
			esc(statisticsVariantLabel(variant)), price, len(closed), window.count, closed[len(closed)-1].At.In(i.location(ctx)).Format("01-02 15:04 MST"))
	}
	if time.Since(history.FetchedAt) >= market.HistoryFreshness {
		ref += i.tr(" · 缓存过期", " · Stale cache")
	} else if o.Fresh && o.Price > 0 && len(closed) >= window.minimum() && r.TradeUnit() == 1 && r.Charges == nil &&
		(r.Rank != nil || variant.Rank == -1) && (r.AmberStars != nil || variant.AmberStars == -1) &&
		(r.CyanStars != nil || variant.CyanStars == -1) && r.Subtype == variant.Subtype {
		if i.english {
			ref += fmt.Sprintf("\nLive quote vs closed ref <b>%+.1f%%</b>", 100*(float64(o.Price)/price-1))
		} else {
			ref += fmt.Sprintf("\n当前挂牌较关单参考价 <b>%+.1f%%</b>", 100*(float64(o.Price)/price-1))
		}
	}
	return ref + "\n<i>" + i.tr("以各桶中位价的中位数为参考，独立于机会评分。", "Median of bucket medians; independent of the opportunity score.") + "</i></blockquote>"
}

func (i *interaction) replayPeriods() []string {
	days := i.bot.Config.Database.RetentionDays
	periods := []string{"7d"}
	if days > 7 {
		periods = append(periods, "30d")
	}
	if days > 30 {
		periods = append(periods, "90d")
	}
	return periods
}

func (i *interaction) defaultReplayPeriod() string {
	if i.bot.Config.Database.RetentionDays <= 7 {
		return "7d"
	}
	return "30d"
}

func (i *interaction) replayEditHelp(r domain.Rule) string {
	if i.english {
		switch r.WatchMode() {
		case domain.Threshold:
			return "Fields (key=value): target (1–900000), side (sell/buy), cooldown (e.g. 30m), min_bucket_coverage (0–100)."
		case domain.RollingLow:
			return "Fields (key=value): window_days, min_samples, coverage_percent, cooldown (e.g. 30m), min_bucket_coverage (0–100)."
		case domain.SmartLow:
			return "Fields (key=value): window_days, min_samples, coverage_hours, discount_percent, percentile, min_change, cooldown (e.g. 30m), min_bucket_coverage (0–100)."
		case domain.NewHigh:
			return "Fields (key=value): cooldown (e.g. 30m), min_bucket_coverage (0–100)."
		default:
			return "Fields (key=value): min_bucket_coverage (0–100; new_low ignores cooldown)."
		}
	}
	switch r.WatchMode() {
	case domain.Threshold:
		return "可用参数（字段=值）：target（1–900000）、side（sell/buy）、cooldown（如 30m）、min_bucket_coverage（0–100）。"
	case domain.RollingLow:
		return "可用参数（字段=值）：window_days、min_samples、coverage_percent、cooldown（如 30m）、min_bucket_coverage（0–100）。"
	case domain.SmartLow:
		return "可用参数（字段=值）：window_days、min_samples、coverage_hours、discount_percent、percentile、min_change、cooldown（如 30m）、min_bucket_coverage（0–100）。"
	case domain.NewHigh:
		return "可用参数（字段=值）：cooldown（如 30m）、min_bucket_coverage（0–100）。"
	default:
		return "可用参数（字段=值）：min_bucket_coverage（0–100，历史新低忽略冷却）。"
	}
}

func (i *interaction) replayMenu() error {
	r := i.session.Replay
	policy := i.tr("仅周期", "Scheduled only")
	if i.session.ReplayManual {
		policy = i.tr("周期与手动", "Scheduled + manual")
	}
	var meta, text string
	if i.english {
		meta = fmt.Sprintf("Mode <b>%s</b> · %s · Period <code>%s</code>\nParams: %s", esc(i.ui(modeLabel(r))), i.ui(sideLabel(r.Side)), esc(i.session.ReplayPeriod), esc(i.replayParamsText(r)))
		if i.session.ReplayCoverage > 0 {
			meta += fmt.Sprintf("\nMin bucket coverage <code>%.0f%%</code>", 100*i.session.ReplayCoverage)
		}
		meta += "\nSample policy <code>" + policy + "</code>"
		text = fmt.Sprintf("🧪 <b>Backtest</b> · <code>%s</code>\n<blockquote>%s</blockquote>\n\n<i>Replays last valid best listing price per completed UTC 30m bucket.</i>", esc(r.Slug), meta)
	} else {
		meta = fmt.Sprintf("模式 <b>%s</b> · %s · 周期 <code>%s</code>\n参数：%s", esc(modeLabel(r)), sideLabel(r.Side), esc(i.session.ReplayPeriod), esc(i.replayParamsText(r)))
		if i.session.ReplayCoverage > 0 {
			meta += fmt.Sprintf("\n最低桶覆盖 <code>%.0f%%</code>", 100*i.session.ReplayCoverage)
		}
		meta += "\n样本政策 <code>" + policy + "</code>"
		text = fmt.Sprintf("🧪 <b>策略回测</b> · <code>%s</code>\n<blockquote>%s</blockquote>\n\n<i>回放已结束的 UTC 半小时桶的末次有效最优挂牌价。</i>", esc(r.Slug), meta)
	}
	mode := r.WatchMode()
	rows := [][]choice{
		{button(markSelected(mode == domain.Threshold, "固定阈值"), "replay-mode threshold"),
			button(markSelected(mode == domain.NewLow, "历史新低"), "replay-mode new_low"),
			button(markSelected(mode == domain.NewHigh, "历史新高"), "replay-mode new_high")},
		{button(markSelected(mode == domain.RollingLow, "滚动低价"), "replay-mode rolling_low"),
			button(markSelected(mode == domain.SmartLow, "智能低价"), "replay-mode smart_low")},
	}
	if mode == domain.Threshold {
		rows = append(rows, []choice{
			button(markSelected(r.Side != "buy", "🟢 卖单"), "replay-side sell"),
			button(markSelected(r.Side == "buy", "🔵 买单"), "replay-side buy"),
		})
	}
	var periodRow []choice
	periodLabels := map[string]string{"7d": "7 天", "30d": "30 天", "90d": "90 天"}
	for _, p := range i.replayPeriods() {
		periodRow = append(periodRow, button(markSelected(i.session.ReplayPeriod == p, periodLabels[p]), "replay-period "+p))
	}
	rows = append(rows, periodRow,
		[]choice{button("⚙️ 参数设置", "replay-edit"), button("🔀 切换样本政策", "replay-source")},
		[]choice{button("▶ 开始回测", "replay-run replay"), button("⚖️ 比较参数", "replay-run replay-compare")},
		i.replayBack())
	return i.view(text, "replay-menu", rows...)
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
	mode := r.WatchMode()
	coverage := i.session.ReplayCoverage
	var params []string
	for _, field := range fields {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			return i.say(i.tr("请使用 字段=值 格式输入回测参数。", "Use key=value format for backtest parameters."))
		}
		if !slices.Contains(allowed, key) {
			return i.say(fmt.Sprintf(i.tr("回测不支持参数 %s。", "Unsupported backtest parameter: %s."), key))
		}
		if key == "target" && mode != domain.Threshold {
			return i.say(i.tr("仅固定阈值模式支持 target 参数。", "target only applies to threshold mode."))
		}
		if key == "min_bucket_coverage" {
			n, ok := parseInt(value)
			if !ok || n < 0 || n > 100 {
				return i.say(i.tr("桶覆盖率须为 0–100 的整数百分比。", "min_bucket_coverage must be an integer 0–100."))
			}
			coverage = float64(n) / 100
		} else {
			params = append(params, field)
		}
	}
	if len(params) > 0 {
		if err := applyFields(&r, params); err != nil {
			return i.say(i.formatRuleError(err))
		}
	}
	if err := r.SignalSettings().Validate(mode, i.bot.Config.Database.RetentionDays); err != nil {
		return i.say(i.formatRuleError(err))
	}
	switch {
	case r.Side != "buy" && r.Side != "sell":
		return i.say(i.tr("方向（side）须为 buy 或 sell。", "side must be buy or sell."))
	case r.Cooldown < 0 || r.Cooldown > 365*24*time.Hour:
		return i.say(i.tr("回测冷却（cooldown）须在 0s–365d 之间。", "Backtest cooldown must be between 0s and 365d."))
	case mode == domain.Threshold && (r.Target < 1 || r.Target > 900000):
		return i.say(i.tr("目标价（target）须为 1–900000 的整数。", "target must be an integer 1–900000."))
	case mode == domain.NewHigh && r.Side != "buy":
		return i.say(i.tr("历史新高仅支持买单（side=buy）。", "new_high requires side=buy."))
	case (mode == domain.NewLow || mode == domain.RollingLow || mode == domain.SmartLow) && r.Side != "sell":
		return i.say(i.tr("该模式仅支持卖单（side=sell）。", "This mode requires side=sell."))
	}
	i.session.Replay, i.session.ReplayCoverage = r, coverage
	return i.replayMenu()
}

func (i *interaction) replayAction(ctx context.Context, kind, arg string) error {
	switch kind {
	case "replay-menu":
		i.session.Replay = i.analysisRule()
		i.session.ReplayRevision = 0
		i.session.ReplayPeriod = i.defaultReplayPeriod()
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
		if r.Mode == domain.Threshold {
			r.PerTrade = 0
			if r.Target == 0 {
				r.Target = 1
			}
		} else {
			r.Target = 0
			r.Source = "all"
			if r.Mode == domain.NewHigh {
				r.Side = "buy"
			} else {
				r.Side = "sell"
			}
			if !r.Mode.Intelligent() {
				r.PerTrade = 0
			}
			if r.Mode == domain.SmartLow {
				if p, err := i.preferences(ctx); err == nil {
					r.Signal.Discount = p.SmartDiscount
				}
			}
		}
	case "replay-side":
		if i.session.Replay.WatchMode() == domain.Threshold && (arg == "buy" || arg == "sell") {
			i.session.Replay.Side = arg
		}
	case "replay-period":
		if slices.Contains(i.replayPeriods(), arg) {
			i.session.ReplayPeriod = arg
		}
	case "replay-source":
		i.session.ReplayManual = !i.session.ReplayManual
	case "replay-edit":
		r := i.session.Replay
		var current string
		if i.english {
			current = fmt.Sprintf("Mode <b>%s</b> · %s", esc(i.ui(modeLabel(r))), esc(i.replayParamsText(r)))
			if i.session.ReplayCoverage > 0 {
				current += fmt.Sprintf(" · Min bucket coverage %.0f%%", 100*i.session.ReplayCoverage)
			}
		} else {
			current = fmt.Sprintf("当前模式 <b>%s</b> · %s", esc(modeLabel(r)), esc(i.replayParamsText(r)))
			if i.session.ReplayCoverage > 0 {
				current += fmt.Sprintf(" · 最低桶覆盖 %.0f%%", 100*i.session.ReplayCoverage)
			}
		}
		return i.view("✏️ <b>"+i.tr("回测参数设置", "Backtest parameters")+"</b>\n<blockquote>"+current+"\n"+esc(i.replayEditHelp(r))+"</blockquote>", "replay-edit", []choice{button("⬅ 返回回测", "replay-options")})
	case "replay-run":
		if i.session.Replay.Slug == "" || analysisPeriods[i.session.ReplayPeriod] == 0 {
			return i.say(i.tr("回测选项已失效。", "Backtest session expired."))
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
			return i.say(i.tr("应用选项已失效。", "Apply option expired."))
		}
		picked := i.session.ReplayChoices[n]
		rule, err := i.rule(ctx, picked.ID)
		if err != nil {
			return err
		}
		if rule.ID == "" || rule.Revision != i.session.ReplayRevision || rule.WatchMode() != picked.WatchMode() || !rule.ComparableTo(picked) {
			return i.say(i.tr("监控已变更或与此回测参数不同。", "Watch changed or no longer matches this backtest."))
		}
		if kind == "replay-apply" {
			var prompt string
			if i.english {
				prompt = "⚠️ <b>Apply parameters to watch?</b>\n<blockquote><b>Current:</b> " + esc(i.replayParamsText(rule)) + "\n<b>Proposed:</b> " + esc(i.replayParamsText(picked)) + "</blockquote>"
			} else {
				prompt = "⚠️ <b>确认修改监控参数？</b>\n<blockquote><b>当前</b>：" + esc(i.replayParamsText(rule)) + "\n<b>拟应用</b>：" + esc(i.replayParamsText(picked)) + "</blockquote>"
			}
			return i.view(prompt, "replay-apply",
				[]choice{button("✅ 确认应用", "replay-apply-confirm "+arg), button("⬅ 返回回测", "replay-options")})
		}
		if i.session.Step != "replay-apply" {
			return i.say(i.tr("请先确认监控参数变更。", "Please confirm the parameter change first."))
		}
		rule.Target, rule.Signal, rule.Cooldown = picked.Target, picked.Signal, picked.Cooldown
		if err = i.bot.Config.ValidateRule(rule); err != nil {
			return i.say(i.formatRuleError(err))
		}
		i.change = &storage.RuleChange{Rule: rule}
		updated := rule
		updated.Revision++
		return i.detailWithNotice(ctx, updated, "✅ <b>"+i.tr("已应用回测参数。", "Backtest parameters applied.")+"</b>")
	}
	return i.replayMenu()
}

func (i *interaction) replayParamsText(r domain.Rule) string {
	return replayParamsLocalized(r, i.english)
}

func replayParams(r domain.Rule) string {
	return replayParamsLocalized(r, false)
}

func replayParamsLocalized(r domain.Rule, english bool) string {
	p := r.SignalSettings()
	if english {
		text := "Cooldown " + r.Cooldown.String()
		switch r.WatchMode() {
		case domain.Threshold:
			return fmt.Sprintf("Target %d p · %s", r.Target, text)
		case domain.RollingLow:
			return fmt.Sprintf("Window %dd · %d samples · %d%% span · %s", p.Days, p.MinSamples, p.CoveragePercent, text)
		case domain.SmartLow:
			return fmt.Sprintf("Discount %d%% · P%d · %dd · %d buckets / %dh · Min drop %d p · %s", p.Discount, p.Percentile, p.Days, p.MinSamples, p.CoverageHours, p.MinChange, text)
		default:
			return text
		}
	}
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
		i.analysisText = i.tr("配置未保留有效历史。", "No retained history available.")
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
		i.analysisText = i.tr("读取回测历史失败。", "Failed to load backtest history.")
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
		i.analysisText = i.tr("回放失败或超时，请检查参数及时间范围。", "Backtest failed or timed out. Check parameters and range.")
		return
	}
	primary := results[0]
	var headerMeta string
	if i.english {
		headerMeta = fmt.Sprintf("Evaluated %s to %s · Warmup from %s\n<code>%s</code> · <code>%d/%d</code> valid buckets (<code>%.1f%%</code>) · Max gap %s",
			esc(i.time(ctx, from)), esc(i.time(ctx, to)), esc(i.time(ctx, warm)), esc(q.Policy), primary.Quality.Buckets, primary.Quality.ExpectedBuckets, 100*primary.Quality.Coverage, primary.Quality.LongestGap.Round(time.Minute))
		if q.Legacy {
			headerMeta += "\n<i>Legacy samples without provenance were excluded.</i>"
		}
		i.analysisText = fmt.Sprintf("<code>%s</code> · <b>%s</b>\n<blockquote>%s</blockquote>\n<i>Listing signal replay; price changes reflect subsequent observed listings.</i>",
			esc(r.Slug), esc(i.ui(modeLabel(r))), headerMeta)
	} else {
		headerMeta = fmt.Sprintf("评估 %s 至 %s · 预热从 %s\n<code>%s</code> · <code>%d/%d</code> 有效桶（<code>%.1f%%</code>） · 最长缺口 %s",
			esc(i.time(ctx, from)), esc(i.time(ctx, to)), esc(i.time(ctx, warm)), esc(q.Policy), primary.Quality.Buckets, primary.Quality.ExpectedBuckets, 100*primary.Quality.Coverage, primary.Quality.LongestGap.Round(time.Minute))
		if q.Legacy {
			headerMeta += "\n<i>已排除来源不明的旧样本。</i>"
		}
		i.analysisText = fmt.Sprintf("<code>%s</code> · <b>%s</b>\n<blockquote>%s</blockquote>\n<i>挂牌信号回放，价格变化为后续挂牌观察。</i>",
			esc(r.Slug), esc(modeLabel(r)), headerMeta)
	}
	if primary.Evaluated == 0 {
		i.analysisText += "\n\n<i>" + i.tr("数据不足，未取得有效挂牌。", "Insufficient data; no valid listings observed.") + "</i>"
		return
	}
	for n, result := range results {
		i.session.ReplayChoices = append(i.session.ReplayChoices, result.Options.Rule)
		var card string
		if i.english {
			card = fmt.Sprintf("Evaluated <code>%d</code> · Ready <code>%d</code> · <b>Signals %d</b> (<code>%.2f/d</code>)\nSuppressed: cooldown <code>%d</code> · same state <code>%d</code>",
				result.Evaluated, result.Ready, len(result.Signals), result.DailyFrequency, result.CooldownSuppressed, result.StateSuppressed)
		} else {
			card = fmt.Sprintf("评估 <code>%d</code> · 基准就绪 <code>%d</code> · <b>信号 %d</b>（<code>%.2f/天</code>）\n抑制：冷却 <code>%d</code> · 同状态 <code>%d</code>",
				result.Evaluated, result.Ready, len(result.Signals), result.DailyFrequency, result.CooldownSuppressed, result.StateSuppressed)
		}
		if result.FirstWait != nil {
			if i.english {
				card += fmt.Sprintf("\nFirst wait <code>%s</code> · Avg <code>%.1f</code> · Median <code>%.1f</code> · Best <b>%d p</b>",
					result.FirstWait.Round(time.Minute), result.Average, result.Median, result.Best)
				if result.AverageDeviation != nil {
					card += fmt.Sprintf(" · vs baseline <b>%+.1f%%</b>", 100**result.AverageDeviation)
				}
			} else {
				card += fmt.Sprintf("\n首个等待 <code>%s</code> · 均值 <code>%.1f</code> · 中位数 <code>%.1f</code> · 最优 <b>%d p</b>",
					result.FirstWait.Round(time.Minute), result.Average, result.Median, result.Best)
				if result.AverageDeviation != nil {
					card += fmt.Sprintf(" · 较基准 <b>%+.1f%%</b>", 100**result.AverageDeviation)
				}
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
					if i.english {
						card += fmt.Sprintf("\n• After %s <code>%+.1f%%</code> (%d/%d)", horizon, 100*sum/float64(count), count, len(result.Signals))
					} else {
						card += fmt.Sprintf("\n• %s 后挂牌 <code>%+.1f%%</code>（%d/%d）", horizon, 100*sum/float64(count), count, len(result.Signals))
					}
				} else {
					if i.english {
						card += fmt.Sprintf("\n• After %s insufficient observations (0/%d)", horizon, len(result.Signals))
					} else {
						card += fmt.Sprintf("\n• %s 后挂牌观察不足（0/%d）", horizon, len(result.Signals))
					}
				}
			}
		}
		if i.english {
			i.analysisText += fmt.Sprintf("\n\n<b>Option %d</b> · <code>%s</code>\n<blockquote>%s</blockquote>", n+1, esc(i.replayParamsText(result.Options.Rule)), card)
		} else {
			i.analysisText += fmt.Sprintf("\n\n<b>方案 %d</b> · <code>%s</code>\n<blockquote>%s</blockquote>", n+1, esc(i.replayParamsText(result.Options.Rule)), card)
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
		i.analysisMedia, err = chart.Render(ctx, r.Slug+" | signal replay", string(r.WatchMode()), from.In(i.location(ctx)), to, data)
		if err != nil {
			i.bot.Log.Warn("replay_chart_failed", "error", err)
			i.analysisText += "\n" + i.tr("图表生成失败。", "Failed to render chart.")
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
	text := "🧪 <b>" + i.ui("策略回测") + "</b>\n\n⏳ <i>" + esc(i.ui(notice)) + "</i>"
	if notice == "" {
		text = "🧪 <b>" + i.ui("策略回测") + "</b> · " + i.analysisText
	}
	rows := [][]choice{{button("⚙️ 调整回测设置", "replay-options"), button("✖ 取消", "replay-cancel")}}
	if notice == "" {
		rows = append(rows, []choice{button("⚖️ 比较参数", "replay-run replay-compare"), button("🖼 图表", "replay-run replay-chart"), button("📥 信号 CSV", "replay-run replay-export")})
		if i.session.ReplayRevision > 0 && i.session.Replay.WatchMode() == i.session.Item.WatchMode() && i.session.Item.ComparableTo(i.session.Replay) {
			for n, r := range i.session.ReplayChoices {
				applyLabel := fmt.Sprintf("✅ 应用方案 %d · %s", n+1, i.replayParamsText(r))
				if i.english {
					applyLabel = fmt.Sprintf("✅ Apply #%d · %s", n+1, i.replayParamsText(r))
				}
				rows = append(rows, []choice{button(applyLabel, "replay-apply "+strconv.Itoa(n))})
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
