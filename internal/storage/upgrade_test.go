package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"formawatch/internal/domain"
)

func TestUpgradePreservesDataAndDoesNotReimport(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	sqlText, err := migrations.ReadFile("migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = legacy.ExecContext(ctx, string(sqlText)+"\nPRAGMA user_version=1;"); err != nil {
		t.Fatal(err)
	}
	r := domain.Rule{ID: "old", Slug: "rolling_guard", Source: "all", Side: "sell", Platform: "pc", Crossplay: true, Language: "en",
		Status: "ingame", MinQuantity: 1, Target: 12, Enabled: true, Interval: time.Minute, Cooldown: time.Hour}
	raw, _ := json.Marshal(r)
	now := time.Now().Truncate(time.Millisecond)
	if _, err = legacy.ExecContext(ctx, "INSERT INTO rules VALUES(?,?,?,1)", r.ID, string(raw), "old-policy"); err != nil {
		t.Fatal(err)
	}
	o := domain.Order{ID: "order", Side: "sell", Platinum: 9, Quantity: 1, User: domain.User{Name: "Player", Status: "ingame"}}
	payload, _ := json.Marshal(o)
	if _, err = legacy.ExecContext(ctx, "INSERT INTO order_state VALUES(?, ?, ?, 1, 1, ?, 1, ?, ?)", r.ID, o.ID, o.Platinum, now.UnixMilli(), now.UnixMilli(), string(payload)); err != nil {
		t.Fatal(err)
	}
	q, _ := json.Marshal(domain.Summarize(r, []domain.Order{o}))
	if _, err = legacy.ExecContext(ctx, "INSERT INTO listing_snapshots VALUES(1,?,?,'all',?,'test',?,1,0,1)", r.ID, now.UnixMilli(), string(raw), string(q)); err != nil {
		t.Fatal(err)
	}
	if _, err = legacy.ExecContext(ctx, "INSERT INTO task_state VALUES(?,?,?,'ok','')", r.ID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err = legacy.ExecContext(ctx, "INSERT INTO notifications(id,rule_id,order_id,text,destination,state,attempts,created_at,updated_at,next_attempt,expires_at,message_id) VALUES(1,?,?,'test','dest','sent',1,?,?,?,?,17)",
		r.ID, o.ID, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err = legacy.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	seed := r
	seed.Target = 20
	other := r
	other.ID = "new"
	if err = s.BootstrapRules(ctx, []domain.Rule{seed, other}, "dest", now); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Rules(ctx)
	if err != nil || len(rows) != 2 || rows[1].Target != 12 || rows[1].Revision != 1 {
		t.Fatalf("rules=%+v err=%v", rows, err)
	}
	r = rows[1]
	health, err := s.Health(ctx)
	if err != nil || health.Sent != 1 {
		t.Fatalf("health=%+v err=%v", health, err)
	}
	outcome, _, err := s.RuleOutcome(ctx, r.ID)
	if err != nil || outcome != "ok" {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	second := o
	second.Platinum = 11
	second.ID = "second"
	observation, err := s.Observe(ctx, r, domain.Item{ID: "item", Slug: r.Slug, Name: "Rolling Guard"}, "test", []domain.Order{o, second},
		now.Add(time.Minute), "dest", false)
	if err != nil || observation.Queued != 1 || observation.NewOrders != 1 {
		t.Fatalf("observe=%+v err=%v", observation, err)
	}
	h, err := s.History(ctx, r, now.Add(-time.Hour))
	if err != nil || h.Count != 2 || h.Min != 9 || h.Max != 11 || h.Median != 9 || !h.From.Equal(now) {
		t.Fatalf("history=%+v err=%v", h, err)
	}
	if err = s.ChangeRule(ctx, RuleChange{Rule: r, Delete: true}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Observe(ctx, r, domain.Item{}, "test", nil, now.Add(2*time.Minute), "dest", false); !errors.Is(err, ErrRuleChanged) {
		t.Fatalf("stale task: %v", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err = s.BootstrapRules(ctx, []domain.Rule{seed, other}, "dest", now); err != nil {
		t.Fatal(err)
	}
	rows, err = s.Rules(ctx)
	if err != nil || len(rows) != 1 || rows[0].ID != other.ID {
		t.Fatalf("rules=%+v err=%v", rows, err)
	}
	n, _, err := s.Claim(ctx, "dest", now.Add(time.Minute))
	if err != nil || n.ID != 0 {
		t.Fatalf("removed notification = %+v, %v", n, err)
	}
}

func TestRuleRevisionProtectsConcurrentMutation(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "watch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	r := domain.Rule{ID: "one", Enabled: true}
	if err = s.ChangeRule(t.Context(), RuleChange{Rule: r, Limit: 1}, time.Now()); err != nil {
		t.Fatal(err)
	}
	rules, err := s.Rules(t.Context())
	if err != nil || len(rules) != 1 {
		t.Fatal(rules, err)
	}
	r = rules[0]
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, target := range []int{10, 20} {
		wg.Go(func() {
			next := r
			next.Target = target
			results <- s.ChangeRule(t.Context(), RuleChange{Rule: next}, time.Now())
		})
	}
	wg.Wait()
	close(results)
	var succeeded, stale int
	for err := range results {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrRuleChanged):
			stale++
		default:
			t.Fatal(err)
		}
	}
	if succeeded != 1 || stale != 1 {
		t.Fatalf("success %d stale %d", succeeded, stale)
	}
	if err = s.ChangeRule(t.Context(), RuleChange{Rule: domain.Rule{ID: "two"}, Limit: 1}, time.Now()); !errors.Is(err, ErrRuleLimit) {
		t.Fatal(err)
	}
}

func TestRejectFutureSchemaLeavesJournalUnchanged(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "future.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = legacy.Close() }()
	if _, err := legacy.ExecContext(ctx, "PRAGMA user_version=900"); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, path)
	if err == nil {
		_ = store.Close()
		t.Fatal("opened unsupported schema")
	}
	var mode string
	if err := legacy.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("journal mode=%s err=%v", mode, err)
	}
}
