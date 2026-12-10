package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

const strategyStateColumns = "collected_at,valid_at,current_price,baseline,anomaly_price,sample_count,covered_ms,sufficient"

type StrategyState struct {
	Collected, ValidAt time.Time
	Current, Anomaly   int
	Baseline           float64
	Count              int
	Coverage           time.Duration
	Sufficient         bool
}

func scanStrategy(row interface{ Scan(...any) error }) (StrategyState, error) {
	var state StrategyState
	var at, valid, covered int64
	var current sql.NullInt64
	err := row.Scan(&at, &valid, &current, &state.Baseline, &state.Anomaly, &state.Count, &covered, &state.Sufficient)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state.Collected, state.Current = time.UnixMilli(at), int(current.Int64)
	if valid != 0 {
		state.ValidAt = time.UnixMilli(valid)
	}
	state.Coverage = time.Duration(covered) * time.Millisecond
	return state, nil
}

func (s *Store) StrategyState(ctx context.Context, id string) (StrategyState, error) {
	return scanStrategy(s.db.QueryRowContext(ctx, "SELECT "+strategyStateColumns+" FROM strategy_state WHERE rule_id=?", id))
}

func observeStrategy(ctx context.Context, tx *sql.Tx, r domain.Rule, item domain.Item, sample market.Snapshot, best domain.BestListing,
	since int64, destination string, dry bool, result *Observation) (bool, error) {
	at := sample.At.UnixMilli()
	collected := time.UnixMilli(at)
	if at < since {
		return false, nil
	}
	state, err := scanStrategy(tx.QueryRowContext(ctx, "SELECT "+strategyStateColumns+" FROM strategy_state WHERE rule_id=?", r.ID))
	if err != nil || !collected.After(state.Collected) {
		return false, err
	}
	series := r.SeriesKey(r.Side)
	var conflicting bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM price_samples WHERE series=?1 AND collected_at=?2 AND price IS NOT NULLIF(?3,0))`,
		series, at, best.Order.Platinum).Scan(&conflicting); err != nil || conflicting {
		return false, err
	}
	var distribution domain.Distribution
	var cutoff float64
	var reason string
	baseline := state.Baseline
	policy := r.SignalSettings()
	switch r.WatchMode() {
	case domain.NewHigh:
		if state.Baseline == 0 && sample.Confirmation.IsEarly() {
			return false, nil
		}
		price := float64(best.Order.Platinum)
		if price > state.Baseline {
			if state.Baseline > 0 {
				reason = "higher_bid"
			}
			state.Baseline, state.Sufficient = price, true
		}
	case domain.RollingLow:
		var low, first, last sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT count(*),min(price),min(collected_at),max(collected_at) FROM price_samples
			WHERE series=? AND collected_at>=? AND collected_at<? AND price IS NOT NULL`,
			series, collected.Add(-policy.Window()).UnixMilli(), at).Scan(&state.Count, &low, &first, &last); err != nil {
			return false, err
		}
		state.Baseline, state.Coverage = float64(low.Int64), time.Duration(last.Int64-first.Int64)*time.Millisecond
		state.Sufficient = policy.Ready(state.Count, state.Coverage, r.WatchMode())
		baseline = state.Baseline
		if state.Sufficient && best.Count > 0 && float64(best.Order.Platinum) < state.Baseline {
			reason = "window_low"
		}
	case domain.SmartLow:
		history, err := readSeries(ctx, tx, series, collected.Add(-policy.Window()), collected)
		if err != nil {
			return false, err
		}
		state.Count = len(history.Points)
		state.Coverage = history.Last.Sub(history.First)
		state.Sufficient = policy.Ready(state.Count, state.Coverage, r.WatchMode())
		distribution = domain.SummarizePrices(history.Points)
		state.Baseline, baseline = distribution.Median, distribution.Median
		if !state.Sufficient {
			state.Anomaly = 0
		} else if best.Count > 0 {
			cutoff = distribution.P10
			if policy.Percentile != 10 {
				cutoff = domain.PriceQuantile(history.Points, policy.Percentile)
			}
			state.Anomaly, reason = policy.SmartSignal(best.Order.Platinum, state.Anomaly, distribution.Median, cutoff)
		}
	}
	validAt := int64(0)
	if !state.ValidAt.IsZero() {
		validAt = state.ValidAt.UnixMilli()
	}
	if best.Count > 0 {
		state.Current, validAt = best.Order.Platinum, at
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO strategy_state(rule_id,`+strategyStateColumns+`)
		VALUES(?,?,?,NULLIF(?,0),?,?,?,?,?) ON CONFLICT(rule_id) DO UPDATE SET
		collected_at=excluded.collected_at,valid_at=excluded.valid_at,current_price=excluded.current_price,baseline=excluded.baseline,
		anomaly_price=excluded.anomaly_price,sample_count=excluded.sample_count,covered_ms=excluded.covered_ms,sufficient=excluded.sufficient`,
		r.ID, at, validAt, state.Current, state.Baseline, state.Anomaly, state.Count, state.Coverage.Milliseconds(), state.Sufficient); err != nil || reason == "" {
		return err == nil, err
	}
	result.Event, result.Queued, result.Preview, err = recordStrategyEvent(ctx, tx, r, item, sample, best.Order, baseline, state, distribution, cutoff, since, reason, destination, dry)
	return err == nil, err
}

func recordStrategyEvent(ctx context.Context, tx *sql.Tx, r domain.Rule, item domain.Item, sample market.Snapshot,
	order domain.Order, baseline float64, state StrategyState, distribution domain.Distribution, cutoff float64, since int64, reason, destination string, dry bool) (bool, int, []string, error) {
	collected := sample.At
	at := collected.UnixMilli()
	stats, err := json.Marshal(struct {
		domain.Distribution
		Policy domain.SignalPolicy
		Cutoff float64
	}{distribution, r.SignalSettings(), cutoff})
	if err != nil {
		return false, 0, nil, err
	}
	status := "disabled"
	if dry {
		status = "preview"
	} else if destination != "" {
		status = "queued"
		var recent, queued int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM price_events WHERE rule_id=? AND collected_at>? AND collected_at>=?
			AND delivery_status IN ('queued','sending','sent','failed','uncertain')),
			(SELECT count(*) FROM notifications WHERE state IN ('queued','sending') AND low_event_id IS NULL)`,
			r.ID, collected.Add(-r.Cooldown).UnixMilli(), since).Scan(&recent, &queued); err != nil {
			return false, 0, nil, err
		}
		switch {
		case recent != 0:
			status = "cooldown"
		case queued >= 1000:
			status = "capacity"
		}
	}
	var id int64
	message := sample.Notice(domain.IntelligenceNotification(item, r, order, collected, baseline, state.Count, state.Coverage, distribution, cutoff, reason), order.ID)
	whisperName := item.EnglishName
	if whisperName == "" {
		whisperName = item.Name
	}
	if trade := domain.TradeCommand(whisperName, order); trade != "" {
		message += "\n<code>" + strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(trade) + "</code>"
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO price_events(rule_id,rule_revision,strategy,slug,series,collected_at,price,baseline,statistics,
		sample_count,covered_ms,reason,summary,delivery_status,observation_source) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING RETURNING id`,
		r.ID, max(r.Revision, 1), r.WatchMode(), r.Slug, r.SeriesKey(r.Side), at, order.Platinum, baseline, string(stats),
		state.Count, state.Coverage.Milliseconds(), reason, message, status, sample.ObservationSource()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil, nil
	}
	if err != nil {
		return false, 0, nil, err
	}
	if status == "preview" || status == "queued" {
		if dry {
			return true, 0, []string{message}, nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notifications(rule_id,text,destination,state,created_at,updated_at,
			next_attempt,expires_at,rule_revision,price,item_slug,price_event_id,observation_source) VALUES(?,?,?,'queued',?,?,?,0,?,?,?,?,?)`,
			r.ID, message, destination, queuedAt(sample), at, at, max(r.Revision, 1), order.Platinum, r.Slug, id, sample.ObservationSource()); err != nil {
			return false, 0, nil, err
		}
		return true, 1, nil, nil
	}
	return true, 0, nil, nil
}
