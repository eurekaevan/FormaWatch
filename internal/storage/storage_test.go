package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formawatch/internal/domain"
)

func TestMigrationPersistenceAndCooldown(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "watch.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := domain.Rule{ID: "sell", Slug: "rolling_guard", Side: "sell", Target: 15, Status: "ingame", Enabled: true, MinQuantity: 1,
		Cooldown: time.Hour, Interval: time.Minute, Source: "all"}
	item := domain.Item{ID: "item", Slug: r.Slug, Name: "Rolling Guard"}
	o := domain.Order{ID: "one", Side: "sell", Platinum: 15, Quantity: 1, User: domain.User{Name: "Trader", Status: "ingame"}}
	now := time.Now()
	if err := s.SyncRules(ctx, []domain.Rule{r}, "chat", now); err != nil {
		t.Fatal(err)
	}
	mode := ""
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("mode=%q err=%v", mode, err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 7 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	if err := s.SaveItem(ctx, item, "en", now); err != nil {
		t.Fatal(err)
	}
	observe := func(at time.Time) Observation {
		t.Helper()
		result, err := s.Observe(ctx, r, item, "test", []domain.Order{o}, at, "chat", false)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	send := func(at time.Time) {
		t.Helper()
		n, _, err := s.Claim(ctx, "chat", at)
		if err != nil || n.ID == 0 || !strings.Contains(n.Text, "Rolling Guard") {
			t.Fatalf("notification=%+v err=%v", n, err)
		}
		if err := s.Complete(ctx, n, "chat", "sent", 123, "", time.Time{}, time.Time{}, at); err != nil {
			t.Fatal(err)
		}
	}
	if v := observe(now); v.NewOrders != 1 || v.ThresholdEntries != 1 || v.Queued != 1 {
		t.Fatalf("initial observation: %+v", v)
	}
	send(now)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SyncRules(ctx, []domain.Rule{r}, "chat", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	cached, _, ok, err := s.Item(ctx, domain.Query{Slug: item.Slug, Language: "en"})
	if err != nil || !ok || cached != item {
		t.Fatalf("metadata missing after restart: %+v %v", cached, err)
	}
	if v := observe(now.Add(time.Minute)); v.Queued != 0 || v.NewOrders != 0 {
		t.Fatalf("duplicate after restart: %+v", v)
	}
	o.Platinum = 13
	if v := observe(now.Add(2 * time.Minute)); v.Queued != 0 || v.PriceChanges != 1 {
		t.Fatalf("cooldown or price change: %+v", v)
	}
	if v := observe(now.Add(time.Hour)); v.Queued != 1 || v.PriceChanges != 0 {
		t.Fatalf("eligible update after cooldown: %+v", v)
	}
	send(now.Add(time.Hour))
	o.Platinum = 20
	if v := observe(now.Add(2 * time.Hour)); v.Queued != 0 {
		t.Fatalf("outside threshold: %+v", v)
	}
	o.Platinum = 15
	if v := observe(now.Add(2*time.Hour + time.Minute)); v.ThresholdEntries != 1 || v.Queued != 1 {
		t.Fatalf("new threshold entry: %+v", v)
	}
	if err := s.Prune(ctx, now.Add(90*24*time.Hour), now.Add(90*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var snapshots int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM listing_snapshots").Scan(&snapshots); err != nil || snapshots != 0 {
		t.Fatalf("retained expired snapshots: %d, err=%v", snapshots, err)
	}
}

func TestPauseAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watch.db")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(15 * time.Minute).Truncate(time.Millisecond)
	if err := s.PauseMarket(t.Context(), until); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	restored, err := s.PausedUntil(t.Context())
	if err != nil || !restored.Equal(until) {
		t.Fatalf("pause was not restored: %s %v", restored, err)
	}
}

func TestWriterLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watch.db")
	unlock, err := LockWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	other, err := LockWriter(path)
	if err == nil {
		other()
		t.Fatal("second writer was admitted")
	}
}

func TestAnalysisReaderSnapshotCancellationAndClose(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "reader.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.PauseMarket(ctx, at); err != nil {
		t.Fatal(err)
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	const query = "SELECT value FROM service_state WHERE key='market_forbidden_until'"
	var seen int64
	if err := tx.QueryRowContext(ctx, query).Scan(&seen); err != nil || seen != at.UnixMilli() {
		t.Fatalf("initial read = %d, %v", seen, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM service_state"); err == nil {
		t.Fatal("read connection accepted a mutation")
	}
	writeCtx, cancelWrite := context.WithTimeout(ctx, time.Second)
	defer cancelWrite()
	newAt := at.Add(time.Hour)
	if err := s.PauseMarket(writeCtx, newAt); err != nil {
		t.Fatal("writer blocked by read snapshot:", err)
	}
	if err := tx.QueryRowContext(ctx, query).Scan(&seen); err != nil || seen != at.UnixMilli() {
		t.Fatalf("snapshot changed = %d, %v", seen, err)
	}
	if err := s.MaintenanceDone(ctx); err != nil {
		t.Fatal(err)
	}
	diag, err := s.Diagnostics(ctx)
	if err != nil || diag.Checkpoint.Log <= diag.Checkpoint.Checkpointed || diag.WALBytes == 0 || diag.Pages == 0 {
		t.Fatalf("reader did not hold a WAL snapshot: %+v, %v", diag, err)
	}
	cancelled, stop := context.WithTimeout(ctx, 10*time.Millisecond)
	defer stop()
	if err := s.reader.QueryRowContext(cancelled, "SELECT 1").Scan(&seen); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("busy read pool did not honor context: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := s.reader.QueryRowContext(ctx, query).Scan(&seen); err != nil || seen != newAt.UnixMilli() {
		t.Fatalf("next snapshot = %d, %v", seen, err)
	}
	if err := s.MaintenanceDone(ctx); err != nil {
		t.Fatal(err)
	}
	diag, err = s.Diagnostics(ctx)
	if err != nil || diag.Checkpoint.Log != diag.Checkpoint.Checkpointed || diag.Reader.WaitCount == 0 {
		t.Fatalf("checkpoint did not catch up after the reader: %+v %v", diag, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s.db.PingContext(ctx) == nil || s.reader.PingContext(ctx) == nil {
		t.Fatal("a connection pool remained open")
	}
}

func TestSQLiteFullRollsBackTransaction(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "limit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// SQLite's page limit injects SQLITE_FULL while keeping the host disk safe.
	var pages int
	if err := s.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", pages)); err != nil {
		t.Fatal(err)
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO service_state VALUES ('marker',1)"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO service_state VALUES ('large',zeroblob(1048576))")
		return err
	})
	var code interface{ Code() int }
	if !errors.As(err, &code) || code.Code() != 13 {
		t.Fatalf("want SQLITE_FULL, got %v", err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM service_state WHERE key IN ('marker','large')").Scan(&pages); err != nil || pages != 0 {
		t.Fatalf("partial write was visible: %d %v", pages, err)
	}
	if err := s.PauseMarket(ctx, time.Now()); err != nil {
		t.Fatal("writer failed to recover:", err)
	}
}

func TestPruneBatchesCrossBoundaryWithoutDroppingPendingData(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "retention.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	const cutoff int64 = 1700000003000
	stmt := `WITH RECURSIVE n(v) AS (VALUES(0) UNION ALL SELECT v+1 FROM n WHERE v<3099)
	INSERT INTO price_samples(series,collected_at,price,listings,api_version)
	SELECT 'retained-series',?+v,10,1,'fixture' FROM n`
	if _, err := s.db.ExecContext(ctx, stmt, cutoff-3000); err != nil {
		t.Fatal(err)
	}
	timer := time.UnixMilli(cutoff)
	r := marketRule(domain.Threshold)
	if err := s.SyncRules(ctx, []domain.Rule{r}, "test", timer); err != nil {
		t.Fatal(err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO price_events(id,rule_id,rule_revision,strategy,slug,series,collected_at,price,
		baseline,statistics,sample_count,covered_ms,reason,summary,delivery_status)
		VALUES(1,?,1,'threshold',?,'retained-series',?-2000,10,10,'{}',1,0,'test','test','queued')`, r.ID, r.Slug, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO notifications(rule_id,text,destination,state,created_at,updated_at,next_attempt,expires_at,price_event_id)
		VALUES(?,'pending','test','queued',?-2000,?-2000,?+2000,0,1)`, r.ID, cutoff, cutoff, cutoff); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, timer, timer); err != nil {
		t.Fatal(err)
	}
	var count int
	var first int64
	if err := s.db.QueryRowContext(ctx, "SELECT count(*),min(collected_at) FROM price_samples").Scan(&count, &first); err != nil ||
		count != 101 || first != cutoff-2000 {
		t.Fatalf("prune lost a pending or recent sample: %d %d %v", count, first, err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE notifications SET state='sent'"); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, timer, timer); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*),min(collected_at) FROM price_samples").Scan(&count, &first); err != nil ||
		count != 100 || first != cutoff {
		t.Fatalf("second prune failed to remove finished sample: %d %d %v", count, first, err)
	}
}

func TestRetentionBoundsDatabaseGrowthAcrossVirtualWeeks(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "growth.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	const (
		week          = 7 * 24 * time.Hour
		step          = 10 * time.Minute
		slotsPerWeek  = int(week / step)
		series        = 12
		retainedWeeks = 4
		totalWeeks    = 48
	)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := BotKey{Bot: "fixture", User: 42}
	item := domain.PositionItem{ItemID: "growth-item", Slug: "growth_item"}
	amount := int64(9)
	var warm Diagnostics
	for n := range totalWeeks {
		weekStart := start.Add(time.Duration(n) * week)
		now := weekStart.Add(week)
		_, err := s.db.ExecContext(ctx, `WITH RECURSIVE
			tick(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM tick WHERE n+1<?),
			variant(id) AS (VALUES(1) UNION ALL SELECT id+1 FROM variant WHERE id<?)
			INSERT INTO price_samples(series,collected_at,price,listings,api_version,observation_source)
			SELECT printf('retention-%02d',id), ?+n*?, 50+n%17, 1, 'fixture', 'scheduled' FROM tick,variant`,
			slotsPerWeek, series, weekStart.UnixMilli(), step.Milliseconds())
		if err != nil {
			t.Fatal(err)
		}
		trade := domain.Trade{ID: fmt.Sprintf("buy-%02d", n), Item: item, Kind: domain.TradeBuy, Quantity: 1, Platinum: &amount, At: weekStart}
		if err := s.SaveTrade(ctx, key, TradeChange{Trade: trade}, now); err != nil {
			t.Fatal(err)
		}
		cutoff := now.Add(-retainedWeeks * week)
		if err := s.Prune(ctx, cutoff, cutoff); err != nil {
			t.Fatal(err)
		}
		if err := s.MaintenanceDone(ctx); err != nil {
			t.Fatal(err)
		}
		diag, err := s.Diagnostics(ctx)
		if err != nil || diag.Checkpoint.Busy != 0 || diag.Checkpoint.Log != diag.Checkpoint.Checkpointed {
			t.Fatalf("week %d did not checkpoint: %+v, %v", n+1, diag.Checkpoint, err)
		}
		var count int
		var first int64
		wantFirst := max(start.UnixMilli(), cutoff.UnixMilli())
		wantCount := min(n+1, retainedWeeks) * slotsPerWeek * series
		if err := s.db.QueryRowContext(ctx, "SELECT count(*),min(collected_at) FROM price_samples").Scan(&count, &first); err != nil ||
			count != wantCount || first != wantFirst {
			t.Fatalf("week %d retained rows=%d want=%d earliest=%d want=%d: %v", n+1, count, wantCount, first, wantFirst, err)
		}
		if n == 2*retainedWeeks-1 {
			warm = diag
		}
		if warm.Pages > 0 && (diag.Pages > 2*warm.Pages || diag.WALBytes > 2*warm.WALBytes) {
			t.Fatalf("week %d exceeded twice the warmed footprint: DB %d/%d pages WAL %d/%d bytes",
				n+1, diag.Pages, warm.Pages, diag.WALBytes, warm.WALBytes)
		}
		if n == retainedWeeks-1 || n == 2*retainedWeeks-1 || n+1 == totalWeeks {
			t.Logf("week=%d samples=%d database_bytes=%d wal_bytes=%d pages=%d free_pages=%d",
				n+1, count, diag.DatabaseBytes, diag.WALBytes, diag.Pages, diag.FreePages)
		}
	}
	trades, err := s.Trades(ctx, key)
	if err != nil || len(trades) != totalWeeks {
		t.Fatalf("retention affected the ledger: transactions=%d, err=%v", len(trades), err)
	}
	book, err := domain.RebuildLedger(trades, false)
	if err != nil || len(book.Positions) != 1 || book.Positions[0].Quantity != totalWeeks ||
		book.Positions[0].KnownCost != totalWeeks*amount {
		t.Fatalf("retention affected FIFO: %+v, %v", book.Positions, err)
	}
	if _, err := CheckDatabase(ctx, path); err != nil {
		t.Fatal(err)
	}
}

func TestPruneRemovesUnreferencedDeletedRules(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tombstone.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().Truncate(time.Millisecond)
	r := domain.Rule{ID: "gone", Slug: "rolling_guard", Side: "sell", Target: 50, Platform: "pc", Language: "en",
		Source: "all", Status: "online", MinQuantity: 1, Interval: time.Minute, Enabled: true, Revision: 1}
	recent := r
	recent.ID = "recent-deleted"
	if err := s.BootstrapRules(ctx, []domain.Rule{r, recent}, "chat", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Observe(ctx, r, domain.Item{ID: "i1", Slug: r.Slug, Name: "Rolling Guard"}, "test", nil, now, "chat", false); err != nil {
		t.Fatal(err)
	}
	for _, del := range []domain.Rule{r, recent} {
		if err := s.ChangeRule(ctx, RuleChange{Rule: del, Delete: true}, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	// Within the retention window, both referenced and unreferenced deleted rules survive Prune.
	if err := s.Prune(ctx, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{r.ID, recent.ID} {
		if got, err := s.Rule(ctx, id, true); err != nil || got.ID != id {
			t.Fatalf("deleted rule %q lost within retention window: %+v %v", id, got, err)
		}
	}
	// Once past the retention cutoff and all referencing rows age out, Prune reclaims the tombstones.
	if err := s.Prune(ctx, now.Add(time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{r.ID, recent.ID} {
		if got, err := s.Rule(ctx, id, true); err != nil || got.ID != "" {
			t.Fatalf("expired unreferenced tombstone %q survived prune: %+v %v", id, got, err)
		}
	}
}
