package storage

import (
	"context"
	"database/sql"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

func (s *Store) RealtimeEnabled(ctx context.Context) (bool, error) {
	var enabled bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM service_state WHERE key='realtime_enabled'),1)`).Scan(&enabled)
	return enabled, err
}

func (s *Store) RealtimeProfile(ctx context.Context, r domain.Rule) (itemID string, baseline int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(
		(SELECT NULLIF(COALESCE(json_extract(item,'$.ID'),json_extract(item,'$.id')),'') FROM catalog_items WHERE slug=?1),
		(SELECT item_id FROM items WHERE slug=?1 ORDER BY fetched_at DESC LIMIT 1),''),
		CASE ?2 WHEN 'new_low' THEN COALESCE((SELECT lowest_price FROM low_watch_state WHERE rule_id=?3),0)
		WHEN 'new_high' THEN CAST(COALESCE((SELECT baseline FROM strategy_state WHERE rule_id=?3),0) AS INTEGER) ELSE 0 END`,
		r.Slug, r.WatchMode(), r.ID).Scan(&itemID, &baseline)
	return
}

func (s *Store) ObservationTimes(ctx context.Context, id string) (scheduled, event time.Time, source string, err error) {
	var a, b sql.NullInt64
	err = s.db.QueryRowContext(ctx, `SELECT scheduled_at,event_at,event_source FROM rule_observations WHERE rule_id=?`, id).Scan(&a, &b, &source)
	if err == sql.ErrNoRows {
		err = nil
	}
	return nullableTime(a), nullableTime(b), source, err
}

func saveEventSource(ctx context.Context, tx *sql.Tx, id string, sample market.Snapshot) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO rule_observations(rule_id,event_source) VALUES(?,?)
		ON CONFLICT(rule_id) DO UPDATE SET event_source=excluded.event_source`, id, sample.ObservationSource())
	return err
}

func queuedAt(sample market.Snapshot) int64 {
	if sample.Confirmation.IsEarly() {
		return time.Now().UnixMilli()
	}
	return sample.At.UnixMilli()
}
