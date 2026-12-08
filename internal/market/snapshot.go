package market

import (
	"context"
	"errors"
	"sync"
	"time"

	"formawatch/internal/domain"
)

type Snapshot struct {
	Orders  []domain.Order
	Version string
	At      time.Time
	Cached  bool
}
type orderFlight struct {
	done     chan struct{}
	snapshot Snapshot
	err      error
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
	return c.QuoteSnapshot(ctx, q, false)
}

func (c *Client) QuoteSnapshot(ctx context.Context, q domain.Query, fresh bool) (Snapshot, error) {
	state := &c.snapshots
	if state.flights == nil {
		return c.loadSnapshot(ctx, q)
	}
	for {
		state.Lock()
		if v, ok := state.cache[q]; ok && !fresh && time.Since(v.At) < state.ttl {
			state.Unlock()
			v.Cached = true
			return v, nil
		}
		if existing := state.flights[q]; existing != nil {
			state.Unlock()
			select {
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			case <-existing.done:
				if errors.Is(existing.err, context.Canceled) && ctx.Err() == nil {
					continue
				}
				return existing.snapshot, existing.err
			}
		}
		flight := &orderFlight{done: make(chan struct{})}
		state.flights[q] = flight
		state.Unlock()
		flight.snapshot, flight.err = c.loadSnapshot(ctx, q)
		state.Lock()
		if flight.err == nil && state.ttl > 0 {
			if len(state.cache) >= 128 {
				oldest, found := domain.Query{}, false
				var at time.Time
				for key, value := range state.cache {
					if !found || value.At.Before(at) {
						oldest, at, found = key, value.At, true
					}
				}
				delete(state.cache, oldest)
			}
			state.cache[q] = flight.snapshot
		}
		delete(state.flights, q)
		close(flight.done)
		state.Unlock()
		return flight.snapshot, flight.err
	}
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

func (c *Client) loadSnapshot(ctx context.Context, q domain.Query) (Snapshot, error) {
	orders, version, err := c.Orders(ctx, q)
	at := time.Now()
	if err == nil {
		c.healthMu.Lock()
		c.health.LastData = at
		c.healthMu.Unlock()
	}
	return Snapshot{Orders: orders, Version: version, At: at}, err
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
