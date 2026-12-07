package storage

import (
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
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 3 {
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
