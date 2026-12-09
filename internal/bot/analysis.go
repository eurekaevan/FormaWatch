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
	text := "市场分析 · " + r.Slug + "\n" + filterDescription(r) + fmt.Sprintf(" · 每笔 %d 件", r.TradeUnit())
	if a := attributes(r); a != "" {
		text += "\n" + a
	}
	rows := [][]choice{
		{button("价格趋势", "analysis trend 7d"), button("历史行情", "analysis history 7d")},
		{button("市场深度", "analysis depth"), button("价格图表", "analysis chart 7d")},
		{button("导出采样", "analysis export 7d"), button("策略回测", "replay-menu")},
		{button("买入机会", "analysis opportunity sell"), button("出售机会", "analysis opportunity buy")},
	}
	if !r.HasExtraVariant() && r.Status != "offline" && r.WatchMode() != domain.NewLow {
		rows = append(rows, []choice{button("完整可见订单系列", "analysis-source all"), button("Top 样本系列", "analysis-source top")})
	}
	item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
	if err != nil {
		return err
	}
	if item.BulkTradable != nil && *item.BulkTradable {
		var units []choice
		for unit := 1; unit <= 6; unit++ {
			units = append(units, button(fmt.Sprintf("%d 件/笔", unit), fmt.Sprintf("analysis-unit %d", unit)))
		}
		rows = append(rows, units)
	}
	return i.view(text, "analysis-menu", append(rows, []choice{button("返回商品", "item")})...)
}

func (i *interaction) analysisPage(ctx context.Context, kind, period, notice string) error {
	switch kind {
	case "history", "trend", "chart", "export":
		if analysisPeriods[period] == 0 {
			return i.say("请选择 24h、7d、30d 或 90d。")
		}
	case "depth":
	case "opportunity":
		if period != "buy" && period != "sell" {
			return i.say("请选择买入或出售机会。")
		}
	default:
		return i.say("请选择市场分析项目。")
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
	defer cancel()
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
			i.analysisText = "市场暂不可用，未取得订单深度。"
			return
		}
		i.recordPriceSample(ctx, r, sample)
		i.analysisText = fmt.Sprintf("全量查询的可见订单 · 采集 %s", i.time(ctx, sample.At))
		if sample.Cached {
			i.analysisText += " · 缓存"
		}
		i.analysisText += "\n" + depthText(r, sample.Orders)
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
			i.analysisText = "该导出范围已超过保留期。"
			return
		}
		if err := i.prepareSampleExport(ctx, r, from, to); err != nil {
			i.bot.Log.Warn("market_export_failed", "error", err)
			i.analysisText = "市场采样导出失败，请缩短时间范围后重试。"
		}
		return
	}
	buy, err := i.bot.Store.ReadSeries(ctx, r.SeriesKey("buy"), from, to)
	if err == nil {
		var sell storage.SeriesHistory
		sell, err = i.bot.Store.ReadSeries(ctx, r.SeriesKey("sell"), from, to)
		if err == nil {
			i.analysisText = fmt.Sprintf("保留期内查询 %s · 每笔 %d 件\n", span, r.TradeUnit())
			switch i.analysisKind {
			case "history":
				i.analysisText += i.describeSeries(ctx, buy, "买单", span) + "\n\n" + i.describeSeries(ctx, sell, "卖单", span)
				i.analysisText += "\n\n均值、分位数与波动按 UTC 半小时末次有效挂牌价等权计算。"
			case "trend":
				split := from.Add(span / 2)
				i.analysisText += describeTrend(buy, "买单", split) + "\n\n" + describeTrend(sell, "卖单", split)
				i.analysisText += "\n\n对比窗口前后各一半的代表价中位数。"
			case "chart":
				err = i.prepareAnalysisMedia(ctx, from, to, buy, sell)
			}
		}
	}
	if err != nil {
		i.bot.Log.Warn("market_analysis_failed", "kind", i.analysisKind, "error", err)
		i.analysisText = "市场分析生成失败，请缩短时间范围后重试。"
	}
}

func describeTrend(h storage.SeriesHistory, side string, split time.Time) string {
	var earlier, later []domain.PricePoint
	for _, p := range h.Points {
		if p.At.Before(split) {
			earlier = append(earlier, p)
		} else {
			later = append(later, p)
		}
	}
	if len(earlier) < 2 || len(later) < 2 {
		return fmt.Sprintf("%s · 前段 %d 桶 · 后段 %d 桶 · 数据不足", side, len(earlier), len(later))
	}
	first, last := domain.SummarizePrices(earlier), domain.SummarizePrices(later)
	return fmt.Sprintf("%s · 中位数 %.2f → %.2f p（%+.1f%%）\n前段 %d 桶 · 后段 %d 桶 · 最近 %d p",
		side, first.Median, last.Median, 100*(last.Median-first.Median)/first.Median, first.Count, last.Count, last.Last.Price)
}

func (i *interaction) describeSeries(ctx context.Context, h storage.SeriesHistory, side string, span time.Duration) string {
	if h.Observations == 0 {
		return side + " · 尚未采样"
	}
	if h.Samples == 0 {
		return fmt.Sprintf("%s · %d 次成功采集，均无合格订单", side, h.Observations)
	}
	d := domain.SummarizePrices(h.Points)
	coverage := 100 * float64(h.Last.Sub(h.First)) / float64(span)
	text := fmt.Sprintf("%s · 有效 %d/%d 次 · %d 个时间桶\n实测最低 %d p · 最高 %d p · 最近 %d p\n覆盖 %s 至 %s（%.1f%% 时间跨度）",
		side, h.Samples, h.Observations, d.Count, h.Min, h.Max, d.Last.Price, i.time(ctx, h.First), i.time(ctx, h.Last), coverage)
	if h.Samples > 1 {
		text += fmt.Sprintf("\n首末变化 %+d p（%+.1f%%）", d.Last.Price-h.FirstPrice, 100*float64(d.Last.Price-h.FirstPrice)/float64(h.FirstPrice))
	}
	if d.Count < 2 {
		return text + "\n数据不足，等待更多时段的采样。"
	}
	text += fmt.Sprintf("\n均值 %.2f · 中位数 %.2f · 最新较中位数 %+.1f%%\nP10 %.2f · P25 %.2f · P75 %.2f · P90 %.2f\nIQR %.2f · MAD %.2f · 总体标准差 %.2f（p）",
		d.Mean, d.Median, 100*(float64(d.Last.Price)-d.Median)/d.Median, d.P10, d.P25, d.P75, d.P90, d.IQR, d.MAD, d.StdDev)
	if d.Count < 30 || coverage < 25 {
		text += "\n数据覆盖有限，统计只反映已采样时段。"
	}
	return text
}

func (i *interaction) prepareAnalysisMedia(ctx context.Context, from, to time.Time, buy, sell storage.SeriesHistory) error {
	if len(buy.Points)+len(sell.Points) == 0 {
		i.analysisText += "当前交易属性、来源和筛选条件下暂无有效挂牌采样。"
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
	i.analysisMedia, err = chart.Render(ctx, trim(r.Slug, 105)+" | "+i.analysisPeriod, strings.Join(parts, "  "), from, to,
		chart.Series{Buy: buy.Points, Sell: sell.Points, Events: append(events, sellEvents...)})
	return err
}

func (i *interaction) prepareSampleExport(ctx context.Context, r domain.Rule, from, to time.Time) error {
	page, next, err := i.bot.Store.SamplePage(ctx, r, from, to)
	if err != nil {
		return err
	}
	if len(page) == 0 {
		i.analysisText = "当前窗口中暂无更多采样。"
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
		if err := w.Write([]string{sample.At.UTC().Format(time.RFC3339Nano), price, strconv.Itoa(sample.Listings), sample.Series, version, sample.ObservationSource}); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	i.analysisText = fmt.Sprintf("本页 %d 个原始样本 · 价格空白表示没有合格订单。\n", len(page))
	i.analysisMedia = buf.Bytes()
	i.exportNext = next
	return nil
}

func (i *interaction) sendAnalysisMedia(ctx context.Context) bool {
	if len(i.analysisMedia) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	r := i.analysisRule()
	caption := fmt.Sprintf("%s · %s · %s · %d 件/笔", r.Slug,
		i.analysisPeriod, r.Query().Source, r.TradeUnit())
	var err error
	switch i.analysisKind {
	case "ledger-export":
		err = i.bot.Out.SendCSV(ctx, i.key.Chat, "FormaWatch · "+i.analysisPeriod+" · UTC", i.analysisMedia)
	case "replay-chart":
		err = i.bot.Out.SendPhoto(ctx, i.key.Chat, "挂牌信号回放 · UTC", i.analysisMedia)
	case "replay-export":
		err = i.bot.Out.SendCSV(ctx, i.key.Chat, "挂牌信号回放 · UTC", i.analysisMedia)
	case "chart":
		err = i.bot.Out.SendPhoto(ctx, i.key.Chat, caption+" · UTC 半小时末次有效挂牌价", i.analysisMedia)
	default:
		err = i.bot.Out.SendCSV(ctx, i.key.Chat, caption+" · UTC 原始采样", i.analysisMedia)
	}
	if err != nil {
		i.bot.Log.Warn("analysis_attachment_failed", "kind", i.analysisKind, "error", err)
		i.analysisText += "附件发送失败，可重新选择时间范围重试。"
		return false
	}
	i.analysisText += "已发送独立附件。"
	return true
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
	if i.analysisKind == "depth" {
		r.Mode, r.Source = domain.Threshold, "all"
	}
	text := map[string]string{"history": "历史行情", "trend": "价格趋势", "depth": "市场深度", "chart": "价格图表", "export": "导出采样", "opportunity": "交易机会评分"}[i.analysisKind]
	text += " · " + r.Slug + "\n" + filterDescription(r)
	if notice != "" {
		text += "\n" + notice
	} else if i.analysisText != "" {
		text += "\n" + i.analysisText
	}
	var rows [][]choice
	if i.analysisKind == "opportunity" {
		if row := i.opportunityButtons(); len(row) > 0 {
			rows = append(rows, row)
		}
		rows = append(rows, []choice{button("买入机会", "analysis opportunity sell"), button("出售机会", "analysis opportunity buy")})
	} else if i.analysisKind != "depth" {
		var periods []choice
		for _, p := range []string{"24h", "7d", "30d", "90d"} {
			periods = append(periods, button(p, "analysis "+i.analysisKind+" "+p))
		}
		rows = append(rows, periods)
	}
	if !i.exportNext.IsZero() {
		rows = append(rows, []choice{button("导出更早的样本", fmt.Sprintf("analysis-export-older %s %d %d",
			i.analysisPeriod, i.exportFrom.UnixMilli(), i.exportNext.UnixMilli()))})
	}
	rows = append(rows, []choice{button("市场分析", "analysis-menu"), button("返回商品", "item")})
	if back := i.session.AnalysisReturn; back != "" {
		rows = append(rows, []choice{button("返回监控", back)})
	}
	return i.view(text, "analysis", rows...)
}
