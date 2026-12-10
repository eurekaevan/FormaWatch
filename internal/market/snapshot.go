package market

import (
	"context"
	"errors"
	"sync"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/metrics"
)

const (
	Scheduled      = "scheduled"
	Manual         = "manual"
	Realtime       = "realtime"
	Reconciliation = "reconciliation"
)

type Confirmation struct {
	Source   string
	Received time.Time
	OrderIDs map[string]struct{}
}

type ConfirmationResult struct {
	Confirmed, Queued     int
	ConfirmedAt, QueuedAt time.Time
}

type Snapshot struct {
	Source       string
	Started      time.Time
	Confirmation Confirmation
	Orders       []domain.Order
	Version      string
	At           time.Time
	Cached       bool
	noReuse      bool
}
type orderFlight struct {
	done         chan struct{}
	snapshot     Snapshot
	err          error
	leaderCtxErr error
	early        bool
	idle         bool
}
type snapshots struct {
	sync.Mutex
	ttl     time.Duration
	cache   map[domain.Query]Snapshot
	flights map[domain.Query]*orderFlight
}

func (c *Client) EnableCache(ttl time.Duration) {
	c.snapshots.ttl = ttl
	c.snapshots.cache = make(map[domain.Query]Snapshot)
	c.snapshots.flights = make(map[domain.Query]*orderFlight)
}

func (c *Client) Snapshot(ctx context.Context, q domain.Query) (Snapshot, error) {
	return c.snapshot(ctx, q, false, Confirmation{Source: Scheduled})
}

func (c *Client) FreshSnapshot(ctx context.Context, q domain.Query) (Snapshot, error) {
	return c.snapshot(ctx, q, true, Confirmation{Source: Scheduled})
}

func (c *Client) QuoteSnapshot(ctx context.Context, q domain.Query, fresh bool) (Snapshot, error) {
	return c.snapshot(ctx, q, fresh, Confirmation{Source: Manual})
}

var ErrIdleBudget = errors.New("market budget busy")

type idleRequest struct{}

// IdleSnapshot never queues for the global request slot or rate budget.
func (c *Client) IdleSnapshot(ctx context.Context, q domain.Query) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return c.snapshot(context.WithValue(ctx, idleRequest{}, true), q, true, Confirmation{Source: Manual})
}

func (c *Client) Confirm(ctx context.Context, q domain.Query, trigger Confirmation) (Snapshot, error) {
	return c.snapshot(ctx, q, false, trigger)
}

func (c *Client) snapshot(ctx context.Context, q domain.Query, fresh bool, trigger Confirmation) (Snapshot, error) {
	state := &c.snapshots
	early := trigger.IsEarly()
	if state.flights == nil {
		metrics.Inc(ctx, metrics.MarketCacheMiss)
		return c.loadSnapshot(ctx, q, trigger)
	}
	miss := false
	for {
		state.Lock()
		if v, ok := state.cache[q]; ok && !v.noReuse && !fresh && !early && state.ttl > 0 && time.Since(v.At) < state.ttl {
			v.Confirmation = trigger
			if trigger.Source != "" {
				v.Source = trigger.Source
			}
			state.Unlock()
			v.Cached = true
			if !miss {
				metrics.Inc(ctx, metrics.MarketCacheHit)
			}
			return v, nil
		}
		if !miss {
			metrics.Inc(ctx, metrics.MarketCacheMiss)
			miss = true
		}
		if existing := state.flights[q]; existing != nil {
			state.Unlock()
			select {
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			case <-existing.done:
				if existing.err != nil && ctx.Err() == nil &&
					(existing.leaderCtxErr != nil ||
						errors.Is(existing.err, errLimiterDeadline) ||
						existing.early && !early ||
						existing.idle && ctx.Value(idleRequest{}) == nil) {
					continue
				}
				sample := existing.snapshot
				if existing.err == nil && (early && sample.Started.Before(trigger.Received) || !early && sample.Confirmation.IsEarly()) {
					continue
				}
				sample.Confirmation = trigger
				if existing.err == nil && !early && trigger.Source != "" {
					sample.Source = trigger.Source
				}
				metrics.Inc(ctx, metrics.MarketCoalesced)
				return sample, existing.err
			}
		}
		flight := &orderFlight{done: make(chan struct{}), early: early, idle: ctx.Value(idleRequest{}) != nil}
		state.flights[q] = flight
		state.Unlock()
		c.runSnapshotFlight(ctx, q, trigger, flight)
		return flight.snapshot, flight.err
	}
}

var errSnapshotInterrupted = errors.New("market snapshot interrupted")

func (c *Client) runSnapshotFlight(ctx context.Context, q domain.Query, trigger Confirmation, flight *orderFlight) {
	state := &c.snapshots
	flight.err = errSnapshotInterrupted
	flight.leaderCtxErr = context.Canceled
	// Release coalesced callers even when the worker's panic handler needs to
	// unwind the leader. An interrupted flight is eligible for an independent retry.
	defer func() {
		state.Lock()
		defer state.Unlock()
		if flight.err == nil {
			cached := flight.snapshot
			cached.noReuse = trigger.IsEarly()
			if _, exists := state.cache[q]; !exists && len(state.cache) >= 128 {
				oldest, found := domain.Query{}, false
				var at time.Time
				for key, value := range state.cache {
					if !found || value.At.Before(at) {
						oldest, at, found = key, value.At, true
					}
				}
				delete(state.cache, oldest)
			}
			state.cache[q] = cached
		}
		delete(state.flights, q)
		close(flight.done)
	}()
	flight.snapshot, flight.err = c.loadSnapshot(ctx, q, trigger)
	flight.leaderCtxErr = ctx.Err()
}

// LastSnapshot provides a previously successful sample for stale UI display.
func (c *Client) LastSnapshot(q domain.Query) (Snapshot, bool) {
	state := &c.snapshots
	state.Lock()
	defer state.Unlock()
	sample, ok := state.cache[q]
	sample.Cached = ok
	return sample, ok
}

func (c *Client) loadSnapshot(ctx context.Context, q domain.Query, trigger Confirmation) (Snapshot, error) {
	started := time.Now()
	if trigger.IsEarly() {
		ctx = context.WithValue(ctx, earlyRequest{}, true)
	}
	orders, version, err := c.Orders(ctx, q)
	at := time.Now()
	if err == nil {
		c.healthMu.Lock()
		c.health.LastData = at
		c.healthMu.Unlock()
	}
	return Snapshot{Orders: orders, Version: version, At: at, Started: started, Source: trigger.Source, Confirmation: trigger}, err
}

func (c Confirmation) IsEarly() bool { return c.Source == Realtime || c.Source == Reconciliation }

func (s Snapshot) SampleSource() string {
	if s.Source == "" {
		return s.ObservationSource()
	}
	return s.Source
}

func (s Snapshot) ObservationSource() string {
	if s.Confirmation.Source != "" {
		return s.Confirmation.Source
	}
	return Scheduled
}

func (s Snapshot) Notice(text, orderID string) string {
	switch s.ObservationSource() {
	case Realtime:
		if _, seen := s.Confirmation.OrderIDs[orderID]; seen {
			return "⚡ <b>实时发现</b> · <i>发现来源：实时新订单 · 确认来源：REST 市场快照</i>\n" + text
		}
		return text + "\n<i>⚡ 触发来源：实时事件触发检查 · 确认来源：REST 市场快照</i>"
	case Reconciliation:
		return text + "\n<i>🔄 触发来源：实时连接恢复校准 · 确认来源：REST 市场快照</i>"
	}
	return text
}

type Health struct {
	LastRequest, LastSuccess, LastData time.Time
	Failures                           int64
	Error                              string
}

func (c *Client) Health() Health {
	c.healthMu.Lock()
	defer c.healthMu.Unlock()
	return c.health
}
func (c *Client) record(err error) {
	c.healthMu.Lock()
	defer c.healthMu.Unlock()
	c.health.LastRequest = time.Now()
	if err != nil {
		c.health.Failures++
		c.health.Error = err.Error()
	} else {
		c.health.LastSuccess = c.health.LastRequest
		c.health.Error = ""
	}
}
