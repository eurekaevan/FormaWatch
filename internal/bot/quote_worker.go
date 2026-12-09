package bot

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"formawatch/internal/telegram"
)

type quoteTask struct {
	page   interaction
	update int64
}

func (b *Bot) startQuoteWorkers(ctx context.Context) (chan quoteTask, func()) {
	ctx, cancel := context.WithCancel(ctx)
	b.quotes = make(chan quoteTask, 8)
	results := make(chan quoteTask, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case task := <-b.quotes:
					nav, err := b.Store.Navigation(ctx, task.page.key)
					if err != nil || nav.Generation != task.page.result.Generation {
						continue
					}
					if task.page.analysisKind != "" {
						task.page.loadAnalysis(ctx)
					} else if task.page.orderRequested {
						task.page.loadOrders(ctx)
					} else {
						task.page.loadItemQuote(ctx, task.page.quoteFresh)
					}
					select {
					case results <- task:
					case <-ctx.Done():
						return
					}
				}
			}
		})
	}
	return results, func() { cancel(); workers.Wait(); b.quotes = nil }
}

func (b *Bot) finishQuote(ctx context.Context, task quoteTask, notice string) error {
	i := &task.page
	nav, err := b.Store.Navigation(ctx, i.key)
	if err != nil || nav.Generation != i.result.Generation {
		return err
	}
	i.result.Callback = ""
	oldToken, oldActions := i.session.Token, i.session.Actions
	if i.analysisKind != "" {
		if notice == "" {
			if len(i.analysisMedia) > 0 {
				i.result.NewMessage = true
			}
			i.sendAnalysisMedia(ctx)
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
			err := b.finishQuote(ctx, task, "")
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
