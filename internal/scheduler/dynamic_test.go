package scheduler

import (
	"context"
	"testing"
	"time"

	"formawatch/internal/domain"
)

func TestDynamicPauseAndResumeCancelInFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	changes := make(chan struct{}, 1)
	loaded := make(chan []domain.Rule, 1)
	started := make(chan domain.Rule, 1)
	stopped := make(chan domain.Rule, 1)
	done := make(chan error, 1)
	r := domain.Rule{ID: "one", Slug: "item", Revision: 1, Enabled: true, Interval: time.Hour}
	go func() {
		done <- RunDynamic(ctx, []domain.Rule{r}, 2, changes, func(context.Context) ([]domain.Rule, error) { return <-loaded, nil },
			func(ctx context.Context, rules []domain.Rule) error {
				started <- rules[0]
				<-ctx.Done()
				stopped <- rules[0]
				return ctx.Err()
			}, nil)
	}()
	wait := func(ch <-chan domain.Rule, want int64) {
		select {
		case got := <-ch:
			if got.Revision != want {
				t.Fatalf("revision=%d want %d", got.Revision, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("revision %d timed out", want)
		}
	}
	wait(started, 1)
	paused := r
	paused.Enabled = false
	paused.Revision = 2
	loaded <- []domain.Rule{paused}
	changes <- struct{}{}
	wait(stopped, 1)
	next := r
	next.Revision = 3
	loaded <- []domain.Rule{next}
	changes <- struct{}{}
	wait(started, 3)
	loaded <- nil
	changes <- struct{}{}
	wait(stopped, 3)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not exit")
	}
}
