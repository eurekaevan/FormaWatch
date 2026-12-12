package monitor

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
					Mode: mode, Side: side, Language: "en", Source: "all", Status: "any", Interval: time.Minute, Enabled: true, Revision: 1})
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

func TestIntelligentRuleNotStarvedByCachedThresholdPoll(t *testing.T) {
	ctx := t.Context()
	var requests atomic.Int32
	client := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[{"id":"b1","type":"buy","platinum":50,"quantity":1,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Buyer","status":"ingame"}}],"error":null}`)
	})
	m := market.New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 100}, client)
	m.EnableCache(time.Minute)
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "starve.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	start := time.Now().Add(-time.Second)
	if err := store.SaveItem(ctx, domain.Item{ID: "i1", Slug: "item"}, "en", start); err != nil {
		t.Fatal(err)
	}
	threshold := domain.Rule{ID: "t1", Slug: "item", Mode: domain.Threshold, Side: "sell", Target: 10, Source: "all", Platform: "pc", Language: "en", Status: "any", MinQuantity: 1, Enabled: true, Interval: time.Minute, Revision: 1}
	high := domain.Rule{ID: "h1", Slug: "item", Mode: domain.NewHigh, Side: "buy", Source: "all", Platform: "pc", Language: "en", Status: "any", MinQuantity: 1, Enabled: true, Interval: time.Minute, Revision: 1}
	if err := store.BootstrapRules(ctx, []domain.Rule{threshold, high}, "", start); err != nil {
		t.Fatal(err)
	}
	e := Engine{Market: m, Store: store, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MetadataTTL: time.Hour}
	if err := e.Check(ctx, []domain.Rule{threshold}); err != nil {
		t.Fatal(err)
	}
	// Polling high within QueryTTL after threshold must not starve high.
	if err := e.Check(ctx, []domain.Rule{high}); err != nil {
		t.Fatal(err)
	}
	state, err := store.StrategyState(ctx, high.ID)
	if err != nil || state.Baseline != 50 || requests.Load() != 2 {
		t.Fatalf("intelligent rule starved: state=%+v requests=%d err=%v", state, requests.Load(), err)
	}
}

func TestThresholdNotStarvedByQueryTTLAndCheckEarlyFallbackLanguage(t *testing.T) {
	ctx := t.Context()
	var requests atomic.Int32
	client := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		n := requests.Add(1)
		price := 50
		if n >= 2 {
			price = 10
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"test","data":[{"id":"s1","type":"sell","platinum":%d,"quantity":1,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Seller","status":"online"}}],"error":null}`, price)
	})
	m := market.New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 100}, client)
	m.EnableCache(time.Minute)
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "threshold.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	start := time.Now().Add(-time.Second)
	if err := store.SaveItem(ctx, domain.Item{ID: "i1", Slug: "item", Name: "English Item"}, "en", start); err != nil {
		t.Fatal(err)
	}
	r := domain.Rule{ID: "t1", Slug: "item", Mode: domain.Threshold, Side: "sell", Target: 20, Source: "all", Platform: "pc", Language: "en", Status: "online", MinQuantity: 1, Enabled: true, Interval: 20 * time.Millisecond, Revision: 1}
	if err := store.BootstrapRules(ctx, []domain.Rule{r}, "chat", start); err != nil {
		t.Fatal(err)
	}
	e := Engine{Market: m, Store: store, Destination: "chat", Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MetadataTTL: time.Hour}
	if err := e.Check(ctx, []domain.Rule{r}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := e.Check(ctx, []domain.Rule{r}); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("threshold rule starved by QueryTTL: requests=%d", requests.Load())
	}
	// CheckEarly falls back to ItemAnyLanguage when rule language differs from cached item language.
	zhRule := r
	zhRule.ID, zhRule.Language, zhRule.Execution, zhRule.Revision = "t-zh", "zh-hans", "hybrid", 0
	if err := store.ChangeRule(ctx, storage.RuleChange{Rule: zhRule}, time.Now()); err != nil {
		t.Fatal(err)
	}
	zhRule.Revision = 1
	report, err := e.CheckEarly(ctx, []domain.Rule{zhRule}, market.Confirmation{Source: market.Realtime, Received: time.Now(), OrderIDs: map[string]struct{}{"s1": {}}})
	if err != nil || report.Confirmed != 1 || report.Queued != 1 {
		t.Fatalf("CheckEarly failed language fallback: report=%+v err=%v", report, err)
	}
}

func TestEditedRuleBypassesQueryTTLCacheAndFillsEnglishName(t *testing.T) {
	ctx := t.Context()
	var orderRequests atomic.Int32
	client := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/item/"):
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":{"id":"i1","slug":"rolling_guard","i18n":{"zh-hans":{"name":"翻滚防护"}}},"error":null}`)
		default:
			orderRequests.Add(1)
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[{"id":"s1","type":"sell","platinum":50,"quantity":1,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Seller","status":"ingame"}}],"error":null}`)
		}
	})
	m := market.New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 100}, client)
	m.EnableCache(time.Minute)
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "edit-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.RememberCatalogItem(ctx, market.CatalogItem{
		ID: "i1", Slug: "rolling_guard",
		Languages: map[string]struct {
			Name string `json:"name"`
		}{"en": {Name: "Rolling Guard"}, "zh-hans": {Name: "翻滚防护"}},
	}); err != nil {
		t.Fatal(err)
	}
	r := domain.Rule{ID: "r1", Slug: "rolling_guard", Mode: domain.Threshold, Side: "sell", Target: 10, Source: "all", Platform: "pc", Language: "zh-hans", Status: "any", MinQuantity: 1, Enabled: true, Interval: time.Hour, Revision: 1}
	if err := store.BootstrapRules(ctx, []domain.Rule{r}, "chat", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	e := Engine{Market: m, Store: store, Destination: "chat", Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MetadataTTL: time.Hour}
	if err := e.Check(ctx, []domain.Rule{r}); err != nil {
		t.Fatal(err)
	}
	// Raise target so existing 50p listing now matches, and check immediately within QueryTTL.
	r.Target = 60
	if err := store.ChangeRule(ctx, storage.RuleChange{Rule: r}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.Revision = 2
	if err := e.Check(ctx, []domain.Rule{r}); err != nil {
		t.Fatal(err)
	}
	if orderRequests.Load() != 2 {
		t.Fatalf("edited rule did not bypass QueryTTL cache: requests=%d", orderRequests.Load())
	}
	notice, _, err := store.Claim(ctx, "chat", time.Now())
	if err != nil || notice.ID == 0 {
		t.Fatalf("edited rule did not queue notification: %+v %v", notice, err)
	}
	if !strings.Contains(notice.Text, "/w Seller Hi! I'd like to buy 1x Rolling Guard for 50 platinum.") {
		t.Fatalf("missing English whisper name after metadata cache miss: %s", notice.Text)
	}
}
