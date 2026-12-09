package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"formawatch/internal/domain"
)

type BotKey struct {
	Bot        string
	User, Chat int64
}
type BotAction struct {
	Digest                                           *DigestPreference
	RealtimeEnabled                                  *bool
	Key                                              BotKey
	Session, Preference, Reply, Conflict, LimitReply []byte
	SaveSession                                      bool
	Rule                                             *RuleChange
	Trade                                            *TradeChange
	ResolveTrade                                     func(error) ([]byte, []byte, error)
	Expires                                          time.Time
	Generation                                       string
	Collections                                      []CollectionChange
	Batch                                            []RuleChange
	ResolveRule                                      func(domain.Rule) ([]byte, []byte, error)
	ResolveBatch                                     func(int, int) ([]byte, []byte, error)
}

func (s *Store) Offset(ctx context.Context, bot string) (int64, time.Time, error) {
	var id, at int64
	err := s.db.QueryRowContext(ctx, `SELECT next_id,updated_at FROM bot_offsets WHERE bot=?`, bot).Scan(&id, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	return id, time.UnixMilli(at), err
}

func (s *Store) ResetOffset(ctx context.Context, bot string, cutoff time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM bot_offsets WHERE bot=? AND updated_at<=?`, bot, cutoff.UnixMilli())
	return err
}

func (s *Store) Session(ctx context.Context, key BotKey, now time.Time) ([]byte, error) {
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT body FROM bot_sessions WHERE bot=? AND user_id=? AND chat_id=? AND expires_at>?`,
		key.Bot, key.User, key.Chat, now.UnixMilli()).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return body, err
}

func (s *Store) Preference(ctx context.Context, key BotKey) (string, error) {
	var body string
	err := s.db.QueryRowContext(ctx, `SELECT body FROM bot_preferences WHERE bot=? AND user_id=?`, key.Bot, key.User).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return body, err
}

// CommitUpdate acknowledges an update locally only after its state and reply are durable.
func (s *Store) CommitUpdate(ctx context.Context, bot string, id int64, action BotAction, now time.Time) (bool, error) {
	changed := false
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO bot_offsets VALUES(?,?,?) ON CONFLICT(bot) DO UPDATE SET
    next_id=excluded.next_id, updated_at=excluded.updated_at WHERE bot_offsets.next_id<excluded.next_id`, bot, id+1, now.UnixMilli())
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil || count == 0 {
			return err
		}
		key := action.Key
		key.Bot = bot
		if action.Digest != nil {
			if err := saveDigestPreference(ctx, tx, key, *action.Digest, now); err != nil {
				return err
			}
		}
		if action.Trade != nil {
			if _, err := tx.ExecContext(ctx, `SAVEPOINT telegram_trade`); err != nil {
				return err
			}
			complete, tradeErr := saveTrade(ctx, tx, key, *action.Trade, now)
			if tradeErr != nil {
				conflict := errors.Is(tradeErr, domain.ErrTradeStock) || errors.Is(tradeErr, domain.ErrTradeChanged) ||
					errors.Is(tradeErr, domain.ErrTradeInvalid) || errors.Is(tradeErr, ErrRuleChanged)
				if action.ResolveTrade == nil || !conflict {
					return tradeErr
				}
				if _, err := tx.ExecContext(ctx, `ROLLBACK TO telegram_trade`); err != nil {
					return err
				}
				action.Session, action.Reply, err = action.ResolveTrade(tradeErr)
				if err != nil {
					return err
				}
				if len(action.Session) > 0 {
					action.SaveSession = true
				}
			}
			if _, err := tx.ExecContext(ctx, `RELEASE telegram_trade`); err != nil {
				return err
			}
			changed = complete
		}
		if action.Rule != nil {
			var duplicate *EquivalentRule
			switch err := changeRule(ctx, tx, *action.Rule, now); {
			case errors.As(err, &duplicate) && action.ResolveRule != nil:
				action.Session, action.Reply, err = action.ResolveRule(duplicate.Rule)
				if err != nil {
					return err
				}
				if len(action.Session) > 0 {
					action.SaveSession = true
				}
			case errors.Is(err, ErrRuleChanged):
				action.Reply, action.SaveSession = action.Conflict, false
			case errors.Is(err, ErrRuleLimit):
				action.Reply, action.SaveSession = action.LimitReply, false
			case err != nil:
				return err
			default:
				changed = true
			}
		}
		if len(action.Batch) > 0 {
			successes, conflicts := 0, 0
			for _, item := range action.Batch {
				err := changeRule(ctx, tx, item, now)
				switch {
				case errors.Is(err, ErrRuleChanged):
					conflicts++
				case err != nil:
					return err
				default:
					successes++
				}
			}
			changed = changed || successes > 0
			if action.ResolveBatch != nil {
				action.Session, action.Reply, err = action.ResolveBatch(successes, conflicts)
				if err != nil {
					return err
				}
				if len(action.Session) > 0 {
					action.SaveSession = true
				}
			}
		}
		for _, change := range action.Collections {
			if err := updateCollection(ctx, tx, key, change, now); err != nil {
				return err
			}
		}
		if action.Generation != "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO bot_navigation(bot,user_id,chat_id,generation) VALUES(?,?,?,?)
				ON CONFLICT(bot,user_id,chat_id) DO UPDATE SET generation=excluded.generation`,
				bot, action.Key.User, action.Key.Chat, action.Generation)
			if err != nil {
				return err
			}
		}
		if action.SaveSession {
			if len(action.Session) == 0 {
				_, err = tx.ExecContext(ctx, `DELETE FROM bot_sessions WHERE bot=? AND user_id=? AND chat_id=?`, bot, action.Key.User, action.Key.Chat)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO bot_sessions VALUES(?,?,?,?,?) ON CONFLICT(bot,user_id,chat_id) DO UPDATE SET
    body=excluded.body,expires_at=excluded.expires_at`, bot, action.Key.User, action.Key.Chat, string(action.Session), action.Expires.UnixMilli())
			}
			if err != nil {
				return err
			}
		}
		if action.RealtimeEnabled != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO service_state VALUES('realtime_enabled',?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, *action.RealtimeEnabled); err != nil {
				return err
			}
			changed = true
		}
		if len(action.Preference) > 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO bot_preferences VALUES(?,?,?) ON CONFLICT(bot,user_id) DO UPDATE SET body=excluded.body`,
				bot, action.Key.User, string(action.Preference))
			if err != nil {
				return err
			}
		}
		if len(action.Reply) > 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO bot_replies VALUES(?,?,?,?)
				ON CONFLICT(bot,update_id) DO UPDATE SET body=excluded.body,expires_at=excluded.expires_at`, bot, id, string(action.Reply), action.Expires.UnixMilli())
		}
		return err
	})
	return changed && err == nil, err
}

func (s *Store) PendingReply(ctx context.Context, bot string, now time.Time) (int64, []byte, error) {
	var id int64
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT update_id,body FROM bot_replies WHERE bot=? AND expires_at>? ORDER BY abs(update_id),update_id DESC LIMIT 1`,
		bot, now.UnixMilli()).Scan(&id, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, nil
	}
	return id, body, err
}

func (s *Store) CompleteReply(ctx context.Context, bot string, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM bot_replies WHERE bot=? AND update_id=?`, bot, id)
	return err
}

type CallbackBinding struct {
	RuleID    string
	Revision  int64
	EventID   *int64
	EventKind string
}

func (s *Store) SaveCallback(ctx context.Context, bot, token string, chat int64, b CallbackBinding, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO bot_callbacks(token,bot,chat_id,rule_id,revision,expires_at,event_id,event_kind) VALUES(?,?,?,?,?,?,?,?)`,
		token, bot, chat, b.RuleID, b.Revision, expires.UnixMilli(), b.EventID, b.EventKind)
	return err
}
func (s *Store) Callback(ctx context.Context, bot, token string, chat int64, now time.Time) (CallbackBinding, error) {
	var b CallbackBinding
	err := s.db.QueryRowContext(ctx, `SELECT rule_id,revision,event_id,event_kind FROM bot_callbacks
        WHERE token=? AND bot=? AND chat_id=? AND expires_at>?`, token, bot, chat, now.UnixMilli()).Scan(&b.RuleID, &b.Revision, &b.EventID, &b.EventKind)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return b, err
}

func (s *Store) PruneBot(ctx context.Context, now time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"bot_replies", "bot_sessions", "bot_callbacks"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE expires_at<=?", now.UnixMilli()); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM digest_deliveries WHERE generated_at<? AND (state NOT IN ('queued','sending') OR expires_at<=?)`,
			now.AddDate(0, 0, -180).UnixMilli(), now.UnixMilli())
		return err
	})
}
