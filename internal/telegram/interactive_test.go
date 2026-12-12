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

func TestTelegramAuditRegressions(t *testing.T) {
	noColon := New(testhttp.URL+"/", "secret-token-without-colon", "1", testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botsecret-token-without-colon/getMe":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"is_bot":false}}`)
		case "/botsecret-token-without-colon/answerCallbackQuery":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: text is too long"}`)
		case "/botsecret-token-without-colon/editMessageText":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: MESSAGE_ID_INVALID"}`)
		}
	}))
	if id := noColon.BotID(); id != "" {
		t.Fatalf("BotID leaked raw token without colon: %q", id)
	}
	key := noColon.LockKey()
	if len(key) != 32 || strings.Contains(key, "secret") {
		t.Fatalf("unexpected LockKey: %q", key)
	}
	if err := noColon.Answer(t.Context(), "cb", "ok"); errors.Is(err, ErrCallbackExpired) || err == nil {
		t.Fatalf("non-expiry 400 misclassified as ErrCallbackExpired: %v", err)
	}
	if noColon.Availability() != "unavailable" {
		t.Fatalf("non-expiry 400 did not mark unavailable: %s", noColon.Availability())
	}
	if err := noColon.EditText(t.Context(), 1, 2, "hi", nil); !errors.Is(err, ErrEditUnavailable) {
		t.Fatalf("MESSAGE_ID_INVALID not mapped to ErrEditUnavailable: %v", err)
	}
	if err := noColon.GetMe(t.Context()); err == nil || noColon.Availability() != "unavailable" {
		t.Fatalf("non-bot getMe failed to set unavailable: err=%v avail=%s", err, noColon.Availability())
	}
}

func TestTelegramHTMLFallbackAndFitHTML(t *testing.T) {
	var modes []string
	var fallbackTexts []string
	c := New(testhttp.URL, "1:secret", "42", testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot1:secret/sendMessage", "/bot1:secret/editMessageText":
			var body struct {
				ParseMode string `json:"parse_mode"`
				Text      string `json:"text"`
				Markup    struct {
					Inline Keyboard `json:"inline_keyboard"`
				} `json:"reply_markup"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			modes = append(modes, body.ParseMode)
			if body.ParseMode == "HTML" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: Unsupported start tag \"seller\""}`)
				return
			}
			fallbackTexts = append(fallbackTexts, body.Text)
			if body.Text == "详情\n<Seller>" {
				keys := body.Markup.Inline
				if len(keys) != 1 || len(keys[0]) != 1 || keys[0][0].Style != Primary ||
					keys[0][0].Copy == nil || keys[0][0].Copy.Text != "/w <Seller> hi" || keys[0][0].Data != "" {
					t.Errorf("copy button changed during retry: %+v", keys)
				}
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":7}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	if id, err := c.Send(t.Context(), "legacy <Seller>"); err != nil || id != 7 || c.Availability() != "ok" {
		t.Fatalf("HTML fallback Send failed: id=%d err=%v avail=%s", id, err, c.Availability())
	}
	if err := c.EditText(t.Context(), 42, 7, "<b>legacy</b> <Seller>", nil); err != nil {
		t.Fatalf("HTML fallback EditText failed: %v", err)
	}
	card := ExpandableQuote("<b>详情</b>\n<code>&lt;Seller&gt;</code>")
	keys := Keyboard{{{Text: "复制", Style: Primary, Copy: &CopyText{Text: "/w <Seller> hi"}}}}
	if id, err := c.SendKeyboard(t.Context(), 42, card, keys); err != nil || id != 7 {
		t.Fatalf("expandable card fallback Send failed: id=%d err=%v", id, err)
	}
	if err := c.EditText(t.Context(), 42, 7, card, keys); err != nil {
		t.Fatalf("expandable card fallback EditText failed: %v", err)
	}
	if strings.Join(modes, ",") != "HTML,,HTML,,HTML,,HTML," {
		t.Fatalf("unexpected parse_mode retry sequence: %v", modes)
	}
	if got := strings.Join(fallbackTexts, "|"); got != "legacy <Seller>|legacy <Seller>|详情\n<Seller>|详情\n<Seller>" {
		t.Fatalf("unexpected plain-text retries: %q", got)
	}

	exact := "<b>&amp;&#x1F525;</b>"
	if got := FitHTML(exact, 3, "…"); got != exact || StripHTML(got) != "&🔥" {
		t.Fatal(got)
	}
	if got := FitHTML(exact+"!", 2, "…"); got != "<b>&amp;</b>…" {
		t.Fatal(got)
	}
	// FitHTML preserves tags, entities, UTF-16 limit, and auto-closes open tags.
	src := "<b>标题</b>\n" + ExpandableQuote("🔥 &lt;Seller&gt; "+strings.Repeat("价", 60))
	fitted := FitHTML(src, 64, "…")
	if UTF16Len(StripHTML(fitted)) != 64 {
		t.Fatalf("FitHTML exceeded limit: utf16=%d text=%q", UTF16Len(StripHTML(fitted)), fitted)
	}
	if !strings.HasSuffix(fitted, "</blockquote>…") || !strings.Contains(fitted, "&lt;Seller&gt;") {
		t.Fatalf("FitHTML broke tag or entity balance: %q", fitted)
	}
	if Escape("<Seller> & I'd") != "&lt;Seller&gt; &amp; I'd" {
		t.Fatalf("unexpected Escape output: %q", Escape("<Seller> & I'd"))
	}
	if StripHTML("<code>/w &lt;Seller&gt; Hi!</code>") != "/w <Seller> Hi!" {
		t.Fatalf("unexpected StripHTML output: %q", StripHTML("<code>/w &lt;Seller&gt; Hi!</code>"))
	}
}
