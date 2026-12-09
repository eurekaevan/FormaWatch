package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

func (s *Store) SyncRules(ctx context.Context, rules []domain.Rule, destination string, now time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		at := now.UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE rules SET active=0`); err != nil {
			return err
		}
		for _, r := range rules {
			raw, err := json.Marshal(r)
			if err != nil {
				return err
			}
			policy := r
			policy.Enabled, policy.Interval, policy.Cooldown = false, 0, 0
			policy.Execution, policy.Priority = "", 0
			policyRaw, err := json.Marshal(policy)
			if err != nil {
				return err
			}
			hash := fmt.Sprintf("%x", sha256.Sum256(append(policyRaw, destination...)))
			if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=?
				WHERE rule_id=? AND state='queued' AND EXISTS (SELECT 1 FROM rules WHERE id=? AND policy<>?)`, at, r.ID, r.ID, hash); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM order_state WHERE rule_id=? AND
				EXISTS (SELECT 1 FROM rules WHERE id=? AND policy<>?)`, r.ID, r.ID, hash); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO rules(id,config,policy,active,created_at) VALUES (?,?,?,?,?)
				ON CONFLICT(id) DO UPDATE SET config=excluded.config,policy=excluded.policy,active=excluded.active AND rules.completed_at IS NULL AND rules.removed=0`, r.ID, string(raw), hash, r.Enabled, at); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='uncertain',updated_at=?,error='interrupted in flight'
			WHERE state='sending'`, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_state SET outcome='interrupted',finished_at=? WHERE outcome='running'`, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE order_state SET handled=0 WHERE EXISTS
			(SELECT 1 FROM notifications n JOIN rules r ON r.id=n.rule_id WHERE r.active=0 AND n.state='queued' AND n.attempts=0
			AND n.rule_id=order_state.rule_id AND n.order_id=order_state.order_id)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=? WHERE state='queued' AND
			(destination<>? OR EXISTS (SELECT 1 FROM rules WHERE id=rule_id AND active=0))`, at, destination)
		return err
	})
}

type Observation struct {
	Quote                                             domain.Quote
	NewOrders, PriceChanges, ThresholdEntries, Queued int
	NewLow                                            bool
	Event                                             bool
	Preview                                           []string
}

type orderState struct {
	price               int
	qualifying, handled bool
	lastAttempt         int64
}

func (s *Store) Observe(ctx context.Context, r domain.Rule, item domain.Item, version string, orders []domain.Order, collected time.Time, destination string, dry bool) (Observation, error) {
	return s.ObserveSnapshot(ctx, r, item, market.Snapshot{At: collected, Version: version, Orders: orders}, destination, dry)
}

func (s *Store) ObserveSnapshot(ctx context.Context, r domain.Rule, item domain.Item, sample market.Snapshot, destination string, dry bool) (Observation, error) {
	orders, collected := sample.Orders, sample.At
	result := Observation{Quote: domain.Summarize(r, orders)}
	buy, sell := r.BestListings(orders)
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var since, strategySince int64
		if r.Revision != 0 || r.WatchMode() == domain.NewLow || r.WatchMode().Intelligent() {
			var current int64
			err := tx.QueryRowContext(ctx, `SELECT revision,low_since,strategy_since FROM rules WHERE id=? AND active=1 AND removed=0`, r.ID).Scan(&current, &since, &strategySince)
			if errors.Is(err, sql.ErrNoRows) || err == nil && current != max(r.Revision, 1) {
				return ErrRuleChanged
			}
			if err != nil {
				return err
			}
		}
		early := sample.Confirmation.IsEarly()
		if early {
			var enabled bool
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM service_state WHERE key='realtime_enabled'),1)`).Scan(&enabled); err != nil {
				return err
			}
			if !enabled || r.ExecutionMode() != "hybrid" || !r.SupportsRealtime() {
				return ErrRuleChanged
			}
		}
		if early || !sample.Cached && sample.ObservationSource() == market.Scheduled {
			var scheduledAt, eventAt any
			if early {
				eventAt = collected.UnixMilli()
			} else {
				scheduledAt = collected.UnixMilli()
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO rule_observations(rule_id,scheduled_at,event_at)
				VALUES(?,?,?) ON CONFLICT(rule_id) DO UPDATE SET
				scheduled_at=COALESCE(excluded.scheduled_at,scheduled_at),event_at=COALESCE(excluded.event_at,event_at)`,
				r.ID, scheduledAt, eventAt); err != nil {
				return err
			}
		}
		if r.WatchMode().Intelligent() {
			if sample.Cached {
				return nil
			}
			best := sell
			if r.Side == "buy" {
				best = buy
			}
			if err := observeStrategy(ctx, tx, r, item, sample, best, strategySince, destination, dry, &result); err != nil {
				return err
			}
			if result.Event {
				if err := saveEventSource(ctx, tx, r.ID, sample); err != nil {
					return err
				}
			}
			return savePriceSample(ctx, tx, r, sample, buy, sell)
		}
		if err := savePriceSample(ctx, tx, r, sample, buy, sell); err != nil {
			return err
		}
		at := collected.UnixMilli()
		ruleJSON, err := json.Marshal(r)
		if err != nil {
			return err
		}
		quote, err := json.Marshal(result.Quote)
		if err != nil {
			return err
		}
		if r.WatchMode() == domain.NewLow {
			if err := observeNewLow(ctx, tx, r, item, sample, since, destination, dry, &result); err != nil {
				return err
			}
		} else if err := observeThreshold(ctx, tx, r, item, sample, destination, dry, &result); err != nil {
			return err
		}
		if result.NewLow || result.Queued > 0 || len(result.Preview) > 0 {
			if err := saveEventSource(ctx, tx, r.ID, sample); err != nil {
				return err
			}
		}
		if early {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO listing_snapshots
			(rule_id,collected_at,market_source,rule_config,api_version,quote_json,new_orders,price_changes,threshold_entries)
			SELECT ?,?,?,?,?,?,?,?,? WHERE NOT EXISTS (
			 SELECT 1 FROM listing_snapshots WHERE rule_id=? AND collected_at=? AND rule_config=?)`, r.ID, at, r.Source, string(ruleJSON), sample.Version, string(quote),
			result.NewOrders, result.PriceChanges, result.ThresholdEntries, r.ID, at, string(ruleJSON))
		return err
	})
	return result, err
}

func observeThreshold(ctx context.Context, tx *sql.Tx, r domain.Rule, item domain.Item, sample market.Snapshot,
	destination string, dry bool, result *Observation) error {
	collected, orders := sample.At, sample.Orders
	at := collected.UnixMilli()
	expires := collected.Add(min(2*r.Interval, 30*time.Minute)).UnixMilli()
	available := 0
	if destination != "" {
		var queued int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM notifications WHERE state IN ('queued','sending') AND low_event_id IS NULL`).Scan(&queued); err != nil {
			return err
		}
		available = min(20, max(0, 1000-queued))
	}
	// Prefer the most favorable orders when a large batch hits the threshold.
	ordered := slices.Clone(orders)
	slices.SortStableFunc(ordered, func(a, b domain.Order) int {
		if r.Side == "buy" {
			return b.Platinum - a.Platinum
		}
		return a.Platinum - b.Platinum
	})
	for _, o := range ordered {
		if o.Side != r.Side {
			continue
		}
		change, err := observeOrder(ctx, tx, r, item, o, sample, expires, destination, available, dry && len(result.Preview) < 20)
		if err != nil {
			return err
		}
		result.NewOrders += change.NewOrders
		result.PriceChanges += change.PriceChanges
		result.ThresholdEntries += change.ThresholdEntries
		result.Queued += change.Queued
		available -= change.Queued
		result.Preview = append(result.Preview, change.Preview...)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE order_state SET handled=0 WHERE rule_id=? AND last_seen<>? AND EXISTS
			(SELECT 1 FROM notifications n WHERE n.rule_id=order_state.rule_id AND n.order_id=order_state.order_id
			AND n.state='queued' AND n.attempts=0)`, r.ID, at); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=? WHERE rule_id=? AND state='queued'
			AND EXISTS (SELECT 1 FROM order_state s WHERE s.rule_id=notifications.rule_id AND s.order_id=notifications.order_id AND s.last_seen<>?)`,
		at, r.ID, at); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE order_state SET present=0 WHERE rule_id=? AND present=1 AND last_seen<>?`, r.ID, at); err != nil {
		return err
	}
	return nil
}

func observeOrder(ctx context.Context, tx *sql.Tx, r domain.Rule, item domain.Item, o domain.Order, sample market.Snapshot, expires int64, destination string, available int, dry bool) (Observation, error) {
	var result Observation
	var previous orderState
	collected := sample.At
	at := collected.UnixMilli()
	err := tx.QueryRowContext(ctx, `SELECT price,qualifying,handled,last_attempt FROM order_state WHERE rule_id=? AND order_id=?`,
		r.ID, o.ID).Scan(&previous.price, &previous.qualifying, &previous.handled, &previous.lastAttempt)
	fresh := errors.Is(err, sql.ErrNoRows)
	if err != nil && !fresh {
		return result, err
	}
	if fresh {
		result.NewOrders++
	}
	matches := r.Matches(o)
	if matches && !previous.qualifying {
		result.ThresholdEntries++
	}
	changed := !fresh && previous.price != o.Platinum
	if changed {
		result.PriceChanges++
	}
	handled := previous.handled && matches && previous.qualifying && !changed
	if previous.qualifying && (!matches || changed) {
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=?
			WHERE rule_id=? AND order_id=? AND state='queued'`, at, r.ID, o.ID); err != nil {
			return result, err
		}
	}
	if matches && handled {
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET expires_at=?,text=CASE WHEN observation_source IN ('realtime','reconciliation') THEN text ELSE ? END
			WHERE rule_id=? AND order_id=? AND state='queued'`, expires, domain.Notification(item, r, o, collected), r.ID, o.ID); err != nil {
			return result, err
		}
	}
	if matches && !handled && (previous.lastAttempt == 0 || at-previous.lastAttempt >= r.Cooldown.Milliseconds()) {
		if dry {
			result.Preview = []string{sample.Notice(domain.Notification(item, r, o, collected), o.ID)}
			handled = true
		} else if available > 0 {
			insert, err := tx.ExecContext(ctx, `INSERT INTO notifications (rule_id,order_id,text,destination,state,created_at,updated_at,next_attempt,expires_at,rule_revision,price,item_slug,observation_source)
				VALUES (?,?,?,?,'queued',?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				r.ID, o.ID, sample.Notice(domain.Notification(item, r, o, collected), o.ID), destination, queuedAt(sample), at, at, expires, max(r.Revision, 1), o.Platinum, r.Slug, sample.ObservationSource())
			if err != nil {
				return result, err
			}
			n, err := insert.RowsAffected()
			if err != nil {
				return result, err
			}
			result.Queued = int(n)
			handled = n > 0
		}
	}
	payload, err := json.Marshal(o)
	if err != nil {
		return result, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO order_state (rule_id,order_id,price,qualifying,handled,last_seen,payload) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(rule_id,order_id) DO UPDATE SET price=excluded.price,qualifying=excluded.qualifying,
		handled=excluded.handled,last_seen=excluded.last_seen,present=1,payload=excluded.payload`,
		r.ID, o.ID, o.Platinum, matches, handled, at, string(payload))
	return result, err
}
