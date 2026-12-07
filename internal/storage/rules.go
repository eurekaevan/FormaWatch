package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"formawatch/internal/domain"
)

var ErrRuleChanged = errors.New("rule no longer exists or has changed")
var ErrRuleLimit = errors.New("watch rule limit reached")

type RuleChange struct {
	Rule     domain.Rule
	Delete   bool
	Limit    int
	ResetLow bool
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
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rules(id,config,policy,active,low_since) VALUES (?,?,?,?,?)`,
					r.ID, string(raw), "", r.Enabled, lowSince(r, now)); err != nil {
					return err
				}
			}
		}
		at := now.UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='queued',updated_at=?,next_attempt=?,error='interrupted in flight'
   WHERE state='sending' AND low_event_id IS NOT NULL AND EXISTS(
    SELECT 1 FROM rules r WHERE r.id=notifications.rule_id AND r.removed=0)`, at, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='uncertain', updated_at=?, error='interrupted in flight' WHERE state='sending'`, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_state SET outcome='interrupted',finished_at=? WHERE outcome='running'`, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE order_state SET handled=0 WHERE EXISTS (
			SELECT 1 FROM notifications n WHERE n.rule_id=order_state.rule_id AND n.order_id=order_state.order_id
			AND n.state='queued' AND n.attempts=0 AND n.destination<>?)`, destination); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=? WHERE state='queued' AND low_event_id IS NULL AND
			(destination<>? OR EXISTS(SELECT 1 FROM rules r WHERE r.id=notifications.rule_id AND r.active=0))`, at, destination)
		return err
	})
}

func (s *Store) Rules(ctx context.Context) ([]domain.Rule, error) {
	return s.readRules(ctx, `SELECT config, revision, active FROM rules WHERE removed=0 ORDER BY id`)
}

func (s *Store) HistoryRules(ctx context.Context) ([]domain.Rule, error) {
	return s.readRules(ctx, `SELECT config,revision,active FROM rules WHERE removed=0 OR
   EXISTS (SELECT 1 FROM listing_snapshots ls WHERE ls.rule_id=rules.id) ORDER BY id`)
}

func (s *Store) readRules(ctx context.Context, query string) ([]domain.Rule, error) {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var rules []domain.Rule
	for rows.Next() {
		var rule domain.Rule
		var raw string
		var revision int64
		var enabled bool
		if err := rows.Scan(&raw, &revision, &enabled); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &rule); err != nil {
			return nil, fmt.Errorf("decode stored rule: %w", err)
		}
		rule.Revision, rule.Enabled = revision, enabled
		rules = append(rules, rule)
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
		if change.Delete || change.ResetLow {
			return ErrRuleChanged
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM rules WHERE removed=0`).Scan(&count); err != nil {
			return err
		}
		if change.Limit > 0 && count >= change.Limit {
			return ErrRuleLimit
		}
		inserted, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rules(id,config,policy,active,low_since) VALUES(?,?,?,?,?)`,
			r.ID, string(raw), "", r.Enabled, lowSince(r, now))
		return checkRuleChange(inserted, err)
	}

	var previous domain.Rule
	var previousJSON []byte
	err = tx.QueryRowContext(ctx, `SELECT config FROM rules WHERE id=? AND revision=? AND removed=0`, r.ID, r.Revision).Scan(&previousJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRuleChanged
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(previousJSON, &previous); err != nil {
		return err
	}
	if change.ResetLow && previous.WatchMode() != domain.NewLow {
		return ErrRuleChanged
	}
	reset := change.ResetLow || r.ResetsLowComparedTo(previous)
	res, err := tx.ExecContext(ctx, `UPDATE rules SET config=?, active=?, removed=?, revision=revision+1,
   low_since=CASE WHEN ? THEN ? ELSE low_since END WHERE id=? AND revision=? AND removed=0`,
		string(raw), r.Enabled && !change.Delete, change.Delete, reset, lowSince(r, now), r.ID, r.Revision)
	if err := checkRuleChange(res, err); err != nil {
		return err
	}
	if reset {
		if _, err := tx.ExecContext(ctx, `DELETE FROM low_watch_state WHERE rule_id=?`, r.ID); err != nil {
			return err
		}
	}

	// Prior sends retain their cooldown and dedup state. Pending, unsent
	// alerts are re-evaluated under the new revision on the next poll.
	if _, err := tx.ExecContext(ctx, `UPDATE order_state SET handled=0 WHERE rule_id=? AND EXISTS (
		SELECT 1 FROM notifications n WHERE n.rule_id=order_state.rule_id AND n.order_id=order_state.order_id
		AND n.state='queued' AND n.attempts=0)`, r.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=? WHERE rule_id=? AND state='queued' AND (low_event_id IS NULL OR ?)`,
		now.UnixMilli(), r.ID, change.Delete); err != nil {
		return err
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
