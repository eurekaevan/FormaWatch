package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

type LowState struct {
	Initial, Current, Lowest, Previous, Breaks int
	Initialized, Broken, Checked               time.Time
}

const lowStateSQL = `SELECT initial_price,current_price,lowest_price,previous_low,break_count,initialized_at,broken_at,checked_at
 FROM low_watch_state WHERE rule_id=?`

func scanLowState(row *sql.Row) (LowState, error) {
	var state LowState
	var initialized, checked int64
	var previous, broken sql.NullInt64
	err := row.Scan(&state.Initial, &state.Current, &state.Lowest, &previous, &state.Breaks, &initialized, &broken, &checked)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state.Previous = int(previous.Int64)
	state.Initialized = time.Unix(0, initialized)
	state.Checked = time.Unix(0, checked)
	if broken.Valid {
		state.Broken = time.Unix(0, broken.Int64)
	}
	return state, nil
}

func (s *Store) LowState(ctx context.Context, ruleID string) (LowState, error) {
	return scanLowState(s.db.QueryRowContext(ctx, lowStateSQL, ruleID))
}

func observeNewLow(ctx context.Context, tx *sql.Tx, r domain.Rule, item domain.Item, sample market.Snapshot,
	since int64, destination string, dry bool, result *Observation) (bool, error) {
	collected := sample.At
	order, found := r.LowestSell(sample.Orders)
	at := collected.UnixNano()
	if !found || (since != 0 && at < since) {
		return false, nil
	}
	state, err := scanLowState(tx.QueryRowContext(ctx, lowStateSQL, r.ID))
	if err != nil {
		return false, err
	}
	if state.Initial == 0 {
		if sample.Confirmation.IsEarly() {
			return false, nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO low_watch_state(rule_id,initial_price,current_price,lowest_price,initialized_at,checked_at)
   VALUES(?,?,?,?,?,?)`, r.ID, order.Platinum, order.Platinum, order.Platinum, at, at)
		return err == nil, err
	}
	if !collected.After(state.Checked) {
		return false, nil
	}
	if order.Platinum >= state.Lowest {
		_, err = tx.ExecContext(ctx, `UPDATE low_watch_state SET current_price=?,checked_at=? WHERE rule_id=?`, order.Platinum, at, r.ID)
		return err == nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE low_watch_state SET current_price=?,lowest_price=?,previous_low=?,broken_at=?,
   break_count=break_count+1,checked_at=? WHERE rule_id=?`, order.Platinum, order.Platinum, state.Lowest, at, at, r.ID); err != nil {
		return false, err
	}
	inserted, err := tx.ExecContext(ctx, `INSERT INTO low_price_events(rule_id,rule_revision,slug,order_id,initial_price,previous_low,new_low,collected_at,observation_source)
   VALUES(?,?,?,?,?,?,?,?,?)`, r.ID, max(r.Revision, 1), r.Slug, order.ID, state.Initial, state.Lowest, order.Platinum, at, sample.ObservationSource())
	if err != nil {
		return false, err
	}
	result.NewLow = true
	message := sample.Notice(domain.NewLowNotification(item, order, state.Initial, state.Lowest, collected), order.ID)
	if dry {
		result.Preview = []string{message}
	} else if destination != "" {
		event, err := inserted.LastInsertId()
		if err != nil {
			return false, err
		}
		ms := collected.UnixMilli()
		_, err = tx.ExecContext(ctx, `INSERT INTO notifications(rule_id,order_id,text,destination,state,created_at,updated_at,
    next_attempt,expires_at,rule_revision,low_event_id,observation_source) VALUES(?,NULL,?,?,'queued',?,?,?,0,?,?,?)`,
			r.ID, message, destination, queuedAt(sample), ms, ms, max(r.Revision, 1), event, sample.ObservationSource())
		if err != nil {
			return false, err
		}
		result.Queued = 1
	}
	return true, nil
}

func lowSince(r domain.Rule, now time.Time) int64 {
	if r.WatchMode() == domain.NewLow {
		return now.UnixNano()
	}
	return 0
}
