package bot

import (
	"bytes"
	"cmp"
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
)

func (i *interaction) loadMarketHistory(ctx context.Context, r domain.Rule) {
	history, err := i.bot.Market.History(ctx, r.Query())
	if err != nil {
		i.bot.Log.Warn("market_history_failed", "slug", r.Slug, "error", err)
		cached, ok := i.bot.Market.LastHistory(r.Query())
		if !ok {
			i.analysisText = i.tr("暂时无法读取 Warframe Market 历史，请稍后重试。", "Warframe Market history is temporarily unavailable. Please try again later.")
			return
		}
		history = cached
	}

	window := statisticsPeriod(i.analysisPeriod)
	from, end := window.bounds(i.now)
	variant, found := selectHistoryVariant(history, r)
	if !found {
		r.Charges = nil
		i.analysisText = i.tr("当前市场范围或所选变体暂无历史记录。", "No history available for this market scope or variant.")
		if attrs := i.attributes(r); attrs != "" {
			i.analysisText += " · <code>" + esc(attrs) + "</code>"
		}
		i.analysisText += i.tr("\n获取时间 <code>", "\nFetched <code>") + i.time(ctx, history.FetchedAt) + "</code>"
		return
	}
	i.analysisText = i.marketHistoryText(ctx, r, history, variant, window, from, end)
}

func statisticsVariantLabel(variant market.HistoryVariant) string {
	return statisticsVariantTitle(variant, false)
}

func statisticsVariantTitle(variant market.HistoryVariant, ascii bool) string {
	amber, cyan, fallback, sep := "琥珀星", "青蓝星", "商品汇总", " · "
	if ascii {
		amber, cyan, fallback, sep = "Amber", "Cyan", "All variants", " | "
	}
	var labels []string
	for _, a := range []struct {
		label string
		value int
	}{{"Rank", variant.Rank}, {amber, variant.AmberStars}, {cyan, variant.CyanStars}} {
		if a.value >= 0 {
			labels = append(labels, fmt.Sprintf("%s %d", a.label, a.value))
		}
	}
	if variant.Subtype != "" {
		labels = append(labels, trim(variant.Subtype, 40))
	}
	if len(labels) == 0 {
		labels = append(labels, fallback)
	}
	return strings.Join(labels, sep)
}

func (i *interaction) marketHistoryText(ctx context.Context, r domain.Rule, history market.MarketHistory, variant market.HistoryVariant, window statisticsWindow, from, end time.Time) string {
	zone := i.location(ctx)
	dateFormat, interval := "01-02 15:04", i.tr("天", "day")
	if window.step == time.Hour {
		interval = i.tr("小时", "hour")
	}
	var out strings.Builder
	if i.english {
		fmt.Fprintf(&out, "<b>%s</b> · per-%s summary\nWindow <code>%s</code> to <code>%s</code> (%s, end exclusive)\nFetched <code>%s</code>\n",
			esc(statisticsVariantTitle(variant, true)), interval, from.In(zone).Format(dateFormat), end.In(zone).Format(dateFormat), esc(zone.String()), i.time(ctx, history.FetchedAt))
		if time.Since(history.FetchedAt) >= market.HistoryFreshness {
			out.WriteString("<i>Upstream refresh failed; showing stale cache.</i>\n")
		}
	} else {
		fmt.Fprintf(&out, "<b>%s</b> · 每%s汇总\n窗口 <code>%s</code> 至 <code>%s</code>（%s，结束时间不含）\n获取时间 <code>%s</code>\n",
			esc(statisticsVariantLabel(variant)), interval, from.In(zone).Format(dateFormat), end.In(zone).Format(dateFormat), esc(zone.String()), i.time(ctx, history.FetchedAt))
		if time.Since(history.FetchedAt) >= market.HistoryFreshness {
			out.WriteString("<i>上游刷新未成功，显示过期缓存。</i>\n")
		}
	}
	var data [3][]chart.StatisticsPoint
	var buf bytes.Buffer
	csvOut := csv.NewWriter(&buf)
	if i.analysisKind == "market-export" {
		_ = csvOut.Write([]string{"source", "slug", "platform", "crossplay", "variant", "series", "bucket_start_utc", "bucket_end_utc", "fetched_at_utc", "median_platinum", "min_platinum", "max_platinum", "reported_volume"})
	}
	for index, series := range []struct {
		label, side string
		rows        []market.HistoryBucket
	}{
		{i.tr("站内关单", "Closed orders"), "", history.Closed[window.key]},
		{i.tr("买单挂牌", "Live bids"), "buy", history.Live[window.key]},
		{i.tr("卖单挂牌", "Live asks"), "sell", history.Live[window.key]},
	} {
		track := make([]float64, window.count)
		var last market.HistoryBucket
		var count int
		var volume int64
		var low, high, medianLow, medianHigh float64
		rows := statisticsRows(series.rows, variant, series.side, from, end)
		for _, row := range rows {
			last = row
			track[int(row.At.Sub(from)/window.step)] = row.Median
			switch i.analysisKind {
			case "market-chart":
				data[index] = append(data[index], chart.StatisticsPoint{At: row.At, Median: row.Median})
			case "market-export":
				seriesName := series.side
				if seriesName == "" {
					seriesName = "closed"
				}
				_ = csvOut.Write([]string{"warframe_market_statistics", csvSafe(r.Slug), csvSafe(r.Platform), strconv.FormatBool(r.Crossplay),
					csvSafe(statisticsVariantLabel(variant)), seriesName, row.At.UTC().Format(time.RFC3339),
					row.At.Add(window.step).UTC().Format(time.RFC3339), history.FetchedAt.Format(time.RFC3339),
					fmt.Sprint(row.Median), fmt.Sprint(row.Min), fmt.Sprint(row.Max), fmt.Sprint(*row.Volume)})
			}
			if count == 0 {
				low, high, medianLow, medianHigh = row.Min, row.Max, row.Median, row.Median
			} else {
				low, high = min(low, row.Min), max(high, row.Max)
				medianLow, medianHigh = min(medianLow, row.Median), max(medianHigh, row.Median)
			}
			count++
			volume += *row.Volume
		}
		fmt.Fprintf(&out, i.tr("\n<b>%s</b> · %d/%d 桶", "\n<b>%s</b> · %d/%d buckets"), series.label, count, window.count)
		if count == 0 {
			out.WriteString(i.tr(" · 暂无数据\n", " · No data\n"))
			continue
		}
		if series.side == "" {
			fmt.Fprintf(&out, i.tr(" · 关单量 %d", " · Closed vol %d"), volume)
		}
		fmt.Fprintf(&out, i.tr("\n最近桶 <code>%s</code> · 中位价 <code>%g p</code>\n窗口价格范围 <code>%g–%g p</code>\n",
			"\nLatest <code>%s</code> · Median <code>%g p</code>\nRange <code>%g–%g p</code>\n"),
			last.At.In(zone).Format(dateFormat+" MST"), last.Median, low, high)
		if i.analysisKind != "market-history" {
			continue
		}
		half := window.count / 2
		split := from.Add(time.Duration(half) * window.step)
		middle := slices.IndexFunc(rows, func(row market.HistoryBucket) bool { return !row.At.Before(split) })
		if middle >= (half+1)/2 && len(rows)-middle >= (window.count-half+1)/2 {
			change := statisticsMedian(rows[middle:])/statisticsMedian(rows[:middle]) - 1
			fmt.Fprintf(&out, i.tr("前后半窗中位价变化 <code>%+.1f%%</code>\n", "Half-window median change <code>%+.1f%%</code>\n"), 100*change)
		}
		out.WriteString(i.tr("<blockquote expandable>中位价走势\n<code>", "<blockquote expandable>Median trend\n<code>"))
		bars := []rune("▁▂▃▄▅▆▇█")
		for n, price := range track {
			if n > 0 && n%24 == 0 {
				out.WriteByte('\n')
			}
			switch {
			case price == 0:
				out.WriteRune('·')
			case medianLow == medianHigh:
				out.WriteRune(bars[3])
			default:
				out.WriteRune(bars[int((price-medianLow)/(medianHigh-medianLow)*7)])
			}
		}
		out.WriteString("</code></blockquote>\n")
	}
	switch i.analysisKind {
	case "market-chart":
		if len(data[0])+len(data[1])+len(data[2]) > 0 {
			scope := strings.ToUpper(r.Platform)
			if r.Crossplay {
				scope += " crossplay"
			}
			variantTitle := statisticsVariantTitle(variant, i.english || !chart.HasCJKFont())
			var err error
			i.analysisMedia, err = chart.RenderStatistics(ctx, r.Slug+" | "+scope+" | "+variantTitle, from.In(zone), end, window.step, data[0], data[1], data[2])
			if err != nil {
				i.bot.Log.Warn("statistics_chart_failed", "slug", r.Slug, "error", err)
				out.WriteString(i.tr("\n图表生成失败。", "\nFailed to render chart."))
			}
		}
	case "market-export":
		csvOut.Flush()
		i.analysisMedia = buf.Bytes()
	default:
		out.WriteString(i.tr("\n<i>走势按各组中位价独立缩放，· 表示缺桶。</i>", "\n<i>Each series is scaled independently; · marks missing buckets.</i>"))
	}
	out.WriteString(i.tr("\n<i>关单量来自站内汇总，游戏内成交需另行确认。</i>\n", "\n<i>Closed volume is site-reported; confirm in-game fills independently.</i>\n"))
	return out.String()
}

func selectHistoryVariant(history market.MarketHistory, r domain.Rule) (market.HistoryVariant, bool) {
	selected := market.HistoryVariant{Rank: -1, AmberStars: -1, CyanStars: -1}
	found := false
	// Pick the same variant in both windows, even when one has no observations.
	for _, rows := range [][]market.HistoryBucket{history.Closed["48hours"], history.Closed["90days"], history.Live["48hours"], history.Live["90days"]} {
		for _, row := range rows {
			v := row.Variant()
			if (r.Rank != nil && v.Rank != *r.Rank) ||
				(r.AmberStars != nil && v.AmberStars != *r.AmberStars) ||
				(r.CyanStars != nil && v.CyanStars != *r.CyanStars) ||
				(r.Subtype != "" && v.Subtype != r.Subtype) {
				continue
			}
			if !found || cmp.Or(cmp.Compare(v.Rank, selected.Rank), cmp.Compare(v.AmberStars, selected.AmberStars),
				cmp.Compare(v.CyanStars, selected.CyanStars), cmp.Compare(v.Subtype, selected.Subtype)) < 0 {
				selected, found = v, true
			}
		}
	}
	return selected, found
}

func (i *interaction) renderMarketHistory(r domain.Rule, notice string) error {
	crossplay := "关闭跨平台"
	if r.Crossplay {
		crossplay = "开启跨平台"
	}
	title := map[string]string{"market-history": "市场历史与趋势", "market-chart": "市场价格图表", "market-export": "导出市场汇总"}[i.analysisKind]
	text := fmt.Sprintf("🌐 <b>%s</b> · <code>%s</code>\n<i>Warframe Market Statistics · %s · %s\n按来源提供的变体汇总，无法按充能次数、每笔件数、在线状态或库存筛选。可在商品页切换变体。</i>",
		title, esc(r.Slug), esc(strings.ToUpper(r.Platform)), crossplay)
	if i.english {
		text = fmt.Sprintf("🌐 <b>%s</b> · <code>%s</code>\n<i>Warframe Market Statistics · %s · %s\nGrouped by available variants. Charges, trade quantity, status and stock filters do not apply.</i>", i.ui(title), esc(r.Slug), esc(strings.ToUpper(r.Platform)), i.ui(crossplay))
	}
	if notice != "" {
		text += "\n\n⏳ <i>" + esc(i.ui(notice)) + "</i>"
	} else {
		text += "\n\n" + i.analysisText
	}
	var periods []choice
	for _, p := range []string{"24h", "48h", "7d", "30d", "90d"} {
		label := map[string]string{"24h": "24 小时", "48h": "48 小时", "7d": "7 天", "30d": "30 天", "90d": "90 天"}[p]
		periods = append(periods, button(markSelected(i.analysisPeriod == p, label), "analysis "+i.analysisKind+" "+p))
	}
	rows := [][]choice{periods}
	if i.analysisKind == "market-history" {
		rows = append(rows, []choice{button("🖼 市场价格图表", "analysis market-chart "+i.analysisPeriod),
			button("📥 导出市场汇总", "analysis market-export "+i.analysisPeriod)})
	} else {
		rows = append(rows, []choice{button("🌐 市场历史", "analysis market-history "+i.analysisPeriod)})
	}
	rows = append(rows, []choice{button("📊 市场分析", "analysis-menu"), button("⬅ 返回商品", "item")})
	if back := i.session.AnalysisReturn; back != "" {
		rows = append(rows, []choice{button("⬅ 返回监控", back)})
	}
	return i.view(text, "analysis", rows...)
}
