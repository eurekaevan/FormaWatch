package bot

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

type runningQuote struct {
	generation string
	cancel     context.CancelFunc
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

func (b *Bot) enqueueQuote(task quoteTask) bool {
	select {
	case b.quotes <- task:
		return true
	default:
	}
	var live []quoteTask
	reclaimed := false
	for drain := true; drain; {
		select {
		case queued := <-b.quotes:
			if queued.ctx != nil && queued.ctx.Err() != nil {
				reclaimed = true
				continue
			}
			live = append(live, queued)
		default:
			drain = false
		}
	}
	for _, queued := range live {
		select {
		case b.quotes <- queued:
		default:
		}
	}
	if !reclaimed {
		return false
	}
	select {
	case b.quotes <- task:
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

func (b *Bot) startQuoteWorkers(ctx context.Context) (chan quoteTask, func()) {
	ctx, cancel := context.WithCancel(ctx)
	b.quotes = make(chan quoteTask, 8)
	b.quoteMu.Lock()
	b.quoteJobs = make(map[storage.BotKey]runningQuote)
	b.quoteMu.Unlock()
	results := make(chan quoteTask, 4)
	var workers sync.WaitGroup
	for range 3 {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case task := <-b.quotes:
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
		b.quotes = nil
		b.quoteMu.Lock()
		b.quoteJobs = nil
		b.quoteMu.Unlock()
	}
}

func (b *Bot) runQuoteTask(ctx context.Context, task quoteTask, results chan<- quoteTask) {
	defer func() {
		if r := recover(); r != nil {
			b.Log.Error("quote_worker_panic", "panic", r)
			task.notice = "处理请求时发生异常，请稍后重试。"
			select {
			case results <- task:
			case <-ctx.Done():
			}
		}
	}()
	if task.ctx.Err() != nil {
		b.cancelQuote(task.page.key, task.page.result.Generation)
		return
	}
	current, err := b.Store.CurrentAnalysis(task.ctx, task.page.key, task.page.result.Generation, time.Now())
	if err != nil {
		if task.ctx.Err() == nil {
			b.Log.Warn("quote_current_check_failed", "error", err)
			task.notice = "读取状态失败，请稍后重试。"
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
	} else if task.page.orderRequested {
		task.page.loadOrders(task.ctx)
	} else {
		task.page.loadItemQuote(task.ctx, task.page.quoteFresh)
	}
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
		if notice == "" && i.sendAnalysisMedia(ctx) {
			i.result.NewMessage = true
		}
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
