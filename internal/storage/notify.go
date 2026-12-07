package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type Notification struct {
	ID       int64
	Text     string
	Attempts int
}

func (s *Store) QueueMarketAlert(ctx context.Context, destination string, now, until time.Time) error {
	if destination == "" {
		return nil
	}
	at := now.UnixMilli()
	text := fmt.Sprintf("FormaWatch · Warframe Market API 返回 HTTP 403。已暂停请求，%s 之后将低频试探恢复。", until.UTC().Format(time.RFC3339))
	_, err := s.db.ExecContext(ctx, `INSERT INTO notifications (text,destination,state,created_at,updated_at,next_attempt,expires_at)
		SELECT ?,?,'queued',?,?,?,? WHERE NOT EXISTS
		(SELECT 1 FROM notifications WHERE rule_id IS NULL AND destination=? AND state IN ('queued','sending'))`,
		text, destination, at, at, at, until.UnixMilli(), destination)
	return err
}

func (s *Store) Claim(ctx context.Context, destination string, now time.Time) (Notification, time.Time, error) {
	var n Notification
	var next time.Time
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		at := now.UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE order_state SET handled=0 WHERE EXISTS (
			SELECT 1 FROM notifications n WHERE n.rule_id=order_state.rule_id AND n.order_id=order_state.order_id
			AND n.state='queued' AND n.attempts=0 AND n.expires_at<=?)`, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=?,error='expired'
			WHERE state='queued' AND expires_at<=?`, at, at); err != nil {
			return err
		}
		var due, blocked int64
		key := "telegram_until:" + destination
		err := tx.QueryRowContext(ctx, `SELECT id,text,attempts,next_attempt,COALESCE((SELECT value FROM service_state WHERE key=?),0)
			FROM notifications WHERE destination=? AND state='queued' ORDER BY next_attempt,id LIMIT 1`, key, destination).
			Scan(&n.ID, &n.Text, &n.Attempts, &due, &blocked)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if nextAt := max(due, blocked); nextAt > at {
			n = Notification{}
			next = time.UnixMilli(nextAt)
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='sending',attempts=attempts+1,updated_at=? WHERE id=?`, at, n.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE order_state SET last_attempt=? WHERE (rule_id,order_id)=
			(SELECT rule_id,order_id FROM notifications WHERE id=?)`, at, n.ID)
		n.Attempts++
		return err
	})
	return n, next, err
}

func (s *Store) Complete(ctx context.Context, n Notification, destination, state string, messageID int64, detail string, next, blockUntil, now time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if !blockUntil.IsZero() {
			_, err := tx.ExecContext(ctx, `INSERT INTO service_state VALUES (?,?)
				ON CONFLICT(key) DO UPDATE SET value=max(value,excluded.value)`,
				"telegram_until:"+destination, blockUntil.UnixMilli())
			if err != nil {
				return err
			}
		}
		// A fresher state may have arrived while sendMessage was on the wire.
		// When the observation replaced the alert, drop the outdated retry.
		_, err := tx.ExecContext(ctx, `UPDATE notifications SET
			state=CASE WHEN ?='queued' AND rule_id IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM order_state s WHERE s.rule_id=notifications.rule_id AND s.order_id=notifications.order_id
				AND s.qualifying=1 AND s.handled=1 AND s.present=1 AND s.last_seen>=?) THEN 'cancelled' ELSE ? END,
			message_id=NULLIF(?,0),error=?,next_attempt=?,updated_at=? WHERE id=? AND state='sending'`,
			state, now.Add(-30*time.Minute).UnixMilli(), state, messageID, detail, next.UnixMilli(), now.UnixMilli(), n.ID)
		return err
	})
}
