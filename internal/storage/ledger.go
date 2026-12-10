package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"formawatch/internal/domain"
)

const tradeColumns = `seq,id,item,kind,quantity,platinum,traded_at,recorded_at,rule_id,event_id,event_kind,notes,revision,voided`

type TradeChange struct {
	Trade    domain.Trade
	Complete *RuleChange
}

func scanTrade(row interface{ Scan(...any) error }) (domain.Trade, int64, error) {
	var t domain.Trade
	var seq, at, recorded int64
	var item string
	if err := row.Scan(&seq, &t.ID, &item, &t.Kind, &t.Quantity, &t.Platinum, &at, &recorded, &t.RuleID, &t.EventID, &t.EventKind, &t.Notes, &t.Revision, &t.Voided); err != nil {
		return t, seq, err
	}
	t.At, t.RecordedAt = time.UnixMilli(at), time.UnixMilli(recorded)
	return t, seq, json.Unmarshal([]byte(item), &t.Item)
}

func (s *Store) Trade(ctx context.Context, key BotKey, id string) (domain.Trade, error) {
	t, _, err := scanTrade(s.db.QueryRowContext(ctx, `SELECT `+tradeColumns+` FROM trades WHERE bot=? AND user_id=? AND id=?`, key.Bot, key.User, id))
	return t, err
}

func (s *Store) Trades(ctx context.Context, key BotKey) ([]domain.Trade, error) {
	return s.ExportTrades(ctx, key, -1)
}

func (s *Store) ExportTrades(ctx context.Context, key BotKey, limit int) ([]domain.Trade, error) {
	return loadTrades(ctx, s.reader, `WHERE bot=? AND user_id=?`, key.Bot, key.User, limit)
}

func (s *Store) PositionTrades(ctx context.Context, key BotKey, position string) ([]domain.Trade, error) {
	return loadTrades(ctx, s.reader, `WHERE bot=? AND user_id=? AND voided=0 AND position_key=?`, key.Bot, key.User, position, -1)
}

// TradePage retains numbered navigation and clamps stale page numbers in the
// same read snapshot used for the rows.
func (s *Store) TradePage(ctx context.Context, key BotKey, from time.Time, position string, page, size int) ([]domain.Trade, int, int, error) {
	if size <= 0 {
		return nil, 0, 0, nil
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	condition := ` WHERE bot=? AND user_id=? AND traded_at>=?`
	args := []any{key.Bot, key.User, ceilMilli(from)}
	if position != "" {
		condition += ` AND position_key=?`
		args = append(args, position)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM trades`+condition, args...).Scan(&count); err != nil {
		return nil, 0, 0, err
	}
	page = max(0, min(page, (count-1)/size))
	// Find page keys in the history index before loading full records.
	// This bounds JSON decoding and table reads even near the end of a journal.
	rows, err := tx.QueryContext(ctx, `SELECT `+tradeColumns+` FROM trades WHERE seq IN (
		SELECT seq FROM trades`+condition+` ORDER BY traded_at DESC,seq DESC LIMIT ? OFFSET ?
	) ORDER BY traded_at DESC,seq DESC`, append(args, size, page*size)...)
	trades, err := readTradeRows(rows, err)
	return trades, count, page, err
}

func loadTrades(ctx context.Context, db seriesReader, condition string, args ...any) ([]domain.Trade, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+tradeColumns+` FROM trades `+condition+` ORDER BY traded_at,seq LIMIT ?`, args...)
	return readTradeRows(rows, err)
}

func readTradeRows(rows *sql.Rows, err error) ([]domain.Trade, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var trades []domain.Trade
	for rows.Next() {
		t, _, err := scanTrade(rows)
		if err != nil {
			return nil, err
		}
		trades = append(trades, t)
	}
	return trades, rows.Err()
}

func (s *Store) SaveTrade(ctx context.Context, key BotKey, change TradeChange, now time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { _, err := saveTrade(ctx, tx, key, change, now); return err })
}

// saveTrade and optional lifecycle completion share the caller's SQLite
// transaction. Expected business conflicts require rolling back this work.
func saveTrade(ctx context.Context, tx *sql.Tx, key BotKey, change TradeChange, now time.Time) (bool, error) {
	t := change.Trade
	if key.Bot == "" || key.User == 0 || t.Voided && t.Revision == 0 {
		return false, domain.ErrTradeInvalid
	}
	if change.Complete != nil && (t.Revision != 0 || !change.Complete.Complete || t.RuleID != change.Complete.Rule.ID) {
		return false, domain.ErrTradeInvalid
	}
	previous, seq, err := scanTrade(tx.QueryRowContext(ctx, `SELECT `+tradeColumns+` FROM trades WHERE bot=? AND user_id=? AND id=?`, key.Bot, key.User, t.ID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if t.Revision == 0 && err == nil {
		return false, nil
	} // Confirming the same draft again.
	if t.Revision != 0 && (previous.Revision != t.Revision || previous.Voided) {
		return false, domain.ErrTradeChanged
	}
	checkNow := now
	if t.Voided && previous.At.After(checkNow) {
		checkNow = previous.At
	}
	if err := t.Validate(checkNow); err != nil {
		return false, err
	}
	raw, err := json.Marshal(t.Item)
	if err != nil {
		return false, err
	}
	position := t.Item.Key()
	if t.Revision == 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO trades(id,bot,user_id,position_key,item,kind,quantity,platinum,traded_at,recorded_at,rule_id,event_id,event_kind,notes)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, t.ID, key.Bot, key.User, position, string(raw), t.Kind, t.Quantity, t.Platinum, t.At.UnixMilli(), now.UnixMilli(), t.RuleID, t.EventID, t.EventKind, t.Notes)
	} else {
		before, marshalErr := json.Marshal(previous)
		if marshalErr != nil {
			return false, marshalErr
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO trade_corrections VALUES(?,?,?,?)`, seq, t.Revision, now.UnixMilli(), string(before)); err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE trades SET position_key=?,item=?,kind=?,quantity=?,platinum=?,traded_at=?,rule_id=?,event_id=?,event_kind=?,notes=?,voided=?,revision=revision+1 WHERE seq=?`,
			position, string(raw), t.Kind, t.Quantity, t.Platinum, t.At.UnixMilli(), t.RuleID, t.EventID, t.EventKind, t.Notes, t.Voided, seq)
	}
	if err != nil {
		return false, err
	}
	priorPosition := position
	if previous.Revision != 0 {
		priorPosition = previous.Item.Key()
	}
	trades, err := loadTrades(ctx, tx, `WHERE bot=? AND user_id=? AND voided=0 AND position_key IN (?,?)`, key.Bot, key.User, position, priorPosition, -1)
	if err != nil {
		return false, err
	}
	if _, err = domain.RebuildLedger(trades, false); err != nil {
		return false, err
	}
	if change.Complete != nil {
		expected := change.Complete.Rule
		rule, err := scanRule(tx.QueryRowContext(ctx, `SELECT `+ruleColumns+` FROM rules WHERE id=? AND revision=? AND removed=0`, expected.ID, expected.Revision))
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrRuleChanged
		}
		if err != nil {
			return false, err
		}
		want := domain.TradeBuy
		if rule.Side == "buy" {
			want = domain.TradeSell
		}
		position := domain.PositionItem{ItemID: t.Item.ItemID, Slug: rule.Slug, Rank: rule.Rank, Charges: rule.Charges, AmberStars: rule.AmberStars, CyanStars: rule.CyanStars, Subtype: rule.Subtype}
		if t.Kind != want || t.Item.Slug != rule.Slug || position.Key() != t.Item.Key() {
			return false, domain.ErrTradeInvalid
		}
		if err = changeRule(ctx, tx, RuleChange{Rule: rule, Complete: true, TradePrice: change.Complete.TradePrice}, now); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}
