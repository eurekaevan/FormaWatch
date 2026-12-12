package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"formawatch/internal/domain"
)

var ErrRuleChanged = errors.New("rule no longer exists or has changed")

type EquivalentRule struct{ Rule domain.Rule }

func (e *EquivalentRule) Error() string { return "an equivalent rule already exists" }

var ErrRuleLimit = errors.New("watch rule limit reached")

type RuleChange struct {
	Rule       domain.Rule
	Delete     bool
	Limit      int
	ResetLow   bool
	Unique     bool
	Complete   bool
	Reactivate bool
	BatchState string
	TradePrice *int
}

// BootstrapRules imports missing IDs once. Existing v0.1 rules and their
// associated state remain authoritative, including paused rules.
func (s *Store) BootstrapRules(ctx context.Context, seed []domain.Rule, destination string, now time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		marker, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO service_state VALUES ('rules_bootstrapped',1)`)
		if err != nil {
			return err
		}
		count, err := marker.RowsAffected()
		if err != nil {
			return err
		}
		if count != 0 {
			for _, r := range seed {
				raw, err := json.Marshal(r)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rules(id,config,policy,active,low_since,created_at,strategy_since) VALUES (?,?,?,?,?,?,?)`,
					r.ID, string(raw), "", r.Enabled, lowSince(r, now), now.UnixMilli(), now.UnixMilli()); err != nil {
					return err
				}
			}
		}
		at := now.UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='queued',updated_at=?,next_attempt=?,error='interrupted in flight'
   WHERE state='sending' AND destination=? AND (low_event_id IS NOT NULL OR price_event_id IS NOT NULL) AND suppress_retry=0 AND EXISTS(
    SELECT 1 FROM rules r WHERE r.id=notifications.rule_id AND r.removed=0 AND r.completed_at IS NULL)`, at, at, destination); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='uncertain', updated_at=?, error='interrupted in flight' WHERE state='sending'`, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_state SET outcome='interrupted',finished_at=? WHERE outcome='running'`, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE order_state SET handled=0 WHERE (rule_id,order_id) IN (
			SELECT n.rule_id,n.order_id FROM notifications n LEFT JOIN rules r ON r.id=n.rule_id
			WHERE n.state='queued' AND n.attempts=0 AND n.rule_id IS NOT NULL AND n.order_id IS NOT NULL
			AND (n.destination<>? OR r.active=0))`, destination); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=? WHERE state='queued' AND
			(destination<>? OR (low_event_id IS NULL AND price_event_id IS NULL AND EXISTS(SELECT 1 FROM rules r WHERE r.id=notifications.rule_id AND r.active=0)))`, at, destination)
		return err
	})
}

const ruleColumns = "config,revision,active,completed_at,created_at,trade_price,removed"

func scanRule(row interface{ Scan(...any) error }) (domain.Rule, error) {
	var r domain.Rule
	var raw []byte
	var revision int64
	var enabled, removed bool
	var completed, created sql.NullInt64
	var price *int
	if err := row.Scan(&raw, &revision, &enabled, &completed, &created, &price, &removed); err != nil {
		return r, err
	}
	err := json.Unmarshal(raw, &r)
	r.Revision, r.Enabled, r.Removed, r.TradePrice = revision, enabled, removed, price
	r.CompletedAt, r.CreatedAt = nullableTime(completed), nullableTime(created)
	return r, err
}

func nullableTime(value sql.NullInt64) time.Time {
	if !value.Valid {
		return time.Time{}
	}
	return time.UnixMilli(value.Int64)
}

func (s *Store) Rule(ctx context.Context, id string, historical bool) (domain.Rule, error) {
	r, err := scanRule(s.db.QueryRowContext(ctx, "SELECT "+ruleColumns+" FROM rules WHERE id=? AND (removed=0 OR ?)", id, historical))
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}

func (s *Store) Rules(ctx context.Context) ([]domain.Rule, error) {
	return readRules(ctx, s.db, " WHERE removed=0 ORDER BY id")
}

func (s *Store) HistoryRules(ctx context.Context) ([]domain.Rule, error) {
	return readRules(ctx, s.db, ` WHERE removed=0 OR
   EXISTS (SELECT 1 FROM listing_snapshots ls WHERE ls.rule_id=rules.id) OR
   EXISTS (SELECT 1 FROM price_events pe WHERE pe.rule_id=rules.id) ORDER BY id`)
}

func (s *Store) ItemRules(ctx context.Context, slug string) ([]domain.Rule, error) {
	return readRules(ctx, s.db, ` WHERE removed=0 AND json_extract(config,'$.Slug')=? ORDER BY active DESC,id`, slug)
}

func readRules(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, suffix string, args ...any) ([]domain.Rule, error) {
	rows, err := db.QueryContext(ctx, "SELECT "+ruleColumns+" FROM rules"+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var rules []domain.Rule
	for rows.Next() {
		r, err := scanRule(rows)
		if err != nil {
			return nil, fmt.Errorf("decode stored rule: %w", err)
		}
		rules = append(rules, r)
	}
	return rules, rows.Err()
}

func (s *Store) ChangeRule(ctx context.Context, change RuleChange, now time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		return changeRule(ctx, tx, change, now)
	})
}

func changeRule(ctx context.Context, tx *sql.Tx, change RuleChange, now time.Time) error {
	r := change.Rule
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if r.Revision == 0 {
		if change.Delete || change.ResetLow || change.Complete || change.Reactivate {
			return ErrRuleChanged
		}
		if change.Unique {
			matches, err := readRules(ctx, tx, ` WHERE removed=0 AND json_extract(config,'$.Slug')=? ORDER BY active DESC,completed_at IS NOT NULL,id`, r.Slug)
			if err != nil {
				return err
			}
			for _, existing := range matches {
				if existing.EquivalentTo(r) {
					return &EquivalentRule{Rule: existing}
				}
			}
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM rules WHERE removed=0`).Scan(&count); err != nil {
			return err
		}
		if change.Limit > 0 && count >= change.Limit {
			return ErrRuleLimit
		}
		inserted, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rules(id,config,policy,active,low_since,created_at,strategy_since) VALUES(?,?,?,?,?,?,?)`,
			r.ID, string(raw), "", r.Enabled, lowSince(r, now), now.UnixMilli(), now.UnixMilli())
		return checkRuleChange(inserted, err)
	}

	previous, err := scanRule(tx.QueryRowContext(ctx, "SELECT "+ruleColumns+" FROM rules WHERE id=? AND revision=? AND removed=0", r.ID, r.Revision))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRuleChanged
	}
	if err != nil {
		return err
	}
	if change.BatchState != "" && previous.Lifecycle() != change.BatchState ||
		change.ResetLow && previous.WatchMode() != domain.NewLow && previous.WatchMode() != domain.NewHigh ||
		change.Complete && !previous.CompletedAt.IsZero() ||
		change.Reactivate && previous.CompletedAt.IsZero() {
		return ErrRuleChanged
	}
	var completed any
	price := previous.TradePrice
	switch {
	case change.Complete:
		completed, price = now.UnixMilli(), change.TradePrice
	case change.Reactivate:
		price = nil
	case !previous.CompletedAt.IsZero():
		completed = previous.CompletedAt.UnixMilli()
	}
	active := r.Enabled && !change.Delete && completed == nil
	reset := change.ResetLow && previous.WatchMode() == domain.NewLow || r.ResetsLowComparedTo(previous)
	resetStrategy := (r.WatchMode().Intelligent() || previous.WatchMode().Intelligent()) &&
		(change.ResetLow || r.WatchMode() != previous.WatchMode() || r.SeriesKey(r.Side) != previous.SeriesKey(previous.Side) ||
			r.SignalSettings() != previous.SignalSettings())
	res, err := tx.ExecContext(ctx, `UPDATE rules SET config=?, active=?, removed=?, revision=revision+1,
   completed_at=?,trade_price=?,low_since=CASE WHEN ? THEN ? ELSE low_since END,
	strategy_since=CASE WHEN ? THEN ? ELSE strategy_since END WHERE id=? AND revision=? AND removed=0`,
		string(raw), active, change.Delete, completed, price, reset, lowSince(r, now), resetStrategy, now.UnixMilli(), r.ID, r.Revision)
	if err := checkRuleChange(res, err); err != nil {
		return err
	}
	if reset || change.Delete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM low_watch_state WHERE rule_id=?`, r.ID); err != nil {
			return err
		}
	}

	if resetStrategy || change.Delete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM strategy_state WHERE rule_id=?`, r.ID); err != nil {
			return err
		}
	}
	if change.Delete {
		for _, table := range []string{"task_state", "rule_observations"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rule_id=?`, r.ID); err != nil {
				return err
			}
		}
	}

	// Execution policy is not a change to order qualification. Carry pending
	// threshold alerts into its new revision along with the existing records.
	if !change.Delete && !change.Complete && !change.Reactivate && !change.ResetLow && (r.Execution != previous.Execution || r.Priority != previous.Priority) {
		same := r
		same.Execution, same.Priority = previous.Execution, previous.Priority
		same.Revision, same.CreatedAt, same.CompletedAt, same.TradePrice, same.Removed = previous.Revision, previous.CreatedAt, previous.CompletedAt, previous.TradePrice, previous.Removed
		if reflect.DeepEqual(same, previous) {
			if _, err := tx.ExecContext(ctx, `UPDATE notifications SET rule_revision=? WHERE state IN ('queued','sending') AND rule_id=? AND rule_revision=?`,
				r.Revision+1, r.ID, r.Revision); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE task_state SET outcome='interrupted',finished_at=? WHERE rule_id=? AND outcome='running'`, now.UnixMilli(), r.ID)
			return err
		}
	}

	// Prior sends retain their cooldown and dedup state. Pending, unsent
	// alerts are re-evaluated under the new revision on the next poll.
	if _, err := tx.ExecContext(ctx, `UPDATE order_state SET handled=0 WHERE rule_id=? AND (rule_id,order_id) IN (
		SELECT rule_id,order_id FROM notifications
		WHERE state IN ('queued','sending') AND state='queued' AND rule_id=? AND order_id IS NOT NULL AND attempts=0)`, r.ID, r.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=? WHERE state IN ('queued','sending') AND state='queued' AND rule_id=? AND
		((low_event_id IS NULL AND price_event_id IS NULL) OR ? OR (price_event_id IS NOT NULL AND ?))`,
		now.UnixMilli(), r.ID, change.Delete || change.Complete, resetStrategy); err != nil {
		return err
	}
	if !change.Delete && !change.Complete {
		if _, err := tx.ExecContext(ctx, `UPDATE rule_observations SET scheduled_at=NULL WHERE rule_id=?`, r.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET rule_revision=? WHERE state IN ('queued','sending') AND rule_id=?
			AND (low_event_id IS NOT NULL OR (price_event_id IS NOT NULL AND NOT ?))`, r.Revision+1, r.ID, resetStrategy); err != nil {
			return err
		}
	}
	if change.Complete || change.Delete || resetStrategy {
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET suppress_retry=1 WHERE rule_id=? AND state='sending' AND (? OR price_event_id IS NOT NULL)`, r.ID, change.Complete || change.Delete); err != nil {
			return err
		}
	}

	_, err = tx.ExecContext(ctx, `UPDATE task_state SET outcome='interrupted',finished_at=? WHERE rule_id=? AND outcome='running'`,
		now.UnixMilli(), r.ID)
	return err
}

func checkRuleChange(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrRuleChanged
	}
	return nil
}

func (s *Store) StartRule(ctx context.Context, r domain.Rule, at time.Time) error {
	if r.Revision == 0 {
		return s.Start(ctx, r.ID, at)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO task_state SELECT id,?,NULL,'running','' FROM rules WHERE id=? AND revision=? AND active=1
		ON CONFLICT(rule_id) DO UPDATE SET started_at=excluded.started_at,finished_at=NULL,outcome='running',detail=''`,
		at.UnixMilli(), r.ID, r.Revision)
	return checkRuleChange(res, err)
}

func (s *Store) FinishRule(ctx context.Context, r domain.Rule, outcome, detail string, at time.Time) error {
	if r.Revision == 0 {
		return s.Finish(ctx, r.ID, outcome, detail, at)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE task_state SET finished_at=?,outcome=?,detail=? WHERE rule_id=?
		AND EXISTS(SELECT 1 FROM rules WHERE id=? AND revision=? AND active=1)`, at.UnixMilli(), outcome, detail, r.ID, r.ID, r.Revision)
	return err
}
