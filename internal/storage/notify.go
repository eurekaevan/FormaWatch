package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type Notification struct {
	Digest       bool
	Recipient    int64
	Source       string
	QueuedAt     time.Time
	ID           int64
	Text         string
	Attempts     int
	RuleID, Slug string
	Revision     int64
	NewLow       bool
	PriceEvent   bool
	EventID      *int64
	EventKind    string
}

func (s *Store) QueueMarketAlert(ctx context.Context, destination string, now, until time.Time) error {
	if destination == "" {
		return nil
	}
	at := now.UnixMilli()
	text := fmt.Sprintf("⚠️ <b>FormaWatch · 市场访问受限（HTTP 403）</b>\n\n<blockquote>Warframe Market API 返回 HTTP 403，已自动暂停请求。\n🕒 <b>试探恢复时间</b>：<code>%s</code> 之后低频试探恢复。</blockquote>", until.UTC().Format(time.RFC3339))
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
		if _, err := tx.ExecContext(ctx, `UPDATE order_state SET handled=0 WHERE (rule_id,order_id) IN (
			SELECT rule_id,order_id FROM notifications
			WHERE state='queued' AND rule_id IS NOT NULL AND order_id IS NOT NULL
			AND low_event_id IS NULL AND attempts=0 AND expires_at<=?)`, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='cancelled',updated_at=?,error='expired'
			WHERE state='queued' AND low_event_id IS NULL AND price_event_id IS NULL AND expires_at<=?`, at, at); err != nil {
			return err
		}
		var due, blocked, queuedAt int64
		key := "telegram_until:" + destination
		err := tx.QueryRowContext(ctx, `SELECT n.id,n.text,n.attempts,n.next_attempt,COALESCE((SELECT value FROM service_state WHERE key=?),0)
			 ,COALESCE(n.rule_id,''),n.rule_revision,COALESCE(e.slug,n.item_slug,json_extract(r.config,'$.Slug'),''),n.low_event_id IS NOT NULL,n.price_event_id IS NOT NULL,n.observation_source,n.created_at,
			COALESCE(n.price_event_id,n.low_event_id,CASE WHEN n.rule_id IS NOT NULL THEN n.id END),
			CASE WHEN n.price_event_id IS NOT NULL THEN 'price_event' WHEN n.low_event_id IS NOT NULL THEN 'new_low' WHEN n.rule_id IS NOT NULL THEN 'notice' ELSE '' END
   FROM notifications n LEFT JOIN rules r ON n.rule_id=r.id LEFT JOIN low_price_events e ON n.low_event_id=e.id
   WHERE n.destination=? AND n.state='queued' ORDER BY n.next_attempt,n.id LIMIT 1`, key, destination).
			Scan(&n.ID, &n.Text, &n.Attempts, &due, &blocked, &n.RuleID, &n.Revision, &n.Slug, &n.NewLow, &n.PriceEvent, &n.Source, &queuedAt, &n.EventID, &n.EventKind)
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
		n.QueuedAt = time.UnixMilli(queuedAt)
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
		nextMS := int64(0)
		if !next.IsZero() {
			nextMS = next.UnixMilli()
		}
		if n.Digest {
			_, err := tx.ExecContext(ctx, `UPDATE digest_deliveries SET state=CASE WHEN ?='queued' AND NOT EXISTS(
                SELECT 1 FROM digest_preferences p WHERE p.bot=digest_deliveries.bot AND p.user_id=digest_deliveries.user_id AND p.enabled=1 AND p.revision=digest_deliveries.preference_revision
            ) THEN 'cancelled' ELSE ? END,message_id=NULLIF(?,0),error=?,next_attempt=?,updated_at=? WHERE id=? AND state='sending'`,
				state, state, messageID, detail, nextMS, now.UnixMilli(), n.ID)
			return err
		}
		// A fresher state may have arrived while sendMessage was on the wire.
		// When the observation replaced the alert, drop the outdated retry.
		_, err := tx.ExecContext(ctx, `UPDATE notifications SET
			state=CASE WHEN ?='queued' AND suppress_retry=1 THEN 'cancelled'
			WHEN ?='queued' AND (low_event_id IS NOT NULL OR price_event_id IS NOT NULL) AND EXISTS(
     SELECT 1 FROM rules r WHERE r.id=notifications.rule_id AND (r.removed=1 OR r.completed_at IS NOT NULL)) THEN 'cancelled'
    WHEN ?='queued' AND low_event_id IS NULL AND price_event_id IS NULL AND rule_id IS NOT NULL AND (NOT EXISTS (SELECT 1 FROM rules r WHERE r.id=notifications.rule_id AND r.active=1 AND r.revision=notifications.rule_revision) OR NOT EXISTS (
				SELECT 1 FROM order_state s WHERE s.rule_id=notifications.rule_id AND s.order_id=notifications.order_id
				AND s.qualifying=1 AND s.handled=1 AND s.present=1 AND s.last_seen>=?)) THEN 'cancelled' ELSE ? END,
			message_id=NULLIF(?,0),error=?,next_attempt=?,updated_at=? WHERE id=? AND state='sending'`,
			state, state, state, now.Add(-30*time.Minute).UnixMilli(), state, messageID, detail, nextMS, now.UnixMilli(), n.ID)
		return err
	})
}

func (s *Store) CurrentNotification(ctx context.Context, n Notification) (bool, error) {
	if n.Digest {
		var current bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM digest_deliveries d JOIN digest_preferences p
            ON p.bot=d.bot AND p.user_id=d.user_id AND p.enabled=1 AND p.revision=d.preference_revision WHERE d.id=? AND d.state='sending')`, n.ID).Scan(&current)
		return current, err
	}
	if n.RuleID == "" {
		return true, nil
	}
	var current bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rules r JOIN notifications n ON n.rule_id=r.id
	    WHERE r.id=? AND n.id=? AND n.suppress_retry=0 AND r.removed=0 AND r.completed_at IS NULL
	    AND (n.low_event_id IS NOT NULL OR n.price_event_id IS NOT NULL OR (
	        n.state='sending' AND r.revision=n.rule_revision AND r.active=1 AND n.expires_at>? AND EXISTS (
	            SELECT 1 FROM order_state s WHERE s.rule_id=n.rule_id AND s.order_id=n.order_id
	            AND s.present=1 AND s.qualifying=1 AND s.handled=1 AND (n.price IS NULL OR s.price=n.price)
	        ))))`, n.RuleID, n.ID, time.Now().UnixMilli()).Scan(&current)
	return current, err
}
