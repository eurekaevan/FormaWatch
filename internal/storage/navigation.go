package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type Navigation struct {
	Message    int64
	Generation string
}

func (s *Store) Navigation(ctx context.Context, key BotKey) (Navigation, error) {
	var nav Navigation
	err := s.db.QueryRowContext(ctx, `SELECT message_id,generation FROM bot_navigation WHERE bot=? AND user_id=? AND chat_id=?`,
		key.Bot, key.User, key.Chat).Scan(&nav.Message, &nav.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return nav, err
}

// CurrentAnalysis checks both navigation generation and conversation lifetime
// before an analytical job reads private data or sends an attachment.
func (s *Store) CurrentAnalysis(ctx context.Context, key BotKey, generation string, now time.Time) (bool, error) {
	var current bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_navigation n JOIN bot_sessions s
        ON s.bot=n.bot AND s.user_id=n.user_id AND s.chat_id=n.chat_id
        WHERE n.bot=? AND n.user_id=? AND n.chat_id=? AND n.generation=? AND s.expires_at>?)`,
		key.Bot, key.User, key.Chat, generation, now.UnixMilli()).Scan(&current)
	return current, err
}

func (s *Store) CompleteNavigationReply(ctx context.Context, key BotKey, update, message int64) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if message > 0 {
			// Record the delivered message even when the following page is
			// already queued. It will edit this message in the next delivery.
			if _, err := tx.ExecContext(ctx, `UPDATE bot_navigation SET message_id=? WHERE bot=? AND user_id=? AND chat_id=?`,
				message, key.Bot, key.User, key.Chat); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM bot_replies WHERE bot=? AND update_id=?`, key.Bot, update)
		return err
	})
}

type CollectionChange struct {
	Kind, Entry, Body string
	Remove, Clear     bool
}

type CollectionEntry struct {
	Entry, Body string
}

func updateCollection(ctx context.Context, tx *sql.Tx, key BotKey, change CollectionChange, now time.Time) error {
	switch {
	case change.Clear:
		_, err := tx.ExecContext(ctx, `DELETE FROM bot_collections WHERE bot=? AND user_id=? AND kind=?`, key.Bot, key.User, change.Kind)
		return err
	case change.Remove:
		_, err := tx.ExecContext(ctx, `DELETE FROM bot_collections WHERE bot=? AND user_id=? AND kind=? AND entry=?`, key.Bot, key.User, change.Kind, change.Entry)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO bot_collections VALUES(?,?,?,?,?,?)
	ON CONFLICT(bot,user_id,kind,entry) DO UPDATE SET body=excluded.body,updated_at=excluded.updated_at`,
		key.Bot, key.User, change.Kind, change.Entry, change.Body, now.UnixMilli())
	if err != nil || change.Kind == "favorite" || change.Kind == "pools" || strings.HasPrefix(change.Kind, "custom/") {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM bot_collections WHERE bot=? AND user_id=? AND kind=? AND entry IN (
	SELECT entry FROM bot_collections WHERE bot=? AND user_id=? AND kind=? ORDER BY updated_at DESC,entry LIMIT -1 OFFSET 20)`,
		key.Bot, key.User, change.Kind, key.Bot, key.User, change.Kind)
	return err
}

func (s *Store) Collection(ctx context.Context, key BotKey, kind string, offset, limit int) ([]CollectionEntry, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	offset = max(0, offset)
	rows, err := s.db.QueryContext(ctx, `SELECT entry,body FROM bot_collections WHERE bot=? AND user_id=? AND kind=?
	ORDER BY updated_at DESC,entry LIMIT ? OFFSET ?`, key.Bot, key.User, kind, limit+1, offset)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var entries []CollectionEntry
	for rows.Next() {
		var e CollectionEntry
		if err := rows.Scan(&e.Entry, &e.Body); err != nil {
			return nil, false, err
		}
		entries = append(entries, e)
	}
	return entries[:min(limit, len(entries))], len(entries) > limit, rows.Err()
}

func (s *Store) HasCollection(ctx context.Context, key BotKey, kind, entry string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_collections WHERE bot=? AND user_id=? AND kind=? AND entry=?)`,
		key.Bot, key.User, kind, entry).Scan(&found)
	return found, err
}

func (s *Store) CollectionWatchCounts(ctx context.Context, entries []CollectionEntry) (map[string]int, error) {
	raw, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT json_extract(e.value,'$.Entry'),count(*)
	  FROM json_each(?) e JOIN rules r ON r.removed=0
	  AND json_valid(json_extract(e.value,'$.Body'))
	  AND json_extract(r.config,'$.Slug')=json_extract(json_extract(e.value,'$.Body'),'$.Slug')
	  AND json_extract(r.config,'$.Rank','$.Charges','$.AmberStars','$.CyanStars','$.Subtype')=
	      json_extract(json_extract(e.value,'$.Body'),'$.Rank','$.Charges','$.AmberStars','$.CyanStars','$.Subtype')
	  GROUP BY 1`, string(raw))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for rows.Next() {
		var key string
		var count int
		if err := rows.Scan(&key, &count); err != nil {
			return nil, err
		}
		counts[key] = count
	}
	return counts, rows.Err()
}

func (s *Store) FinishQuote(ctx context.Context, key BotKey, generation string, update int64, session, reply []byte, now time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var expires int64
		err := tx.QueryRowContext(ctx, `SELECT s.expires_at FROM bot_sessions s JOIN bot_navigation n USING(bot,user_id,chat_id)
			WHERE s.bot=? AND s.user_id=? AND s.chat_id=? AND n.generation=? AND s.expires_at>?`,
			key.Bot, key.User, key.Chat, generation, now.UnixMilli()).Scan(&expires)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE bot_sessions SET body=? WHERE bot=? AND user_id=? AND chat_id=?`, string(session), key.Bot, key.User, key.Chat); err != nil {
			return err
		}
		// The quote follows the initial page for the same Telegram update.
		_, err = tx.ExecContext(ctx, `INSERT INTO bot_replies VALUES(?,?,?,?) ON CONFLICT(bot,update_id) DO UPDATE SET body=excluded.body`,
			key.Bot, -update, string(reply), expires)
		return err
	})
}
