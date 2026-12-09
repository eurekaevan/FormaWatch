package market

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/testhttp"
)

func TestSimultaneousMarketQueryAndEventuallyCached(t *testing.T) {
	var requests atomic.Int32
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	client := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		entered <- struct{}{}
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[],"error":null}`)
	})
	m := New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 1}, client)
	m.EnableCache(15 * time.Second)
	q := domain.Query{Slug: "item", Source: "all", Rank: -1}
	var wg sync.WaitGroup
	seen := make(chan Snapshot, 8)
	for range 8 {
		wg.Go(func() {
			s, err := m.Snapshot(t.Context(), q)
			if err != nil {
				t.Error(err)
			}
			seen <- s
		})
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("request did not arrive")
	}
	close(block)
	wg.Wait()
	close(seen)
	first := <-seen
	for sample := range seen {
		if !sample.At.Equal(first.At) {
			t.Fatal("mixed sample timestamps")
		}
	}
	sample, err := m.Snapshot(t.Context(), q)
	if err != nil || !sample.Cached || requests.Load() != 1 {
		t.Fatalf("sample=%+v requests=%d err=%v", sample, requests.Load(), err)
	}
}
func TestCatalogueSharesRequestLimiter(t *testing.T) {
	at := make(chan time.Time, 3)
	client := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		at <- time.Now()
		body := `{"apiVersion":"test","data":[],"error":null}`
		if r.URL.Path == "/v2/items" {
			body = `{"apiVersion":"test","data":[{"id":"1","slug":"item","i18n":{"en":{"name":"Model"},"zh-hans":{"name":"模型"}}}],"error":null}`
		}
		_, _ = fmt.Fprint(w, body)
	})
	c := New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 25}, client)
	q := domain.Query{Slug: "item", Source: "all", Rank: -1}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := c.Snapshot(ctx, q); err != nil {
			t.Error(err)
		}
	})
	wg.Go(func() {
		if models, err := c.Catalog(ctx, q); err != nil || len(models) != 1 || models[0].Name("zh-hans") != "模型" {
			t.Errorf("items=%v err=%v", models, err)
		}
	})
	wg.Wait()
	close(at)
	var prev time.Time
	count := 0
	for got := range at {
		if !prev.IsZero() && got.Sub(prev) < 30*time.Millisecond {
			t.Fatalf("limiter interval=%s", got.Sub(prev))
		}
		prev = got
		count++
	}
	if count != 3 {
		t.Fatalf("requests=%d", count)
	}
}

func TestConfirmationOrdersCacheAndInFlightFreshness(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	started := make(chan int32, 5)
	var calls atomic.Int32
	first := make(chan struct{})
	c := New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 100}, testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		started <- n
		if n == 1 {
			select {
			case <-first:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[],"error":null}`)
	}))
	c.EnableCache(time.Minute)
	q := domain.Query{Slug: "item", Source: "all", Rank: -1}
	initial := make(chan error, 1)
	go func() { _, err := c.Snapshot(ctx, q); initial <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	received := time.Now()
	close(first)
	event, err := c.Confirm(ctx, q, Confirmation{Source: Realtime, Received: received})
	if err != nil || event.Cached || event.Started.Before(received) || event.Source != Realtime || calls.Load() != 2 {
		t.Fatalf("confirmation=%+v, err=%v, calls=%d", event, err, calls.Load())
	}
	if err := <-initial; err != nil {
		t.Fatal(err)
	}
	normal, err := c.Snapshot(ctx, q)
	if err != nil || normal.Cached || normal.Source != Scheduled || !normal.Started.After(event.Started) || calls.Load() != 3 {
		t.Fatalf("scheduled=%+v, err=%v, calls=%d", normal, err, calls.Load())
	}
}

func TestScheduledReadOutlivesFailedEarlyFlight(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	started := make(chan struct{})
	var calls atomic.Int32
	c := New(testhttp.URL, "test", config.HTTP{}, config.Market{RequestsPerSecond: 100}, testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[],"error":null}`)
	}))
	c.EnableCache(time.Minute)
	q := domain.Query{Slug: "item", Source: "all", Rank: -1}
	early, cancelEarly := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancelEarly()
	done := make(chan error, 1)
	go func() {
		_, err := c.Confirm(early, q, Confirmation{Source: Realtime, Received: time.Now()})
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	sample, err := c.Snapshot(ctx, q)
	if err != nil || sample.Source != Scheduled || calls.Load() != 2 {
		t.Fatalf("scheduled=%+v err=%v calls=%d", sample, err, calls.Load())
	}
	if err := <-done; err == nil {
		t.Fatal("early request unexpectedly succeeded")
	}
}
