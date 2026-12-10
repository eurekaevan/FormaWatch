package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/monitor"
	"formawatch/internal/storage"
	"formawatch/internal/testhttp"
)

func TestHybridConfirmationAndPeriodicIsolation(t *testing.T) {
	for _, count := range []int{5, 10, 100} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			t.Parallel()
			testHybridConfirmationAndPeriodicIsolation(t, count)
		})
	}
}

func testHybridConfirmationAndPeriodicIsolation(t *testing.T, count int) {
	ctx, cancel := context.WithTimeout(t.Context(), 18*time.Second)
	defer cancel()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(configPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(ctx, filepath.Join(dir, "hybrid.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var price, bid atomic.Int64
	price.Store(60)
	bid.Store(30)
	var calls atomic.Int64
	client := market.New(testhttp.URL, "test", cfg.HTTP, cfg.Market, testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/v2/item/") {
			_, _ = io.WriteString(w, `{"apiVersion":"2","error":null,"data":{"id":"item","slug":"fixture","i18n":{"en":{"name":"Test Item"},"zh-hans":{"name":"测试商品"}}}}`)
			return
		}
		calls.Add(1)
		_, _ = fmt.Fprintf(w, `{"apiVersion":"2","error":null,"data":[%s,%s]}`, listing("ask", "sell", price.Load()), listing("bid", "buy", bid.Load()))
	}))
	client.EnableCache(10 * time.Second)
	rules := []domain.Rule{
		{ID: "low", Slug: "fixture", Side: "sell", Mode: domain.NewLow, Execution: "hybrid"},
		{ID: "high", Slug: "fixture", Side: "buy", Mode: domain.NewHigh, Execution: "hybrid"},
		{ID: "threshold", Slug: "fixture", Side: "sell", Target: 55, Execution: "hybrid"},
		{ID: "rolling", Slug: "fixture", Side: "sell", Mode: domain.RollingLow},
		{ID: "smart", Slug: "fixture", Side: "sell", Mode: domain.SmartLow},
	}
	for i := len(rules); i < count; i++ {
		rules = append(rules, domain.Rule{ID: fmt.Sprintf("shared-%03d", i), Slug: "fixture", Side: "sell", Target: 50 + i%10, Execution: "hybrid"})
	}
	const interval = 8 * time.Second // Leave room for two confirmations using the default minimum interval.
	for index := range rules {
		r := &rules[index]
		r.Enabled, r.Language, r.Platform, r.Crossplay, r.Source, r.Status = true, "en", "pc", true, "all", "ingame"
		r.Interval, r.MinQuantity = interval, 1
	}
	if err := db.BootstrapRules(ctx, rules, "chat", time.Now()); err != nil {
		t.Fatal(err)
	}
	rules, err = db.Rules(ctx)
	if err != nil {
		t.Fatal(err)
	}

	events := make(chan ws.Event, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"wfm"}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		var request struct{ Route, ID string }
		if wsjson.Read(ctx, conn, &request) != nil {
			return
		}
		if wsjson.Write(ctx, conn, map[string]string{"route": request.Route + ":ok", "id": request.ID}) != nil {
			return
		}
		read := conn.CloseRead(ctx)
		for {
			select {
			case <-read.Done():
				return
			case e := <-events:
				raw, _ := json.Marshal(e)
				if wsjson.Write(ctx, conn, map[string]any{"route": "@wfm|event/subscriptions/newOrder", "payload": json.RawMessage(raw)}) != nil {
					return
				}
			}
		}
	}))
	defer server.Close()
	socket := ws.New("FormaWatch/test", server.Client(), cfg.Realtime.ConnectTimeout.Duration, cfg.Realtime.SubscriptionDebounce.Duration)
	socket.Endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
	rt := NewRealtime(socket, db, cfg.Realtime, cfg.Market.RequestsPerSecond, client.PauseRemaining, log)
	socket.OnConnected = rt.Reconnected
	engine := monitor.Engine{Market: client, Store: db, Destination: "chat", MetadataTTL: time.Hour, Log: log}
	done := make(chan error, 1)
	socketDone := make(chan struct{})
	go func() { defer close(socketDone); rt.Run(ctx) }()
	var polled atomic.Int64
	go func() {
		done <- RunHybrid(ctx, rules, 2, make(chan struct{}), db.Rules, func(ctx context.Context, rules []domain.Rule) error {
			err := engine.Check(ctx, rules)
			polled.Add(1)
			return err
		}, nil, rt, engine.CheckEarly)
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		<-socketDone
	}()

	eventually(t, ctx, func() bool { return polled.Load() >= 1 && socket.Status().Subscriptions == 1 })
	// Scheduler publishes the baseline and item-ID profiles immediately after Check.
	eventually(t, ctx, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.profiles["low"].baseline == 60 && rt.profiles["high"].baseline == 30
	})
	startCalls := calls.Load()
	events <- testEvent("unrelated", "sell", 1)
	// The advertised 50 p listing disappears; REST reports the prior price.
	missing := testEvent("gone", "sell", 50)
	missing.ItemID = "item"
	events <- missing
	eventually(t, ctx, func() bool { return rt.Stats().ConfirmDelay > 0 })
	state, err := db.LowState(ctx, "low")
	if err != nil || state.Lowest != 60 || rt.Stats().Confirmed != 0 {
		t.Fatalf("disappeared candidate changed baseline: %+v confirmed=%d err=%v", state, rt.Stats().Confirmed, err)
	}
	if calls.Load() != startCalls+1 {
		t.Fatalf("REST calls=%d, base=%d", calls.Load(), startCalls)
	}

	price.Store(50)
	bid.Store(45)
	ask, buy := testEvent("ask", "sell", 48), testEvent("bid", "buy", 46)
	ask.ItemID, buy.ItemID = "item", "item"
	events <- ask
	events <- buy
	const duplicates = 400
	for range duplicates {
		select {
		case events <- ask:
		case <-ctx.Done():
			t.Fatal("WebSocket fixture stopped accepting events")
		}
	}
	wantNotices := count - 2
	eventually(t, ctx, func() bool {
		m := rt.Stats()
		return m.Queued == uint64(wantNotices) && m.Duplicate == duplicates
	})
	metrics := rt.Stats()
	t.Logf("controlled confirmation=%s scheduled=%s queued=%s REST_confirmations=%d coalesced=%d duplicate=%d", metrics.ConfirmDelay, metrics.ScheduleDelay, metrics.OutboxDelay, metrics.Requests, metrics.Coalesced, metrics.Duplicate)
	if metrics.Confirmed != 2 || metrics.Coalesced < 1 || metrics.Failed != 0 || calls.Load() != startCalls+2 {
		t.Fatalf("metrics=%+v requests=%d (base %d)", metrics, calls.Load(), startCalls)
	}
	for _, id := range []string{"low", "high", "threshold"} {
		periodic, early, source, err := db.ObservationTimes(ctx, id)
		if err != nil || periodic.IsZero() || !early.After(periodic) || source != "realtime" {
			t.Fatalf("%s periodic=%s early=%s source=%q err=%v", id, periodic, early, source, err)
		}
	}
	low, _ := db.LowState(ctx, "low")
	high, _ := db.StrategyState(ctx, "high")
	if low.Lowest != 50 || low.Breaks != 1 || high.Baseline != 45 {
		t.Fatalf("low=%+v high=%+v", low, high)
	}
	history, err := db.ReadSeries(ctx, rules[0].SeriesKey("buy"), time.Now().Add(-time.Minute), time.Now().Add(time.Second))
	if err != nil || len(history.Points) != 1 || history.Points[0].Price != 30 {
		t.Fatalf("event changed statistical history %+v, %v", history, err)
	}
	seen := make(map[string]bool, wantNotices)
	for range wantNotices {
		at := time.Now()
		n, _, err := db.Claim(ctx, "chat", at)
		if err != nil || n.ID == 0 || !strings.Contains(n.Text, "确认来源：REST") || n.Source != "realtime" || seen[n.RuleID] {
			t.Fatalf("notification id=%d source=%s err=%v", n.ID, n.Source, err)
		}
		seen[n.RuleID] = true
		if err := db.Complete(ctx, n, "chat", "sent", 1, "", time.Time{}, time.Time{}, at); err != nil {
			t.Fatal(err)
		}
	}
	// The same confirmed listing at the next scheduled interval has no duplicate.
	eventually(t, ctx, func() bool { return polled.Load() >= 2 })
	if n, _, err := db.Claim(ctx, "chat", time.Now()); err != nil || n.ID != 0 {
		t.Fatalf("repeated price notification %d: %v", n.ID, err)
	}
	t.Logf("rules=%d subscription_groups=%d periodic_checks=%d fresh_order_requests=%d socket_frames=%d deduplicated=%d outbox_completed=%d",
		count, socket.Status().Subscriptions, polled.Load(), calls.Load(), socket.Status().Received, metrics.Duplicate, len(seen))
}

func listing(id, side string, price int64) string {
	return fmt.Sprintf(`{"id":%q,"type":%q,"platinum":%d,"quantity":1,"perTrade":1,"updatedAt":"2026-12-09T00:00:00Z","user":{"ingameName":"Fixture","status":"ingame"}}`, id, side, price)
}

func testEvent(id, side string, price int) ws.Event {
	now := time.Now()
	event := ws.Event{Order: domain.Order{ID: id, Side: side, Platinum: price, Quantity: 1, UpdatedAt: now}, CreatedAt: now, Visible: true, Received: now}
	event.User.Platform, event.User.Status = "pc", "ingame"
	return event
}

func eventually(t *testing.T, ctx context.Context, check func() bool) {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !check() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("timed out waiting for hybrid pipeline")
		}
	}
}

func TestCandidateVariantAndQueueBudget(t *testing.T) {
	now := time.Now()
	r := domain.Rule{ID: "r", Slug: "test", Side: "buy", Mode: domain.NewHigh, Rank: new(5), Charges: new(8), AmberStars: new(2), CyanStars: new(3),
		Status: "ingame", Platform: "pc", Crossplay: true, PerTrade: 2, Subtype: "variant", MinQuantity: 3}
	e := testEvent("id", "buy", 60)
	e.Rank, e.Charges, e.AmberStars, e.CyanStars, e.Subtype, e.Quantity, e.PerTrade = new(5), new(8), new(2), new(3), "variant", 3, new(2)
	p := watchProfile{r, "item", 50}
	if !p.matches(e) {
		t.Fatal("filter rejected exact order")
	}
	for _, vary := range []func(*ws.Event){
		func(e *ws.Event) { e.Rank = new(0) }, func(e *ws.Event) { e.Charges = new(7) },
		func(e *ws.Event) { e.AmberStars = new(1) }, func(e *ws.Event) { e.CyanStars = new(2) },
		func(e *ws.Event) { e.Subtype = "other" }, func(e *ws.Event) { e.Quantity = 2 },
		func(e *ws.Event) { e.PerTrade = new(1) }, func(e *ws.Event) { e.Platinum = 50 },
		func(e *ws.Event) { e.User.Status = "online" }, func(e *ws.Event) { e.User.Platform = "switch" },
	} {
		other := e
		vary(&other)
		if p.matches(other) {
			t.Fatalf("filter matched wrong variant: %+v", other)
		}
	}
	e.PerTrade = nil
	if !p.matches(e) {
		t.Fatal("optional field prevented REST confirmation")
	}
	rt := NewRealtime(nil, nil, config.Realtime{QueueCapacity: 2, RequestsPerSecond: 0.25, CandidateTTL: config.Duration{Duration: time.Second},
		Coalesce: config.Duration{Duration: time.Millisecond}, MinimumInterval: config.Duration{Duration: 5 * time.Second}}, 3, func() time.Duration { return 0 }, nil)
	rt.enqueue(r, now, "1")
	r.Slug, r.Priority = "important", 2
	rt.enqueue(r, now, "2")
	for index := range 200 {
		r.Slug = "flood-" + strconv.Itoa(index)
		rt.enqueue(r, now, "3")
	}
	_, batch, _ := rt.next(now.Add(5*time.Millisecond), nil)
	if batch == nil || batch.priority != 2 {
		t.Fatal("higher priority candidate did not lead")
	}
	if _, b, _ := rt.next(now.Add(10*time.Millisecond), nil); b != nil {
		t.Fatal("event budget allowed another immediate request")
	}
	_, _, _ = rt.next(now.Add(2*time.Second), nil)
	stats := rt.Stats()
	if stats.Requests != 1 || stats.QueueDepth != 0 || stats.Dropped != 200 || stats.Expired != 1 {
		t.Fatalf("stats=%+v", stats)
	}
}

func BenchmarkRealtimeUnrelatedEvents(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			rt := NewRealtime(nil, nil, config.Realtime{QueueCapacity: 128, RequestsPerSecond: 0.25}, 3, func() time.Duration { return 0 }, nil)
			rt.profiles = make(map[string]watchProfile)
			for index := range count {
				id := strconv.Itoa(index)
				rt.profiles[id] = watchProfile{rule: domain.Rule{ID: id, Side: "sell"}, item: id}
			}
			rt.reindex()
			event := testEvent("irrelevant", "sell", 42)
			event.ItemID = "unwatched"
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				rt.ingest(event)
			}
		})
	}
}

func TestRealtimeFrameFloodStaysBounded(t *testing.T) {
	const unrelated, relevant = 4000, 400
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"wfm"}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		var command struct{ ID, Route string }
		if wsjson.Read(ctx, conn, &command) != nil {
			return
		}
		if wsjson.Write(ctx, conn, map[string]string{"route": command.Route + ":ok", "id": command.ID}) != nil {
			return
		}
		conn.CloseRead(ctx)
		for i := range unrelated + relevant {
			e := testEvent("order-"+strconv.Itoa(i), "sell", 42)
			e.ItemID = "unrelated"
			if i >= unrelated {
				e.ItemID = "item"
			}
			raw, _ := json.Marshal(e)
			if wsjson.Write(ctx, conn, map[string]any{"route": "@wfm|event/subscriptions/newOrder", "payload": json.RawMessage(raw)}) != nil {
				return
			}
		}
		<-ctx.Done()
	}))
	defer server.Close()
	socket := ws.New("FormaWatch/test", server.Client(), time.Second, time.Millisecond)
	socket.Endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
	rule := domain.Rule{ID: "rule", Slug: "test", Side: "sell", Source: "all", Platform: "pc", Status: "any", Target: 50}
	socket.SetSubscriptions([]ws.Subscription{subscription(rule)})
	rt := NewRealtime(socket, nil, config.Realtime{QueueCapacity: 4, RequestsPerSecond: 0.25,
		Coalesce: config.Duration{Duration: time.Millisecond}, CandidateTTL: config.Duration{Duration: time.Minute}}, 3, func() time.Duration { return 0 }, nil)
	rt.profiles = map[string]watchProfile{rule.ID: {rule: rule, item: "item"}}
	rt.reindex()
	done := make(chan struct{})
	go func() { defer close(done); rt.Run(ctx) }()
	start := time.Now()
	defer func() { cancel(); <-done }()
	eventually(t, ctx, func() bool { return rt.Stats().Matched == relevant })
	metrics := rt.Stats()
	if metrics.QueueDepth != 1 || metrics.Coalesced != relevant-1 || metrics.Dropped != relevant-16 ||
		socket.Status().Received != unrelated+relevant {
		t.Fatalf("unexpected bounded flood state: %+v %+v", metrics, socket.Status())
	}
	t.Logf("%d local WebSocket frames filtered in %s", unrelated+relevant, time.Since(start))
	_, batch, _ := rt.next(time.Now(), nil)
	if batch == nil || len(batch.OrderIDs) != 16 || rt.Stats().Requests != 1 {
		t.Fatalf("bounded batch=%+v stats=%+v", batch, rt.Stats())
	}
}

func TestRealtimeCoalesceExtendsExpiryEvictsReconciliationAndMatchesZeroPerTrade(t *testing.T) {
	rt := NewRealtime(nil, nil, config.Realtime{
		QueueCapacity: 1, RequestsPerSecond: 1,
		Coalesce: config.Duration{Duration: time.Millisecond}, CandidateTTL: config.Duration{Duration: 30 * time.Second},
	}, 4, func() time.Duration { return 0 }, nil)
	r1 := domain.Rule{ID: "r1", Slug: "item-1", Side: "sell", Source: "all", Platform: "pc", Status: "any", Target: 50, Revision: 1}
	r2 := domain.Rule{ID: "r2", Slug: "item-2", Side: "sell", Source: "all", Platform: "pc", Status: "any", Target: 50, Revision: 1}
	t0 := time.Now()
	rt.enqueue(r1, t0, "") // reconciliation fills QueueCapacity=1
	rt.enqueue(r1, t0.Add(25*time.Second), "ord-1")
	if got := rt.pending[r1.Query()].expires; !got.Equal(t0.Add(55 * time.Second)) {
		t.Fatalf("coalesced realtime event did not extend expiry: %s", got.Sub(t0))
	}
	delete(rt.pending, r1.Query())
	rt.enqueue(r1, t0, "") // reconciliation again
	rt.enqueue(r2, t0.Add(time.Second), "ord-2")
	if _, ok := rt.pending[r2.Query()]; !ok {
		t.Fatal("live realtime event did not evict reconciliation entry")
	}
	zero := 0
	high := watchProfile{
		rule:     domain.Rule{ID: "h1", Mode: domain.NewHigh, Side: "buy", Platform: "pc", Status: "any", MinQuantity: 1},
		baseline: 10,
	}
	ev := testEvent("ord-high", "buy", 20)
	ev.PerTrade = &zero
	if !high.matches(ev) {
		t.Fatal("NewHigh rejected WS event with perTrade=0")
	}
}

func TestRealtimeCrossplayPauseOrderingAndStaleBatchBudget(t *testing.T) {
	p := watchProfile{
		rule: domain.Rule{ID: "r1", Slug: "item", Side: "sell", Platform: "pc", Crossplay: true, Status: "any", Target: 50, MinQuantity: 1, Revision: 1},
	}
	ev := testEvent("o1", "sell", 40)
	ev.User.Crossplay = new(false)
	if p.matches(ev) {
		t.Fatal("pc crossplay=true rule matched pc crossplay=false event")
	}
	pause := time.Second
	rt := NewRealtime(nil, nil, config.Realtime{
		QueueCapacity: 4, RequestsPerSecond: 1,
		Coalesce: config.Duration{Duration: time.Millisecond}, CandidateTTL: config.Duration{Duration: time.Minute},
		MinimumInterval: config.Duration{Duration: 10 * time.Second},
	}, 4, func() time.Duration { return pause }, nil)
	now := time.Now()
	rt.last[p.rule.Query()] = now
	rt.enqueue(p.rule, now, "o1")
	_, batch, deadline := rt.next(now.Add(500*time.Millisecond), nil)
	if batch != nil || deadline.Before(now.Add(9*time.Second)) {
		t.Fatalf("shorter pause overwrote longer minimum interval due: batch=%+v deadline=%s", batch, deadline.Sub(now))
	}
	// Stale batch whose rule is absent from jobs must not consume budget or increment Requests.
	pause = 0
	rt.last[p.rule.Query()] = time.Time{}
	_, batch, _ = rt.nextFor(now.Add(5*time.Millisecond), nil, map[string]*scheduled{})
	if batch != nil || rt.Stats().Requests != 0 || rt.Stats().QueueDepth != 0 {
		t.Fatalf("stale batch consumed budget or remained queued: batch=%+v stats=%+v", batch, rt.Stats())
	}
}

func TestHybridAlternatesBetweenDuePollingAndConfirmation(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "fair.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var rules []domain.Rule
	for _, id := range []string{"a", "b", "c"} {
		rules = append(rules, domain.Rule{ID: id, Slug: id, Enabled: true, Interval: time.Minute, Mode: domain.Threshold,
			Execution: "hybrid", Side: "sell", Target: 10, Source: "all", Platform: "pc", Language: "en"})
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt := NewRealtime(ws.New("test", nil, time.Second, time.Second), db, config.Realtime{
		QueueCapacity: 8, CandidateTTL: config.Duration{Duration: time.Second}, RequestsPerSecond: .25,
	}, 1, func() time.Duration { return 0 }, log)
	rt.enqueue(rules[2], time.Now(), "one")
	trace := make(chan string, 8)
	finished := make(chan error, 1)
	go func() {
		finished <- RunHybrid(ctx, rules, 1, nil, db.Rules, func(_ context.Context, r []domain.Rule) error {
			trace <- "poll:" + r[0].ID
			return nil
		}, nil, rt, func(_ context.Context, r []domain.Rule, _ market.Confirmation) (market.ConfirmationResult, error) {
			trace <- "confirm:" + r[0].ID
			return market.ConfirmationResult{}, nil
		})
	}()
	defer func() { stop(); <-finished }()
	for _, want := range []string{"poll:a", "confirm:c", "poll:b", "poll:c"} {
		select {
		case got := <-trace:
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal("due work starved")
		}
	}
}

func TestHybridIndependentQueriesShareMarketBudget(t *testing.T) {
	const ruleCount, budget = 100, 1
	start := time.Now()
	ctx, cancel := context.WithTimeout(metrics.Start(t.Context(), start), 14*time.Second)
	defer cancel()
	metrics.SetBudget(ctx, budget)
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	client := market.New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: budget}, testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"apiVersion":"2","data":[]}`)
	}))
	settings := config.Realtime{QueueCapacity: 128, CandidateTTL: config.Duration{Duration: 30 * time.Second},
		Coalesce: config.Duration{Duration: 500 * time.Millisecond}, MinimumInterval: config.Duration{Duration: 5 * time.Second}, RequestsPerSecond: .25}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt := NewRealtime(ws.New("test", nil, time.Second, time.Second), db, settings, budget, client.PauseRemaining, log)
	rules := make([]domain.Rule, ruleCount)
	for i := range rules {
		id := fmt.Sprintf("query-%03d", i)
		rules[i] = domain.Rule{ID: id, Slug: id, Enabled: true, Interval: time.Minute, Execution: "hybrid",
			Mode: domain.Threshold, Side: "sell", Target: 10, Source: "all", Platform: "pc", Language: "en"}
	}
	rules[len(rules)-1].Priority = 1
	for _, r := range rules {
		rt.enqueue(r, start.Add(-settings.Coalesce.Duration), r.ID)
	}

	type outcome struct {
		kind, id string
		at       time.Time
		err      error
	}
	trace := make(chan outcome, 1)
	check := func(ctx context.Context, rules []domain.Rule, kind string) error {
		_, _, err := client.Orders(ctx, rules[0].Query())
		select {
		case trace <- outcome{kind, rules[0].ID, time.Now(), err}:
		case <-ctx.Done():
		}
		return err
	}
	done := make(chan error, 1)
	go func() {
		done <- RunHybrid(ctx, rules, 1, nil, db.Rules,
			func(ctx context.Context, rules []domain.Rule) error { return check(ctx, rules, "poll") }, nil, rt,
			func(ctx context.Context, rules []domain.Rule, _ market.Confirmation) (market.ConfirmationResult, error) {
				return market.ConfirmationResult{}, check(ctx, rules, "confirm")
			})
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	var first time.Time
	var polls, confirmations int
	for polls < 3 || confirmations < 2 {
		select {
		case got := <-trace:
			if got.err != nil {
				t.Fatal(got.err)
			}
			expectedSpacing := time.Duration(polls+confirmations) * time.Second
			if first.IsZero() {
				first = got.at
				if got.kind != "poll" || got.id != rules[0].ID {
					t.Fatalf("first due poll yielded to a confirmation: %+v", got)
				}
			} else if got.at.Sub(first)+20*time.Millisecond < expectedSpacing {
				t.Fatalf("shared limiter allowed request %d at %s: %v", polls+confirmations+1, got.at.Sub(first), got)
			}
			if got.kind == "poll" {
				polls++
			} else {
				confirmations++
				if confirmations == 1 && (polls != 1 || got.id != rules[len(rules)-1].ID) {
					t.Fatalf("confirmation starved or ignored priority: polls=%d, outcome=%+v", polls, got)
				}
			}
		case <-ctx.Done():
			t.Fatalf("due workload starved: polls=%d confirmations=%d", polls, confirmations)
		}
	}
	schedule, realtime := metrics.Read(ctx).Schedule, rt.Stats()
	if schedule.ActiveRules != ruleCount || schedule.QueryGroups != ruleCount || schedule.PendingRules == 0 ||
		schedule.PollingRPS <= budget || realtime.QueueDepth == 0 {
		t.Fatalf("expected ongoing overload in both queues: %+v %+v", schedule, realtime)
	}
	t.Logf("rules=%d groups=%d polling_demand=%.3f budget=%d polls=%d confirmations=%d pending_rules=%d candidate_groups=%d",
		ruleCount, schedule.QueryGroups, schedule.PollingRPS, budget, polls, confirmations, schedule.PendingRules, realtime.QueueDepth)
}

func TestRealtimeEnqueuePrunesExpiredBeforeDropping(t *testing.T) {
	rt := NewRealtime(nil, nil, config.Realtime{
		QueueCapacity: 1, RequestsPerSecond: 1,
		Coalesce: config.Duration{Duration: time.Millisecond}, CandidateTTL: config.Duration{Duration: 10 * time.Second},
	}, 4, func() time.Duration { return 0 }, nil)
	r1 := domain.Rule{ID: "r1", Slug: "item-1", Side: "sell", Source: "all", Platform: "pc", Status: "any", Target: 50, Revision: 1}
	r2 := domain.Rule{ID: "r2", Slug: "item-2", Side: "sell", Source: "all", Platform: "pc", Status: "any", Target: 50, Revision: 1}
	t0 := time.Now()
	if !rt.enqueueOrder(r1, t0, "ord-old", true) {
		t.Fatal("initial enqueue failed")
	}
	// After r1 expires, enqueueing a fresh r2 must sweep expired r1 instead of dropping r2.
	if !rt.enqueueOrder(r2, t0.Add(15*time.Second), "ord-new", true) {
		t.Fatal("fresh event dropped while expired entry occupied queue capacity")
	}
	stats := rt.Stats()
	if stats.Expired != 1 || stats.Dropped != 0 || stats.QueueDepth != 1 {
		t.Fatalf("unexpected stats after pruning expired entry: %+v", stats)
	}
}
