package market

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/httpx"
	"formawatch/internal/testhttp"
)

const order = `{"id":"o1","type":"sell","platinum":12,"quantity":2,"rank":0,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Trader","status":"ingame"}}`

func TestMarketContracts(t *testing.T) {
	httpClient := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Platform") != "pc" || r.Header.Get("Crossplay") != "true" || r.Header.Get("Language") != "zh-hans" ||
			r.Header.Get("Accept") != "application/json" || r.UserAgent() != "FormaWatch/test" {
			t.Errorf("unexpected headers: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/item/rolling_guard":
			_, _ = fmt.Fprint(w, `{"apiVersion":"0.25.0","data":{"id":"item","slug":"rolling_guard","maxRank":10,"i18n":{"zh-hans":{"name":"翻滚防护"}}},"error":null}`)
		case "/v2/orders/item/rolling_guard":
			_, _ = fmt.Fprint(w, `{"apiVersion":"0.25.0","data":[`+order+`],"error":null}`)
		case "/v2/orders/item/rolling_guard/top":
			if r.URL.Query().Get("rank") != "0" {
				t.Error("rank 0 must be included")
			}
			_, _ = fmt.Fprint(w, `{"apiVersion":"0.25.0","data":{"buy":[],"sell":[`+order+`]},"error":null}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	client := newTestClient(httpClient, 0, 1000)
	q := domain.Query{Slug: "rolling_guard", Source: "all", Rank: -1, Platform: "pc", Crossplay: true, Language: "zh-hans"}
	item, err := client.Item(t.Context(), q)
	if err != nil || item.Name != "翻滚防护" || item.MaxRank == nil || *item.MaxRank != 10 {
		t.Fatalf("item=%+v err=%v", item, err)
	}
	for _, source := range []string{"all", "top"} {
		q.Source, q.Rank = source, 0
		orders, version, err := client.Orders(t.Context(), q)
		if err != nil || version != "0.25.0" || len(orders) != 1 || orders[0].Rank == nil || *orders[0].Rank != 0 || orders[0].UpdatedAt.IsZero() {
			t.Fatalf("orders=%+v version=%s err=%v", orders, version, err)
		}
	}
}

func TestMarketFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		body  string
		kind  httpx.Kind
		calls int
	}{
		{"challenge", 403, "<html>blocked</html>", httpx.Forbidden, 1},
		{"server", 502, "proxy error", httpx.Server, 3},
		{"non-json", 200, "<html>proxy error</html>", httpx.Protocol, 1},
		{"business", 200, `{"apiVersion":"0.25.0","error":{"some":["failure"]},"data":null}`, httpx.Business, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			httpClient := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.code)
				_, _ = fmt.Fprint(w, tc.body)
			})
			client := newTestClient(httpClient, 2, 1000)
			q := domain.Query{Slug: "test", Source: "all"}
			_, _, err := client.Orders(t.Context(), q)
			assertKind(t, err, tc.kind)
			if tc.kind == httpx.Forbidden {
				_, _, err = client.Orders(t.Context(), q)
				assertKind(t, err, httpx.Paused)
			}
			if calls.Load() != int64(tc.calls) {
				t.Fatalf("%d requests, want %d", calls.Load(), tc.calls)
			}
		})
	}
}

func TestMarketRestRecoversAfterTransportFailure(t *testing.T) {
	for _, fault := range []string{"truncated TCP response", "stalled response"} {
		t.Run(fault, func(t *testing.T) {
			var calls atomic.Int64
			cancelled := make(chan struct{}, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 2 {
					_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[`+order+`]}`)
					return
				}
				if fault == "stalled response" {
					<-r.Context().Done()
					cancelled <- struct{}{}
					return
				}
				// net/http closes the connection when the response ends before Content-Length.
				w.Header().Set("Content-Length", "200")
				_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[`)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			settings := config.HTTP{ConnectTimeout: config.Duration{Duration: time.Second}, RequestTimeout: config.Duration{Duration: 350 * time.Millisecond},
				MaxRetries: 1, RetryBase: config.Duration{Duration: time.Millisecond}, RetryMax: config.Duration{Duration: time.Second}}
			httpClient := httpx.NewClient(settings)
			defer httpClient.CloseIdleConnections()
			client := New(server.URL, "test", settings, config.Market{RequestsPerSecond: 3}, httpClient)
			q := domain.Query{Slug: "test", Source: "all"}
			orders, version, err := client.Orders(ctx, q)
			assertKind(t, err, httpx.Network)
			if orders != nil || version != "" || calls.Load() != 2 || client.Health().Failures != 2 {
				t.Fatalf("failed requests appeared successful or retried beyond the budget: orders=%+v version=%q calls=%d health=%+v",
					orders, version, calls.Load(), client.Health())
			}
			if fault == "stalled response" {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("wrong stalled response error: %v", err)
				}
				for range 2 {
					select {
					case <-cancelled:
					case <-ctx.Done():
						t.Fatal("timed-out requests remained open on the server")
					}
				}
			}
			orders, version, err = client.Orders(ctx, q)
			if err != nil || version != "test" || len(orders) != 1 || orders[0].ID != "o1" || calls.Load() != 3 || client.Health().Error != "" {
				t.Fatalf("transport recovery: orders=%+v version=%q calls=%d health=%+v err=%v", orders, version, calls.Load(), client.Health(), err)
			}
		})
	}
}

func TestMarketRecoversAfterDNSFailure(t *testing.T) {
	var responses atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		responses.Add(1)
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[`+order+`]}`)
	}))
	defer server.Close()

	var attempts atomic.Int64
	dialer := &net.Dialer{Timeout: time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if attempts.Add(1) <= 2 {
				return nil, &net.DNSError{Err: "resolver timeout", Name: "market.test", IsTimeout: true}
			}
			return dialer.DialContext(ctx, network, address)
		},
	}
	defer transport.CloseIdleConnections()
	settings := config.HTTP{MaxRetries: 1, RetryBase: config.Duration{Duration: time.Millisecond}, RetryMax: config.Duration{Duration: time.Second}}
	client := New(server.URL, "test", settings, config.Market{RequestsPerSecond: 3},
		&http.Client{Transport: transport, Timeout: 2 * time.Second})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	q := domain.Query{Slug: "test", Source: "all"}
	orders, version, err := client.Orders(ctx, q)
	assertKind(t, err, httpx.Network)
	health := client.Health()
	if health.Error != "network (DNS)" || orders != nil || version != "" || attempts.Load() != 2 ||
		responses.Load() != 0 || health.Failures != 2 {
		t.Fatalf("DNS outage: orders=%v version=%q attempts=%d responses=%d health=%+v err=%v",
			orders, version, attempts.Load(), responses.Load(), health, err)
	}
	orders, version, err = client.Orders(ctx, q)
	if err != nil || len(orders) != 1 || orders[0].ID != "o1" || version != "test" ||
		attempts.Load() != 3 || responses.Load() != 1 || client.Health().Error != "" {
		t.Fatalf("DNS recovery: orders=%v version=%q attempts=%d responses=%d health=%+v err=%v",
			orders, version, attempts.Load(), responses.Load(), client.Health(), err)
	}
}

func TestMarketRateLimitAndRetryAfter(t *testing.T) {
	arrivals := make(chan time.Time, 2)
	var calls atomic.Int64
	httpClient := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		arrivals <- time.Now()
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"0.25.0","data":[],"error":null}`)
	})
	client := newTestClient(httpClient, 1, 10)
	if _, _, err := client.Orders(t.Context(), domain.Query{Slug: "test", Source: "all"}); err != nil {
		t.Fatal(err)
	}
	first, second := <-arrivals, <-arrivals
	if second.Sub(first) < time.Second {
		t.Fatalf("retry too early after %s", second.Sub(first))
	}
}

func TestMarketLimiterAppliesAcrossItems(t *testing.T) {
	arrivals := make(chan time.Time, 2)
	httpClient := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		arrivals <- time.Now()
		_, _ = fmt.Fprint(w, `{"apiVersion":"0.25.0","data":[],"error":null}`)
	})
	client := newTestClient(httpClient, 0, 10)
	for _, slug := range []string{"one", "two"} {
		if _, _, err := client.Orders(t.Context(), domain.Query{Slug: slug, Source: "all"}); err != nil {
			t.Fatal(err)
		}
	}
	first, second := <-arrivals, <-arrivals
	if second.Sub(first) < 80*time.Millisecond {
		t.Fatal("requests were not globally spaced")
	}
}

func TestOrdersSkipsThirdPartyOutliersWithoutBlindingItem(t *testing.T) {
	httpClient := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"apiVersion":"0.25.0","data":[`+order+`,
			{"id":"troll-price","type":"sell","platinum":999999,"quantity":1,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Troll","status":"offline"}},
			{"id":"huge-qty","type":"sell","platinum":15,"quantity":50000,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Hoarder","status":"online"}}
		],"error":null}`)
	})
	client := newTestClient(httpClient, 0, 1000)
	orders, _, err := client.Orders(t.Context(), domain.Query{Slug: "rolling_guard", Source: "all"})
	if err != nil || len(orders) != 1 || orders[0].ID != "o1" {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
}

func assertKind(t *testing.T, err error, want httpx.Kind) {
	t.Helper()
	var failure *httpx.Error
	if !errors.As(err, &failure) || failure.Kind != want {
		t.Fatalf("failure %v, want %s", err, want)
	}
}

func newTestClient(httpClient *http.Client, retries int, rate float64) *Client {
	h := config.HTTP{MaxRetries: retries, RetryBase: config.Duration{Duration: time.Millisecond}, RetryMax: config.Duration{Duration: 2 * time.Second}}
	m := config.Market{RequestsPerSecond: rate, ForbiddenProbeInterval: config.Duration{Duration: time.Minute}}
	return New(testhttp.URL, "test", h, m, httpClient)
}

func TestConcurrent429WaitsWithoutSpuriousPausedAndHealthTracksProtocol(t *testing.T) {
	var calls atomic.Int64
	httpClient := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/item/bad_item" {
			_, _ = fmt.Fprint(w, `{"apiVersion":"2","data":{"id":"","slug":"bad_item"},"error":null}`)
			return
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"2","data":[],"error":null}`)
	})
	c := newTestClient(httpClient, 1, 100)
	c.RestorePause(time.Time{})
	if c.PauseRemaining() != 0 {
		t.Fatalf("zero RestorePause left pause=%s", c.PauseRemaining())
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, slug := range []string{"one", "two"} {
		wg.Go(func() {
			_, _, err := c.Orders(t.Context(), domain.Query{Slug: slug, Source: "all"})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent 429 worker failed: %v", err)
		}
	}
	beforeFailures := c.Health().Failures
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := c.Orders(canceledCtx, domain.Query{Slug: "canceled", Source: "all"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled: %v", err)
	}
	if c.Health().Failures != beforeFailures {
		t.Fatalf("caller cancel incremented health failures: %d -> %d", beforeFailures, c.Health().Failures)
	}
	if _, err := c.Item(t.Context(), domain.Query{Slug: "bad_item", Source: "all"}); err == nil {
		t.Fatal("expected protocol error for empty item id")
	}
	if c.Health().Error == "" || c.Health().Failures != beforeFailures+1 {
		t.Fatalf("post-unmarshal protocol error not recorded in health: %+v", c.Health())
	}
}
