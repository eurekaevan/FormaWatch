package scheduler

import (
	"context"
	"errors"
	"time"

	"formawatch/internal/domain"
)

type scheduled struct {
	rule domain.Rule
	next time.Time
	busy bool
	done bool
}

type result struct {
	query    domain.Query
	indices  []int
	finished time.Time
	err      error
}

// Run coalesces rules due at the same time and never overlaps requests for the
// same query. Overdue rules are selected oldest first, with no job backlog.
func Run(ctx context.Context, rules []domain.Rule, workers int, once bool, work func(context.Context, []domain.Rule) error) error {
	var jobs []scheduled
	now := time.Now()
	for _, rule := range rules {
		if rule.Enabled {
			jobs = append(jobs, scheduled{rule: rule, next: now})
		}
	}
	active := make(map[domain.Query]bool)
	results := make(chan result, workers)
	var runErr error
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for ctx.Err() == nil {
		due, index := nextJob(jobs, active)
		switch {
		case index >= 0 && len(active) < workers && !due.After(time.Now()):
			query := jobs[index].rule.Query()
			active[query] = true
			indices, batch := collect(jobs, query, time.Now())
			go func() {
				err := work(ctx, batch)
				results <- result{query, indices, time.Now(), err}
			}()
			continue
		case index < 0 && len(active) == 0 && once:
			return runErr
		}
		var tick <-chan time.Time
		if index >= 0 && len(active) < workers {
			timer.Reset(max(time.Until(due), 0))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-tick:
		case completed := <-results:
			delete(active, completed.query)
			for _, i := range completed.indices {
				jobs[i].busy = false
				jobs[i].done = once
				jobs[i].next = completed.finished.Add(jobs[i].rule.Interval)
			}
			if once {
				runErr = errors.Join(runErr, completed.err)
			}
		}
		timer.Stop()
	}
	for range len(active) {
		<-results
	}
	return errors.Join(runErr, ctx.Err())
}

func nextJob(jobs []scheduled, active map[domain.Query]bool) (time.Time, int) {
	var earliest time.Time
	index := -1
	for i, job := range jobs {
		if job.done || job.busy || active[job.rule.Query()] {
			continue
		}
		if index < 0 || job.next.Before(earliest) {
			index, earliest = i, job.next
		}
	}
	return earliest, index
}

func collect(jobs []scheduled, query domain.Query, now time.Time) ([]int, []domain.Rule) {
	var indices []int
	var batch []domain.Rule
	for i, job := range jobs {
		if job.done || job.busy || job.next.After(now) || job.rule.Query() != query {
			continue
		}
		jobs[i].busy = true
		indices = append(indices, i)
		batch = append(batch, job.rule)
	}
	return indices, batch
}
