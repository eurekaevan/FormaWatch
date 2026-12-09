package telegram

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"formawatch/internal/httpx"
	"formawatch/internal/testhttp"
)

func TestTelegramInteractiveTransportConflictAndRetryAfter(t *testing.T) {
	requests := 0
	h := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch r.URL.Path {
		case "/bot1:secret/getUpdates":
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":409,"description":"sensitive placeholder"}`)
		case "/bot1:secret/editMessageText":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: message is not modified"}`)
		case "/bot1:secret/editMessageReplyMarkup":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot1:secret/answerCallbackQuery":
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":8}}`)
		default:
			t.Errorf("unexpected method")
		}
	})
	c := New(testhttp.URL, "1:secret", "1", h)
	_, err := c.GetUpdates(t.Context(), 0, 30*time.Second)
	var failure *httpx.Error
	if !errors.As(err, &failure) || failure.Status != 409 || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
	if err := c.EditText(t.Context(), 1, 2, "same", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.EditMarkup(t.Context(), 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	err = c.Answer(t.Context(), "callback", "")
	if !errors.As(err, &failure) || failure.RetryAfter != 8*time.Second {
		t.Fatal(err)
	}
	_, err = c.Send(t.Context(), "reply")
	if !errors.As(err, &failure) || failure.Kind != httpx.Throttled || requests != 4 {
		t.Fatalf("gate requests=%d err=%v", requests, err)
	}
}

func TestCallbackExpiredDoesNotDegradeAvailabilityAndRetryAfterCapped(t *testing.T) {
	h := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot1:secret/getMe":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"is_bot":true}}`)
		case "/bot1:secret/answerCallbackQuery":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: query is too old"}`)
		case "/bot1:secret/sendMessage":
			w.Header().Set("Retry-After", "999999999999")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":999999999}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	c := New(testhttp.URL, "1:secret", "1", h)
	if err := c.GetMe(t.Context()); err != nil || c.Availability() != "ok" {
		t.Fatalf("getMe err=%v avail=%s", err, c.Availability())
	}
	if err := c.Answer(t.Context(), "stale", "ok"); !errors.Is(err, ErrCallbackExpired) || c.Availability() != "ok" {
		t.Fatalf("expired callback degraded availability: err=%v avail=%s", err, c.Availability())
	}
	_, err := c.Send(t.Context(), "hi")
	var failure *httpx.Error
	if !errors.As(err, &failure) || failure.Kind != httpx.Throttled || failure.RetryAfter > time.Hour {
		t.Fatalf("retry_after was not capped: %v", err)
	}
}
