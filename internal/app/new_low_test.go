package app

import (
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
			raw, err := io.ReadAll(r.Body)
			if err != nil || !strings.Contains(string(raw), "翻滚防护 / Rolling Guard") || !strings.Contains(string(raw), "本次跌幅：10 p") {
				t.Errorf("invalid notice: %s, %v", raw, err)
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
	if final, err := svc.completeDelivery(ctx, db, notice, "chat", msg, sendErr); err != nil || final || sendErr == nil {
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
	if _, err := svc.completeDelivery(ctx, db, notice, "chat", msg, sendErr); err != nil {
		t.Fatal(err)
	}
	if n, _, err := db.Claim(ctx, "chat", now.Add(2*time.Hour)); err != nil || n.ID != 0 || sends.Load() != 2 {
		t.Fatalf("unexpected pending item: %+v %v", n, err)
	}
}
