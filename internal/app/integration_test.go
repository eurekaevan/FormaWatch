package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"formawatch/internal/bot"
	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/metrics"
	"formawatch/internal/monitor"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
	"formawatch/internal/testhttp"
)

func TestPollSendRetryAndRestart(t *testing.T) {
	ctx := t.Context()
	var sent atomic.Int64
	httpClient := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/item/rolling_guard":
			_, _ = fmt.Fprint(w, `{"apiVersion":"0.25.0","data":{"id":"item","slug":"rolling_guard","i18n":{"en":{"name":"Rolling Guard"}}},"error":null}`)
		case "/v2/orders/item/rolling_guard":
			_, _ = fmt.Fprint(w, `{"apiVersion":"0.25.0","data":[{"id":"one","type":"sell","platinum":10,"quantity":2,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Seller","status":"ingame"}}],"error":null}`)
		case "/bot1:fake/sendMessage":
			if sent.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":99}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	rules := []domain.Rule{{ID: "test", Slug: "rolling_guard", Side: "sell", Source: "all", Platform: "pc", Language: "en",
		Status: "ingame", Target: 12, MinQuantity: 1, Enabled: true, Interval: time.Minute, Cooldown: time.Hour}}
	dbPath := filepath.Join(t.TempDir(), "watch.db")
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	settings := config.HTTP{MaxRetries: 2, RetryBase: config.Duration{Duration: time.Millisecond}, RetryMax: config.Duration{Duration: 2 * time.Second}}
	svc := Service{Log: logger, Rules: rules, Version: "test"}
	svc.Config.HTTP = settings
	sender := telegram.New(testhttp.URL, "1:fake", "42", httpClient)
	for cycle := range 2 {
		db, err := storage.Open(ctx, dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if err := db.SyncRules(ctx, rules, "chat", time.Now()); err != nil {
			t.Fatal(err)
		}
		engine := monitor.Engine{
			Market: market.New(testhttp.URL, "test", settings, config.Market{RequestsPerSecond: 1000}, httpClient),
			Store:  db, Log: logger, MetadataTTL: time.Hour, Destination: "chat",
		}
		if err := engine.Check(ctx, rules); err != nil {
			t.Fatal(err)
		}
		if err := svc.dispatch(ctx, db, sender, "chat", true); err != nil {
			t.Fatal(err)
		}
		if sent.Load() != 2 {
			t.Fatalf("cycle %d: expected exactly one retry and one delivered message, got %d requests", cycle, sent.Load())
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPriceNotificationsDrainAfterTelegramOutageAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const destination = "fixture"
		prices := []int{140, 130, 120, 110, 100, 90}
		ctx := metrics.Start(t.Context(), time.Now())
		path := filepath.Join(t.TempDir(), "outage.db")
		store, err := storage.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.Close() }()
		rule := domain.Rule{ID: "outage", Mode: domain.NewLow, Slug: "fixture", Side: "sell", Source: "all",
			Platform: "pc", Language: "en", Status: "ingame", MinQuantity: 1, Enabled: true, Interval: time.Minute}
		first := time.Now().Add(-time.Duration(len(prices)+1) * time.Minute)
		if err := store.BootstrapRules(ctx, []domain.Rule{rule}, destination, first); err != nil {
			t.Fatal(err)
		}
		rules, err := store.Rules(ctx)
		if err != nil || len(rules) != 1 {
			t.Fatalf("rules=%d: %v", len(rules), err)
		}
		for index, price := range append([]int{150}, prices...) {
			order := domain.Order{ID: "order", Side: "sell", Platinum: price, Quantity: 1, User: domain.User{Name: "Fixture", Status: "ingame"}}
			observed, err := store.Observe(ctx, rules[0], domain.Item{Slug: rule.Slug, EnglishName: "Fixture"}, "test", []domain.Order{order},
				first.Add(time.Duration(index)*time.Minute), destination, false)
			if err != nil || observed.NewLow != (index > 0) {
				t.Fatalf("observation at %d p: %+v, %v", price, observed, err)
			}
		}

		available := false
		var rejected int
		delivered := make(map[int]int)
		client := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/bot1:fixture/sendMessage" {
				t.Errorf("unexpected Telegram endpoint %q", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if !available {
				rejected++
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"ok":false,"error_code":503}`)
				return
			}
			var payload struct{ Text string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, price := range prices {
				if strings.Contains(payload.Text, fmt.Sprintf("本轮最低挂牌价：%d p", price)) {
					delivered[price]++
				}
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":99}}`)
		})
		svc := Service{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		svc.Config.HTTP = config.HTTP{MaxRetries: 0, RetryBase: config.Duration{Duration: time.Second}, RetryMax: config.Duration{Duration: 2 * time.Second}}
		sender := telegram.New(testhttp.URL, "1:fixture", "42", client)
		for wave := 1; wave <= 2; wave++ {
			if err := svc.dispatch(ctx, store, sender, destination, true); err == nil || !strings.Contains(err.Error(), "deferred Telegram notification") {
				t.Fatalf("wave %d did not defer remaining deliveries: %v", wave, err)
			}
			health, err := store.Health(ctx)
			if err != nil || health.Pending != len(prices) || health.Sent != 0 || health.Failed != 0 || rejected != wave*len(prices) {
				t.Fatalf("wave %d: outbox=%+v rejected=%d err=%v", wave, health, rejected, err)
			}
			if wave == 1 {
				time.Sleep(time.Minute)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}

		ctx = metrics.Start(t.Context(), time.Now())
		reopened, err := storage.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reopened.Close() }()
		if err := reopened.BootstrapRules(ctx, nil, destination, time.Now()); err != nil {
			t.Fatal(err)
		}
		available = true
		sender = telegram.New(testhttp.URL, "1:fixture", "42", client)
		if err := svc.dispatch(ctx, reopened, sender, destination, true); err == nil || len(delivered) != 0 {
			t.Fatalf("backoff did not survive restart: delivered=%v err=%v", delivered, err)
		}
		time.Sleep(time.Minute)
		if err := svc.dispatch(ctx, reopened, sender, destination, true); err != nil {
			t.Fatal(err)
		}
		for _, price := range prices {
			if delivered[price] != 1 {
				t.Fatalf("expected one successful send for %d p, got %v", price, delivered)
			}
		}
		health, err := reopened.Health(ctx)
		counter := metrics.Read(ctx).Counter
		if err != nil || health.Sent != len(prices) || health.Pending != 0 || health.Failed != 0 ||
			counter["notification_retries"] != uint64(len(prices)) || counter["notification_success"] != uint64(len(prices)) {
			t.Fatalf("recovery outbox=%+v attempts=%d retries=%d successful=%d err=%v", health, counter["notification_attempts"],
				counter["notification_retries"], counter["notification_success"], err)
		}
		t.Logf("Telegram 503 responses=%d backlog=%d sent_after_restart=%d pending_after_restart=%d; retry clock simulated",
			rejected, len(prices), health.Sent, health.Pending)
	})
}

func TestDispatcherRecoversFromSQLiteClaimLock(t *testing.T) {
	ctx, stop := context.WithTimeout(metrics.Start(t.Context(), time.Now()), 12*time.Second)
	defer stop()
	path := filepath.Join(t.TempDir(), "busy.db")
	store, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.QueueMarketAlert(ctx, "test", time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_txlock=immediate"}
	blocker, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Close() }()
	tx, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	sent := make(chan struct{}, 1)
	client := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		sent <- struct{}{}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":99}}`)
	})
	sender := telegram.New(testhttp.URL, "1:fixture", "42", client)
	s := Service{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	done := make(chan error, 1)
	go func() { done <- s.dispatch(ctx, store, sender, "test", false) }()
	defer func() {
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
	}()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for metrics.Read(ctx).Counter["sqlite_busy"] == 0 {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("did not observe SQLITE_BUSY from the held write lock")
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sent:
	case <-ctx.Done():
		t.Fatal("stalled after the lock was released")
	}
	for metrics.Read(ctx).Counter["notification_success"] != 1 {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("no successful notification recorded")
		}
	}
}

func TestSQLiteCompletionLockDoesNotRepeatTelegramSend(t *testing.T) {
	ctx, stop := context.WithTimeout(metrics.Start(t.Context(), time.Now()), 13*time.Second)
	defer stop()
	path := filepath.Join(t.TempDir(), "completion.db")
	store, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.QueueMarketAlert(ctx, "test", time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int64
	client := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":99}}`)
	})
	sender := telegram.New(testhttp.URL, "1:fixture", "42", client)
	s := Service{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	done := make(chan error, 1)
	go func() { done <- s.dispatch(ctx, store, sender, "test", false) }()
	defer func() {
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("notification did not reach Telegram")
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_txlock=immediate"}
	blocker, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Close() }()
	tx, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	close(release)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for metrics.Read(ctx).Counter["sqlite_busy"] == 0 {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("did not observe completion lock")
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for {
		h, err := store.Health(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if h.Sent == 1 && h.Pending == 0 {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("notification did not complete, health = %+v", h)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("Telegram send was repeated: %d requests", requests.Load())
	}
}

func TestCancelledNotificationDoesNotPersistCallback(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "callbacks.db")
	store, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	now := time.Now().Truncate(time.Millisecond)
	r := domain.Rule{ID: "r1", Slug: "rolling_guard", Mode: domain.Threshold, Side: "sell", Target: 50,
		Platform: "pc", Language: "en", Source: "all", Status: "online", MinQuantity: 1, Interval: time.Minute, Enabled: true, Revision: 1}
	if err := store.BootstrapRules(ctx, []domain.Rule{r}, "100", now); err != nil {
		t.Fatal(err)
	}
	order := domain.Order{ID: "o1", Side: "sell", Platinum: 40, Quantity: 1, UpdatedAt: now, User: domain.User{Name: "Seller", Status: "online"}}
	if _, err := store.Observe(ctx, r, domain.Item{ID: "i1", Slug: r.Slug, Name: "Rolling Guard"}, "v2", []domain.Order{order}, now.Add(time.Second), "100", false); err != nil {
		t.Fatal(err)
	}
	// Supersede rule revision before dispatch runs so the queued notification is cancelled.
	r.Target = 20
	if err := store.ChangeRule(ctx, storage.RuleChange{Rule: r}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var sent atomic.Int64
	tgClient := telegram.New(testhttp.URL, "123:token", "100", testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	cfg := config.Config{
		HTTP:     config.HTTP{RetryBase: config.Duration{Duration: time.Millisecond}, RetryMax: config.Duration{Duration: time.Second}},
		Telegram: config.Telegram{AllowedUserIDs: []int64{100}, AllowedChatIDs: []int64{100}},
	}
	controller := &bot.Bot{Config: cfg, Store: store, Out: tgClient, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	svc := Service{Config: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := svc.dispatchWithBot(ctx, store, tgClient, "100", true, controller, nil); err != nil {
		t.Fatal(err)
	}
	if sent.Load() != 0 {
		t.Fatalf("superseded notification was sent %d times", sent.Load())
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	var callbacks int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM bot_callbacks`).Scan(&callbacks); err != nil {
		t.Fatal(err)
	}
	if callbacks != 0 {
		t.Fatalf("cancelled notification created %d orphan bot_callbacks rows", callbacks)
	}
}
