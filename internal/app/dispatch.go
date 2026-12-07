package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"formawatch/internal/httpx"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

func (s Service) dispatch(ctx context.Context, store *storage.Store, sender *telegram.Client, destination string, once bool) error {
	// One delivery per second at most, including retries and health alerts.
	var deliveryErr error
	for ctx.Err() == nil {
		n, next, err := store.Claim(ctx, destination, time.Now())
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("claim notification: %w", err)
		}
		if n.ID == 0 {
			delay := time.Second
			if once {
				if next.IsZero() {
					return deliveryErr
				}
				delay = max(time.Until(next), 0)
				if delay > s.Config.HTTP.RetryMax.Duration {
					return errors.Join(deliveryErr, fmt.Errorf("deferred Telegram notification until %s", next.UTC().Format(time.RFC3339)))
				}
			}
			if err := httpx.Wait(ctx, delay); err != nil {
				return err
			}
			continue
		}
		started := time.Now()
		messageID, err := sender.Send(ctx, n.Text)
		final, saveErr := s.completeDelivery(ctx, store, n, destination, messageID, err)
		if saveErr != nil {
			return saveErr
		}
		if once && final {
			deliveryErr = errors.Join(deliveryErr, fmt.Errorf("deliver Telegram notification %d: %w", n.ID, err))
		}
		if err := httpx.Wait(ctx, max(time.Second-time.Since(started), 0)); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s Service) completeDelivery(ctx context.Context, store *storage.Store, n storage.Notification, destination string, messageID int64, err error) (bool, error) {
	now := time.Now()
	state, detail := "sent", ""
	var next, block time.Time
	if err != nil {
		state, detail = "failed", err.Error()
		var failure *httpx.Error
		switch {
		case ctx.Err() != nil:
			state = "uncertain"
		case errors.As(err, &failure) && failure.Retryable():
			next = now.Add(max(httpx.Delay(s.Config.HTTP, n.Attempts-1), failure.RetryAfter))
			if failure.Kind == httpx.Throttled {
				block = next
			}
			if n.Attempts <= s.Config.HTTP.MaxRetries {
				state = "queued"
			} else if failure.Kind != httpx.Throttled {
				state = "uncertain"
			}
		case errors.As(err, &failure) && failure.Kind == httpx.Protocol:
			state = "uncertain"
		}
		s.Log.Warn("telegram_delivery_error", "notification", n.ID, "state", state, "attempt", n.Attempts, "error", err)
	} else {
		s.Log.Info("telegram_delivered", "notification", n.ID, "attempt", n.Attempts)
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := store.Complete(saveCtx, n, destination, state, messageID, detail, next, block, now); err != nil {
		return true, fmt.Errorf("complete notification %d: %w", n.ID, err)
	}
	return state == "failed" || state == "uncertain", nil
}
