package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/httpx"
	"formawatch/internal/market"
	"formawatch/internal/storage"
)

type Engine struct {
	Market      *market.Client
	Store       *storage.Store
	Log         *slog.Logger
	MetadataTTL time.Duration
	Destination string
	DryRun      bool
}

func (e *Engine) Check(ctx context.Context, rules []domain.Rule) error {
	q := rules[0].Query()
	started := time.Now()
	var runnable []domain.Rule
	var runErr error
	for _, r := range rules {
		if err := e.Store.Start(ctx, r.ID, started); err != nil {
			e.Log.Error("record task start", "rule", r.ID, "error", err)
			runErr = errors.Join(runErr, fmt.Errorf("%s: %w", r.ID, err))
			continue
		}
		runnable = append(runnable, r)
	}
	if len(runnable) == 0 {
		return runErr
	}
	item, err := e.item(ctx, q)
	if err != nil {
		return errors.Join(runErr, e.finishBatch(ctx, runnable, err))
	}
	var valid []domain.Rule
	for _, r := range runnable {
		if err := ValidateRank(item, r.Rank); err != nil {
			runErr = errors.Join(runErr, e.finish(ctx, r, err))
		} else {
			valid = append(valid, r)
		}
	}
	if len(valid) == 0 {
		return runErr
	}
	orders, version, err := e.Market.Orders(ctx, q)
	collected := time.Now()
	if err != nil {
		return errors.Join(runErr, e.finishBatch(ctx, valid, err))
	}
	for _, r := range valid {
		result, err := e.Store.Observe(ctx, r, item, version, orders, collected, e.Destination, e.DryRun)
		if err == nil {
			e.Log.Info("listing_snapshot", "rule", r.ID, "slug", r.Slug, "source", r.Source,
				"platform", r.Platform, "crossplay", r.Crossplay, "api_version", version,
				"lowest_ask", result.Quote.Sell.Min, "highest_bid", result.Quote.Buy.Max,
				"listings", result.Quote, "new_orders", result.NewOrders,
				"price_changes", result.PriceChanges, "threshold_entries", result.ThresholdEntries, "queued", result.Queued)
			for _, message := range result.Preview {
				e.Log.Info("dry_run_match", "rule", r.ID, "message", message)
			}
		}
		runErr = errors.Join(runErr, e.finish(ctx, r, err))
	}
	return runErr
}

func ValidateRank(item domain.Item, rank *int) error {
	if rank != nil && (item.MaxRank == nil || *rank > *item.MaxRank) {
		return fmt.Errorf("rank %d is unsupported for %s", *rank, item.Slug)
	}
	return nil
}

func (e *Engine) item(ctx context.Context, q domain.Query) (domain.Item, error) {
	cached, at, exists, err := e.Store.Item(ctx, q)
	if err != nil {
		return domain.Item{}, fmt.Errorf("read item cache: %w", err)
	}
	if exists && time.Since(at) < e.MetadataTTL {
		return cached, nil
	}
	item, err := e.Market.Item(ctx, q)
	if err != nil {
		var failure *httpx.Error
		if exists && errors.As(err, &failure) && (failure.Kind == httpx.Network || failure.Kind == httpx.Server) {
			e.Log.Warn("using stale item metadata", "slug", q.Slug, "error", err)
			return cached, nil
		}
		return domain.Item{}, err
	}
	if err := e.Store.SaveItem(ctx, item, q.Language, time.Now()); err != nil {
		return domain.Item{}, fmt.Errorf("save item cache: %w", err)
	}
	return item, nil
}

func (e *Engine) finishBatch(ctx context.Context, rules []domain.Rule, cause error) error {
	var failure *httpx.Error
	if errors.As(cause, &failure) && failure.Kind == httpx.Forbidden {
		now := time.Now()
		until := now.Add(failure.RetryAfter)
		e.Log.Error("market_access_forbidden", "probe_after", until)
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := e.Store.PauseMarket(saveCtx, until); err != nil {
			e.Log.Error("persist market pause", "error", err)
		}
		if err := e.Store.QueueMarketAlert(saveCtx, e.Destination, now, until); err != nil {
			e.Log.Error("queue market alert", "error", err)
		}
	}
	var combined error
	for _, r := range rules {
		combined = errors.Join(combined, e.finish(ctx, r, cause))
	}
	return combined
}

func (e *Engine) finish(ctx context.Context, r domain.Rule, cause error) error {
	outcome, detail := "ok", ""
	if cause != nil {
		outcome, detail = "error", cause.Error()
		var failure *httpx.Error
		switch {
		case ctx.Err() != nil:
			outcome = "interrupted"
		case errors.As(cause, &failure) && failure.Kind == httpx.Paused:
			outcome = "paused"
			e.Log.Debug("market gate active", "rule", r.ID, "retry_after", failure.RetryAfter.String())
		default:
			e.Log.Warn("market_check_failed", "rule", r.ID, "slug", r.Slug, "error", cause)
		}
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := e.Store.Finish(saveCtx, r.ID, outcome, detail, time.Now()); err != nil {
		e.Log.Error("record task finish", "rule", r.ID, "error", err)
		cause = errors.Join(cause, err)
	}
	if cause != nil {
		return fmt.Errorf("rule %s: %w", r.ID, cause)
	}
	return nil
}
