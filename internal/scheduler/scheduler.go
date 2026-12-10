package scheduler

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/metrics"
)

type scheduled struct {
	rule       domain.Rule
	next       time.Time
	busy, done bool
}
type running struct {
	cancel context.CancelFunc
	jobs   []*scheduled
	ctx    context.Context
	early  bool
}
type result struct {
	query    domain.Query
	finished time.Time
	err      error
}
type Check func(context.Context, []domain.Rule) error

func Run(ctx context.Context, rules []domain.Rule, workers int, once bool, work Check) error {
	return run(ctx, rules, workers, once, nil, nil, work, nil, nil, nil)
}

// RunDynamic reloads committed rules on a coalesced signal. Invalidated batches
// are cancelled and retain their slot until they have exited.
func RunDynamic(ctx context.Context, rules []domain.Rule, workers int, changed <-chan struct{}, load func(context.Context) ([]domain.Rule, error), work Check, ready func() error) error {
	return run(ctx, rules, workers, false, changed, load, work, ready, nil, nil)
}

type EarlyCheck func(context.Context, []domain.Rule, market.Confirmation) (market.ConfirmationResult, error)

func RunHybrid(ctx context.Context, rules []domain.Rule, workers int, changed <-chan struct{}, load func(context.Context) ([]domain.Rule, error), work Check, ready func() error, rt *Realtime, early EarlyCheck) error {
	return run(ctx, rules, workers, false, changed, load, work, ready, rt, early)
}

func run(ctx context.Context, rules []domain.Rule, workers int, once bool, changed <-chan struct{}, load func(context.Context) ([]domain.Rule, error), work Check, ready func() error, rt *Realtime, early EarlyCheck) error {
	jobs := update(nil, rules)
	capacity := pollingCapacity(jobs)
	active := make(map[domain.Query]running)
	results := make(chan result, workers)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	if ready != nil {
		if err := ready(); err != nil {
			return err
		}
	}
	var runErr error
	var retryAt time.Time
	var wake <-chan struct{}
	if rt != nil {
		wake = rt.wake
		if err := rt.reload(ctx, rules); err != nil {
			rt.log.Warn("realtime_index_reload_failed", "error", err)
			retryAt = time.Now().Add(time.Second)
		}
	}
	reload := func() {
		current, err := load(ctx)
		if err != nil {
			retryAt = time.Now().Add(time.Second)
			return
		}
		retryAt = time.Time{}
		jobs = update(jobs, current)
		capacity = pollingCapacity(jobs)
		if err := rt.reload(ctx, current); err != nil {
			rt.log.Warn("realtime_index_reload_failed", "error", err)
			retryAt = time.Now().Add(time.Second)
		}
		for _, batch := range active {
			for _, job := range batch.jobs {
				if jobs[job.rule.ID] != job || batch.early && rt != nil && !rt.enabled {
					batch.cancel()
					break
				}
			}
		}
	}
	preferEarly := false
	for ctx.Err() == nil {
		select {
		case <-changed:
			reload()
		default:
		}
		if !retryAt.IsZero() && !time.Now().Before(retryAt) {
			reload()
		}
		var first *scheduled
		now := time.Now()
		capacity.PendingRules, capacity.RunningChecks = 0, len(active)
		for _, job := range jobs {
			if !job.done && !job.busy && !job.next.After(now) {
				capacity.PendingRules++
			}
			if _, busy := active[job.rule.Query()]; job.busy || job.done || busy {
				continue
			}
			if first == nil || job.next.Before(first.next) || job.next.Equal(first.next) && job.rule.ID < first.rule.ID {
				first = job
			}
		}
		metrics.SetSchedule(ctx, capacity)
		periodicDue := first != nil && len(active) < workers && !first.next.After(now)
		if first == nil && len(active) == 0 && once {
			return runErr
		}
		deadline := retryAt
		if rt != nil && len(active) < workers && (!periodicDue || preferEarly) {
			earlyRunning := false
			for _, batch := range active {
				earlyRunning = earlyRunning || batch.early
			}
			if !earlyRunning {
				query, pending, next := rt.nextFor(now, active, jobs)
				if !next.IsZero() && (deadline.IsZero() || next.Before(deadline)) {
					deadline = next
				}
				if pending != nil {
					batch := running{early: true}
					var due []domain.Rule
					for id, revision := range pending.rules {
						if job := jobs[id]; job != nil && job.rule.Revision == revision {
							batch.jobs = append(batch.jobs, job)
							due = append(due, job.rule)
						}
					}
					if len(due) > 0 {
						preferEarly = false
						metrics.Observe(ctx, metrics.EarlySchedule, now.Sub(pending.Received))
						slices.SortFunc(due, func(a, b domain.Rule) int { return strings.Compare(a.ID, b.ID) })
						task, cancel := context.WithDeadline(ctx, pending.expires)
						batch.ctx, batch.cancel = task, cancel
						active[query] = batch
						go func() {
							report, err := early(task, due, pending.Confirmation)
							rt.checked(pending.Confirmation, report, err)
							if !report.ConfirmedAt.IsZero() {
								metrics.Observe(task, metrics.EarlyConfirm, report.ConfirmedAt.Sub(pending.Received))
							}
							profileCtx, stopProfile := context.WithTimeout(ctx, 5*time.Second)
							rt.updateProfiles(profileCtx, due)
							stopProfile()
							results <- result{query, time.Now(), err}
						}()
					}
					continue
				}
			}
		}
		if periodicDue {
			preferEarly = true
			delay := now.Sub(first.next)
			metrics.Observe(ctx, metrics.ScheduleDelay, delay)
			if delay >= first.rule.Interval {
				metrics.Inc(ctx, metrics.SchedulesOverInterval)
			}
			query := first.rule.Query()
			task, cancel := context.WithCancel(ctx)
			batch := running{cancel: cancel, ctx: task}
			var due []domain.Rule
			for _, job := range jobs {
				if job.busy || job.done || job.next.After(now) || job.rule.Query() != query {
					continue
				}
				job.busy = true
				batch.jobs = append(batch.jobs, job)
				due = append(due, job.rule)
			}
			slices.SortFunc(due, func(a, b domain.Rule) int { return strings.Compare(a.ID, b.ID) })
			active[query] = batch
			go func() {
				checkDone := metrics.Time(task, metrics.ScheduledCheck)
				err := work(task, due)
				checkDone()
				rt.updateProfiles(task, due)
				results <- result{query, time.Now(), err}
			}()
			continue
		}
		if first != nil && len(active) < workers && (deadline.IsZero() || first.next.Before(deadline)) {
			deadline = first.next
		}
		var tick <-chan time.Time
		if !deadline.IsZero() {
			timer.Reset(max(time.Until(deadline), 0))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-tick:
		case <-wake:
		case <-changed:
			reload()
		case finish := <-results:
			batch := active[finish.query]
			delete(active, finish.query)
			canceled := batch.ctx.Err() != nil
			batch.cancel()
			if batch.early {
				break
			}
			for _, job := range batch.jobs {
				job.busy = false
				job.done = once
				job.next = finish.finished
				if !canceled {
					job.next = job.next.Add(job.rule.Interval)
				}
			}
			if once {
				runErr = errors.Join(runErr, finish.err)
			}
		}
		timer.Stop()
	}
	for _, batch := range active {
		batch.cancel()
	}
	for range len(active) {
		<-results
	}
	return errors.Join(runErr, ctx.Err())
}

func update(old map[string]*scheduled, rules []domain.Rule) map[string]*scheduled {
	jobs := make(map[string]*scheduled, len(rules))
	now := time.Now()
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		job := old[rule.ID]
		if job == nil || job.rule.Revision != rule.Revision {
			job = &scheduled{rule: rule, next: now}
		}
		jobs[rule.ID] = job
	}
	return jobs
}

// Polling demand with perfect sharing is the fastest check per query group.
func pollingCapacity(jobs map[string]*scheduled) metrics.Schedule {
	state := metrics.Schedule{ActiveRules: len(jobs)}
	intervals := make(map[domain.Query]time.Duration)
	for _, job := range jobs {
		interval := job.rule.Interval
		if interval <= 0 {
			continue
		}
		q := job.rule.Query()
		if old := intervals[q]; old == 0 || interval < old {
			intervals[q] = interval
		}
		state.UnsharedRPS += 1 / interval.Seconds()
	}
	state.QueryGroups = len(intervals)
	for _, interval := range intervals {
		state.PollingRPS += 1 / interval.Seconds()
	}
	return state
}
