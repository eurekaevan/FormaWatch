package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"formawatch/internal/bot"
	"formawatch/internal/chart"
	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/monitor"
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
	"formawatch/internal/testhttp"
)

func TestConstrainedSoak(t *testing.T) {
	spec := os.Getenv("FW_SOAK_DURATION")
	if spec == "" {
		t.Skip("opt in with tests/perf/soak.sh")
	}
	duration, err := time.ParseDuration(spec)
	if err != nil || duration < 20*time.Second {
		t.Fatal("duration must be at least 20s")
	}
	dir := os.Getenv("FW_SOAK_DIRECTORY")
	mode := os.Getenv("FW_SOAK_MODE")
	if !filepath.IsAbs(dir) || mode != "baseline" && mode != "mixed" {
		t.Fatal("run via tests/perf/soak.sh")
	}
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	cgroup := filepath.Join("/sys/fs/cgroup", strings.TrimSpace(strings.TrimPrefix(string(raw), "0::")))
	readLimit := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(cgroup, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	if readLimit("cpu.max") != "100000 100000" || readLimit("memory.max") != "536870912" || readLimit("memory.swap.max") != "0" {
		t.Fatal("require 1 CPU, 512 MiB and no swap")
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := config.Load(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database.Path = filepath.Join(dir, "soak.db")
	cfg.Database.RetentionDays = 120
	cfg.Telegram.AllowedUserIDs = []int64{42}
	logFile, err := os.OpenFile(filepath.Join(dir, "service.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }()
	log := slog.New(slog.NewJSONHandler(logFile, &slog.HandlerOptions{Level: slog.LevelWarn}))
	store, err := storage.Open(t.Context(), cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	now := time.Now().UTC().Truncate(domain.PriceBucket)
	rules := seedSoak(t, store, now)
	key := storage.BotKey{Bot: "1", User: 42, Chat: 42}
	svc := Service{Config: cfg, Version: "0.7.0", Log: log}
	var ask, bid, update, delivered, views atomic.Int64
	ask.Store(58)
	bid.Store(42)
	transport := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/item/"):
			slug := filepath.Base(r.URL.Path)
			_, _ = fmt.Fprintf(w, `{"apiVersion":"2","data":{"id":%q,"slug":%q,"i18n":{"en":{"name":%q}}}}`, slug, slug, slug)
		case strings.HasPrefix(r.URL.Path, "/v2/orders/item/"):
			_, _ = fmt.Fprintf(w, `{"apiVersion":"2","data":[
				{"id":"ask","type":"sell","platinum":%d,"quantity":2,"perTrade":1,"updatedAt":"2026-12-09T00:00:00Z","user":{"ingameName":"FixtureSeller","status":"ingame"}},
				{"id":"bid","type":"buy","platinum":%d,"quantity":2,"perTrade":1,"updatedAt":"2026-12-09T00:00:00Z","user":{"ingameName":"FixtureBuyer","status":"ingame"}}]}`, ask.Load(), bid.Load())
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = io.WriteString(w, `{"ok":true,"result":{"url":""}}`)
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":1,"is_bot":true,"username":"FixtureBot"}}`)
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			// Simulate a long-poll transport that cancels when a job result is ready.
			select {
			case <-r.Context().Done():
				return
			case <-time.After(600 * time.Millisecond):
			}
			n := update.Load()
			var poll struct{ Offset int64 }
			_ = json.NewDecoder(r.Body).Decode(&poll)
			if n > 0 && n >= poll.Offset {
				_, _ = fmt.Fprintf(w, `{"ok":true,"result":[{"update_id":%d,"message":{"message_id":%d,"chat":{"id":42,"type":"private"},"from":{"id":42},"text":"/start"}}]}`, n, n)
			} else {
				_, _ = io.WriteString(w, `{"ok":true,"result":[]}`)
			}
		case strings.HasSuffix(r.URL.Path, "/setMyCommands"):
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			views.Add(1)
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var body struct {
				Text string
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.Contains(body.Text, "FormaWatch v"+svc.Version) && strings.Contains(body.Text, "市场 API") {
				views.Add(1)
			} else {
				delivered.Add(1)
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	client := market.New(testhttp.URL, svc.Version, cfg.HTTP, cfg.Market, transport)
	client.EnableCache(cfg.Telegram.QueryTTL.Duration)
	sender := telegram.New(testhttp.URL, "1:fixture", "42", transport)
	start := time.Now()
	ctx, cancel := context.WithCancel(metrics.Start(t.Context(), start))
	defer cancel()
	metrics.SetBudget(ctx, cfg.Market.RequestsPerSecond)
	events := make(chan ws.Event, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"wfm"}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		var msg struct{ Route, ID string }
		if wsjson.Read(ctx, conn, &msg) != nil || wsjson.Write(ctx, conn, map[string]string{"route": msg.Route + ":ok", "id": msg.ID}) != nil {
			return
		}
		read := conn.CloseRead(ctx)
		for {
			select {
			case <-read.Done():
				return
			case e := <-events:
				if wsjson.Write(ctx, conn, map[string]any{"route": "@wfm|event/subscriptions/newOrder", "payload": e}) != nil {
					return
				}
			}
		}
	}))
	defer server.Close()
	socket := ws.New("FormaWatch/soak", server.Client(), cfg.Realtime.ConnectTimeout.Duration, cfg.Realtime.SubscriptionDebounce.Duration)
	socket.Endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
	rt := scheduler.NewRealtime(socket, store, cfg.Realtime, cfg.Market.RequestsPerSecond, client.PauseRemaining, log)
	socket.OnConnected = rt.Reconnected
	engine := monitor.Engine{Store: store, Market: client, Log: log, Destination: "soak", MetadataTTL: time.Hour}
	changed := make(chan struct{}, 1)
	controller := bot.Bot{Config: cfg, Store: store, Market: client, Out: sender, Poll: sender, Log: log, Realtime: rt,
		Destination: "soak", Version: svc.Version, Started: start, Changed: changed}
	cycles := make(chan error, 3)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	wg.Go(func() { rt.Run(ctx) })
	wg.Go(func() { controller.Run(ctx) })
	wg.Go(func() { controller.DigestLoop(ctx) })
	wg.Go(func() { svc.retentionLoop(ctx, store) })
	wg.Go(func() {
		if err := svc.dispatchWithBot(ctx, store, sender, "soak", false, &controller, rt); err != nil && ctx.Err() == nil {
			cycles <- err
		}
	})
	wg.Go(func() {
		err := scheduler.RunHybrid(ctx, rules, cfg.Monitoring.Workers, changed, store.Rules, engine.Check, nil, rt, engine.CheckEarly)
		if err != nil && ctx.Err() == nil {
			cycles <- err
		}
	})
	var analysisCycles atomic.Int64
	if mode == "mixed" {
		wg.Go(func() {
			tick := time.NewTicker(15 * time.Second)
			defer tick.Stop()
			for ctx.Err() == nil {
				if err := soakAnalyze(ctx, store, key, now); err != nil {
					if ctx.Err() == nil {
						cycles <- err
					}
					return
				}
				analysisCycles.Add(1)
				select {
				case <-ctx.Done():
				case <-tick.C:
				}
			}
		})
	}
	type sample struct {
		ElapsedSeconds                    float64
		Runtime                           metrics.Runtime
		Database                          storage.Diagnostics
		Outbox                            storage.Health
		Metrics                           metrics.Snapshot
		Realtime                          scheduler.RealtimeStats
		Socket                            ws.Status
		Analytics, MenuReplies, Delivered int64
	}
	var sampledPeakRSS uint64
	record := func() sample {
		db, err := store.Diagnostics(ctx)
		if err != nil {
			t.Fatal(err)
		}
		outbox, err := store.Health(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s := sample{time.Since(start).Seconds(), metrics.ReadRuntime(), db, outbox, metrics.Read(ctx), rt.Stats(), socket.Status(),
			analysisCycles.Load(), views.Load(), delivered.Load()}
		sampledPeakRSS = max(sampledPeakRSS, s.Runtime.RSS)
		body, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("sample %s", body)
		return s
	}
	input := time.NewTicker(4 * time.Second)
	defer input.Stop()
	samples := time.NewTicker(5 * time.Second)
	defer samples.Stop()
	stop := time.NewTimer(duration)
	defer stop.Stop()
	n := 0
loop:
	for {
		select {
		case err := <-cycles:
			t.Fatal(err)
		case <-samples.C:
			record()
		case <-input.C:
			n++
			update.Store(int64(n))
			ask.Store(int64(43 + n%17))
			bid.Store(int64(43 + n%19))
			at := time.Now()
			event := ws.Event{Order: domain.Order{ID: "ask", Side: "sell", Platinum: int(ask.Load()), Quantity: 1, UpdatedAt: at},
				ItemID: "soak-000", Visible: true, CreatedAt: at, Received: at}
			event.User.Platform, event.User.Status = "pc", "ingame"
			for range 4 {
				select {
				case events <- event:
				default:
				}
			}
			if n%15 == 0 {
				if err := soakMutate(ctx, store, key, changed, n); err != nil {
					t.Fatal(err)
				}
			}
		case <-stop.C:
			break loop
		}
	}
	last := record()
	if last.Metrics.Latency["scheduled_check"].Count < 2 || last.MenuReplies < 2 || last.Socket.Received == 0 ||
		last.Realtime.Confirmed == 0 || last.Outbox.Sent == 0 || mode == "mixed" && last.Analytics == 0 {
		t.Fatalf("workload did not exercise all configured paths: %+v", last)
	}
	profile, err := os.OpenFile(filepath.Join(dir, "goroutine.pprof"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	profileErr := pprof.Lookup("goroutine").WriteTo(profile, 0)
	if err := profile.Close(); err != nil || profileErr != nil {
		t.Fatalf("goroutine profile: %v %v", profileErr, err)
	}
	cancel()
	wg.Wait()
	if _, err := storage.CheckDatabase(t.Context(), cfg.Database.Path); err != nil {
		t.Fatal(err)
	}
	out := struct {
		Source, Mode, OOM, CPUMax, MemoryMax, SwapMax, CgroupPeak, CgroupCPU string
		SampledPeakRSS                                                       uint64
		Final                                                                sample
	}{
		os.Getenv("FW_SOAK_SOURCE"), mode, readLimit("memory.events"), readLimit("cpu.max"), readLimit("memory.max"),
		readLimit("memory.swap.max"), readLimit("memory.peak"), readLimit("cpu.stat"), sampledPeakRSS, last,
	}
	memoryEvents := "\n" + out.OOM + "\n"
	if !strings.Contains(memoryEvents, "\noom 0\n") || !strings.Contains(memoryEvents, "\noom_kill 0\n") {
		t.Fatalf("OOM recorded: %s", out.OOM)
	}
	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
}

func seedSoak(t *testing.T, s *storage.Store, now time.Time) []domain.Rule {
	t.Helper()
	ctx := t.Context()
	r := domain.Rule{Slug: "soak-000", Platform: "pc", Crossplay: true, Language: "en", Source: "all", Side: "sell",
		Status: "ingame", Enabled: true, Interval: 10 * time.Second, MinQuantity: 1, Target: 55, Cooldown: 9 * time.Second}
	var rules []domain.Rule
	for n, mode := range []domain.WatchMode{domain.Threshold, domain.NewLow, domain.NewHigh, domain.RollingLow, domain.SmartLow} {
		rule := r
		rule.Mode, rule.ID = mode, fmt.Sprintf("rule-%d", n)
		if n < 3 {
			rule.Execution = "hybrid"
		}
		if mode == domain.NewHigh {
			rule.Side = "buy"
		}
		rules = append(rules, rule)
	}
	if err := s.BootstrapRules(ctx, rules, "soak", now); err != nil {
		t.Fatal(err)
	}
	for n := range 100 {
		r.Slug = fmt.Sprintf("soak-%03d", n)
		slots := 160
		if n == 0 {
			slots = 120 * 48
		}
		for slot := range slots {
			at := now.Add(time.Duration(slot-slots) * domain.PriceBucket)
			sample := market.Snapshot{At: at, Version: "fixture", Confirmation: market.Confirmation{Source: market.Scheduled}}
			if slot%11 != 0 {
				sample.Orders = []domain.Order{{ID: "ask", Side: "sell", Platinum: 50 + slot%19, Quantity: 1, User: domain.User{Status: "ingame"}}}
			}
			if err := s.RecordPriceSample(ctx, r, sample); err != nil {
				t.Fatal(err)
			}
		}
		for k := range 100 {
			at := now.Add(time.Duration(k-100) * time.Hour)
			item := domain.PositionItem{ItemID: r.Slug, Slug: r.Slug}
			amount := int64(9 + k%5)
			kind := domain.TradeBuy
			if k%2 == 1 {
				kind = domain.TradeSell
			}
			trade := domain.Trade{ID: fmt.Sprintf("%s-%d", r.Slug, k), Item: item, Kind: kind, At: at, Quantity: 1, Platinum: &amount}
			if err := s.SaveTrade(ctx, storage.BotKey{Bot: "1", User: 42}, storage.TradeChange{Trade: trade}, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	actual, err := s.Rules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return actual
}

func soakAnalyze(ctx context.Context, s *storage.Store, key storage.BotKey, now time.Time) error {
	r := domain.Rule{Mode: domain.SmartLow, Slug: "soak-000", Platform: "pc", Crossplay: true, Language: "en", Source: "all",
		Side: "sell", Status: "ingame", MinQuantity: 1}
	warm, from := now.Add(-120*24*time.Hour), now.Add(-90*24*time.Hour)
	points, _, err := s.AnalyticalSeries(ctx, r.SeriesKey("sell"), warm, now, false)
	if err != nil {
		return err
	}
	if len(points) < 5000 {
		return fmt.Errorf("replay fixture has only %d eligible buckets", len(points))
	}
	var variants []domain.ReplayOptions
	for n := range 12 {
		r.Signal = domain.SignalPolicy{Days: 30, Discount: 8 + n, Percentile: 10 + n%3}
		variants = append(variants, domain.ReplayOptions{Rule: r, WarmFrom: warm, From: from, To: now, MinCoverage: .7})
	}
	replayDone := metrics.Time(ctx, metrics.Replay)
	replay, err := domain.ReplaySignals(ctx, points, variants)
	replayDone()
	if err != nil {
		return err
	}
	chartDone := metrics.Time(ctx, metrics.Chart)
	_, err = chart.Render(ctx, r.Slug, "soak fixture", from, now, chart.Series{Sell: points, Baseline: replay[0].Baseline})
	chartDone()
	if err != nil {
		return err
	}
	screenDone := metrics.Time(ctx, metrics.Screener)
	r.Mode = domain.Threshold
	for n := range 100 {
		r.Slug = fmt.Sprintf("soak-%03d", n)
		history, quality, err := s.AnalyticalSeries(ctx, r.SeriesKey("sell"), now.Add(-7*24*time.Hour), now, false)
		if err != nil {
			return err
		}
		_ = domain.ScoreOpportunity(r, "sell", market.Scheduled, now, now, domain.MarketDepth{}, history, quality, 54)
	}
	screenDone()
	trades, err := s.Trades(ctx, key)
	if err != nil {
		return err
	}
	ledgerDone := metrics.Time(ctx, metrics.Ledger)
	_, err = domain.RebuildLedger(trades, true)
	ledgerDone()
	return err
}

func soakMutate(ctx context.Context, s *storage.Store, key storage.BotKey, changed chan<- struct{}, n int) error {
	now := time.Now()
	trade := domain.Trade{ID: fmt.Sprintf("backfill-%05d", n), Item: domain.PositionItem{ItemID: "soak-000", Slug: "soak-000"},
		Kind: domain.TradeOpening, Quantity: 1, At: now.Add(-time.Hour)}
	if err := s.SaveTrade(ctx, key, storage.TradeChange{Trade: trade}, now); err != nil {
		return err
	}
	pending, err := s.Trade(ctx, key, trade.ID)
	if err != nil {
		return err
	}
	pending.Quantity = 2
	if err := s.SaveTrade(ctx, key, storage.TradeChange{Trade: pending}, now); err != nil {
		return err
	}
	rule, err := s.Rule(ctx, "rule-3", false)
	if err != nil {
		return err
	}
	rule.Enabled = !rule.Enabled
	if err := s.ChangeRule(ctx, storage.RuleChange{Rule: rule}, now); err != nil {
		return err
	}
	select {
	case changed <- struct{}{}:
	default:
	}
	return nil
}
