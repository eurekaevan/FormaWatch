package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"formawatch/internal/bot"
	"formawatch/internal/httpx"
	"formawatch/internal/market"
	"formawatch/internal/metrics"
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
	var deferredUntil time.Time
	claimBlocked := false
	for ctx.Err() == nil {
		n, next, err := store.Claim(ctx, destination, time.Now())
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !once && storage.SQLiteLockError(err) {
				if !claimBlocked {
					s.Log.Warn("notification_claim_waiting", "error_class", "sqlite_lock", "error", err)
				}
				claimBlocked = true
				if err := httpx.Wait(ctx, time.Second); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("claim notification: %w", err)
		}
		if claimBlocked {
			s.Log.Info("notification_claim_recovered")
			claimBlocked = false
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
				if !deferredUntil.IsZero() && !next.Before(deferredUntil) {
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
		if ctx.Err() != nil {
			if requeueErr := s.saveCompletion(ctx, store, n, destination, "queued", 0, "shutdown before send", time.Now(), time.Time{}, time.Now()); requeueErr != nil {
				s.Log.Warn("notification_requeue_failed", "notification", n.ID, "error", requeueErr)
			}
			return ctx.Err()
		}
		valid, err := s.checkCurrentNotification(ctx, store, n)
		if err != nil {
			if ctx.Err() != nil {
				if requeueErr := s.saveCompletion(ctx, store, n, destination, "queued", 0, "shutdown before send", time.Now(), time.Time{}, time.Now()); requeueErr != nil {
					s.Log.Warn("notification_requeue_failed", "notification", n.ID, "error", requeueErr)
				}
				return ctx.Err()
			}
			retryAt := time.Now().Add(time.Second)
			if n.Digest {
				retryAt = time.Now().Add(time.Minute)
			}
			_ = s.saveCompletion(ctx, store, n, destination, "queued", 0, err.Error(), retryAt, time.Time{}, time.Now())
			if !n.Digest {
				return err
			}
			s.Log.Warn("digest_check_failed", "notification", n.ID, "error", err)
			continue
		}
		if !valid || n.Digest && !controller.DigestAllowed(n.Recipient) {
			if err := s.saveCompletion(ctx, store, n, destination, "cancelled", 0, "rule revision superseded", time.Time{}, time.Time{}, time.Now()); err != nil {
				if !n.Digest {
					return err
				}
				s.Log.Warn("digest_cancel_state_failed", "error", err)
			}
			continue
		}
		if ctx.Err() != nil {
			if requeueErr := s.saveCompletion(ctx, store, n, destination, "queued", 0, "shutdown before send", time.Now(), time.Time{}, time.Now()); requeueErr != nil {
				s.Log.Warn("notification_requeue_failed", "notification", n.ID, "error", requeueErr)
			}
			return ctx.Err()
		}
		var keys telegram.Keyboard
		text := n.Text
		if controller != nil && !n.Digest {
			text = controller.NotificationText(ctx, sender.RecipientID(), text)
			keys = controller.NotificationKeys(ctx, sender.RecipientID(), n, text)
		}
		var messageID int64
		if !n.QueuedAt.IsZero() {
			metrics.Observe(ctx, metrics.NotifyQueue, time.Since(n.QueuedAt))
		}
		metrics.Inc(ctx, metrics.NotifyAttempts)
		if n.Attempts > 1 {
			metrics.Inc(ctx, metrics.NotifyRetries)
		}
		sendDone := metrics.Time(ctx, metrics.NotifySend)
		if n.Digest {
			messageID, err = sender.SendKeyboard(ctx, n.Recipient, text, controller.NotificationKeys(ctx, n.Recipient, n, text))
		} else if len(keys) > 0 {
			messageID, err = sender.SendKeyboard(ctx, sender.RecipientID(), text, keys)
		} else {
			messageID, err = sender.Send(ctx, text)
		}
		sendDone()
		if err == nil {
			metrics.Inc(ctx, metrics.NotifySuccess)
		} else {
			metrics.Inc(ctx, metrics.NotifyFailure)
		}
		final, retryAt, saveErr := s.completeDelivery(ctx, store, n, destination, messageID, err)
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
		} else if once && err != nil && (n.NewLow || n.PriceEvent) && n.Attempts > s.Config.HTTP.MaxRetries {
			deliveryErr = errors.Join(deliveryErr, fmt.Errorf("deferred Telegram notification %d after %d attempts: %w", n.ID, n.Attempts, err))
			if !retryAt.IsZero() {
				truncated := retryAt.Truncate(time.Millisecond)
				if deferredUntil.IsZero() || truncated.Before(deferredUntil) {
					deferredUntil = truncated
				}
			}
		}
		if err := httpx.Wait(ctx, max(time.Second-time.Since(started), 0)); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s Service) checkCurrentNotification(ctx context.Context, store *storage.Store, n storage.Notification) (bool, error) {
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	reportedLock := false
	for {
		valid, err := store.CurrentNotification(checkCtx, n)
		if err == nil {
			return valid, nil
		}
		if !storage.SQLiteLockError(err) || checkCtx.Err() != nil {
			return false, err
		}
		if !reportedLock {
			s.Log.Warn("notification_check_waiting", "notification", n.ID, "error_class", "sqlite_lock", "error", err)
			reportedLock = true
		}
		if err := httpx.Wait(checkCtx, 250*time.Millisecond); err != nil {
			return false, err
		}
	}
}

func (s Service) saveCompletion(ctx context.Context, store *storage.Store, n storage.Notification, destination, state string, messageID int64, detail string, next, block, now time.Time) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	reportedLock := false
	for {
		err := store.Complete(saveCtx, n, destination, state, messageID, detail, next, block, now)
		if err == nil {
			return nil
		}
		if !storage.SQLiteLockError(err) || saveCtx.Err() != nil {
			return fmt.Errorf("complete notification %d: %w", n.ID, err)
		}
		if !reportedLock {
			s.Log.Warn("notification_completion_waiting", "notification", n.ID, "error_class", "sqlite_lock", "error", err)
			reportedLock = true
		}
		if err := httpx.Wait(saveCtx, 250*time.Millisecond); err != nil {
			return fmt.Errorf("complete notification %d: %w", n.ID, err)
		}
	}
}

func (s Service) completeDelivery(ctx context.Context, store *storage.Store, n storage.Notification, destination string, messageID int64, err error) (bool, time.Time, error) {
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
	// The Telegram request has already returned. Retry only the local
	// completion, allowing more than one SQLite busy timeout within the
	// shutdown budget. Sending the request again could duplicate a notice.
	if err := s.saveCompletion(ctx, store, n, destination, state, messageID, detail, next, block, now); err != nil {
		return true, next, err
	}
	return state == "failed" || state == "uncertain", next, nil
}
