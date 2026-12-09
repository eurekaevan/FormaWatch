package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func TargetSchema() (int, error) {
	entries, err := migrations.ReadDir("migrations")
	return len(entries), err
}

func (s *Store) Schema(ctx context.Context) (int, error) {
	return schema(ctx, s.db)
}

func schema(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version, err
}

func openDiagnostic(path string) (*sql.DB, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("database path must be absolute")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return nil, errors.Join(err, closeErr)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("database must be a private regular file")
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

// CheckDatabase reads committed data, including a live WAL, without migrating.
func CheckDatabase(ctx context.Context, path string) (int, error) {
	db, err := openDiagnostic(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var result string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		return 0, fmt.Errorf("SQLite integrity check: %w", err)
	}
	if result != "ok" {
		return 0, errors.New("SQLite integrity check failed")
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return 0, errors.New("SQLite foreign key check failed")
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var version int
	err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version, err
}

// ReadOnlyPausedUntil reads the persisted market pause without creating or migrating the DB.
func ReadOnlyPausedUntil(ctx context.Context, path string) (time.Time, bool, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	db, err := openDiagnostic(path)
	if err != nil {
		return time.Time{}, false, err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return time.Time{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return time.Time{}, true, err
	}
	if version == 0 {
		return time.Time{}, true, nil
	}
	var value int64
	err = tx.QueryRowContext(ctx, `SELECT value FROM service_state WHERE key='market_forbidden_until'`).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, true, nil
	}
	return time.UnixMilli(value), true, err
}

// BackupDatabase uses SQLite's transactional snapshot, including committed WAL
// frames. The installer serializes writers and publishes the verified backup.
func BackupDatabase(ctx context.Context, source, output string) (int, error) {
	db, err := openDiagnostic(source)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	if !filepath.IsAbs(output) {
		return 0, errors.New("backup path must be absolute")
	}
	file, err := os.OpenFile(output, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, err
	}
	keep := false
	defer func() {
		_ = file.Close()
		if !keep {
			_ = os.Remove(output)
		}
	}()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", output); err != nil {
		return 0, fmt.Errorf("SQLite backup: %w", err)
	}
	version, err := CheckDatabase(ctx, output)
	if err != nil {
		return 0, fmt.Errorf("verify backup: %w", err)
	}
	if err := file.Sync(); err != nil {
		return 0, err
	}
	if dir, err := os.Open(filepath.Dir(output)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	keep = true
	return version, nil
}
