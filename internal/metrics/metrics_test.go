package metrics

import (
	"math"
	"runtime/metrics"
	"sync"
	"testing"
	"time"
)

func TestMeasurementsAreBoundedConcurrentAndProcessLocal(t *testing.T) {
	ctx := Start(t.Context(), time.Now().Add(-time.Minute))
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for n := range 1000 {
				Observe(ctx, MarketRequest, time.Duration(n)*time.Microsecond)
				Inc(ctx, MarketRequests)
				Add(ctx, JobsRunning, 1)
				Add(ctx, JobsRunning, -1)
			}
		})
	}
	workers.Wait()
	Observe(ctx, MarketRequest, 3*time.Hour)
	r := Read(ctx)
	s := r.Latency["market_request"]
	if s.Count != 8001 || s.P50 != 512*time.Microsecond || s.P95 != 1024*time.Microsecond ||
		s.P99 != 1024*time.Microsecond || s.Max != 3*time.Hour ||
		r.Counter["market_requests"] != 8000 || r.Gauge["analytics_running"] != 0 {
		t.Fatalf("snapshot = %+v, latency = %+v", r, s)
	}
	if len(r.Latency) != int(latencyCount) || len(r.Counter) != int(counterCount) || len(r.Gauge) != int(gaugeCount) {
		t.Fatal("fixed metric set changed")
	}
	after := Read(Start(t.Context(), time.Now()))
	if after.Latency["market_request"].Count != 0 || after.Counter["market_requests"] != 0 {
		t.Fatal("new process counters inherited historical data")
	}
}

func TestGCPauseP95HandlesInfBucket(t *testing.T) {
	h := &metrics.Float64Histogram{
		Counts:  []uint64{1, 9},
		Buckets: []float64{0, 0.5, math.Inf(1)},
	}
	total, p95 := gcPauseP95(h)
	if total != 10 || p95 != 500*time.Millisecond {
		t.Fatalf("gcPauseP95(+Inf bucket) = (%d, %v), want (10, 500ms)", total, p95)
	}
}
