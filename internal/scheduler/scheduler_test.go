package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"formawatch/internal/domain"
)

func TestCoalesceAndSkipDisabled(t *testing.T) {
	rules := []domain.Rule{
		{ID: "buy", Slug: "same", Enabled: true},
		{ID: "sell", Slug: "same", Enabled: true},
		{ID: "paused", Slug: "other"},
	}
	var calls int
	if err := Run(t.Context(), rules, 2, true, func(_ context.Context, batch []domain.Rule) error {
		calls++
		if len(batch) != 2 || batch[0].ID != "buy" || batch[1].ID != "sell" {
			t.Errorf("unexpected batch: %+v", batch)
		}
		return nil
	}); err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestGracefulShutdownAndLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rules := []domain.Rule{
		{ID: "a", Slug: "a", Enabled: true, Interval: time.Millisecond},
		{ID: "b", Slug: "b", Enabled: true, Interval: time.Millisecond},
		{ID: "c", Slug: "c", Enabled: true, Interval: time.Millisecond},
	}
	var running atomic.Int32
	started := make(chan struct{}, len(rules))
	finished := make(chan error, 1)
	go func() {
		finished <- Run(ctx, rules, 2, false, func(ctx context.Context, _ []domain.Rule) error {
			running.Add(1)
			defer running.Add(-1)
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("worker did not start")
		}
	}
	if running.Load() != 2 {
		t.Fatalf("expected 2 running workers, got %d", running.Load())
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) || running.Load() != 0 || len(started) != 0 {
			t.Fatalf("shutdown: err=%v workers=%d", err, running.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("workers failed to stop")
	}
}

func TestPollingCapacitySeparatesSharedAndIndependentDemand(t *testing.T) {
	var rules []domain.Rule
	for n := range 100 {
		rules = append(rules, domain.Rule{ID: fmt.Sprint(n), Slug: fmt.Sprintf("item-%d", n), Enabled: true, Interval: time.Minute})
	}
	independent := pollingCapacity(update(nil, rules))
	if independent.QueryGroups != 100 || independent.ActiveRules != 100 || math.Abs(independent.PollingRPS-100.0/60) > 1e-12 {
		t.Fatalf("independent demand: %+v", independent)
	}
	for n := range rules {
		rules[n].Slug = "shared"
	}
	rules[0].Interval = 30 * time.Second
	shared := pollingCapacity(update(nil, rules))
	if shared.QueryGroups != 1 || math.Abs(shared.PollingRPS-1.0/30) > 1e-12 || math.Abs(shared.UnsharedRPS-101.0/60) > 1e-12 {
		t.Fatalf("shared demand: %+v", shared)
	}
}
