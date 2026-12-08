package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"formawatch/internal/domain"
)

func legacyV3(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v021.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"001_initial.sql", "002_interactive.sql", "003_new_low.sql"} {
		script, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.ExecContext(t.Context(), string(script)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.ExecContext(t.Context(), "PRAGMA user_version=3"); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func execFixture(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeFromV021KeepsPendingLowAndBotState(t *testing.T) {
	ctx := t.Context()
	db, path := legacyV3(t)
	r := domain.Rule{ID: "old", Slug: "rolling_guard", Source: "all", Side: "sell", Mode: domain.NewLow, Status: "ingame", MinQuantity: 1, Interval: time.Minute}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Minute)
	nano, ms := at.UnixNano(), at.UnixMilli()
	execFixture(t, db, `INSERT INTO rules(id,config,policy,active,revision,low_since) VALUES('old',?,'',0,8,?)`, string(raw), nano)
	execFixture(t, db, `INSERT INTO service_state VALUES ('rules_bootstrapped',1)`)
	execFixture(t, db, `INSERT INTO low_watch_state VALUES('old',50,32,32,40,?,?,2,?)`, nano, nano, nano)
	execFixture(t, db, `INSERT INTO low_price_events VALUES(1,'old',7,'rolling_guard','listing',50,40,32,?)`, nano)
	execFixture(t, db, `INSERT INTO notifications(rule_id,state,text,destination,created_at,updated_at,next_attempt,expires_at,rule_revision,low_event_id)
	VALUES('old','queued','price event','dest',?,?,?,0,7,1)`, ms, ms, ms)
	execFixture(t, db, `INSERT INTO bot_preferences VALUES('123',7,'en')`)
	execFixture(t, db, `INSERT INTO bot_offsets VALUES('123',89,?)`, ms)
	execFixture(t, db, `INSERT INTO bot_sessions VALUES('123',7,7,'{"Step":"target"}',?)`, at.Add(time.Hour).UnixMilli())
	execFixture(t, db, `INSERT INTO catalog_items VALUES('rolling_guard','{"id":"catalog","slug":"rolling_guard"}')`)
	execFixture(t, db, `INSERT INTO task_state VALUES('old',?,?,'ok','')`, ms, ms)
	execFixture(t, db, `INSERT INTO listing_snapshots VALUES(1,'old',?,'all',?,'test','{"sell":{"count":1,"min":32}}',1,0,0)`, ms, string(raw))
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db4, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db4.Close() }()
	if err = db4.BootstrapRules(ctx, []domain.Rule{{ID: "toml-import"}}, "dest", time.Now()); err != nil {
		t.Fatal(err)
	}
	loaded, err := db4.Rules(ctx)
	if err != nil || len(loaded) != 1 || loaded[0].Lifecycle() != "paused" || loaded[0].Revision != 8 {
		t.Fatal(loaded, err)
	}
	low, err := db4.LowState(ctx, r.ID)
	if err != nil || low.Initial != 50 || low.Lowest != 32 || low.Breaks != 2 {
		t.Fatal(low, err)
	}
	n, _, err := db4.Claim(ctx, "dest", time.Now())
	if err != nil || !n.NewLow || n.Text != "price event" {
		t.Fatal(n, err)
	}
	offset, _, err := db4.Offset(ctx, "123")
	if err != nil || offset != 89 {
		t.Fatal(offset, err)
	}
	pref, err := db4.Preference(ctx, BotKey{Bot: "123", User: 7, Chat: 7})
	if err != nil || pref != "en" {
		t.Fatal(pref, err)
	}
	dash, count, err := db4.WatchDashboard(ctx, "paused", "created", "", 0, 10)
	if err != nil || count != 1 || len(dash) != 1 || dash[0].Price == nil || *dash[0].Price != 32 || dash[0].Outcome != "ok" || dash[0].Name == "" {
		t.Fatal(dash, count, err)
	}
}

func TestUniqueRuleIsTransactional(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "dedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var group sync.WaitGroup
	results := make(chan error, 8)
	for n := range cap(results) {
		group.Go(func() {
			rank := 0
			r := domain.Rule{ID: fmt.Sprintf("rule-%d", n), Slug: "rolling_guard", Rank: &rank, Side: "sell", Source: "all", Language: "en",
				Mode: domain.NewLow, Enabled: true, Platform: "pc", Crossplay: true, Status: "ingame", MinQuantity: 1, Interval: time.Minute}
			results <- s.ChangeRule(ctx, RuleChange{Rule: r, Unique: true}, time.Now())
		})
	}
	group.Wait()
	close(results)
	success, duplicates := 0, 0
	for err := range results {
		var duplicate *EquivalentRule
		switch {
		case err == nil:
			success++
		case errors.As(err, &duplicate):
			if !duplicate.Rule.Enabled || duplicate.Rule.Revision != 1 {
				t.Fatal(duplicate.Rule)
			}
			duplicates++
		default:
			t.Fatal(err)
		}
	}
	if success != 1 || duplicates != 7 {
		t.Fatal(success, duplicates)
	}
}

func TestCollectionDeduplicationBoundAndIsolation(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "collection.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	key := BotKey{Bot: "bot", User: 7, Chat: 7}
	now := time.Now()
	add := func(ctx context.Context, update int64, entry string, k BotKey) {
		t.Helper()
		_, err := s.CommitUpdate(ctx, k.Bot, update, BotAction{Key: k, Collections: []CollectionChange{{Kind: "search", Entry: entry, Body: entry}}}, now.Add(time.Duration(update)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
	}
	for n := range int64(21) {
		add(ctx, n+1, fmt.Sprint(n), key)
	}
	add(ctx, 22, "4", key)
	add(ctx, 23, "other", BotKey{Bot: key.Bot, User: 8, Chat: 8})
	entries, more, err := s.Collection(ctx, key, "search", 0, 100)
	if err != nil || more || len(entries) != 20 || entries[0].Entry != "4" {
		t.Fatal(entries, more, err)
	}
	for _, e := range entries {
		if e.Entry == "0" || e.Entry == "other" {
			t.Fatal(entries)
		}
	}
}

func TestCompletionInvalidatesOldSamplingAndClaimedRetry(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "completion.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	r := domain.Rule{ID: "deal", Slug: "deal", Side: "sell", Source: "all", Status: "any", MinQuantity: 1, Enabled: true, Mode: domain.NewLow}
	now := time.Now()
	if err = s.ChangeRule(ctx, RuleChange{Rule: r}, now); err != nil {
		t.Fatal(err)
	}
	r.Revision = 1
	item := domain.Item{Slug: r.Slug, Name: "Deal"}
	o := domain.Order{ID: "listing", Side: "sell", Platinum: 25, Quantity: 1, User: domain.User{Name: "Seller", Status: "ingame"}}
	if _, err = s.Observe(ctx, r, item, "test", []domain.Order{o}, now.Add(time.Second), "dest", false); err != nil {
		t.Fatal(err)
	}
	o.Platinum = 20
	if _, err = s.Observe(ctx, r, item, "test", []domain.Order{o}, now.Add(2*time.Second), "dest", false); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := s.Claim(ctx, "dest", now.Add(3*time.Second))
	if err != nil || claimed.ID == 0 {
		t.Fatal(claimed, err)
	}
	price := 18
	if err = s.ChangeRule(ctx, RuleChange{Rule: r, Complete: true, TradePrice: &price}, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Observe(ctx, r, item, "test", []domain.Order{o}, now.Add(5*time.Second), "dest", false); !errors.Is(err, ErrRuleChanged) {
		t.Fatal(err)
	}
	if err = s.StartRule(ctx, r, now.Add(5*time.Second)); !errors.Is(err, ErrRuleChanged) {
		t.Fatal(err)
	}
	done, err := s.Rule(ctx, r.ID, false)
	if err != nil || done.Lifecycle() != "completed" || done.TradePrice == nil || *done.TradePrice != 18 {
		t.Fatal(done, err)
	}
	done.Enabled = true
	if err = s.ChangeRule(ctx, RuleChange{Rule: done, Reactivate: true}, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	if valid, err := s.CurrentNotification(ctx, claimed); err != nil || valid {
		t.Fatal(valid, err)
	}
	if err = s.Complete(ctx, claimed, "dest", "queued", 0, "retry", now.Add(8*time.Second), time.Time{}, now.Add(7*time.Second)); err != nil {
		t.Fatal(err)
	}
	alerts, _, err := s.Alerts(ctx, "new_low", now, 0, 10)
	if err != nil || len(alerts) != 1 || alerts[0].State != "cancelled" || alerts[0].Attempts != 1 {
		t.Fatal(alerts, err)
	}
	low, err := s.LowState(ctx, r.ID)
	if err != nil || low.Initial != 25 || low.Lowest != 20 || low.Breaks != 1 {
		t.Fatal(low, err)
	}
}
