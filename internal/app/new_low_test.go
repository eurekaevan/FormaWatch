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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/httpx"
	"formawatch/internal/market"
	"formawatch/internal/monitor"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
	"formawatch/internal/testhttp"
)

func TestNewLowMarketFailureAndTelegramRetry(t *testing.T) {
	ctx := t.Context()
	var calls, sends atomic.Int32
	client := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/item/rolling_guard":
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":{"id":"item","slug":"rolling_guard","maxRank":10,
    "i18n":{"en":{"name":"Rolling Guard"},"zh-hans":{"name":"翻滚防护"}}},"error":null}`)
		case "/v2/orders/item/rolling_guard":
			call := calls.Add(1)
			if call == 2 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			price := 150
			if call > 2 {
				price = 140
			}
			if r.Header.Get("Platform") != "pc" || r.Header.Get("Crossplay") != "true" {
				t.Error("missing market filters")
			}
			_, _ = fmt.Fprintf(w, `{"apiVersion":"test","data":[{"id":"one","type":"sell","platinum":%d,
    "quantity":2,"rank":0,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Seller","status":"ingame"}}],"error":null}`, price)
		case "/bot1:fake/sendMessage":
			var payload struct {
				Text      string `json:"text"`
				ParseMode string `json:"parse_mode"`
			}
			err := json.NewDecoder(r.Body).Decode(&payload)
			plain := telegram.StripHTML(payload.Text)
			if err != nil || payload.ParseMode != "HTML" || !strings.Contains(plain, "翻滚防护 / Rolling Guard") || !strings.Contains(plain, "本次跌幅：10 p") {
				t.Errorf("invalid notice: %+v, %v", payload, err)
			}
			if sends.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":99}}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	h := config.HTTP{MaxRetries: 0, RetryBase: config.Duration{Duration: time.Millisecond}, RetryMax: config.Duration{Duration: 2 * time.Second}}
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "new-low.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rank := 0
	r := domain.Rule{ID: "low", Mode: domain.NewLow, Side: "sell", Slug: "rolling_guard", Source: "all", Platform: "pc", Crossplay: true,
		Language: "en", Rank: &rank, Target: 0, Status: "ingame", MinQuantity: 1, Enabled: true, Interval: time.Minute}
	if err := db.BootstrapRules(ctx, []domain.Rule{r}, "chat", time.Now()); err != nil {
		t.Fatal(err)
	}
	rules, err := db.Rules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	engine := monitor.Engine{Store: db, Market: market.New(testhttp.URL, "test", h, config.Market{RequestsPerSecond: 1000}, client),
		Log: logger, MetadataTTL: time.Hour, Destination: "chat"}
	if err := engine.Check(ctx, rules); err != nil {
		t.Fatal(err)
	}
	before, err := db.LowState(ctx, r.ID)
	if err != nil || before.Initial != 150 {
		t.Fatalf("%+v %v", before, err)
	}
	if err := engine.Check(ctx, rules); err == nil {
		t.Fatal("API failure not reported")
	}
	after, err := db.LowState(ctx, r.ID)
	if err != nil || before != after {
		t.Fatalf("%+v %v", after, err)
	}
	if err := engine.Check(ctx, rules); err != nil {
		t.Fatal(err)
	}
	sender := telegram.New(testhttp.URL, "1:fake", "42", client)
	svc := Service{Log: logger}
	svc.Config.HTTP = h
	now := time.Now()
	notice, _, err := db.Claim(ctx, "chat", now)
	if err != nil || !notice.NewLow {
		t.Fatalf("%+v %v", notice, err)
	}
	msg, sendErr := sender.Send(ctx, notice.Text)
	if final, _, err := svc.completeDelivery(ctx, db, notice, "chat", msg, sendErr); err != nil || final || sendErr == nil {
		t.Fatalf("first delivery was not deferred: %v %v %v", final, err, sendErr)
	}
	if n, next, err := db.Claim(ctx, "chat", now); err != nil || n.ID != 0 || next.Before(now.Add(time.Second)) {
		t.Fatalf("backoff: %+v %v %v", n, next, err)
	}
	if err := db.BootstrapRules(ctx, nil, "chat", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The transport also honors its short in-process retry gate.
	time.Sleep(time.Until(now.Add(1100 * time.Millisecond)))
	notice, _, err = db.Claim(ctx, "chat", now.Add(time.Hour))
	if err != nil || !notice.NewLow || notice.Attempts != 2 {
		t.Fatalf("%+v %v", notice, err)
	}
	msg, sendErr = sender.Send(ctx, notice.Text)
	if sendErr != nil || msg != 99 {
		t.Fatalf("send => %d %v", msg, sendErr)
	}
	if _, _, err := svc.completeDelivery(ctx, db, notice, "chat", msg, sendErr); err != nil {
		t.Fatal(err)
	}
	if n, _, err := db.Claim(ctx, "chat", now.Add(2*time.Hour)); err != nil || n.ID != 0 || sends.Load() != 2 {
		t.Fatalf("unexpected pending item: %+v %v", n, err)
	}
}

func TestDispatchOnceDeferredDurableExitAndPreSendCancelRequeue(t *testing.T) {
	ctx := t.Context()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "dispatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := time.Now().Truncate(time.Millisecond)
	r := domain.Rule{ID: "low", Slug: "rolling_guard", Mode: domain.NewLow, Side: "sell", Source: "all",
		Platform: "pc", Language: "en", Status: "any", MinQuantity: 1, Enabled: true, Interval: time.Minute, Revision: 1}
	if err := db.BootstrapRules(ctx, []domain.Rule{r}, "chat", now); err != nil {
		t.Fatal(err)
	}
	item := domain.Item{Slug: "rolling_guard", Name: "Rolling Guard", EnglishName: "Rolling Guard"}
	order := func(price int) []domain.Order {
		return []domain.Order{{ID: fmt.Sprintf("o-%d", price), Side: "sell", Platinum: price, Quantity: 1, User: domain.User{Name: "Seller", Status: "ingame"}}}
	}
	if _, err := db.Observe(ctx, r, item, "test", order(100), now, "chat", false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Observe(ctx, r, item, "test", order(80), now.Add(time.Second), "chat", false); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	client := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"ok":false,"error_code":503}`)
	})
	svc := Service{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	// RetryMax >= 1m used to cause once=true to loop forever on durable alerts.
	svc.Config.HTTP = config.HTTP{
		MaxRetries: 0,
		RetryBase:  config.Duration{Duration: time.Millisecond},
		RetryMax:   config.Duration{Duration: 2 * time.Minute},
	}
	sender := telegram.New(testhttp.URL, "1:fake", "42", client)
	start := time.Now()
	if err := svc.dispatch(ctx, db, sender, "chat", true); err == nil || !strings.Contains(err.Error(), "deferred Telegram notification") {
		t.Fatalf("expected deferred error, got %v", err)
	}
	if time.Since(start) > 3*time.Second || attempts.Load() != 1 {
		t.Fatalf("once dispatch looped or retried excessively: elapsed=%s attempts=%d", time.Since(start), attempts.Load())
	}
	// Verify pre-send cancellation reverts a claimed row back to queued instead of leaving it sending.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := svc.saveCompletion(cancelCtx, db, storage.Notification{ID: 1}, "chat", "queued", 0, "shutdown before send", now, time.Time{}, now); err != nil {
		t.Fatalf("saveCompletion failed under cancelled ctx: %v", err)
	}
	claimed, _, err := db.Claim(ctx, "chat", now.Add(2*time.Hour))
	if err != nil || claimed.ID != 1 {
		t.Fatalf("expected queued durable notification to remain claimable: %+v %v", claimed, err)
	}
}

func TestDoctorNewDBReleasesLockAndDryRunHonorsPersistedPause(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "fresh-doctor.db")
	cfg := config.Config{
		HTTP: config.HTTP{
			ConnectTimeout: config.Duration{Duration: 20 * time.Millisecond},
			RequestTimeout: config.Duration{Duration: 50 * time.Millisecond},
			RetryBase:      config.Duration{Duration: time.Millisecond},
			RetryMax:       config.Duration{Duration: 20 * time.Millisecond},
		},
		Market: config.Market{
			Platform: "pc", Language: "en", Source: "all", RequestsPerSecond: 3,
			ForbiddenProbeInterval: config.Duration{Duration: 30 * time.Minute},
			MetadataTTL:            config.Duration{Duration: time.Hour},
		},
	}
	cfg.Monitoring.Workers = 1
	cfg.Database.Path = dbPath
	cfg.Database.RetentionDays = 7
	rule := domain.Rule{ID: "r1", Slug: "rolling_guard", Mode: domain.Threshold, Side: "sell", Target: 20,
		Platform: "pc", Language: "en", Source: "all", Status: "ingame", MinQuantity: 1, Enabled: true, Interval: time.Minute}
	svc := Service{Config: cfg, Rules: []domain.Rule{rule}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "test"}
	// Doctor creates a new DB and releases its writer lock before probing market.
	_ = svc.Doctor(ctx, false)
	unlock, err := storage.LockWriter(dbPath)
	if err != nil {
		t.Fatalf("Doctor left writer lock held: %v", err)
	}
	store, err := storage.Open(ctx, dbPath)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	if err := store.PauseMarket(ctx, time.Now().Add(time.Hour)); err != nil {
		_ = store.Close()
		unlock()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()

	// DryRun must restore the persisted 403 pause from the real DB instead of reading the empty preview DB.
	svc.DryRun = true
	err = svc.Run(ctx, true)
	var failure *httpx.Error
	if !errors.As(err, &failure) || failure.Kind != httpx.Paused {
		t.Fatalf("DryRun did not honor persisted 403 pause: err=%v", err)
	}
}

func TestDoctorRejectsUnreadableOrInvalidStoredRules(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "doctor.db")
	store, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.BootstrapRules(ctx, []domain.Rule{{ID: "broken"}}, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	svc := Service{DryRun: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	svc.Config.Database.Path = path
	svc.Config.Market.RequestsPerSecond = 1
	if err := svc.Doctor(ctx, false); err == nil || !strings.Contains(err.Error(), "existing rule broken") {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, "UPDATE rules SET config='[]'"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Doctor(ctx, false); err == nil || !strings.Contains(err.Error(), "read preview rule") {
		t.Fatal(err)
	}
}
