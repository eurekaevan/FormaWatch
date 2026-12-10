// Package metrics tracks process-lifetime measurements with fixed cardinality.
package metrics

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"os"
	"runtime"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type Latency int

const (
	MarketRequest Latency = iota
	MarketWait
	ScheduleDelay
	ScheduledCheck
	EventMatch
	EarlySchedule
	EarlyConfirm
	PriceCommit
	EventToOutbox
	NotifyQueue
	NotifySend
	TelegramUpdate
	SQLiteQuery
	SQLiteTransaction
	Retention
	AnalyticsJob
	Replay
	Screener
	Chart
	Ledger
	latencyCount
)

var latencyNames = [...]string{
	"market_request", "market_budget_wait", "schedule_delay", "scheduled_check", "event_match", "early_schedule", "early_confirm",
	"price_commit", "event_to_outbox", "notification_queue", "notification_send", "telegram_local_update", "sqlite_analysis_query",
	"sqlite_transaction", "retention", "analytics_job", "replay", "screener", "chart", "ledger_rebuild",
}

type Counter int

const (
	MarketRequests Counter = iota
	MarketSuccess
	MarketFailure
	Market403
	Market429
	Market5xx
	MarketCacheHit
	MarketCacheMiss
	MarketCoalesced
	SchedulesOverInterval
	SQLiteBusy
	SQLiteLocked
	NotifyAttempts
	NotifySuccess
	NotifyFailure
	NotifyRetries
	CallbackErrors
	JobCancelled
	JobTimedOut
	JobRejected
	JobPanics
	counterCount
)

var counterNames = [...]string{
	"market_requests", "market_success", "market_failure", "market_403", "market_429", "market_5xx", "market_cache_hit", "market_cache_miss",
	"market_coalesced", "schedules_delayed_by_interval", "sqlite_busy", "sqlite_locked", "notification_attempts", "notification_success",
	"notification_failure", "notification_retries", "callback_errors", "analytics_cancelled", "analytics_timed_out", "analytics_rejected", "worker_panics",
}

type Gauge int

const (
	JobsQueued Gauge = iota
	JobsRunning
	gaugeCount
)

var gaugeNames = [...]string{"analytics_queued", "analytics_running"}

// Latencies are in nanoseconds. Quantiles are upper bounds from fixed
// power-of-two microsecond buckets, capped at the exact sample maximum.
type LatencySummary struct {
	Count              uint64
	P50, P95, P99, Max time.Duration
}

type histogram struct {
	buckets [32]uint64
	max     time.Duration
}

func (h *histogram) observe(d time.Duration) {
	i := min(bits.Len64(uint64(d/time.Microsecond)), len(h.buckets)-1)
	h.buckets[i]++
	h.max = max(h.max, d)
}

func (h *histogram) summary() LatencySummary {
	s := LatencySummary{Max: h.max}
	for _, n := range h.buckets {
		s.Count += n
	}
	if s.Count == 0 {
		return s
	}
	quantile := func(percent uint64) time.Duration {
		rank := (s.Count*percent + 99) / 100
		for i, n := range h.buckets {
			if n >= rank {
				if i == len(h.buckets)-1 {
					return h.max
				}
				return min(time.Duration(1<<i)*time.Microsecond, h.max)
			}
			rank -= n
		}
		return h.max
	}
	s.P50, s.P95, s.P99 = quantile(50), quantile(95), quantile(99)
	return s
}

type Schedule struct {
	ActiveRules, QueryGroups, PendingRules, RunningChecks int
	PollingRPS, UnsharedRPS, BudgetRPS                    float64
}

type Measurements struct {
	Started time.Time
	mu      sync.Mutex
	hist    [latencyCount]histogram
	counts  [counterCount]atomic.Uint64
	gauges  [gaugeCount]atomic.Int64
	sched   Schedule
}

type contextKey struct{}

func Start(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, contextKey{}, &Measurements{Started: at})
}

func from(ctx context.Context) *Measurements {
	m, _ := ctx.Value(contextKey{}).(*Measurements)
	return m
}

func Observe(ctx context.Context, kind Latency, d time.Duration) {
	if m := from(ctx); m != nil && d >= 0 {
		m.mu.Lock()
		m.hist[kind].observe(d)
		m.mu.Unlock()
	}
}

func Time(ctx context.Context, kind Latency) func() {
	if from(ctx) == nil {
		return func() {}
	}
	start := time.Now()
	return func() { Observe(ctx, kind, time.Since(start)) }
}

func Inc(ctx context.Context, kind Counter) {
	if m := from(ctx); m != nil {
		m.counts[kind].Add(1)
	}
}

func Add(ctx context.Context, kind Gauge, n int64) {
	if m := from(ctx); m != nil {
		m.gauges[kind].Add(n)
	}
}

func SetSchedule(ctx context.Context, state Schedule) {
	if m := from(ctx); m != nil {
		m.mu.Lock()
		state.BudgetRPS = m.sched.BudgetRPS
		m.sched = state
		m.mu.Unlock()
	}
}

func SetBudget(ctx context.Context, rps float64) {
	if m := from(ctx); m != nil {
		m.mu.Lock()
		m.sched.BudgetRPS = rps
		m.mu.Unlock()
	}
}

type Snapshot struct {
	Started time.Time
	Latency map[string]LatencySummary
	Counter map[string]uint64
	Gauge   map[string]int64
	Schedule
	MarketMeanRPS float64
}

func Read(ctx context.Context) Snapshot {
	s := Snapshot{Latency: make(map[string]LatencySummary, latencyCount), Counter: make(map[string]uint64, counterCount), Gauge: make(map[string]int64, gaugeCount)}
	if m := from(ctx); m != nil {
		m.mu.Lock()
		s.Started, s.Schedule = m.Started, m.sched
		for i, name := range latencyNames {
			s.Latency[name] = m.hist[i].summary()
		}
		m.mu.Unlock()
		for i, name := range counterNames {
			s.Counter[name] = m.counts[i].Load()
		}
		for i, name := range gaugeNames {
			s.Gauge[name] = m.gauges[i].Load()
		}
		if elapsed := time.Since(s.Started).Seconds(); elapsed > 0 {
			s.MarketMeanRPS = float64(s.Counter["market_requests"]) / elapsed
		}
	}
	return s
}

type Runtime struct {
	HeapAllocated, HeapInUse, GCCount, GCPauses uint64
	RSS, PeakRSS                                uint64
	Goroutines, OpenFDs                         int
	CPU, GCPauseP95                             time.Duration
}

func ReadRuntime() Runtime {
	samples := []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/heap/unused:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"}, {Name: "/sched/pauses/total/gc:seconds"},
	}
	metrics.Read(samples)
	r := Runtime{Goroutines: runtime.NumGoroutine()}
	if samples[0].Value.Kind() == metrics.KindUint64 {
		r.HeapAllocated = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == metrics.KindUint64 {
		r.HeapInUse = r.HeapAllocated + samples[1].Value.Uint64()
	}
	if samples[2].Value.Kind() == metrics.KindUint64 {
		r.GCCount = samples[2].Value.Uint64()
	}
	if samples[3].Value.Kind() == metrics.KindFloat64Histogram {
		r.GCPauses, r.GCPauseP95 = gcPauseP95(samples[3].Value.Float64Histogram())
	}
	if data, err := os.ReadFile("/proc/self/statm"); err == nil {
		var virtual, resident uint64
		if n, _ := fmt.Sscanf(string(data), "%d %d", &virtual, &resident); n == 2 {
			r.RSS = resident * uint64(os.Getpagesize())
		}
	}
	if fds, err := os.ReadDir("/proc/self/fd"); err == nil {
		r.OpenFDs = max(0, len(fds)-1) // Exclude the directory FD used by ReadDir.
	}
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		r.CPU = time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
		r.PeakRSS = uint64(usage.Maxrss) * 1024
	}
	return r
}

func gcPauseP95(pauses *metrics.Float64Histogram) (uint64, time.Duration) {
	if pauses == nil || len(pauses.Counts) == 0 || len(pauses.Buckets) <= len(pauses.Counts) {
		return 0, 0
	}
	var total uint64
	for _, n := range pauses.Counts {
		total += n
	}
	if total == 0 {
		return 0, 0
	}
	rank := (95*total + 99) / 100
	for i, n := range pauses.Counts {
		if n >= rank {
			seconds := pauses.Buckets[i+1]
			if math.IsInf(seconds, 0) || math.IsNaN(seconds) {
				seconds = pauses.Buckets[i]
			}
			if math.IsInf(seconds, 0) || math.IsNaN(seconds) || seconds <= 0 {
				return total, 0
			}
			ns := seconds * float64(time.Second)
			if ns >= float64(math.MaxInt64) {
				return total, time.Duration(math.MaxInt64)
			}
			return total, time.Duration(ns)
		}
		rank -= n
	}
	return total, 0
}
