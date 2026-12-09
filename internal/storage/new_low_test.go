package storage

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

func lowRule(id string) domain.Rule {
	rank := 0
	return domain.Rule{ID: id, Mode: domain.NewLow, Side: "sell", Slug: "rolling_guard", Source: "all",
		Platform: "pc", Crossplay: true, Language: "en", Status: "ingame", Rank: &rank,
		MinQuantity: 2, Enabled: true, Interval: time.Minute, Cooldown: 24 * time.Hour}
}

func lowOrder(price int) domain.Order {
	rank := 0
	return domain.Order{ID: "seller-order", Side: "sell", Platinum: price, Quantity: 3, Rank: &rank,
		User: domain.User{Name: "Seller", Status: "ingame"}}
}

func sampleLow(t *testing.T, s *Store, r domain.Rule, at time.Time, orders ...domain.Order) Observation {
	t.Helper()
	item := domain.Item{Slug: r.Slug, EnglishName: "Rolling Guard", ChineseName: "翻滚防护"}
	got, err := s.Observe(t.Context(), r, item, "test", orders, at, "chat", false)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func currentRule(t *testing.T, s *Store, id string) domain.Rule {
	t.Helper()
	rows, err := s.Rules(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("missing rule %q", id)
	return domain.Rule{}
}

func checkLow(t *testing.T, s *Store, id string) LowState {
	t.Helper()
	state, err := s.LowState(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestNewLowSequenceAndRestart(t *testing.T) {
	ctx := t.Context()
	now := time.Now().Truncate(time.Millisecond)
	path := filepath.Join(t.TempDir(), "new-low.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := lowRule("one")
	if err := s.BootstrapRules(ctx, []domain.Rule{r}, "chat", now); err != nil {
		t.Fatal(err)
	}
	r = currentRule(t, s, r.ID)
	var events []int
	for j, price := range []int{150, 140, 145, 130, 135, 130, 120, 110, 125} {
		result := sampleLow(t, s, r, now.Add(time.Duration(j+1)*time.Minute), lowOrder(price))
		if result.NewLow {
			if result.Queued != 1 {
				t.Fatalf("event did not queue: %+v", result)
			}
			events = append(events, price)
		} else if result.Queued != 0 {
			t.Fatalf("phantom notice: %+v", result)
		}
	}
	if !slices.Equal(events, []int{140, 130, 120, 110}) {
		t.Fatal(events)
	}
	state := checkLow(t, s, r.ID)
	if state.Initial != 150 || state.Current != 125 || state.Lowest != 110 || state.Previous != 120 || state.Breaks != 4 ||
		!state.Initialized.Equal(now.Add(time.Minute)) || !state.Broken.Equal(now.Add(8*time.Minute)) || !state.Checked.Equal(now.Add(9*time.Minute)) {
		t.Fatalf("%+v", state)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BootstrapRules(ctx, nil, "chat", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if after := checkLow(t, s, r.ID); after != state {
		t.Fatalf("state changed across restart: %+v != %+v", after, state)
	}
	if result := sampleLow(t, s, r, now.Add(time.Hour), lowOrder(110)); result.NewLow {
		t.Fatal("equal price broke after restart")
	}
	for _, price := range events {
		n, _, err := s.Claim(ctx, "chat", now.Add(2*time.Hour))
		if err != nil || !n.NewLow || !strings.Contains(n.Text, fmt.Sprintf("本轮最低挂牌价：%d p", price)) ||
			!strings.Contains(n.Text, "翻滚防护 / Rolling Guard") || !strings.Contains(n.Text, "/w Seller") {
			t.Fatalf("notification %+v, %v", n, err)
		}
		if err := s.Complete(ctx, n, "chat", "sent", 1, "", time.Time{}, time.Time{}, now.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if n, _, err := s.Claim(ctx, "chat", now.Add(3*time.Hour)); err != nil || n.ID != 0 {
		t.Fatalf("%+v %v", n, err)
	}
}

func TestNewLowFiltersAndEmptyObservations(t *testing.T) {
	now := time.Now()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "new-low.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	a, b := lowRule("unranked"), lowRule("ranked")
	high := 10
	b.Rank = &high
	if err := s.BootstrapRules(t.Context(), []domain.Rule{a, b}, "chat", now); err != nil {
		t.Fatal(err)
	}
	a, b = currentRule(t, s, a.ID), currentRule(t, s, b.ID)
	ranked, offline, short, invalid, buy := lowOrder(7), lowOrder(3), lowOrder(4), lowOrder(0), lowOrder(2)
	ranked.Rank = &high
	offline.User.Status = "online"
	short.Quantity = 1
	buy.Side = "buy"
	start := now.Add(time.Second)
	sampleLow(t, s, a, start, ranked, offline, short, invalid, buy)
	if state := checkLow(t, s, a.ID); state.Initial != 0 {
		t.Fatal(state)
	}
	sampleLow(t, s, a, start, lowOrder(20), ranked)
	sampleLow(t, s, b, start, lowOrder(20), ranked)
	sampleLow(t, s, a, start.Add(time.Second))
	sampleLow(t, s, a, start.Add(time.Second), invalid, offline, short, buy, ranked)
	if state := checkLow(t, s, a.ID); state.Lowest != 20 || !state.Checked.Equal(start) {
		t.Fatal(state)
	}
	if state := checkLow(t, s, b.ID); state.Lowest != 7 || !state.Checked.Equal(start) {
		t.Fatal(state)
	}
}

func TestNewLowPauseEditResetAndStaleSample(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "new-low.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	r := lowRule("one")
	if err := s.BootstrapRules(ctx, []domain.Rule{r}, "chat", now); err != nil {
		t.Fatal(err)
	}
	r = currentRule(t, s, r.ID)
	sampleLow(t, s, r, now.Add(time.Second), lowOrder(20))
	sampleLow(t, s, r, now.Add(2*time.Second), lowOrder(18))
	old := r
	r.Enabled = false
	change := func(r domain.Rule, reset bool, sec int) domain.Rule {
		t.Helper()
		if err := s.ChangeRule(ctx, RuleChange{Rule: r, ResetLow: reset}, now.Add(time.Duration(sec)*time.Second)); err != nil {
			t.Fatal(err)
		}
		return currentRule(t, s, r.ID)
	}
	r = change(r, false, 3)
	if _, err := s.Observe(ctx, old, domain.Item{}, "test", []domain.Order{lowOrder(1)}, now.Add(4*time.Second), "chat", false); !errors.Is(err, ErrRuleChanged) {
		t.Fatal(err)
	}
	r.Enabled, r.Interval = true, 2*time.Minute
	r = change(r, false, 5)
	if state := checkLow(t, s, r.ID); state.Lowest != 18 || state.Breaks != 1 {
		t.Fatal(state)
	}
	r.Status = "online"
	r = change(r, false, 6)
	if state := checkLow(t, s, r.ID); state.Initial != 0 {
		t.Fatal(state)
	}
	sampleLow(t, s, r, now.Add(5*time.Second), lowOrder(1))
	if state := checkLow(t, s, r.ID); state.Initial != 0 {
		t.Fatal("pre-edit sample initialized record")
	}
	sampleLow(t, s, r, now.Add(7*time.Second), lowOrder(40))
	stale := r
	r = change(r, true, 8)
	if _, err := s.Observe(ctx, stale, domain.Item{}, "test", []domain.Order{lowOrder(1)}, now.Add(9*time.Second), "chat", false); !errors.Is(err, ErrRuleChanged) {
		t.Fatal(err)
	}
	if state := checkLow(t, s, r.ID); state.Initial != 0 {
		t.Fatal(state)
	}
	sampleLow(t, s, r, now.Add(9*time.Second), lowOrder(50))
	sampleLow(t, s, r, now.Add(7*time.Second), lowOrder(8))
	if state := checkLow(t, s, r.ID); state.Initial != 50 || state.Lowest != 50 || state.Breaks != 0 {
		t.Fatal(state)
	}
	var snapshots, events int
	if err := s.db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM listing_snapshots),(SELECT count(*) FROM low_price_events)").Scan(&snapshots, &events); err != nil || snapshots < 4 || events != 1 {
		t.Fatalf("snapshots=%d events=%d err=%v", snapshots, events, err)
	}
	if notice, _, err := s.Claim(ctx, "chat", now.Add(time.Hour)); err != nil || !notice.NewLow {
		t.Fatalf("lost pre-reset event: %+v %v", notice, err)
	}
}

func TestNewLowConcurrentCheckAndOutboxRollback(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	path := filepath.Join(t.TempDir(), "new-low.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	second, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	r := lowRule("one")
	if err := s.BootstrapRules(ctx, []domain.Rule{r}, "chat", now); err != nil {
		t.Fatal(err)
	}
	r = currentRule(t, s, r.ID)
	sampleLow(t, s, r, now.Add(time.Second), lowOrder(20))
	sqlExec := func(statement string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	sqlExec(`CREATE TRIGGER fail_notice BEFORE INSERT ON notifications BEGIN SELECT RAISE(ABORT,'test outbox failure'); END;`)
	orders := []domain.Order{lowOrder(10)}
	breakAt := now.Add(2 * time.Second)
	if _, err := s.Observe(ctx, r, domain.Item{}, "test", orders, breakAt, "chat", false); err == nil {
		t.Fatal("expected outbox rollback")
	}
	if state := checkLow(t, s, r.ID); state.Lowest != 20 || state.Breaks != 0 {
		t.Fatal(state)
	}
	sqlExec("DROP TRIGGER fail_notice")
	var wg sync.WaitGroup
	for _, db := range []*Store{s, second} {
		wg.Go(func() {
			if _, err := db.Observe(ctx, r, domain.Item{}, "test", orders, breakAt, "chat", false); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if state := checkLow(t, s, r.ID); state.Lowest != 10 || state.Breaks != 1 {
		t.Fatal(state)
	}
	var events, notices int
	if err := s.db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM low_price_events),(SELECT count(*) FROM notifications)").Scan(&events, &notices); err != nil || events != 1 || notices != 1 {
		t.Fatalf("events=%d notices=%d err=%v", events, notices, err)
	}
	n, _, err := s.Claim(ctx, "chat", now.Add(time.Hour))
	if err != nil || !n.NewLow {
		t.Fatalf("%+v %v", n, err)
	}
	if err := second.BootstrapRules(ctx, nil, "chat", now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	valid, err := second.CurrentNotification(ctx, n)
	if err != nil || !valid {
		t.Fatalf("valid=%v err=%v", valid, err)
	}
	retry, _, err := second.Claim(ctx, "chat", now.Add(2*time.Hour))
	if err != nil || retry.ID != n.ID || retry.Attempts != 2 {
		t.Fatalf("%+v %v", retry, err)
	}
}

func TestRealtimeRecordSurvivesExecutionChangesAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "realtime.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := domain.Rule{ID: "low", Slug: "item", Mode: domain.NewLow, Execution: "hybrid", Enabled: true, Side: "sell", Source: "all", Status: "any", MinQuantity: 1}
	if err := s.BootstrapRules(ctx, []domain.Rule{r}, "chat", now); err != nil {
		t.Fatal(err)
	}
	r, err = s.Rule(ctx, r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	observe := func(db *Store, rule domain.Rule, offset time.Duration, price int, source string) (Observation, error) {
		order := lowOrder(price)
		return db.ObserveSnapshot(ctx, rule, domain.Item{Slug: rule.Slug, Name: "Fixture"}, market.Snapshot{
			At: now.Add(offset), Orders: []domain.Order{order}, Version: "fixture",
			Confirmation: market.Confirmation{Source: source, OrderIDs: map[string]struct{}{order.ID: {}}},
		}, "chat", false)
	}
	if o, err := observe(s, r, time.Second, 50, market.Realtime); err != nil || o.Queued != 0 {
		t.Fatalf("early baseline: %+v %v", o, err)
	}
	if state, err := s.LowState(ctx, r.ID); err != nil || state.Initial != 0 {
		t.Fatalf("early initial: %+v %v", state, err)
	}
	if _, err := observe(s, r, 2*time.Second, 60, market.Scheduled); err != nil {
		t.Fatal(err)
	}
	if o, err := observe(s, r, 3*time.Second, 50, market.Realtime); err != nil || o.Queued != 1 {
		t.Fatalf("early record: %+v %v", o, err)
	}
	stale := r
	r.Execution = "polling"
	if err := s.ChangeRule(ctx, RuleChange{Rule: r}, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := observe(s, stale, 5*time.Second, 40, market.Realtime); !errors.Is(err, ErrRuleChanged) {
		t.Fatalf("stale check: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.BootstrapRules(ctx, nil, "chat", now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	r, err = s.Rule(ctx, r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := s.LowState(ctx, r.ID); err != nil || s.Initial != 60 || s.Lowest != 50 || s.Breaks != 1 {
		t.Fatalf("restored: %+v %v", s, err)
	}
	if o, err := observe(s, r, 7*time.Second, 50, market.Scheduled); err != nil || o.Queued != 0 {
		t.Fatalf("duplicate record: %+v %v", o, err)
	}
	n, _, err := s.Claim(ctx, "chat", now.Add(8*time.Second))
	if err != nil || n.ID == 0 || n.Source != market.Realtime {
		t.Fatalf("outbox ID %d source %s: %v", n.ID, n.Source, err)
	}
	r, err = s.Rule(ctx, r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	r.Execution = "hybrid"
	if err := s.ChangeRule(ctx, RuleChange{Rule: r}, now.Add(8*time.Second)); err != nil {
		t.Fatal(err)
	}
	r, err = s.Rule(ctx, r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeRule(ctx, RuleChange{Rule: r, Complete: true}, now.Add(9*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := observe(s, r, 10*time.Second, 30, market.Realtime); !errors.Is(err, ErrRuleChanged) {
		t.Fatalf("completed check: %v", err)
	}
}
