package storage

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"formawatch/internal/domain"
	"formawatch/internal/metrics"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	db, reader    *sql.DB
	path          string
	maintenance   sync.Mutex
	lastRetention time.Time
	checkpoint    Checkpoint
}

func Open(ctx context.Context, path string) (*Store, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, fmt.Errorf("open database file: %w", err)
	}
	info, err := file.Stat()
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return nil, fmt.Errorf("inspect database file: %w", errors.Join(err, closeErr))
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("database must be a regular file with no group or other permissions")
	}
	dsn := url.URL{Scheme: "file", Path: path}
	dsn.RawQuery = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, path: path}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize SQLite: %w", err)
	}
	// Heavy reads use their own WAL snapshot. DEFERRED is SQLite's default
	// here. An immediate transaction on this handle would acquire a write lock.
	dsn.RawQuery = "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	reader, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open SQLite reader: %w", err)
	}
	reader.SetMaxOpenConns(1)
	reader.SetMaxIdleConns(1)
	s.reader = reader
	if err := reader.PingContext(ctx); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("initialize SQLite reader: %w", err)
	}
	return s, nil
}

// LockWriter prevents overlapping daemons or live checks on one database.
func LockWriter(path string) (func(), error) {
	file, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, fmt.Errorf("open state lock: %w", err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		_ = file.Close()
		return nil, errors.New("state lock must be a private regular file")
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("acquire state lock (another run or check may own this database): %w", err)
	}
	return func() { _ = file.Close() }, nil
}

func (s *Store) Close() error { return errors.Join(s.reader.Close(), s.db.Close()) }

func (s *Store) migrate(ctx context.Context) error {
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	current, err := s.Schema(ctx)
	if err != nil {
		return err
	}
	if current < 0 || current > len(entries) {
		return fmt.Errorf("unsupported schema version %d", current)
	}
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
			return err
		}
		if mode != "wal" {
			return fmt.Errorf("WAL not available (journal mode %q)", mode)
		}
	}
	if current == len(entries) {
		return nil
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var current int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
			return err
		}
		if current < 0 || current > len(entries) {
			return fmt.Errorf("unsupported schema version %d", current)
		}
		for i, entry := range entries[current:] {
			migration, err := migrations.ReadFile(path.Join("migrations", entry.Name()))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
				return fmt.Errorf("apply %s: %w", entry.Name(), err)
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", current+i+1)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) transaction(ctx context.Context, fn func(*sql.Tx) error) (result error) {
	defer metrics.Time(ctx, metrics.SQLiteTransaction)()
	defer func() { recordSQLiteLock(ctx, result) }()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Item(ctx context.Context, q domain.Query) (domain.Item, time.Time, bool, error) {
	item := domain.Item{Slug: q.Slug}
	var fetched int64
	err := s.db.QueryRowContext(ctx, `SELECT item_id,name,max_rank,fetched_at FROM items WHERE slug=? AND language=?`,
		q.Slug, q.Language).Scan(&item.ID, &item.Name, &item.MaxRank, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return item, time.Time{}, false, nil
	}
	return item, time.UnixMilli(fetched), err == nil, err
}

func (s *Store) ItemAnyLanguage(ctx context.Context, slug string) (domain.Item, bool, error) {
	item := domain.Item{Slug: slug}
	err := s.db.QueryRowContext(ctx, `SELECT item_id,name,max_rank FROM items WHERE slug=? ORDER BY language='en' DESC,fetched_at DESC LIMIT 1`,
		slug).Scan(&item.ID, &item.Name, &item.MaxRank)
	if errors.Is(err, sql.ErrNoRows) {
		return item, false, nil
	}
	return item, err == nil, err
}

func (s *Store) SaveItem(ctx context.Context, item domain.Item, language string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO items VALUES (?,?,?,?,?,?)
		ON CONFLICT(slug,language) DO UPDATE SET item_id=excluded.item_id,name=excluded.name,
		max_rank=excluded.max_rank,fetched_at=excluded.fetched_at`,
		item.Slug, language, item.ID, item.Name, item.MaxRank, at.UnixMilli())
	return err
}

func (s *Store) Start(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO task_state VALUES (?,?,NULL,'running','')
		ON CONFLICT(rule_id) DO UPDATE SET started_at=excluded.started_at,finished_at=NULL,outcome='running',detail=''`, id, at.UnixMilli())
	return err
}

func (s *Store) Finish(ctx context.Context, id, outcome, detail string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE task_state SET finished_at=?,outcome=?,detail=? WHERE rule_id=?`,
		at.UnixMilli(), outcome, detail, id)
	return err
}

func (s *Store) PausedUntil(ctx context.Context) (time.Time, error) {
	var value int64
	err := s.db.QueryRowContext(ctx, `SELECT value FROM service_state WHERE key='market_forbidden_until'`).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.UnixMilli(value), err
}

func (s *Store) PauseMarket(ctx context.Context, until time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO service_state VALUES ('market_forbidden_until',?)
		ON CONFLICT(key) DO UPDATE SET value=max(value,excluded.value)`, until.UnixMilli())
	return err
}

func (s *Store) Prune(ctx context.Context, before, ordersBefore time.Time) error {
	cutoff := before.UnixMilli()
	statements := []struct {
		query string
		args  []any
	}{
		{`DELETE FROM listing_snapshots WHERE id IN (SELECT id FROM listing_snapshots
			WHERE collected_at < ? ORDER BY collected_at LIMIT 1000)`, []any{cutoff}},
		{`DELETE FROM notifications WHERE id IN (SELECT id FROM notifications
			WHERE updated_at < ? AND state NOT IN ('queued','sending') ORDER BY updated_at LIMIT 1000)`, []any{cutoff}},
		{`DELETE FROM price_events WHERE id IN (SELECT id FROM price_events WHERE collected_at < ? AND NOT EXISTS
			(SELECT 1 FROM notifications WHERE price_event_id=price_events.id) ORDER BY collected_at LIMIT 1000)`, []any{cutoff}},
		{`DELETE FROM price_samples WHERE (series,collected_at) IN (SELECT p.series,p.collected_at FROM price_samples p
			WHERE p.collected_at < ? AND NOT EXISTS (SELECT 1 FROM price_events e JOIN notifications n ON n.price_event_id=e.id
			WHERE e.series=p.series AND e.collected_at=p.collected_at AND n.state IN ('queued','sending'))
			ORDER BY p.collected_at LIMIT 1000)`, []any{cutoff}},
		{`DELETE FROM low_price_events WHERE id IN (SELECT id FROM low_price_events WHERE collected_at < ? AND NOT EXISTS
			(SELECT 1 FROM notifications WHERE low_event_id=low_price_events.id) ORDER BY collected_at LIMIT 1000)`, []any{clampedNano(before)}},
		{`DELETE FROM order_state WHERE (rule_id,order_id) IN (SELECT rule_id,order_id FROM order_state
			WHERE (rule_id IN (SELECT id FROM rules WHERE removed=1) OR (last_seen < ? AND last_attempt < ?)) AND NOT EXISTS
			(SELECT 1 FROM notifications n WHERE n.state IN ('queued','sending') AND n.rule_id=order_state.rule_id AND n.order_id=order_state.order_id)
			LIMIT 1000)`, []any{ordersBefore.UnixMilli(), ordersBefore.UnixMilli()}},
	}
	for _, statement := range statements {
		for {
			result, err := s.db.ExecContext(ctx, statement.query, statement.args...)
			if err != nil {
				recordSQLiteLock(ctx, err)
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n < 1000 {
				break
			}
		}
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"low_watch_state", "strategy_state", "task_state", "rule_observations"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rule_id IN (SELECT id FROM rules WHERE removed=1)`); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM rules WHERE removed=1
			AND created_at IS NOT NULL AND created_at < ?
			AND (completed_at IS NULL OR completed_at < ?)
			AND low_since < ? AND strategy_since < ?
			AND NOT EXISTS (SELECT 1 FROM listing_snapshots WHERE rule_id=rules.id)
			AND NOT EXISTS (SELECT 1 FROM order_state WHERE rule_id=rules.id)
			AND NOT EXISTS (SELECT 1 FROM notifications WHERE rule_id=rules.id)
			AND NOT EXISTS (SELECT 1 FROM bot_callbacks WHERE rule_id=rules.id)
			AND NOT EXISTS (SELECT 1 FROM low_price_events WHERE rule_id=rules.id)
			AND NOT EXISTS (SELECT 1 FROM price_events WHERE rule_id=rules.id)`,
			cutoff, cutoff, cutoff, cutoff)
		return err
	})
}
