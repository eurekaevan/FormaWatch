package market

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/httpx"
)

// HistoryBucket is a Warframe Market aggregate, never an individual order or fill.
type HistoryBucket struct {
	At         time.Time `json:"datetime"`
	Rank       *int      `json:"mod_rank"`
	AmberStars *int      `json:"amber_stars"`
	CyanStars  *int      `json:"cyan_stars"`
	Subtype    string    `json:"subtype"`
	Side       string    `json:"order_type"`
	Volume     *int64    `json:"volume"`
	Min        float64   `json:"min_price"`
	Max        float64   `json:"max_price"`
	Median     float64   `json:"median"`
}

// HistoryVariant identifies which orders were aggregated. -1 means absent.
type HistoryVariant struct {
	Rank, AmberStars, CyanStars int
	Subtype                     string
}

func (b HistoryBucket) Variant() HistoryVariant {
	return HistoryVariant{
		Rank: historyAttribute(b.Rank), AmberStars: historyAttribute(b.AmberStars),
		CyanStars: historyAttribute(b.CyanStars), Subtype: b.Subtype,
	}
}

func historyAttribute(value *int) int {
	if value == nil {
		return -1
	}
	return *value
}

type MarketHistory struct {
	FetchedAt time.Time                  `json:"-"`
	Closed    map[string][]HistoryBucket `json:"statistics_closed"`
	Live      map[string][]HistoryBucket `json:"statistics_live"`
}

const HistoryFreshness = time.Hour

type historyCache struct {
	value   MarketHistory
	retryAt time.Time
}

// HistoryQuery identifies the upstream series. Language and order filters have
// no effect on the numeric aggregates returned for an item market.
func HistoryQuery(q domain.Query) domain.Query {
	return domain.Query{Slug: q.Slug, Platform: q.Platform, Crossplay: q.Crossplay}
}

// LastHistory returns the last successful response, including an empty one.
// Callers treat the returned maps and slices as read-only.
func (c *Client) LastHistory(q domain.Query) (MarketHistory, bool) {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	value := c.history[HistoryQuery(q)].value
	return value, !value.FetchedAt.IsZero()
}

func (c *Client) HistoryDue(q domain.Query) bool {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	entry := c.history[HistoryQuery(q)]
	now := time.Now()
	return now.Sub(entry.value.FetchedAt) >= HistoryFreshness && !now.Before(entry.retryAt)
}

// RefreshHistory is best effort and uses only spare REST budget.
func (c *Client) RefreshHistory(ctx context.Context, q domain.Query) error {
	if !c.HistoryDue(q) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := c.History(context.WithValue(ctx, idleRequest{}, true), q)
	return err
}

// History returns read-only aggregates, shared across variants of the same market.
func (c *Client) History(ctx context.Context, q domain.Query) (MarketHistory, error) {
	if cached, ok := c.LastHistory(q); ok && time.Since(cached.FetchedAt) < HistoryFreshness {
		return cached, nil
	}

	var result MarketHistory
	err := c.get(ctx, "/v1/items/"+url.PathEscape(q.Slug)+"/statistics", q, &result, func() error {
		if !validHistory(result.Closed, false) || !validHistory(result.Live, true) {
			return &httpx.Error{Kind: httpx.Protocol, Detail: "invalid statistics buckets"}
		}
		return nil
	})
	now := time.Now().UTC()
	if err != nil && (errors.Is(err, ErrIdleBudget) || errors.Is(ctx.Err(), context.Canceled)) {
		return MarketHistory{}, err
	}
	key := HistoryQuery(q)
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	if c.history == nil {
		c.history = make(map[domain.Query]historyCache)
	}
	if _, exists := c.history[key]; !exists && len(c.history) >= 512 {
		var oldest domain.Query
		var at time.Time
		found := false
		for k, v := range c.history {
			if touched := v.value.FetchedAt; !found || touched.Before(at) {
				oldest, at, found = k, touched, true
			}
		}
		if found {
			delete(c.history, oldest)
		}
	}
	entry := c.history[key]
	if err != nil {
		entry.retryAt = now.Add(10 * time.Minute)
		c.history[key] = entry
		return MarketHistory{}, err
	}
	result.FetchedAt = now
	if !entry.value.FetchedAt.After(now) {
		c.history[key] = historyCache{value: result}
	}
	return result, nil
}

func validHistory(windows map[string][]HistoryBucket, live bool) bool {
	for window, step := range map[string]time.Duration{"48hours": time.Hour, "90days": 24 * time.Hour} {
		rows := windows[window]
		if rows == nil {
			return false
		}
		type bucketKey struct {
			at      time.Time
			variant HistoryVariant
			side    string
		}
		seen := make(map[bucketKey]bool, len(rows))
		for _, row := range rows {
			if row.At.IsZero() || !row.At.Equal(row.At.Truncate(step)) || row.Min <= 0 ||
				row.Median < row.Min || row.Max < row.Median || row.Max > 1_000_000_000 ||
				row.Volume == nil || *row.Volume < 0 || *row.Volume > 1_000_000_000 ||
				(live && row.Side != "buy" && row.Side != "sell") || (!live && row.Side != "") {
				return false
			}
			for _, attr := range []*int{row.Rank, row.AmberStars, row.CyanStars} {
				if attr != nil && (*attr < 0 || *attr > 255) {
					return false
				}
			}
			key := bucketKey{row.At.UTC(), row.Variant(), row.Side}
			if seen[key] {
				return false
			}
			seen[key] = true
		}
		slices.SortFunc(rows, func(a, b HistoryBucket) int { return a.At.Compare(b.At) })
	}
	return true
}
