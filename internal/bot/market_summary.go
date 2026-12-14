package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

type statisticsWindow struct {
	key   string
	step  time.Duration
	count int
}

func statisticsPeriod(period string) statisticsWindow {
	switch period {
	case "24h":
		return statisticsWindow{"48hours", time.Hour, 24}
	case "48h":
		return statisticsWindow{"48hours", time.Hour, 48}
	case "7d":
		return statisticsWindow{"90days", 24 * time.Hour, 7}
	case "30d":
		return statisticsWindow{"90days", 24 * time.Hour, 30}
	case "90d":
		return statisticsWindow{"90days", 24 * time.Hour, 90}
	default:
		return statisticsWindow{}
	}
}

func (w statisticsWindow) bounds(at time.Time) (time.Time, time.Time) {
	end := at.UTC().Truncate(w.step)
	return end.Add(-time.Duration(w.count) * w.step), end
}

func statisticsRows(rows []market.HistoryBucket, variant market.HistoryVariant, side string, from, to time.Time) []market.HistoryBucket {
	var result []market.HistoryBucket
	for _, row := range rows {
		if row.Side == side && row.Variant() == variant && !row.At.Before(from) && row.At.Before(to) {
			result = append(result, row)
		}
	}
	return result
}

func statisticsMedian(rows []market.HistoryBucket) float64 {
	prices := make([]float64, 0, len(rows))
	for _, row := range rows {
		prices = append(prices, row.Median)
	}
	slices.Sort(prices)
	mid := len(prices) / 2
	if len(prices)%2 == 0 {
		return prices[mid-1]/2 + prices[mid]/2
	}
	return prices[mid]
}

type marketSummary struct {
	rule            domain.Rule
	variant         market.HistoryVariant
	current         int
	volume          int64
	price           float64
	change          *float64
	fetched, latest time.Time
}

func (i *interaction) refreshMarketPool(ctx context.Context, rules []domain.Rule) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	seen := make(map[domain.Query]bool)
	attempts := 0
	for _, r := range rules {
		raw := r.Query()
		q := market.HistoryQuery(raw)
		if seen[q] || !i.bot.Market.HistoryDue(q) {
			continue
		}
		seen[q] = true
		err := i.bot.Market.RefreshHistory(ctx, raw)
		if err != nil && !errors.Is(err, market.ErrIdleBudget) && ctx.Err() == nil {
			i.bot.Log.Warn("statistics_refresh_failed", "slug", q.Slug, "platform", q.Platform, "error", err)
		}
		attempts++
		if attempts >= 6 || ctx.Err() != nil {
			return
		}
		// Wait outside the shared slot so waiting monitors get the next token.
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(time.Second, i.bot.Market.LimiterSpacing())):
		}
	}
}

func (i *interaction) marketSummaries(rules []domain.Rule, window statisticsWindow, at time.Time) []marketSummary {
	from, end := window.bounds(at)
	previousFrom := from.Add(-time.Duration(window.count) * window.step)
	rows := make([]marketSummary, 0, len(rules))
	type historySeries struct {
		query   domain.Query
		variant market.HistoryVariant
	}
	seen := make(map[historySeries]bool)
	for _, r := range rules {
		row := marketSummary{rule: r}
		if history, ok := i.bot.Market.LastHistory(r.Query()); ok {
			row.fetched = history.FetchedAt
			variant, found := selectHistoryVariant(history, r)
			if found {
				key := historySeries{market.HistoryQuery(r.Query()), variant}
				if seen[key] {
					continue
				}
				seen[key] = true
				row.variant = variant
				current := statisticsRows(history.Closed[window.key], variant, "", from, end)
				previous := statisticsRows(history.Closed[window.key], variant, "", previousFrom, from)
				row.current = len(current)
				for _, p := range current {
					row.volume += *p.Volume
					row.latest = p.At
				}
				if row.current != 0 {
					row.price = statisticsMedian(current)
				}
				if row.current >= window.minimum() && len(previous) >= window.minimum() {
					change := row.price/statisticsMedian(previous) - 1
					row.change = &change
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func (w statisticsWindow) minimum() int { return (w.count + 1) / 2 }

func (r marketSummary) fresh(now time.Time) bool {
	return !r.fetched.IsZero() && now.Sub(r.fetched) < market.HistoryFreshness
}

func marketRank(rows []marketSummary, window statisticsWindow, now time.Time, sort string) []marketSummary {
	ranked := make([]marketSummary, 0, len(rows))
	for _, row := range rows {
		if !row.fresh(now) || row.current < window.minimum() {
			continue
		}
		switch sort {
		case "rise":
			if row.change == nil || *row.change <= 0 {
				continue
			}
		case "fall":
			if row.change == nil || *row.change >= 0 {
				continue
			}
		}
		ranked = append(ranked, row)
	}
	slices.SortStableFunc(ranked, func(a, b marketSummary) int {
		switch sort {
		case "rise":
			return cmp.Compare(*b.change, *a.change)
		case "fall":
			return cmp.Compare(*a.change, *b.change)
		default:
			return cmp.Compare(b.volume, a.volume)
		}
	})
	return ranked
}

func marketCoverage(rows []marketSummary, window statisticsWindow, now time.Time, english bool) string {
	var missing, stale, sparse int
	for _, row := range rows {
		switch {
		case row.fetched.IsZero():
			missing++
		case !row.fresh(now):
			stale++
		case row.current < window.minimum():
			sparse++
		}
	}
	if english {
		return fmt.Sprintf("Fresh & covered %d/%d · Missing %d · Stale %d · Low coverage %d",
			len(rows)-missing-stale-sparse, len(rows), missing, stale, sparse)
	}
	return fmt.Sprintf("新鲜且覆盖达标 %d/%d · 缺数据 %d · 缓存过期 %d · 关单覆盖不足 %d",
		len(rows)-missing-stale-sparse, len(rows), missing, stale, sparse)
}

func (r marketSummary) line(window statisticsWindow, zone *time.Location, english bool) string {
	variant := statisticsVariantTitle(r.variant, english)
	marketScope := strings.ToUpper(r.rule.Platform)
	if r.rule.Crossplay {
		if english {
			marketScope += " crossplay"
		} else {
			marketScope += " 跨平台"
		}
	}
	change := "涨跌未知"
	if english {
		change = "N/A"
	}
	if r.change != nil {
		change = fmt.Sprintf("%+.1f%%", 100**r.change)
	}
	if english {
		return fmt.Sprintf("<b>%s</b> · %s · %s\n<code>%s</code> · Closed vol <code>%d</code> · Ref price <code>%.2f p</code>\nCoverage %d/%d buckets · Latest %s",
			esc(r.rule.Slug), esc(marketScope), esc(variant), change, r.volume, r.price, r.current, window.count, r.latest.In(zone).Format("01-02 15:04 MST"))
	}
	return fmt.Sprintf("<b>%s</b> · %s · %s\n<code>%s</code> · 关单量 <code>%d</code> · 关单参考价 <code>%.2f p</code>\n覆盖 %d/%d 桶 · 最新 %s",
		esc(r.rule.Slug), esc(marketScope), esc(variant), change, r.volume, r.price, r.current, window.count, r.latest.In(zone).Format("01-02 15:04 MST"))
}
