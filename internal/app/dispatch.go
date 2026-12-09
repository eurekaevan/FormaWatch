package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"formawatch/internal/bot"
	"formawatch/internal/httpx"
	"formawatch/internal/market"
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

func (s Service) dispatch(ctx context.Context, store *storage.Store, sender *telegram.Client, destination string, once bool) error {
	return s.dispatchWithBot(ctx, store, sender, destination, once, nil, nil)
}

func (s Service) dispatchWithBot(ctx context.Context, store *storage.Store, sender *telegram.Client, destination string, once bool, controller *bot.Bot, realtime *scheduler.Realtime) error {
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
		if n.ID == 0 && !once && controller != nil {
			n, err = store.ClaimDigest(ctx, sender.BotID(), destination, time.Now())
			if err != nil {
				n = storage.Notification{}
				if ctx.Err() == nil {
					s.Log.Warn("digest_claim_failed", "error", err)
				}
			}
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
		var keys telegram.Keyboard
		text := n.Text
		if controller != nil && !n.Digest {
			text = controller.NotificationText(ctx, sender.RecipientID(), text)
			keys = controller.NotificationKeys(ctx, sender.RecipientID(), n, text)
		}
		valid, err := store.CurrentNotification(ctx, n)
		if err != nil {
			return err
		}
		if !valid || n.Digest && !controller.DigestAllowed(n.Recipient) {
			if err := store.Complete(ctx, n, destination, "cancelled", 0, "rule revision superseded", time.Time{}, time.Time{}, time.Now()); err != nil {
				if !n.Digest {
					return err
				}
				s.Log.Warn("digest_cancel_state_failed", "error", err)
			}
			continue
		}
		var messageID int64
		if n.Digest {
			messageID, err = sender.SendKeyboard(ctx, n.Recipient, text, nil)
		} else if len(keys) > 0 {
			messageID, err = sender.SendKeyboard(ctx, sender.RecipientID(), text, keys)
		} else {
			messageID, err = sender.Send(ctx, text)
		}
		final, saveErr := s.completeDelivery(ctx, store, n, destination, messageID, err)
		if saveErr != nil {
			if !n.Digest {
				return saveErr
			}
			s.Log.Warn("digest_delivery_state_failed", "error", saveErr)
		}
		if err == nil && realtime != nil && (n.Source == market.Realtime || n.Source == market.Reconciliation) {
			realtime.Delivered(n.QueuedAt)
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
			next = now.Add(max(httpx.Delay(s.Config.HTTP, min(n.Attempts-1, 32)), failure.RetryAfter))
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
		if (n.NewLow || n.PriceEvent) && (ctx.Err() != nil || !errors.As(err, &failure) || failure.Retryable() || failure.Kind == httpx.Protocol) {
			// A price record survives an unavailable destination or an uncertain send.
			// Keep retrying durable events after the regular notification retry budget,
			// but stop on permanent 4xx rejections (e.g., invalid chat or blocked bot).
			state = "queued"
			if next.IsZero() {
				next = now.Add(time.Hour)
				if ctx.Err() != nil {
					next = now.Add(s.Config.HTTP.RetryBase.Duration)
				}
			} else if n.Attempts > s.Config.HTTP.MaxRetries {
				if minimum := now.Add(time.Minute); next.Before(minimum) {
					next = minimum
				}
			}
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
