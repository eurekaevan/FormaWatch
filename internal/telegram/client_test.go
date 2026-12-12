package telegram

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"formawatch/internal/httpx"
	"formawatch/internal/testhttp"
)

func TestSend(t *testing.T) {
	httpClient := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/bot123:fake/sendMessage" {
			t.Error("unexpected request")
		}
		var body struct {
			Chat string `json:"chat_id"`
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Chat != "-10042" || body.Text != "15 p" {
			t.Error("incorrect message payload")
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":42}}`)
	})
	client := New(testhttp.URL, "123:fake", "-10042", httpClient)
	if id, err := client.Send(t.Context(), "15 p"); err != nil || id != 42 {
		t.Fatalf("id=%d err=%v", id, err)
	}
}

func TestRateLimitAndRedaction(t *testing.T) {
	httpClient := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"123:fake","parameters":{"retry_after":3}}`)
	})
	client := New(testhttp.URL, "123:fake", "42", httpClient)
	_, err := client.Send(t.Context(), "hello")
	var failure *httpx.Error
	if !errors.As(err, &failure) || failure.Kind != httpx.Throttled || failure.RetryAfter != 3*time.Second {
		t.Fatalf("incorrect 429 handling: %v", err)
	}
	client = New(testhttp.URL, "123:fake", "42", &http.Client{Transport: testhttp.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("network error for %s", r.URL)
	})})
	_, err = client.Send(t.Context(), "hello")
	if !errors.As(err, &failure) || failure.Kind != httpx.Network || strings.Contains(err.Error(), "123:fake") {
		t.Fatalf("incorrect network error: %v", err)
	}
}

func TestGetChatRequiresConfiguredDestination(t *testing.T) {
	client := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":-42}}`)
	})
	if err := New(testhttp.URL, "123:fake", "-42", client).GetChat(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := New(testhttp.URL, "123:fake", "42", client).GetChat(t.Context()); err == nil {
		t.Fatal("accepted another chat")
	}
}
