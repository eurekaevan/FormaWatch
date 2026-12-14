package bot

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
	"time"

	"formawatch/internal/chart"
	"formawatch/internal/domain"
	"formawatch/internal/metrics"
	"formawatch/internal/storage"
)

func (i *interaction) analysisRule() domain.Rule {
	r := i.session.Item
	if i.session.AnalysisUnit > 0 {
		r.PerTrade = i.session.AnalysisUnit
	}
	if i.session.AnalysisSource != "" {
		r.Source = i.session.AnalysisSource
	}
	return r
}

var analysisPeriods = map[string]time.Duration{
	"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour,
}

func (i *interaction) analysisMenu(ctx context.Context) error {
	r := i.analysisRule()
	meta := fmt.Sprintf("%s · 每笔 <code>%d</code> 件", esc(i.filterLabel(r)), r.TradeUnit())
	if a := i.attributes(r); a != "" {
		meta = "<code>" + esc(a) + "</code>\n" + meta
	}
	if i.english {
		meta = fmt.Sprintf("%s · <code>%d</code> items per trade", esc(i.filterLabel(r)), r.TradeUnit())
		if a := i.attributes(r); a != "" {
			meta = "<code>" + esc(a) + "</code>\n" + meta
		}
	}
	text := "📊 <b>" + i.ui("市场分析") + "</b> · <code>" + esc(r.Slug) + "</code>\n<blockquote>" + meta + "</blockquote>"
	rows := [][]choice{
		{button("🌐 市场历史与趋势", "analysis market-history 90d"), button("🖼 市场价格图表", "analysis market-chart 30d")},
		{button("📚 市场深度", "analysis depth"), button("📥 导出市场汇总", "analysis market-export 30d")},
		{button("📜 本地历史行情", "analysis history 7d"), button("📥 导出采样", "analysis export 7d"), button("🧪 策略回测", "replay-menu")},
		{button("🟢 买入机会", "analysis opportunity sell"), button("🔵 出售机会", "analysis opportunity buy")},
	}
	if !r.HasExtraVariant() && r.Status != "offline" && r.WatchMode() != domain.NewLow {
		rows = append(rows, []choice{button(markSelected(r.Source == "all", "完整可见订单系列"), "analysis-source all"),
			button(markSelected(r.Source == "top", "Top 样本系列"), "analysis-source top")})
	}
	item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
	if err != nil {
		return err
	}
	if item.BulkTradable != nil && *item.BulkTradable {
		var units []choice
		for unit := 1; unit <= 6; unit++ {
			unitLabel := fmt.Sprintf("%d 件/笔", unit)
			if i.english {
				unitLabel = fmt.Sprintf("%d/trade", unit)
			}
			units = append(units, button(markSelected(r.TradeUnit() == unit, unitLabel), fmt.Sprintf("analysis-unit %d", unit)))
		}
		rows = append(rows, units)
	}
	return i.view(text, "analysis-menu", append(rows, []choice{button("⬅ 返回商品", "item")})...)
}

func (i *interaction) analysisPage(ctx context.Context, kind, period, notice string) error {
	switch kind {
	case "history", "trend", "chart", "export":
		if analysisPeriods[period] == 0 {
			return i.say(i.tr("请选择 24h、7d、30d 或 90d。", "Choose 24h, 7d, 30d, or 90d."))
		}
	case "depth":
	case "market-history", "market-chart", "market-export":
		if statisticsPeriod(period).count == 0 {
			return i.say(i.tr("请选择 24h、48h、7d、30d 或 90d。", "Choose 24h, 48h, 7d, 30d, or 90d."))
		}
	case "opportunity":
		if period != "buy" && period != "sell" {
			return i.say(i.tr("请选择买入或出售机会。", "Choose buy or sell opportunity."))
		}
	default:
		return i.say(i.tr("请选择市场分析项目。", "Choose an analysis option."))
	}
	i.analysisKind, i.analysisPeriod = kind, period
	if i.bot.quotes == nil {
		i.loadAnalysis(ctx)
		if notice == "" {
			i.sendAnalysisMedia(ctx)
		}
		return i.renderAnalysis(ctx, notice)
	}
	return i.renderAnalysis(ctx, "正在准备市场分析…")
}

func (i *interaction) loadAnalysis(ctx context.Context) {
	timeout := 12 * time.Second
	if i.analysisKind == "screen-refresh" {
		timeout = 35 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer func() {
		if ctx.Err() == context.DeadlineExceeded {
			metrics.Inc(ctx, metrics.JobTimedOut)
		}
		cancel()
	}()
	if i.analysisKind == "digest" {
		i.loadDigest(ctx)
		return
	}
	if strings.HasPrefix(i.analysisKind, "screen-") {
		i.loadScreener(ctx)
		return
	}
	if i.analysisKind == "ledger-view" {
		i.loadLedgerPage(ctx)
		return
	}
	if i.analysisKind == "ledger-export" {
		i.loadLedgerExport(ctx)
		return
	}
	r := i.analysisRule()
	if strings.HasPrefix(i.analysisKind, "market-") {
		i.loadMarketHistory(ctx, r)
		return
	}
	if strings.HasPrefix(i.analysisKind, "replay") {
		i.loadReplay(ctx)
		return
	}
	if i.analysisKind == "opportunity" {
		i.loadOpportunity(ctx, r)
		return
	}
	if i.analysisKind == "depth" {
		r.Mode, r.Source = domain.Threshold, "all"
		sample, err := i.bot.Market.QuoteSnapshot(ctx, r.Query(), false)
		if err != nil {
			i.bot.marketError(ctx, err)
			i.analysisText = i.tr("市场暂不可用，未取得订单深度。", "Market unavailable; order depth could not be loaded.")
			return
		}
		i.recordPriceSample(ctx, r, sample)
		if i.english {
			i.analysisText = fmt.Sprintf("<i>All visible orders · Collected %s", esc(i.time(ctx, sample.At)))
			if sample.Cached {
				i.analysisText += " · Cached"
			}
		} else {
			i.analysisText = fmt.Sprintf("<i>全量查询的可见订单 · 采集 %s", esc(i.time(ctx, sample.At)))
			if sample.Cached {
				i.analysisText += " · 缓存"
			}
		}
		i.analysisText += "</i>\n\n" + depthTextLocalized(r, sample.Orders, i.english)
		return
	}
	span := min(analysisPeriods[i.analysisPeriod], time.Duration(i.bot.Config.Database.RetentionDays)*24*time.Hour)
	from, to := i.now.Add(-span), i.now
	if i.analysisKind == "export" {
		if !i.exportFrom.IsZero() {
			from, to = i.exportFrom, i.exportTo
			if cutoff := i.now.AddDate(0, 0, -i.bot.Config.Database.RetentionDays); cutoff.After(from) {
				from = cutoff
			}
		}
		i.exportFrom = from
		if !from.Before(to) {
			i.analysisText = i.tr("该导出范围已超过保留期。", "Export range is outside the retention window.")
			return
		}
		if err := i.prepareSampleExport(ctx, r, from, to); err != nil {
			i.bot.Log.Warn("market_export_failed", "error", err)
			i.analysisText = i.tr("市场采样导出失败，请缩短时间范围后重试。", "Failed to export samples. Try a shorter time range.")
		}
		return
	}
	buy, err := i.bot.Store.ReadSeries(ctx, r.SeriesKey("buy"), from, to)
	if err == nil {
		var sell storage.SeriesHistory
		sell, err = i.bot.Store.ReadSeries(ctx, r.SeriesKey("sell"), from, to)
		if err == nil {
			if i.english {
				i.analysisText = fmt.Sprintf("<i>Window %s (within retention) · %d items/trade</i>\n\n", span, r.TradeUnit())
			} else {
				i.analysisText = fmt.Sprintf("<i>保留期内查询 %s · 每笔 %d 件</i>\n\n", span, r.TradeUnit())
			}
			switch i.analysisKind {
			case "history":
				i.analysisText += i.describeSeries(ctx, buy, "买单", span) + "\n\n" + i.describeSeries(ctx, sell, "卖单", span)
				i.analysisText += "\n\n<i>" + i.tr("均值、分位数与波动按 UTC 半小时末次有效挂牌价等权计算。", "Mean, quantiles, and spread use equal-weighted last valid prices per UTC 30m bucket.") + "</i>"
			case "trend":
				split := from.Add(span / 2)
				i.analysisText += i.describeTrend(ctx, buy, "买单", split) + "\n\n" + i.describeTrend(ctx, sell, "卖单", split)
				i.analysisText += "\n\n<i>" + i.tr("对比窗口前后各一半的代表价中位数。", "Compares representative medians between the first and second half of the window.") + "</i>"
			case "chart":
				if buy.Samples+sell.Samples > 0 {
					if i.english {
						i.analysisText += fmt.Sprintf("<blockquote>Latest valid sample · Bid %s · Ask %s</blockquote>\n",
							esc(i.time(ctx, buy.Last)), esc(i.time(ctx, sell.Last)))
					} else {
						i.analysisText += fmt.Sprintf("<blockquote>最近有效采样 · 买单 %s · 卖单 %s</blockquote>\n",
							esc(i.time(ctx, buy.Last)), esc(i.time(ctx, sell.Last)))
					}
				}
				err = i.prepareAnalysisMedia(ctx, from, to, buy, sell)
			}
		}
	}
	if err != nil {
		i.bot.Log.Warn("market_analysis_failed", "kind", i.analysisKind, "error", err)
		i.analysisText = i.tr("市场分析生成失败，请缩短时间范围后重试。", "Failed to generate analysis. Try a shorter time range.")
	}
}

func (i *interaction) describeTrend(ctx context.Context, h storage.SeriesHistory, side string, split time.Time) string {
	icon := "🔴"
	if side == "买单" {
		icon = "🟢"
	}
	sideTitle := i.ui(side)
	var earlier, later []domain.PricePoint
	for _, p := range h.Points {
		if p.At.Before(split) {
			earlier = append(earlier, p)
		} else {
			later = append(later, p)
		}
	}
	if len(earlier) < 2 || len(later) < 2 {
		if i.english {
			return fmt.Sprintf("%s <b>%s</b>\n<blockquote>Earlier <code>%d</code> buckets · Later <code>%d</code> buckets · Insufficient data\nLatest sample %s</blockquote>",
				icon, sideTitle, len(earlier), len(later), esc(i.time(ctx, h.Last)))
		}
		return fmt.Sprintf("%s <b>%s</b>\n<blockquote>前段 <code>%d</code> 桶 · 后段 <code>%d</code> 桶 · 数据不足\n最近有效采样 %s</blockquote>",
			icon, sideTitle, len(earlier), len(later), esc(i.time(ctx, h.Last)))
	}
	first, last := domain.SummarizePrices(earlier), domain.SummarizePrices(later)
	pct := ""
	if first.Median > 0 {
		if i.english {
			pct = fmt.Sprintf(" (<b>%+.1f%%</b>)", 100*(last.Median-first.Median)/first.Median)
		} else {
			pct = fmt.Sprintf("（<b>%+.1f%%</b>）", 100*(last.Median-first.Median)/first.Median)
		}
	}
	if i.english {
		return fmt.Sprintf("%s <b>%s</b>\n<blockquote>Median <code>%.2f → %.2f p</code>%s\nEarlier <code>%d</code> · Later <code>%d</code> buckets · Latest <b>%d p</b>\nSampled %s</blockquote>",
			icon, sideTitle, first.Median, last.Median, pct, first.Count, last.Count, last.Last.Price, esc(i.time(ctx, last.Last.At)))
	}
	return fmt.Sprintf("%s <b>%s</b>\n<blockquote>中位数 <code>%.2f → %.2f p</code>%s\n前段 <code>%d</code> 桶 · 后段 <code>%d</code> 桶 · 最近 <b>%d p</b>\n采样 %s</blockquote>",
		icon, sideTitle, first.Median, last.Median, pct, first.Count, last.Count, last.Last.Price, esc(i.time(ctx, last.Last.At)))
}

func (i *interaction) describeSeries(ctx context.Context, h storage.SeriesHistory, side string, span time.Duration) string {
	icon := "🔴"
	if side == "买单" {
		icon = "🟢"
	}
	sideTitle := i.ui(side)
	if h.Observations == 0 {
		return icon + " <b>" + sideTitle + "</b>\n<blockquote><i>" + i.tr("尚未采样", "No samples yet") + "</i></blockquote>"
	}
	if h.Samples == 0 {
		if i.english {
			return fmt.Sprintf("%s <b>%s</b>\n<blockquote>%d successful polls, no eligible listings</blockquote>", icon, sideTitle, h.Observations)
		}
		return fmt.Sprintf("%s <b>%s</b>\n<blockquote>%d 次成功采集，均无合格订单</blockquote>", icon, sideTitle, h.Observations)
	}
	d := domain.SummarizePrices(h.Points)
	coverage := 0.0
	if span > 0 {
		coverage = 100 * float64(h.Last.Sub(h.First)) / float64(span)
	}
	var body string
	if i.english {
		body = fmt.Sprintf("Valid <code>%d/%d</code> · <code>%d</code> buckets\n<b>Min %d p</b> · <b>Max %d p</b> · Latest <code>%d p</code>\nSpan %s to %s (<code>%.1f%%</code>)",
			h.Samples, h.Observations, d.Count, h.Min, h.Max, d.Last.Price, esc(i.time(ctx, h.First)), esc(i.time(ctx, h.Last)), coverage)
	} else {
		body = fmt.Sprintf("有效 <code>%d/%d</code> 次 · <code>%d</code> 个时间桶\n<b>实测最低 %d p</b> · <b>最高 %d p</b> · 最近 <code>%d p</code>\n覆盖 %s 至 %s（<code>%.1f%%</code> 时间跨度）",
			h.Samples, h.Observations, d.Count, h.Min, h.Max, d.Last.Price, esc(i.time(ctx, h.First)), esc(i.time(ctx, h.Last)), coverage)
	}
	if h.Samples > 1 {
		if h.FirstPrice > 0 {
			if i.english {
				body += fmt.Sprintf("\nFirst-to-last <code>%+d p (%+.1f%%)</code>", d.Last.Price-h.FirstPrice, 100*float64(d.Last.Price-h.FirstPrice)/float64(h.FirstPrice))
			} else {
				body += fmt.Sprintf("\n首末变化 <code>%+d p（%+.1f%%）</code>", d.Last.Price-h.FirstPrice, 100*float64(d.Last.Price-h.FirstPrice)/float64(h.FirstPrice))
			}
		} else {
			if i.english {
				body += fmt.Sprintf("\nFirst-to-last <code>%+d p</code>", d.Last.Price-h.FirstPrice)
			} else {
				body += fmt.Sprintf("\n首末变化 <code>%+d p</code>", d.Last.Price-h.FirstPrice)
			}
		}
	}
	if d.Count < 2 {
		return icon + " <b>" + sideTitle + "</b>\n<blockquote>" + body + "\n<i>" + i.tr("数据不足，等待更多时段的采样。", "Insufficient data; waiting for more buckets.") + "</i></blockquote>"
	}
	vsMedian := "—"
	if d.Median > 0 {
		vsMedian = fmt.Sprintf("%+.1f%%", 100*(float64(d.Last.Price)-d.Median)/d.Median)
	}
	if i.english {
		body += fmt.Sprintf("\nMean <code>%.2f</code> · Median <code>%.2f</code> · vs median <b>%s</b>\nP10 <code>%.2f</code> · P25 <code>%.2f</code> · P75 <code>%.2f</code> · P90 <code>%.2f</code>\nIQR <code>%.2f</code> · MAD <code>%.2f</code> · StdDev <code>%.2f</code> (p)",
			d.Mean, d.Median, vsMedian, d.P10, d.P25, d.P75, d.P90, d.IQR, d.MAD, d.StdDev)
	} else {
		body += fmt.Sprintf("\n均值 <code>%.2f</code> · 中位数 <code>%.2f</code> · 最新较中位数 <b>%s</b>\nP10 <code>%.2f</code> · P25 <code>%.2f</code> · P75 <code>%.2f</code> · P90 <code>%.2f</code>\nIQR <code>%.2f</code> · MAD <code>%.2f</code> · 标准差 <code>%.2f</code>（p）",
			d.Mean, d.Median, vsMedian, d.P10, d.P25, d.P75, d.P90, d.IQR, d.MAD, d.StdDev)
	}
	if d.Count < 30 || coverage < 25 {
		body += "\n<i>" + i.tr("数据覆盖有限，统计只反映已采样时段。", "Limited coverage; stats reflect sampled periods only.") + "</i>"
	}
	return icon + " <b>" + sideTitle + "</b>\n<blockquote>" + body + "</blockquote>"
}

func (i *interaction) prepareAnalysisMedia(ctx context.Context, from, to time.Time, buy, sell storage.SeriesHistory) error {
	defer metrics.Time(ctx, metrics.Chart)()
	if len(buy.Points)+len(sell.Points) == 0 {
		i.analysisText += i.tr("当前交易属性、来源和筛选条件下暂无有效挂牌采样。", "No valid listing samples for this variant, source, and filter.")
		return nil
	}
	r := i.analysisRule()
	events, err := i.bot.Store.PriceEventPoints(ctx, r.SeriesKey("buy"), from, to)
	if err != nil {
		return err
	}
	sellEvents, err := i.bot.Store.PriceEventPoints(ctx, r.SeriesKey("sell"), from, to)
	if err != nil {
		return err
	}
	variant := fmt.Sprintf("%s | %d items/trade | %s", r.Platform, r.TradeUnit(), r.Query().Source)
	parts := []string{variant}
	for _, attr := range []struct {
		name string
		n    *int
	}{{"rank", r.Rank}, {"charges", r.Charges}, {"amber", r.AmberStars}, {"cyan", r.CyanStars}} {
		if attr.n != nil {
			parts = append(parts, attr.name+"="+strconv.Itoa(*attr.n))
		}
	}
	if r.Subtype != "" {
		parts = append(parts, r.Subtype)
	}
	i.analysisMedia, err = chart.Render(ctx, trim(r.Slug, 105)+" | "+i.analysisPeriod, strings.Join(parts, "  "), from.In(i.location(ctx)), to,
		chart.Series{Buy: buy.Points, Sell: sell.Points, Events: append(events, sellEvents...)})
	return err
}

func (i *interaction) prepareSampleExport(ctx context.Context, r domain.Rule, from, to time.Time) error {
	page, next, err := i.bot.Store.SamplePage(ctx, r, from, to)
	if err != nil {
		return err
	}
	if len(page) == 0 {
		i.analysisText = i.tr("当前窗口中暂无更多采样。", "No more samples in this window.")
		return nil
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write([]string{"collected_at_utc", "price_platinum_per_trade", "eligible_listings", "series_identity", "api_version", "observation_source"}); err != nil {
		return err
	}
	for _, sample := range page {
		price := ""
		if sample.Price != nil {
			price = strconv.Itoa(*sample.Price)
		}
		version := csvSafe(sample.APIVersion)
		if err := w.Write([]string{sample.At.UTC().Format(time.RFC3339Nano), price, strconv.Itoa(sample.Listings), csvSafe(sample.Series), version, csvSafe(sample.ObservationSource)}); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	if buf.Len() > 2<<20 {
		i.analysisText = i.tr("导出文件超过 2 MiB 上限，请缩短时间范围后重试。", "Export exceeds the 2 MiB limit. Try a shorter time range.")
		return nil
	}
	if i.english {
		i.analysisText = fmt.Sprintf("<code>%d</code> raw samples on this page · Blank price means no eligible listings.\n", len(page))
	} else {
		i.analysisText = fmt.Sprintf("本页 <code>%d</code> 个原始样本 · 价格空白表示没有合格订单。\n", len(page))
	}
	i.analysisMedia = buf.Bytes()
	i.exportNext = next
	return nil
}

func (i *interaction) sendAnalysisMedia(ctx context.Context) {
	if len(i.analysisMedia) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	r := i.analysisRule()
	caption := fmt.Sprintf("<code>%s</code> · <b>%s</b> · %s · %d 件/笔", esc(r.Slug),
		esc(i.analysisPeriod), esc(r.Query().Source), r.TradeUnit())
	if i.english {
		caption = fmt.Sprintf("<code>%s</code> · <b>%s</b> · %s · %d/trade", esc(r.Slug),
			esc(i.analysisPeriod), esc(r.Query().Source), r.TradeUnit())
	}
	var err error
	switch i.analysisKind {
	case "ledger-export":
		err = i.bot.Out.SendCSV(ctx, i.key.Chat, "📥 <b>"+i.tr("FormaWatch 交易导出", "FormaWatch trade export")+"</b> · <code>"+esc(i.analysisPeriod)+"</code> · UTC", i.analysisMedia)
	case "replay-chart":
		err = i.bot.Out.SendPhoto(ctx, i.key.Chat, "🧪 <b>"+i.tr("挂牌信号回放", "Listing signal replay")+"</b> · <code>"+esc(r.Slug)+"</code> · "+esc(i.location(ctx).String()), i.analysisMedia)
	case "replay-export":
		err = i.bot.Out.SendCSV(ctx, i.key.Chat, "📥 <b>"+i.tr("挂牌信号回放 CSV", "Listing signal replay CSV")+"</b> · <code>"+esc(r.Slug)+"</code> · UTC", i.analysisMedia)
	case "market-chart":
		err = i.bot.Out.SendPhoto(ctx, i.key.Chat, "🖼 <b>"+i.tr("市场价格图表", "Market price chart")+"</b> · <code>"+esc(r.Slug)+"</code> · "+esc(i.analysisPeriod)+" · Warframe Market Statistics", i.analysisMedia)
	case "market-export":
		err = i.bot.Out.SendCSV(ctx, i.key.Chat, "📥 <b>"+i.tr("市场汇总 CSV", "Market summary CSV")+"</b> · <code>"+esc(r.Slug)+"</code> · UTC · Warframe Market Statistics", i.analysisMedia)
	case "chart":
		err = i.bot.Out.SendPhoto(ctx, i.key.Chat, "🖼 "+caption+"\n<i>"+i.tr("半小时末次有效挂牌价", "Last valid listing price per 30m bucket")+" · "+esc(i.location(ctx).String())+"</i>", i.analysisMedia)
	default:
		err = i.bot.Out.SendCSV(ctx, i.key.Chat, "📥 "+caption+"\n<i>"+i.tr("UTC 原始采样", "Raw UTC samples")+"</i>", i.analysisMedia)
	}
	sep := ""
	if i.analysisText != "" && !strings.HasSuffix(i.analysisText, "\n") {
		sep = "\n"
	}
	if err != nil {
		i.bot.Log.Warn("analysis_attachment_failed", "kind", i.analysisKind, "error", err)
		i.analysisText += sep + i.ui("附件发送失败，可重新选择时间范围重试。")
		return
	}
	i.analysisText += sep + i.ui("已发送独立附件。")
}

func (i *interaction) renderAnalysis(_ context.Context, notice string) error {
	if i.analysisKind == "digest" {
		return i.renderDigest(notice)
	}
	if strings.HasPrefix(i.analysisKind, "screen-") {
		return i.renderScreener(notice)
	}
	if strings.HasPrefix(i.analysisKind, "replay") {
		return i.renderReplay(notice)
	}
	if i.analysisKind == "ledger-view" {
		return i.renderLedgerPage(notice)
	}
	if i.analysisKind == "ledger-export" {
		return i.renderLedgerExport(notice)
	}
	r := i.analysisRule()
	if strings.HasPrefix(i.analysisKind, "market-") {
		return i.renderMarketHistory(r, notice)
	}
	if i.analysisKind == "depth" {
		r.Mode, r.Source = domain.Threshold, "all"
	}
	titles := map[string]string{"history": "📜 历史行情", "trend": "📈 价格趋势", "depth": "📚 市场深度", "chart": "🖼 价格图表", "export": "📥 导出采样", "opportunity": "🎯 交易机会评分"}
	text := fmt.Sprintf("<b>%s</b> · <code>%s</code>\n<i>%s</i>", i.ui(titles[i.analysisKind]), esc(r.Slug), esc(i.filterLabel(r)))
	if notice != "" {
		text += "\n\n⏳ <i>" + esc(i.ui(notice)) + "</i>"
	} else if i.analysisText != "" {
		text += "\n\n" + i.analysisText
	}
	var rows [][]choice
	if i.analysisKind == "opportunity" {
		if row := i.opportunityButtons(); len(row) > 0 {
			rows = append(rows, row)
		}
		rows = append(rows, []choice{button(markSelected(i.analysisPeriod == "sell", "🟢 买入机会"), "analysis opportunity sell"),
			button(markSelected(i.analysisPeriod == "buy", "🔵 出售机会"), "analysis opportunity buy")})
	} else if i.analysisKind != "depth" {
		var periods []choice
		for _, p := range []string{"24h", "7d", "30d", "90d"} {
			periods = append(periods, button(markSelected(i.analysisPeriod == p, p), "analysis "+i.analysisKind+" "+p))
		}
		rows = append(rows, periods)
	}
	if i.analysisKind == "history" || i.analysisKind == "trend" || i.analysisKind == "chart" {
		rows = append(rows, []choice{button("📜 本地历史", "analysis history "+i.analysisPeriod),
			button("📈 本地走势", "analysis trend "+i.analysisPeriod), button("🖼 本地图表", "analysis chart "+i.analysisPeriod)})
	}
	if !i.exportNext.IsZero() {
		rows = append(rows, []choice{button("📥 导出更早的样本", fmt.Sprintf("analysis-export-older %s %d %d",
			i.analysisPeriod, i.exportFrom.UnixMilli(), i.exportNext.UnixMilli()))})
	}
	rows = append(rows, []choice{button("📊 市场分析", "analysis-menu"), button("⬅ 返回商品", "item")})
	if back := i.session.AnalysisReturn; back != "" {
		rows = append(rows, []choice{button("⬅ 返回监控", back)})
	}
	return i.view(text, "analysis", rows...)
}
