package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type DigestPreference struct {
	Revision            int64
	User                int64
	Cadence, Zone, Pool string
	Minute              int
	Enabled             bool
}

type DigestDelivery struct {
	Period      string
	State       string
	Error       string
	GeneratedAt time.Time
	UpdatedAt   time.Time
}

func (s *Store) DigestPreference(ctx context.Context, key BotKey) (DigestPreference, error) {
	p := DigestPreference{User: key.User, Cadence: "daily", Zone: "UTC", Pool: "favorite", Minute: 19 * 60}
	err := s.db.QueryRowContext(ctx, `SELECT cadence,zone,pool,minute,enabled,revision FROM digest_preferences WHERE bot=? AND user_id=?`, key.Bot, key.User).Scan(&p.Cadence, &p.Zone, &p.Pool, &p.Minute, &p.Enabled, &p.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return p, err
}

func (s *Store) EnabledDigests(ctx context.Context, bot string) ([]DigestPreference, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id,cadence,zone,pool,minute,enabled,revision FROM digest_preferences WHERE bot=? AND enabled=1 AND pool<>'holdings' ORDER BY user_id`, bot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var prefs []DigestPreference
	for rows.Next() {
		var p DigestPreference
		if err := rows.Scan(&p.User, &p.Cadence, &p.Zone, &p.Pool, &p.Minute, &p.Enabled, &p.Revision); err != nil {
			return nil, err
		}
		prefs = append(prefs, p)
	}
	return prefs, rows.Err()
}

func saveDigestPreference(ctx context.Context, tx *sql.Tx, key BotKey, p DigestPreference, now time.Time) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO digest_preferences(bot,user_id,cadence,zone,minute,pool,enabled) VALUES(?,?,?,?,?,?,?)
	ON CONFLICT(bot,user_id) DO UPDATE SET cadence=excluded.cadence,zone=excluded.zone,minute=excluded.minute,pool=excluded.pool,enabled=excluded.enabled,revision=digest_preferences.revision+1
    WHERE (digest_preferences.cadence,digest_preferences.zone,digest_preferences.minute,digest_preferences.pool,digest_preferences.enabled)
    IS NOT (excluded.cadence,excluded.zone,excluded.minute,excluded.pool,excluded.enabled)`, key.Bot, key.User, p.Cadence, p.Zone, p.Minute, p.Pool, p.Enabled)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE digest_deliveries SET state='cancelled',updated_at=?,error='schedule changed' WHERE bot=? AND user_id=? AND state='queued'`, now.UnixMilli(), key.Bot, key.User)
	return err
}

func (s *Store) DigestExists(ctx context.Context, key BotKey, period string) (bool, error) {
	state, err := s.DigestPeriodState(ctx, key, period)
	return state != "", err
}

// DigestPeriodState omits cancelled deliveries that QueueDigest may replace.
func (s *Store) DigestPeriodState(ctx context.Context, key BotKey, period string) (string, error) {
	var state string
	err := s.db.QueryRowContext(ctx, `SELECT state FROM digest_deliveries WHERE bot=? AND user_id=? AND period=?
        AND NOT(state='cancelled' AND message_id IS NULL AND error IN ('schedule changed','rule revision superseded'))`, key.Bot, key.User, period).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return state, err
}

// LastDigestDelivery returns the latest meaningful delivery for the user,
// ignoring unattempted cancellations caused by schedule edits.
func (s *Store) LastDigestDelivery(ctx context.Context, key BotKey, excludeQueued bool) (DigestDelivery, bool, error) {
	var d DigestDelivery
	var generatedAt, updatedAt int64
	err := s.db.QueryRowContext(ctx, `SELECT period,state,error,generated_at,updated_at FROM digest_deliveries
        WHERE bot=? AND user_id=?
        AND NOT(state='cancelled' AND message_id IS NULL AND error IN ('schedule changed','rule revision superseded'))
        AND (?=0 OR state<>'queued')
        ORDER BY updated_at DESC, id DESC LIMIT 1`, key.Bot, key.User, excludeQueued).Scan(&d.Period, &d.State, &d.Error, &generatedAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DigestDelivery{}, false, nil
	}
	if err != nil {
		return DigestDelivery{}, false, err
	}
	d.GeneratedAt = time.UnixMilli(generatedAt)
	d.UpdatedAt = time.UnixMilli(updatedAt)
	return d, true, nil
}

func (s *Store) QueueDigest(ctx context.Context, key BotKey, p DigestPreference, period, text string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO digest_deliveries(bot,user_id,period,preference_revision,text,generated_at,state,next_attempt,expires_at,updated_at)
    SELECT ?,?,?,?,?,?,'queued',?,?,? WHERE EXISTS(SELECT 1 FROM digest_preferences WHERE bot=? AND user_id=? AND enabled=1 AND revision=?)
    ON CONFLICT(bot,user_id,period) DO UPDATE SET preference_revision=excluded.preference_revision,text=excluded.text,
        generated_at=excluded.generated_at,state='queued',attempts=0,next_attempt=excluded.next_attempt,expires_at=excluded.expires_at,updated_at=excluded.updated_at,error=''
    WHERE digest_deliveries.state='cancelled' AND digest_deliveries.message_id IS NULL AND digest_deliveries.error IN ('schedule changed','rule revision superseded')`,
		key.Bot, key.User, period, p.Revision, text, now.UnixMilli(), now.UnixMilli(), now.Add(2*time.Hour).UnixMilli(), now.UnixMilli(), key.Bot, key.User, p.Revision)
	return err
}

func (s *Store) RecoverDigests(ctx context.Context, bot string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE digest_deliveries SET state='uncertain',updated_at=?,error='interrupted in flight' WHERE bot=? AND state='sending'`, now.UnixMilli(), bot)
	return err
}

// ClaimDigest is called by the price notification dispatcher only when no
// normal notification is due. Both share the persisted flood-control pause.
func (s *Store) ClaimDigest(ctx context.Context, bot, destination string, now time.Time) (Notification, error) {
	var n Notification
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		at := now.UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE digest_deliveries SET state='cancelled',updated_at=?,error='expired' WHERE bot=? AND state='queued' AND expires_at<=?`, at, bot, at); err != nil {
			return err
		}
		var generated int64
		err := tx.QueryRowContext(ctx, `SELECT d.id,d.user_id,d.text,d.attempts,d.generated_at FROM digest_deliveries d
		JOIN digest_preferences p ON p.bot=d.bot AND p.user_id=d.user_id AND p.enabled=1 AND p.pool<>'holdings' AND p.revision=d.preference_revision
		WHERE d.bot=? AND d.state='queued' AND d.next_attempt<=? AND COALESCE((SELECT value FROM service_state WHERE key=?),0)<=?
		AND NOT EXISTS(SELECT 1 FROM notifications WHERE destination=? AND state='queued' AND next_attempt<=?) ORDER BY d.next_attempt,d.id LIMIT 1`, bot, at, "telegram_until:"+destination, at, destination, at).Scan(&n.ID, &n.Recipient, &n.Text, &n.Attempts, &generated)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		n.Digest, n.QueuedAt, n.Attempts = true, time.UnixMilli(generated), n.Attempts+1
		_, err = tx.ExecContext(ctx, `UPDATE digest_deliveries SET state='sending',attempts=?,updated_at=? WHERE id=?`, n.Attempts, at, n.ID)
		return err
	})
	return n, err
}
