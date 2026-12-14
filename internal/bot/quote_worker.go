package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"formawatch/internal/metrics"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

type runningQuote struct {
	generation, kind    string
	queuedAt, startedAt time.Time
	cancel              context.CancelFunc
}

func (b *Bot) registerQuote(key storage.BotKey, job runningQuote) {
	b.quoteMu.Lock()
	b.quoteJobs[key] = job
	b.quoteMu.Unlock()
}

func (b *Bot) cancelQuote(key storage.BotKey, generation string) {
	b.quoteMu.Lock()
	job, ok := b.quoteJobs[key]
	if ok && (generation == "" || job.generation == generation) {
		delete(b.quoteJobs, key)
	} else {
		ok = false
	}
	b.quoteMu.Unlock()
	if ok {
		job.cancel()
	}
}

func (b *Bot) markAnalysisWork(task quoteTask, startedAt time.Time) {
	b.quoteMu.Lock()
	defer b.quoteMu.Unlock()
	job, ok := b.quoteJobs[task.page.key]
	if !ok || job.generation != task.page.result.Generation {
		return
	}
	job.startedAt = startedAt
	if startedAt.IsZero() {
		job.kind = ""
	}
	b.quoteJobs[task.page.key] = job
}

func (b *Bot) enqueueQuote(task quoteTask) (accepted bool) {
	defer func() {
		if task.heavy() && !accepted {
			metrics.Add(task.ctx, metrics.JobsQueued, -1)
			metrics.Inc(task.ctx, metrics.JobRejected)
		}
	}()
	if task.heavy() {
		metrics.Add(task.ctx, metrics.JobsQueued, 1)
	}
	queue := b.quotes
	if task.heavy() && b.analysis != nil {
		queue = b.analysis
	}
	select {
	case queue <- task:
		return true
	default:
	}
	var live []quoteTask
	reclaimed := false
	for drain := true; drain; {
		select {
		case queued := <-queue:
			if queued.ctx != nil && queued.ctx.Err() != nil {
				reclaimed = true
				if queued.heavy() {
					metrics.Add(queued.ctx, metrics.JobsQueued, -1)
					metrics.Inc(queued.ctx, metrics.JobCancelled)
				}
				continue
			}
			live = append(live, queued)
		default:
			drain = false
		}
	}
	for _, queued := range live {
		// Telegram's update loop is the only producer and has just
		// reclaimed these slots. Workers can only free more slots.
		queue <- queued
	}
	if !reclaimed && len(live) >= cap(queue) {
		return false
	}
	select {
	case queue <- task:
		return true
	default:
		return false
	}
}

type quoteTask struct {
	ctx    context.Context
	page   interaction
	update int64
	notice string
}

func (task quoteTask) heavy() bool {
	return task.page.analysisKind != "" && task.page.analysisKind != "depth"
}

func (b *Bot) startQuoteWorkers(ctx context.Context) (chan quoteTask, func()) {
	ctx, cancel := context.WithCancel(ctx)
	b.quotes = make(chan quoteTask, 8)
	b.analysis = make(chan quoteTask, 4)
	b.quoteMu.Lock()
	b.quoteJobs = make(map[storage.BotKey]runningQuote)
	b.quoteMu.Unlock()
	results := make(chan quoteTask, 4)
	var workers sync.WaitGroup
	for _, queue := range []chan quoteTask{b.quotes, b.quotes, b.quotes, b.analysis} {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case task := <-queue:
					b.runQuoteTask(ctx, task, results)
				}
			}
		})
	}
	return results, func() {
		cancel()
		b.quoteMu.Lock()
		jobs := make([]runningQuote, 0, len(b.quoteJobs))
		for key, job := range b.quoteJobs {
			jobs = append(jobs, job)
			delete(b.quoteJobs, key)
		}
		b.quoteMu.Unlock()
		for _, job := range jobs {
			job.cancel()
		}
		workers.Wait()
		for len(b.analysis) > 0 {
			task := <-b.analysis
			metrics.Add(task.ctx, metrics.JobsQueued, -1)
			metrics.Inc(task.ctx, metrics.JobCancelled)
		}
		b.quotes = nil
		b.analysis = nil
		b.quoteMu.Lock()
		b.quoteJobs = nil
		b.quoteMu.Unlock()
	}
}

func (b *Bot) runQuoteTask(ctx context.Context, task quoteTask, results chan<- quoteTask) {
	resultReady := false
	defer func() {
		if r := recover(); r != nil {
			metrics.Inc(task.ctx, metrics.JobPanics)
			b.Log.Error("quote_worker_panic", "panic_type", fmt.Sprintf("%T", r))
			task.notice = task.page.tr("处理请求时发生异常，请稍后重试。", "An error occurred while processing the request. Please try again.")
			select {
			case results <- task:
			case <-ctx.Done():
			}
		}
	}()
	if task.heavy() {
		b.markAnalysisWork(task, time.Now())
		defer b.markAnalysisWork(task, time.Time{})
		metrics.Add(task.ctx, metrics.JobsQueued, -1)
		metrics.Add(task.ctx, metrics.JobsRunning, 1)
		defer metrics.Add(task.ctx, metrics.JobsRunning, -1)
		defer metrics.Time(task.ctx, metrics.AnalyticsJob)()
		defer func() {
			if !resultReady && task.ctx.Err() == context.Canceled {
				metrics.Inc(task.ctx, metrics.JobCancelled)
			}
		}()
	}
	if task.ctx.Err() != nil {
		b.cancelQuote(task.page.key, task.page.result.Generation)
		return
	}
	current, err := b.Store.CurrentAnalysis(task.ctx, task.page.key, task.page.result.Generation, time.Now())
	if err != nil {
		if task.ctx.Err() == nil {
			b.Log.Warn("quote_current_check_failed", "error", err)
			task.notice = task.page.tr("读取状态失败，请稍后重试。", "Failed to read state. Please try again.")
			select {
			case results <- task:
			case <-ctx.Done():
			}
		} else {
			b.cancelQuote(task.page.key, task.page.result.Generation)
		}
		return
	}
	if !current {
		b.cancelQuote(task.page.key, task.page.result.Generation)
		return
	}
	if task.page.analysisKind != "" {
		task.page.loadAnalysis(task.ctx)
		if len(task.page.analysisMedia) > 0 && task.ctx.Err() == nil {
			current, err := b.Store.CurrentAnalysis(task.ctx, task.page.key, task.page.result.Generation, time.Now())
			switch {
			case err != nil && task.ctx.Err() == nil:
				b.Log.Warn("analysis_attachment_current_check_failed", "error", err)
				task.notice = task.page.tr("读取状态失败，附件未发送。", "Failed to read state; attachment was not sent.")
			case current:
				task.page.sendAnalysisMedia(task.ctx)
			}
		}
	} else if task.page.orderRequested {
		task.page.loadOrders(task.ctx)
	} else {
		task.page.loadItemQuote(task.ctx, task.page.quoteFresh)
	}
	resultReady = task.ctx.Err() == nil
	select {
	case results <- task:
	case <-ctx.Done():
	}
}

func (b *Bot) finishQuote(ctx context.Context, task quoteTask, notice string) error {
	i := &task.page
	defer b.cancelQuote(i.key, i.result.Generation)
	current, err := b.Store.CurrentAnalysis(ctx, i.key, i.result.Generation, time.Now())
	if err != nil || !current {
		return err
	}
	i.result.Callback = ""
	i.result.NewMessage = false
	oldToken, oldActions := i.session.Token, i.session.Actions
	if i.analysisKind != "" {
		err = i.renderAnalysis(ctx, notice)
	} else if i.orderRequested {
		err = i.renderOrders(ctx, notice)
	} else {
		err = i.itemPage(ctx, notice)
	}
	if err != nil {
		return err
	}
	if oldToken != "" && slices.Equal(oldActions, i.session.Actions) {
		for _, row := range i.result.Keys {
			for n := range row {
				row[n].Data = strings.Replace(row[n].Data, i.session.Token, oldToken, 1)
			}
		}
		i.session.Token, i.session.LastKeys = oldToken, i.result.Keys
	}
	body, response, err := i.marshal()
	if err != nil {
		return err
	}
	return b.Store.FinishQuote(ctx, i.key, i.result.Generation, task.update, body, response, time.Now())
}

type pollResult struct {
	updates []telegram.Update
	err     error
}

func (b *Bot) pollUpdates(ctx context.Context, offset int64, quotes <-chan quoteTask) ([]telegram.Update, error) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan pollResult, 1)
	defer cancel()
	go func() {
		updates, err := b.Poll.GetUpdates(ctx, offset, b.Config.Telegram.PollTimeout.Duration)
		done <- pollResult{updates: updates, err: err}
	}()
	for {
		select {
		case result := <-done:
			return result.updates, result.err
		case task := <-quotes:
			err := b.finishQuote(ctx, task, task.notice)
			if err == nil {
				err = b.deliver(ctx)
			}
			if err != nil {
				cancel()
				<-done
				return nil, err
			}
		case <-ctx.Done():
			<-done
			return nil, ctx.Err()
		}
	}
}
