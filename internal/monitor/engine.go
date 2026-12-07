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
		if err := e.Store.StartRule(ctx, r, started); err != nil {
			if errors.Is(err, storage.ErrRuleChanged) {
				continue
			}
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
	sample, err := e.Market.Snapshot(ctx, q)
	orders, version, collected := sample.Orders, sample.Version, sample.At
	if err != nil {
		return errors.Join(runErr, e.finishBatch(ctx, valid, err))
	}
	lowItem := item
	for _, r := range valid {
		if r.WatchMode() == domain.NewLow {
			if _, found := r.LowestSell(orders); found {
				lowItem = e.lowNames(ctx, q, item)
				break
			}
		}
	}
	for _, r := range valid {
		noticeItem := item
		if r.WatchMode() == domain.NewLow {
			noticeItem = lowItem
		}
		result, err := e.Store.Observe(ctx, r, noticeItem, version, orders, collected, e.Destination, e.DryRun)
		if err == nil {
			e.Log.Info("listing_snapshot", "rule", r.ID, "slug", r.Slug, "source", r.Source,
				"platform", r.Platform, "crossplay", r.Crossplay, "api_version", version,
				"lowest_ask", result.Quote.Sell.Min, "highest_bid", result.Quote.Buy.Max,
				"listings", result.Quote, "new_orders", result.NewOrders,
				"price_changes", result.PriceChanges, "threshold_entries", result.ThresholdEntries, "new_low", result.NewLow, "queued", result.Queued)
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
	if errors.Is(cause, storage.ErrRuleChanged) {
		return nil
	}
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
	if err := e.Store.FinishRule(saveCtx, r, outcome, detail, time.Now()); err != nil {
		e.Log.Error("record task finish", "rule", r.ID, "error", err)
		cause = errors.Join(cause, err)
	}
	if cause != nil {
		return fmt.Errorf("rule %s: %w", r.ID, cause)
	}
	return nil
}

func (e *Engine) lowNames(ctx context.Context, q domain.Query, item domain.Item) domain.Item {
	catalog, err := e.Store.CatalogItem(ctx, q.Slug)
	if err == nil && catalog.ID != "" {
		if name := catalog.Languages["en"].Name; name != "" {
			item.EnglishName = name
		}
		if name := catalog.Languages["zh-hans"].Name; name != "" {
			item.ChineseName = name
		}
	}
	for _, entry := range []struct {
		lang string
		name *string
	}{{"en", &item.EnglishName}, {"zh-hans", &item.ChineseName}} {
		if *entry.name != "" {
			continue
		}
		if q.Language == entry.lang {
			*entry.name = item.Name
			continue
		}
		localized := q
		localized.Language = entry.lang
		lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
		alternate, err := e.item(lookup, localized)
		cancel()
		if err == nil {
			*entry.name = alternate.Name
		} else {
			_ = e.finishBatch(ctx, nil, err)
		}
	}
	return item
}
