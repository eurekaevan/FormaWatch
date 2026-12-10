package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

func (s *Store) ReplaceCatalog(ctx context.Context, items []market.CatalogItem, at time.Time) error {
	if len(items) == 0 {
		return errors.New("catalog is empty")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_items`); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO catalog_items VALUES(?,?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, i := range items {
			data, err := json.Marshal(i)
			if err != nil {
				return err
			}
			if _, err := stmt.ExecContext(ctx, i.Slug, string(data)); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO service_state VALUES('catalog_at',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, at.UnixMilli())
		return err
	})
}
func (s *Store) CatalogAt(ctx context.Context) (time.Time, error) {
	var ms int64
	err := s.db.QueryRowContext(ctx, `SELECT value FROM service_state WHERE key='catalog_at'`).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.UnixMilli(ms), err
}
func (s *Store) Catalog(ctx context.Context) ([]market.CatalogItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT item FROM catalog_items ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var items []market.CatalogItem
	for rows.Next() {
		var raw []byte
		var item market.CatalogItem
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
func (s *Store) RememberCatalogItem(ctx context.Context, item market.CatalogItem) error {
	body, err := json.Marshal(item)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO catalog_items(slug,item) VALUES(?,?)`, item.Slug, string(body))
	return err
}

func (s *Store) CatalogItem(ctx context.Context, slug string) (market.CatalogItem, error) {
	var item market.CatalogItem
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT item FROM catalog_items WHERE slug=?`, slug).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return item, nil
	}
	if err != nil {
		return item, err
	}
	return item, json.Unmarshal(raw, &item)
}

type History struct {
	Count, Min, Max, First, Last int
	Mean, Median                 float64
	From, To                     time.Time
}

func (s *Store) History(ctx context.Context, r domain.Rule, since time.Time) (History, error) {
	var h History
	// Compare one homogeneous rule profile; old snapshots have the same JSON fields.
	rows, err := s.reader.QueryContext(ctx, `SELECT collected_at,quote_json FROM listing_snapshots WHERE rule_id=? AND collected_at>=?
 AND market_source=? AND json_extract(rule_config,'$.Slug')=? AND json_extract(rule_config,'$.Platform')=?
 AND json_extract(rule_config,'$.Crossplay')=? AND json_extract(rule_config,'$.Rank') IS ?
 AND json_extract(rule_config,'$.Side')=? AND json_extract(rule_config,'$.Status')=?
 AND json_extract(rule_config,'$.MinQuantity')=? AND json_extract(rule_config,'$.Charges') IS ?
 AND json_extract(rule_config,'$.AmberStars') IS ? AND json_extract(rule_config,'$.CyanStars') IS ?
 AND COALESCE(json_extract(rule_config,'$.Subtype'),'')=? AND COALESCE(json_extract(rule_config,'$.Mode'),'threshold')=? ORDER BY collected_at,id`,
		r.ID, since.UnixMilli(), r.Source, r.Slug, r.Platform, r.Crossplay, r.Rank, r.Side, r.Status, r.MinQuantity, r.Charges, r.AmberStars, r.CyanStars, r.Subtype, string(r.WatchMode()))
	if err != nil {
		return h, err
	}
	defer func() { _ = rows.Close() }()
	freq := make(map[int]int)
	var sum float64
	var lastAt int64
	for rows.Next() {
		var at int64
		var raw []byte
		var quote domain.Quote
		if err := rows.Scan(&at, &raw); err != nil {
			return h, err
		}
		if at == lastAt {
			continue
		}
		if err := json.Unmarshal(raw, &quote); err != nil {
			return h, err
		}
		stats, best := quote.Sell, quote.Sell.Min
		if r.Side == "buy" {
			stats, best = quote.Buy, quote.Buy.Max
		}
		if best == nil || stats.Min == nil || stats.Max == nil {
			continue
		}
		if h.Count == 0 {
			h.Min, h.Max, h.First, h.From = *stats.Min, *stats.Max, *best, time.UnixMilli(at)
		}
		h.Min, h.Max = min(h.Min, *stats.Min), max(h.Max, *stats.Max)
		h.To, h.Last = time.UnixMilli(at), *best
		h.Count++
		lastAt = at
		freq[*best]++
		sum += float64(*best)
	}
	if h.Count > 0 {
		sorted := make([]int, 0, len(freq))
		for price := range freq {
			sorted = append(sorted, price)
		}
		slices.Sort(sorted)
		pos := 0
		for _, price := range sorted {
			end := pos + freq[price]
			if (h.Count-1)/2 >= pos && (h.Count-1)/2 < end {
				h.Median += float64(price) / 2
			}
			if h.Count/2 >= pos && h.Count/2 < end {
				h.Median += float64(price) / 2
			}
			pos = end
		}
		h.Mean = sum / float64(h.Count)
	}
	return h, rows.Err()
}

type Health struct {
	Active, Paused, Sent, Failed int
	Pending, PendingReplies      int
	OldestPending                time.Time
}

func (s *Store) Health(ctx context.Context) (Health, error) {
	var h Health
	var oldest sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM rules WHERE removed=0 AND active=1),
 (SELECT count(*) FROM rules WHERE removed=0 AND active=0 AND completed_at IS NULL), (SELECT count(*) FROM notifications WHERE state='sent'),
 (SELECT count(*) FROM notifications WHERE state IN ('failed','uncertain')),
 (SELECT count(*) FROM notifications WHERE state IN ('queued','sending')),
 (SELECT min(created_at) FROM notifications WHERE state IN ('queued','sending')),
 (SELECT count(*) FROM bot_replies)`).Scan(&h.Active, &h.Paused, &h.Sent, &h.Failed, &h.Pending, &oldest, &h.PendingReplies)
	h.OldestPending = nullableTime(oldest)
	return h, err
}
func (s *Store) RuleOutcome(ctx context.Context, id string) (string, time.Time, error) {
	var outcome string
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT outcome,COALESCE(finished_at,started_at) FROM task_state WHERE rule_id=?`, id).Scan(&outcome, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}
	return outcome, time.UnixMilli(at), err
}
