package monitor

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
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
	"formawatch/internal/testhttp"
)

func TestSchedulerSharesRequestsAndDoesNotStoreFailedSamples(t *testing.T) {
	for _, tc := range []struct{ rules, queries int }{{1, 1}, {10, 2}, {100, 5}} {
		t.Run(fmt.Sprintf("%d_rules", tc.rules), func(t *testing.T) {
			ctx := t.Context()
			var requests atomic.Int32
			var fail atomic.Bool
			client := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				if fail.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[],"error":null}`)
			})
			m := market.New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 3}, client)
			m.EnableCache(time.Minute)
			store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "market.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			e := Engine{Market: m, Store: store, Log: log, MetadataTTL: time.Hour}
			start := time.Now().Add(-time.Second)
			for n := range tc.queries {
				item := domain.Item{ID: fmt.Sprint(n), Slug: fmt.Sprintf("item-%d", n)}
				if err := store.SaveItem(ctx, item, "en", start); err != nil {
					t.Fatal(err)
				}
			}
			var rules []domain.Rule
			for n := range tc.rules {
				mode, side := domain.SmartLow, "sell"
				if n%2 != 0 {
					mode, side = domain.NewHigh, "buy"
				}
				rules = append(rules, domain.Rule{ID: fmt.Sprint(n), Slug: fmt.Sprintf("item-%d", n%tc.queries),
					Mode: mode, Side: side, Language: "en", Source: "all", Status: "any", Enabled: true, Revision: 1})
			}
			if err := store.BootstrapRules(ctx, rules, "", start); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := scheduler.Run(ctx, rules, 4, true, e.Check); err != nil {
					t.Fatal(err)
				}
			}
			if got := int(requests.Load()); got != tc.queries {
				t.Fatalf("requests = %d want %d", got, tc.queries)
			}
			r := rules[0]
			// An uncached client surfaces the failure without inserting a new timestamp.
			fail.Store(true)
			e.Market = market.New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 3}, client)
			if err := e.Check(ctx, []domain.Rule{r}); err == nil {
				t.Fatal("expected unavailable market")
			}
			history, err := store.ReadSeries(ctx, r.SeriesKey(r.Side), start, time.Now().Add(time.Second))
			if err != nil || history.Observations != 1 || history.Samples != 0 {
				t.Fatalf("duplicated or failed observation: %+v %v", history, err)
			}
			t.Logf("%d rules, %d distinct fetch queries, %d successful order requests across two checks; failure added no sample", tc.rules, tc.queries, requests.Load()-1)
		})
	}
}
