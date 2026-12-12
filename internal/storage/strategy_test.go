package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

func marketRule(mode domain.WatchMode) domain.Rule {
	r := domain.Rule{Mode: mode, ID: "signal", Slug: "item", Side: "sell", Source: "all",
		Platform: "pc", Language: "en", Status: "any", MinQuantity: 1, Crossplay: true, Enabled: true, Revision: 1}
	if mode == domain.NewHigh {
		r.Side = "buy"
	}
	return r
}

func listing(side string, price int) domain.Order {
	return domain.Order{ID: "listing", Side: side, Platinum: price, Quantity: 8, User: domain.User{Name: "Trader", Status: "ingame"}}
}

func priceFixture(t *testing.T, r domain.Rule, at time.Time) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "market.db")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.BootstrapRules(t.Context(), []domain.Rule{r}, "chat", at); err != nil {
		t.Fatal(err)
	}
	return s, path
}

func checkPrice(t *testing.T, s *Store, r domain.Rule, at time.Time, value int, event bool, cached ...bool) Observation {
	t.Helper()
	var orders []domain.Order
	if value > 0 {
		orders = []domain.Order{listing(r.Side, value)}
	}
	sample := market.Snapshot{At: at, Version: "wfm-v2", Orders: orders, Cached: len(cached) > 0 && cached[0]}
	result, err := s.ObserveSnapshot(t.Context(), r, domain.Item{Slug: r.Slug, Name: "Test Item"}, sample, "chat", false)
	if err != nil || result.Event != event {
		t.Fatalf("mode=%s at=%s price=%d: result=%+v err=%v event want=%t", r.Mode, at, value, result, err, event)
	}
	return result
}

func TestSeriesSeparatesTradeScopeAndSharesIndependentSamples(t *testing.T) {
	r := marketRule(domain.Threshold)
	now := time.Date(2026, 8, 26, 8, 10, 0, 0, time.UTC)
	s, _ := priceFixture(t, r, now)
	valid := listing("sell", 18)
	mixed := []domain.Order{valid, listing("buy", 15)}
	for _, field := range []func(*domain.Order){
		func(o *domain.Order) { o.Rank = new(0) }, func(o *domain.Order) { o.Charges = new(2) },
		func(o *domain.Order) { o.AmberStars = new(0) }, func(o *domain.Order) { o.CyanStars = new(3) },
		func(o *domain.Order) { o.Subtype = "variant" }, func(o *domain.Order) { o.PerTrade = 3 },
	} {
		o := listing("sell", 1)
		field(&o)
		if r.SeriesOrder(o) {
			t.Fatalf("accepted incompatible listing %+v", o)
		}
		mixed = append(mixed, o)
	}
	record := func(rule domain.Rule, at time.Time, prices []domain.Order, cached bool) {
		t.Helper()
		if err := s.RecordPriceSample(t.Context(), rule, market.Snapshot{At: at, Orders: prices, Version: "1", Cached: cached}); err != nil {
			t.Fatal(err)
		}
	}
	record(r, now, mixed, false)
	policy := r
	policy.ID, policy.Target, policy.Cooldown, policy.Interval, policy.Language = "other", 70, time.Hour, time.Minute, "zh-hans"
	record(policy, now, []domain.Order{listing("sell", 2)}, false)
	record(r, now.Add(time.Minute), []domain.Order{listing("sell", 4)}, true)
	record(r, now.Add(2*time.Minute), nil, false)
	top := r
	top.Source = "top"
	record(top, now, []domain.Order{listing("sell", 8)}, false)
	h, err := s.ReadSeries(t.Context(), r.SeriesKey("sell"), now, now.Add(time.Hour))
	if err != nil || len(h.Points) != 1 || h.Samples != 1 || h.Observations != 2 || h.Min != 18 || h.Max != 18 {
		t.Fatalf("shared series: %+v %v", h, err)
	}
	for _, rule := range []domain.Rule{top, r} {
		side, expected := "sell", 8
		if rule.Source == "all" {
			side, expected = "buy", 15
		}
		h, err := s.ReadSeries(t.Context(), rule.SeriesKey(side), now, now.Add(time.Hour))
		if err != nil || h.Min != expected {
			t.Fatalf("isolated series: %+v %v", h, err)
		}
	}
	for _, apply := range []func(*domain.Rule){
		func(r *domain.Rule) { r.Platform = "ps4" }, func(r *domain.Rule) { r.Status = "offline" },
		func(r *domain.Rule) { r.Crossplay = false }, func(r *domain.Rule) { r.MinQuantity = 3 },
		func(r *domain.Rule) { r.Rank = new(0) }, func(r *domain.Rule) { r.Subtype = "a/b" },
		func(r *domain.Rule) { r.Charges = new(0) }, func(r *domain.Rule) { r.AmberStars = new(0) },
		func(r *domain.Rule) { r.CyanStars = new(0) }, func(r *domain.Rule) { r.PerTrade = 3 },
	} {
		separate := r
		apply(&separate)
		if separate.SeriesKey("sell") == r.SeriesKey("sell") {
			t.Fatalf("identity conflates %+v with %+v", separate, r)
		}
	}
}

func TestRollingLowBoundaryCoverageAndExpiration(t *testing.T) {
	r := marketRule(domain.RollingLow)
	r.Signal = domain.SignalPolicy{Days: 1, MinSamples: 2, CoveragePercent: 25}
	now := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	s, _ := priceFixture(t, r, now)
	tick := func(hours int) time.Time { return now.Add(time.Duration(hours) * time.Hour) }
	checkPrice(t, s, r, tick(0), 100, false)
	checkPrice(t, s, r, tick(12), 105, false)
	checkPrice(t, s, r, tick(24), 100, false) // left boundary includes the first observation
	checkPrice(t, s, r, tick(25), 95, true)
	checkPrice(t, s, r, tick(25), 90, false) // duplicate conflicting observation
	checkPrice(t, s, r, tick(24).Add(time.Minute), 101, false)
	checkPrice(t, s, r, tick(26), 95, false, true)
	checkPrice(t, s, r, tick(27), 95, false)
	checkPrice(t, s, r, tick(38), 105, false)
	checkPrice(t, s, r, tick(48), 110, false)
	checkPrice(t, s, r, tick(52), 98, true)
	state, err := s.StrategyState(t.Context(), r.ID)
	if err != nil || state.Baseline != 105 || state.Coverage != 10*time.Hour || !state.Sufficient {
		t.Fatalf("rolling state: %+v %v", state, err)
	}
}

func TestHighStateDurableAndNotificationConsistent(t *testing.T) {
	r := marketRule(domain.NewHigh)
	now := time.Now().Truncate(time.Millisecond)
	s, path := priceFixture(t, r, now)
	checkPrice(t, s, r, now, 10, false)
	checkPrice(t, s, r, now.Add(time.Minute), 9, false)
	checkPrice(t, s, r, now.Add(2*time.Minute), 0, false)
	checkPrice(t, s, r, now.Add(3*time.Minute), 80, false, true)
	checkPrice(t, s, r, now.Add(4*time.Minute), 11, true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	at := now.Add(5 * time.Minute)
	notice, _, err := s.Claim(t.Context(), "chat", at)
	if err != nil || !notice.PriceEvent || notice.NewLow {
		t.Fatalf("claim: %+v %v", notice, err)
	}
	if strings.Count(notice.Text, "/w Trader ") != 1 {
		t.Fatalf("expected one whisper: %s", notice.Text)
	}
	next := at.Add(time.Second)
	if err := s.Complete(t.Context(), notice, "chat", "queued", 0, "server error", next, time.Time{}, at); err != nil {
		t.Fatal(err)
	}
	notice, _, err = s.Claim(t.Context(), "chat", next)
	if err != nil || notice.Attempts != 2 {
		t.Fatalf("retry: %+v %v", notice, err)
	}
	if err := s.Prune(t.Context(), next, next); err != nil {
		t.Fatal(err)
	}
	var retained int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM price_samples WHERE series=? AND collected_at=?", r.SeriesKey("buy"), now.Add(4*time.Minute).UnixMilli()).Scan(&retained); err != nil || retained != 1 {
		t.Fatalf("pending delivery reference: %d %v", retained, err)
	}
	if err := s.Complete(t.Context(), notice, "chat", "sent", 12, "", time.Time{}, time.Time{}, next); err != nil {
		t.Fatal(err)
	}
	events, _, err := s.Alerts(t.Context(), "intelligent", now, 0, 4)
	if err != nil || len(events) != 1 || events[0].State != "sent" {
		t.Fatalf("events: %+v %v", events, err)
	}
	checkPrice(t, s, r, now.Add(6*time.Minute), 11, false)
	paused := r
	paused.Enabled = false
	if err := s.ChangeRule(t.Context(), RuleChange{Rule: paused}, now.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Observe(t.Context(), r, domain.Item{}, "test", nil, at, "chat", false); !errors.Is(err, ErrRuleChanged) {
		t.Fatalf("expected stale revision rejection: %v", err)
	}
	r.Revision++
	if err := s.ChangeRule(t.Context(), RuleChange{Rule: r}, now.Add(8*time.Minute)); err != nil {
		t.Fatal(err)
	}
	r.Revision++
	checkPrice(t, s, r, now.Add(9*time.Minute), 12, true)
	if err := s.ChangeRule(t.Context(), RuleChange{Rule: r, ResetLow: true}, now.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	r.Revision++
	checkPrice(t, s, r, now.Add(11*time.Minute), 6, false)
	state, err := s.StrategyState(t.Context(), r.ID)
	if err != nil || state.Baseline != 6 {
		t.Fatalf("high state: %+v %v", state, err)
	}
	events, _, err = s.Alerts(t.Context(), "intelligent", now, 0, 4)
	if err != nil || len(events) != 2 || events[0].State != "cancelled" {
		t.Fatalf("reset lost old event or queued notification: %+v %v", events, err)
	}
}

func TestSmartLowArmingAndTransactionalEvents(t *testing.T) {
	r := marketRule(domain.SmartLow)
	r.Signal = domain.SignalPolicy{Days: 1, MinSamples: 4, CoverageHours: 1, MinChange: 2}
	r.Cooldown = 4 * time.Hour
	now := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	s, _ := priceFixture(t, r, now)
	for j := 0; j < 5; j++ {
		checkPrice(t, s, r, now.Add(time.Duration(j)*30*time.Minute), 100, false)
	}
	first := now.Add(150 * time.Minute)
	if _, err := s.db.ExecContext(t.Context(), "CREATE TRIGGER fail_queue BEFORE INSERT ON notifications BEGIN SELECT RAISE(ABORT, 'test transaction'); END"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Observe(t.Context(), r, domain.Item{}, "test", []domain.Order{listing("sell", 75)}, first, "chat", false)
	if err == nil {
		t.Fatal("notification failure committed partial event")
	}
	state, err := s.StrategyState(t.Context(), r.ID)
	if err != nil || state.Anomaly != 0 || !state.Collected.Before(first) {
		t.Fatalf("partial state: %+v %v", state, err)
	}
	if _, err := s.db.ExecContext(t.Context(), "DROP TRIGGER fail_queue"); err != nil {
		t.Fatal(err)
	}
	checkPrice(t, s, r, first, 75, true)
	checkPrice(t, s, r, first.Add(time.Minute), 74, false)
	if result := checkPrice(t, s, r, first.Add(2*time.Minute), 70, true); result.Queued != 0 {
		t.Fatal("cooldown queued a further drop")
	}
	checkPrice(t, s, r, first.Add(3*time.Minute), 0, false)
	checkPrice(t, s, r, first.Add(4*time.Minute), 91, false)
	checkPrice(t, s, r, first.Add(5*time.Minute), 75, true)
	events, _, err := s.Alerts(t.Context(), "intelligent", now, 0, 5)
	if err != nil || len(events) != 3 || events[0].State != "cooldown" || !strings.Contains(events[0].Text, "历史中位数") || !strings.Contains(events[0].Text, "P10") {
		t.Fatalf("events: %+v %v", events, err)
	}
}

func TestStrategyResetClearsCooldownAndSubMillisecondBounds(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "reset-bounds.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	t0 := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	r := marketRule(domain.NewHigh)
	r.Side = "buy"
	r.Cooldown = time.Hour
	if err := s.BootstrapRules(ctx, []domain.Rule{r}, "dest", t0); err != nil {
		t.Fatal(err)
	}
	item := domain.Item{Slug: r.Slug, Name: "Test Item"}
	bid := func(at time.Time, price int) Observation {
		t.Helper()
		obs, err := s.Observe(ctx, r, item, "test", []domain.Order{{ID: fmt.Sprintf("b-%d", at.UnixMilli()), Side: "buy", Platinum: price, Quantity: 1, User: domain.User{Name: "Buyer", Status: "ingame"}}}, at, "dest", false)
		if err != nil {
			t.Fatal(err)
		}
		return obs
	}
	bid(t0, 50)
	if obs := bid(t0.Add(time.Minute), 70); obs.Queued != 1 {
		t.Fatalf("expected initial new_high alert: %+v", obs)
	}
	// Reset strategy 2 minutes later (well inside the 1h cooldown window).
	resetAt := t0.Add(2 * time.Minute)
	if err := s.ChangeRule(ctx, RuleChange{Rule: r, ResetLow: true}, resetAt); err != nil {
		t.Fatal(err)
	}
	r.Revision++
	bid(resetAt.Add(time.Minute), 40)
	// Post-reset new high must NOT be suppressed by pre-reset event cooldown.
	if obs := bid(resetAt.Add(2*time.Minute), 60); obs.Queued != 1 {
		t.Fatalf("pre-reset event suppressed post-reset strategy alert: %+v", obs)
	}

	// Sub-millisecond [from, to) query bounds must exclude samples before from and include samples before to.
	series := r.SeriesKey("buy")
	from := t0.Add(500 * time.Microsecond)           // strictly after t0 (0ms)
	to := t0.Add(time.Minute + 500*time.Microsecond) // strictly after t0+1m
	points, quality, err := s.AnalyticalSeries(ctx, series, from, to, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 || !points[0].At.Equal(t0.Add(time.Minute)) || quality.Samples != 1 {
		t.Fatalf("sub-millisecond [from, to) mismatch: points=%+v quality=%+v", points, quality)
	}
}

func BenchmarkReadSeries90Days(b *testing.B) {
	path := filepath.Join(b.TempDir(), "market.db")
	ctx := context.Background()
	s, err := Open(ctx, path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	now := time.Now().UTC().Truncate(time.Millisecond)
	from := now.Add(-90 * 24 * time.Hour)
	series := marketRule(domain.Threshold).SeriesKey("sell")
	_, err = s.db.ExecContext(ctx, `WITH RECURSIVE minutes(n) AS (SELECT 0 UNION ALL SELECT n+1 FROM minutes WHERE n+1<129600)
	INSERT INTO price_samples(series,collected_at,price,listings,api_version) SELECT ?,?+n*60000,80+(n%41),4,'v2' FROM minutes`, series, from.UnixMilli())
	if err != nil {
		b.Fatal(err)
	}
	var pages, size int64
	if err := s.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
		b.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&size); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		history, err := s.ReadSeries(ctx, series, from, now)
		if err != nil || history.Samples != 129600 || len(history.Points) < 4320 {
			b.Fatalf("history=%d/%d %v", len(history.Points), history.Samples, err)
		}
		_ = domain.SummarizePrices(history.Points)
	}
	b.ReportMetric(float64(pages*size), "db-B")
	if info, err := os.Stat(path + "-wal"); err == nil {
		b.ReportMetric(float64(info.Size()), "wal-B")
	}
}

func BenchmarkWriteDuringHistory(b *testing.B) {
	ctx := b.Context()
	s, err := Open(ctx, filepath.Join(b.TempDir(), "mixed.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	series := marketRule(domain.Threshold).SeriesKey("sell")
	if _, err = s.db.ExecContext(ctx, `WITH RECURSIVE minutes(n) AS (
		SELECT 0 UNION ALL SELECT n+1 FROM minutes WHERE n+1<129600
	) INSERT INTO price_samples(series,collected_at,price,listings,api_version)
	SELECT ?,?+n*60000,CASE WHEN n%7!=0 THEN 80+(n%41) END,4,'fixture' FROM minutes`, series, from.UnixMilli()); err != nil {
		b.Fatal(err)
	}
	var elapsed, maxWait time.Duration
	before := s.db.Stats()
	for b.Loop() {
		read := make(chan error, 1)
		go func() {
			_, err := s.ReadSeries(ctx, series, from, from.Add(90*24*time.Hour))
			read <- err
		}()
		// Give the range query a head start, as when an ongoing analysis
		// overlaps a new price observation.
		time.Sleep(5 * time.Millisecond)
		start := time.Now()
		err := s.PauseMarket(ctx, start)
		cost := time.Since(start)
		elapsed += cost
		maxWait = max(maxWait, cost)
		if err != nil {
			b.Fatal(err)
		}
		if err := <-read; err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "write-ns/op")
	b.ReportMetric(float64(maxWait.Nanoseconds()), "write-max-ns")
	b.ReportMetric(float64((s.db.Stats().WaitDuration-before.WaitDuration).Nanoseconds())/float64(b.N), "db-wait-ns/op")
}

func TestRawSamplePagesKeepBothDirectionsAndEmptyResponse(t *testing.T) {
	r := marketRule(domain.Threshold)
	now := time.Now().Truncate(time.Millisecond)
	s, _ := priceFixture(t, r, now)
	ctx := t.Context()
	for _, side := range []string{"buy", "sell"} {
		_, err := s.db.ExecContext(ctx, `WITH RECURSIVE minutes(n) AS (SELECT 0 UNION ALL SELECT n+1 FROM minutes WHERE n<1502)
		INSERT INTO price_samples(series,collected_at,price,listings,api_version) SELECT ?,?+n*60000,CASE WHEN n=0 THEN NULL ELSE 50 END,CASE WHEN n=0 THEN 0 ELSE 4 END,'v2' FROM minutes`,
			r.SeriesKey(side), now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	page, next, err := s.SamplePage(ctx, r, now, now.Add(1503*time.Minute))
	if err != nil || len(page) != 3000 || next.IsZero() || !next.Equal(page[len(page)-1].At) {
		t.Fatalf("first page: %d next=%s %v", len(page), next, err)
	}
	older, last, err := s.SamplePage(ctx, r, now, next)
	if err != nil || len(older) != 6 || !last.IsZero() || older[0].Price == nil || older[5].Price != nil || older[5].Listings != 0 {
		t.Fatalf("second page: %+v next=%s %v", older, last, err)
	}
}

func TestStorageAuditFixesDestinationChangePruneSignalResetAndLargeBaseline(t *testing.T) {
	ctx := t.Context()
	now := time.Now().Truncate(time.Millisecond)
	r := marketRule(domain.NewHigh)
	s, _ := priceFixture(t, r, now)
	checkPrice(t, s, r, now, 100, false)
	checkPrice(t, s, r, now.Add(time.Minute), 120, true)

	// Changing destination cancels queued price_event notifications so they are not orphaned.
	if err := s.BootstrapRules(ctx, nil, "new-chat", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _, err := s.Claim(ctx, "chat", now.Add(3*time.Minute)); err != nil || n.ID != 0 {
		t.Fatalf("old destination notification survived destination change: %+v %v", n, err)
	}

	// RealtimeProfile handles REAL baseline >= 1e6 without strconv ParseInt scientific-notation error.
	if _, err := s.db.ExecContext(ctx, `UPDATE strategy_state SET baseline=1500000.0 WHERE rule_id=?`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, baseline, err := s.RealtimeProfile(ctx, r); err != nil || baseline != 1500000 {
		t.Fatalf("RealtimeProfile failed on >=1e6 baseline: baseline=%d err=%v", baseline, err)
	}

	// Editing SmartLow signal parameters resets strategy_state.
	smart := marketRule(domain.SmartLow)
	smart.ID, smart.Revision = "smart-reset", 0
	smart.Signal = domain.SignalPolicy{Days: 7, MinSamples: 2, CoverageHours: 1, Discount: 15, MinChange: 1, Percentile: 10}
	if err := s.ChangeRule(ctx, RuleChange{Rule: smart}, now); err != nil {
		t.Fatal(err)
	}
	smart.Revision = 1
	checkPrice(t, s, smart, now.Add(3*time.Minute), 100, false)
	updated := smart
	updated.Signal.Discount = 25
	if err := s.ChangeRule(ctx, RuleChange{Rule: updated}, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if state, err := s.StrategyState(ctx, smart.ID); err != nil || !state.Collected.IsZero() {
		t.Fatalf("strategy_state not reset on signal edit: %+v %v", state, err)
	}

	// Prune cleans aged low_price_events without pending notifications.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO low_price_events(rule_id,rule_revision,slug,order_id,initial_price,previous_low,new_low,collected_at)
		VALUES(?,1,'item','o1',100,90,80,?)`, r.ID, now.Add(-100*24*time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, now.Add(-90*24*time.Hour), now.Add(-90*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM low_price_events`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("aged low_price_events not pruned: count=%d err=%v", count, err)
	}
}

func TestAuditRegressionsStorage(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	r := marketRule(domain.Threshold)
	r.Target = 15
	r.Interval = time.Minute
	r.Execution = "hybrid"
	s, _ := priceFixture(t, r, now)
	item := domain.Item{ID: "i1", Slug: r.Slug, Name: "Item"}

	// 1. Out-of-order cached threshold snapshot must not cancel fresher realtime alert.
	ord := domain.Order{ID: "o-fast", Side: "sell", Platinum: 10, Quantity: 1, User: domain.User{Name: "Seller", Status: "ingame"}}
	rtSnap := market.Snapshot{Orders: []domain.Order{ord}, Version: "2", At: now.Add(2 * time.Minute), Source: market.Realtime, Confirmation: market.Confirmation{Source: market.Realtime, OrderIDs: map[string]struct{}{"o-fast": {}}}}
	if obs, err := s.ObserveSnapshot(ctx, r, item, rtSnap, "chat", false); err != nil || obs.Queued != 1 {
		t.Fatalf("realtime observe: %+v %v", obs, err)
	}
	staleSnap := market.Snapshot{Orders: nil, Version: "2", At: now.Add(time.Minute), Cached: true, Source: market.Scheduled}
	if _, err := s.ObserveSnapshot(ctx, r, item, staleSnap, "chat", false); err != nil {
		t.Fatal(err)
	}
	// 2. Execution/priority fast path keeps queued notification even when Rule came from DB (with CreatedAt/Revision).
	loaded, err := s.Rule(ctx, r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	loaded.Execution = "polling"
	if err := s.ChangeRule(ctx, RuleChange{Rule: loaded}, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	n, _, err := s.Claim(ctx, "chat", now.Add(3*time.Minute))
	if err != nil || n.ID == 0 {
		t.Fatalf("notification lost across stale cached observe or execution fast path: %+v %v", n, err)
	}
	// 3. Complete with zero next time persists 0, not negative UnixMilli.
	if err := s.Complete(ctx, n, "chat", "sent", 99, "", time.Time{}, time.Time{}, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var nextAttempt int64
	if err := s.db.QueryRowContext(ctx, `SELECT next_attempt FROM notifications WHERE id=?`, n.ID).Scan(&nextAttempt); err != nil || nextAttempt != 0 {
		t.Fatalf("next_attempt=%d err=%v", nextAttempt, err)
	}
	// 4. ObserveSnapshot with Revision==0 on paused rule returns ErrRuleChanged.
	loaded.Revision++
	loaded.Enabled = false
	if err := s.ChangeRule(ctx, RuleChange{Rule: loaded}, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	zeroRev := loaded
	zeroRev.Revision = 0
	if _, err := s.ObserveSnapshot(ctx, zeroRev, item, market.Snapshot{At: now.Add(5 * time.Minute), Source: market.Scheduled}, "chat", false); !errors.Is(err, ErrRuleChanged) {
		t.Fatalf("paused rule with rev 0 accepted: %v", err)
	}
	// 5. SmartLow resets anomaly across !Sufficient outage.
	smart := marketRule(domain.SmartLow)
	smart.ID, smart.Revision = "smart-outage", 0
	smart.Signal = domain.SignalPolicy{Days: 1, MinSamples: 4, CoverageHours: 1, Discount: 15, MinChange: 2, Percentile: 10}
	if err := s.ChangeRule(ctx, RuleChange{Rule: smart}, now); err != nil {
		t.Fatal(err)
	}
	smart.Revision = 1
	for j := range 5 {
		checkPrice(t, s, smart, now.Add(time.Duration(j)*30*time.Minute), 100, false)
	}
	checkPrice(t, s, smart, now.Add(150*time.Minute), 75, true)
	if st, err := s.StrategyState(ctx, smart.ID); err != nil || st.Anomaly != 75 {
		t.Fatalf("expected anomaly=75: %+v %v", st, err)
	}
	checkPrice(t, s, smart, now.Add(48*time.Hour), 75, false)
	if st, err := s.StrategyState(ctx, smart.ID); err != nil || st.Sufficient || st.Anomaly != 0 {
		t.Fatalf("anomaly retained across outage: %+v %v", st, err)
	}
	// 6. Pre-send cancelled digest does not block re-queuing for the same period.
	key := BotKey{Bot: "123", User: 42, Chat: 42}
	pref := DigestPreference{User: 42, Enabled: true, Cadence: "daily", Minute: 600, Zone: "UTC", Pool: "favorite"}
	if err := s.QueueDigest(ctx, key, pref, "daily/2026-09-01", "first", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE digest_deliveries SET state='cancelled',error='schedule changed' WHERE period='daily/2026-09-01'`); err != nil {
		t.Fatal(err)
	}
	if exists, err := s.DigestExists(ctx, key, "daily/2026-09-01"); err != nil || exists {
		t.Fatalf("pre-send cancelled digest blocked period: exists=%v err=%v", exists, err)
	}
	if err := s.QueueDigest(ctx, key, pref, "daily/2026-09-01", "second", now.Add(time.Minute)); err != nil {
		t.Fatalf("re-queue digest failed: %v", err)
	}
	// 7. Custom pools are exempt from 20-entry collection eviction.
	for n := range 25 {
		_, err := s.CommitUpdate(ctx, key.Bot, int64(n+1), BotAction{
			Key:         key,
			Collections: []CollectionChange{{Kind: "pools", Entry: "p" + strings.Repeat("x", 1) + string(rune('a'+n%26)) + string(rune('0'+n/26)), Body: "pool"}},
		}, now.Add(time.Duration(n)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
	}
	pools, _, err := s.Collection(ctx, key, "pools", 0, 30)
	if err != nil || len(pools) != 25 {
		t.Fatalf("pools evicted: len=%d err=%v", len(pools), err)
	}
}

func BenchmarkHistoryRanges(b *testing.B) {
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	s, err := Open(b.Context(), filepath.Join(b.TempDir(), "range.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	series := marketRule(domain.Threshold).SeriesKey("sell")
	start := now.Add(-90 * 24 * time.Hour)
	if _, err := s.db.ExecContext(b.Context(), `WITH RECURSIVE n(v) AS (VALUES(0) UNION ALL SELECT v+1 FROM n WHERE v<129599)
	INSERT INTO price_samples(series,collected_at,price,listings,api_version,observation_source)
	SELECT ?,?+v*60000,CASE WHEN v%123<110 AND v/1200%3!=0 THEN 80+v%41 END,3,'fixture',
	CASE WHEN v%3=0 THEN 'manual' ELSE 'scheduled' END FROM n`, series, start.UnixMilli()); err != nil {
		b.Fatal(err)
	}
	var sqlite, journal string
	var synchronous, checkpoint int
	for _, pragma := range []struct {
		sql    string
		target any
	}{
		{"SELECT sqlite_version()", &sqlite}, {"PRAGMA journal_mode", &journal},
		{"PRAGMA synchronous", &synchronous}, {"PRAGMA wal_autocheckpoint", &checkpoint},
	} {
		if err := s.db.QueryRowContext(b.Context(), pragma.sql).Scan(pragma.target); err != nil {
			b.Fatal(err)
		}
	}
	b.Logf("SQLite %s journal_mode=%s synchronous=%d wal_autocheckpoint=%d", sqlite, journal, synchronous, checkpoint)
	for _, days := range []int{7, 30, 90} {
		b.Run(fmt.Sprintf("%dd-gaps", days), func(b *testing.B) {
			from := now.Add(time.Duration(-days) * 24 * time.Hour)
			for b.Loop() {
				if _, quality, err := s.AnalyticalSeries(b.Context(), series, from, now, false); err != nil || quality.Samples < days*500 {
					b.Fatalf("history samples=%d: %v", quality.Samples, err)
				}
			}
		})
	}
}

func TestClaimedThresholdRequiresCurrentOrder(t *testing.T) {
	for _, change := range []string{"missing", "price", "offline", "expired"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			r := marketRule(domain.Threshold)
			r.Interval, r.Target, r.Status = time.Minute, 20, "online"
			s, _ := priceFixture(t, r, now)
			checkPrice(t, s, r, now, 15, false)
			n, _, err := s.Claim(ctx, "chat", now)
			if err != nil || n.ID == 0 {
				t.Fatal(n, err)
			}
			if ok, err := s.CurrentNotification(ctx, n); err != nil || !ok {
				t.Fatal(ok, err)
			}
			orders := []domain.Order{listing("sell", 15)}
			switch change {
			case "missing":
				orders = nil
			case "price":
				orders[0].Platinum = 14
			case "offline":
				orders[0].User.Status = "offline"
			case "expired":
				if _, err := s.db.ExecContext(ctx, "UPDATE notifications SET expires_at=? WHERE id=?", now.UnixMilli(), n.ID); err != nil {
					t.Fatal(err)
				}
			}
			if change != "expired" {
				if _, err := s.Observe(ctx, r, domain.Item{Slug: r.Slug}, "test", orders, now.Add(time.Second), "chat", false); err != nil {
					t.Fatal(err)
				}
			}
			if ok, err := s.CurrentNotification(ctx, n); err != nil || ok {
				t.Fatal("stale order valid", ok, err)
			}
			if err := s.Complete(ctx, n, "chat", "queued", 0, "retry", now, time.Time{}, now); err != nil {
				t.Fatal(err)
			}
			if retry, _, err := s.Claim(ctx, "chat", now.Add(time.Second)); err != nil || retry.ID != 0 {
				t.Fatal(retry, err)
			}
		})
	}
}

func TestScheduledSampleWinsSharedResponse(t *testing.T) {
	ctx := t.Context()
	now := time.Now().Truncate(time.Millisecond)
	r := marketRule(domain.SmartLow)
	s, _ := priceFixture(t, r, now)
	for index, sources := range [][]string{{market.Manual, market.Scheduled}, {market.Scheduled, market.Manual}, {market.Manual, market.Manual}} {
		at := now.Add(time.Duration(index) * time.Hour)
		for _, source := range sources {
			sample := market.Snapshot{At: at, Source: source, Version: "v2", Orders: []domain.Order{listing("sell", 15)}}
			if source == market.Scheduled {
				if _, err := s.ObserveSnapshot(ctx, r, domain.Item{Slug: r.Slug}, sample, "chat", false); err != nil {
					t.Fatal(err)
				}
			} else if err := s.RecordPriceSample(ctx, r, sample); err != nil {
				t.Fatal(err)
			}
		}
	}
	shared := market.Snapshot{At: now.Add(3 * time.Hour), Source: market.Manual, Version: "v2", Orders: []domain.Order{listing("sell", 15)}}
	done := make(chan error, 1)
	go func() { done <- s.RecordPriceSample(ctx, r, shared) }()
	scheduled := shared
	scheduled.Source = market.Scheduled
	_, err := s.ObserveSnapshot(ctx, r, domain.Item{Slug: r.Slug}, scheduled, "chat", false)
	if manualErr := <-done; manualErr != nil || err != nil {
		t.Fatal(manualErr, err)
	}
	for manual, want := range map[bool]int{false: 3, true: 4} {
		points, _, err := s.AnalyticalSeries(ctx, r.SeriesKey("sell"), now, now.Add(4*time.Hour), manual)
		if err != nil || len(points) != want {
			t.Fatal(manual, points, err)
		}
	}
}
