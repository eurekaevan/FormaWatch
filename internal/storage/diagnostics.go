package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"formawatch/internal/metrics"
)

type Checkpoint struct {
	At                      time.Time
	Busy, Log, Checkpointed int
}

type Diagnostics struct {
	Writer, Reader          sql.DBStats
	DatabaseBytes, WALBytes int64
	Pages, FreePages        int
	LastRetention           time.Time
	Checkpoint              Checkpoint
}

func sqliteCode(err error) int {
	var sqlite interface{ Code() int }
	if errors.As(err, &sqlite) {
		return sqlite.Code() & 0xff
	}
	return 0
}

func SQLiteLockError(err error) bool {
	code := sqliteCode(err)
	return code == 5 || code == 6
}

func recordSQLiteLock(ctx context.Context, err error) {
	switch sqliteCode(err) {
	case 5: // SQLITE_BUSY (including extended codes)
		metrics.Inc(ctx, metrics.SQLiteBusy)
	case 6: // SQLITE_LOCKED (including extended codes)
		metrics.Inc(ctx, metrics.SQLiteLocked)
	}
}

// MaintenanceDone records successful retention and runs a nonblocking checkpoint.
func (s *Store) MaintenanceDone(ctx context.Context) error {
	var cp Checkpoint
	now := time.Now()
	err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&cp.Busy, &cp.Log, &cp.Checkpointed)
	s.maintenance.Lock()
	defer s.maintenance.Unlock()
	s.lastRetention = now
	if err == nil {
		cp.At = now
		s.checkpoint = cp
	} else {
		recordSQLiteLock(ctx, err)
	}
	return err
}

func (s *Store) Diagnostics(ctx context.Context) (Diagnostics, error) {
	out := Diagnostics{Writer: s.db.Stats(), Reader: s.reader.Stats()}
	s.maintenance.Lock()
	out.LastRetention, out.Checkpoint = s.lastRetention, s.checkpoint
	s.maintenance.Unlock()
	info, err := os.Stat(s.path)
	if err != nil {
		return out, err
	}
	out.DatabaseBytes = info.Size()
	if info, err := os.Stat(s.path + "-wal"); err == nil {
		out.WALBytes = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return out, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT page_count,freelist_count FROM pragma_page_count(),pragma_freelist_count()`).Scan(&out.Pages, &out.FreePages)
	recordSQLiteLock(ctx, err)
	return out, err
}
