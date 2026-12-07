package app

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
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
