package httpx

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"formawatch/internal/config"
)

type Kind string

const (
	Network   Kind = "network"
	Forbidden Kind = "forbidden"
	Throttled Kind = "throttled"
	Server    Kind = "server"
	HTTP      Kind = "http"
	Protocol  Kind = "protocol"
	Business  Kind = "business"
	Paused    Kind = "paused"
)

type Error struct {
	Kind       Kind
	Status     int
	RetryAfter time.Duration
	Detail     string
	Cause      error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s (HTTP %d)", e.Kind, e.Status)
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s (%s)", e.Kind, e.Detail)
	}
	return string(e.Kind)
}

func (e *Error) Unwrap() error { return e.Cause }

func (e *Error) Retryable() bool {
	return e.Kind == Network || e.Kind == Server || e.Kind == Throttled
}

func NewClient(c config.HTTP) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: c.ConnectTimeout.Duration, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = c.ConnectTimeout.Duration
	t.MaxIdleConns, t.MaxIdleConnsPerHost, t.MaxConnsPerHost = 8, 4, 4
	return &http.Client{
		Transport: t, Timeout: c.RequestTimeout.Duration,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func Wait(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func Delay(c config.HTTP, attempt int) time.Duration {
	delay := max(c.RetryBase.Duration, 0)
	for range attempt {
		delay = min(delay*2, max(c.RetryMax.Duration, delay))
	}
	return delay/2 + time.Duration(rand.Int64N(int64(delay/2)+1))
}

const maxRetryAfter = time.Hour

func RetryAfter(h string, now time.Time) time.Duration {
	h = strings.TrimSpace(h)
	if seconds, err := strconv.ParseInt(h, 10, 64); err == nil {
		return Seconds(seconds)
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(h, "-") {
		return maxRetryAfter
	}
	if date, err := http.ParseTime(h); err == nil {
		return min(max(date.Sub(now), 0), maxRetryAfter)
	}
	return 0
}

func Seconds(seconds int64) time.Duration {
	const maxSeconds = int64(maxRetryAfter / time.Second)
	return time.Duration(min(max(seconds, 0), maxSeconds)) * time.Second
}

func StatusError(status int, retryAfter time.Duration) *Error {
	e := &Error{Kind: HTTP, Status: status}
	switch {
	case status == http.StatusForbidden:
		e.Kind = Forbidden
	case status == http.StatusTooManyRequests:
		e.Kind, e.RetryAfter = Throttled, retryAfter
	case status >= 500 && status <= 599:
		e.Kind, e.RetryAfter = Server, retryAfter
	}
	return e
}

// Do never returns request URLs or response bodies in errors. In particular,
// Telegram puts the bot credential in the URL path.
func Do(client *http.Client, req *http.Request, maxBytes int64) (int, time.Duration, []byte, error) {
	res, err := client.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return 0, 0, nil, req.Context().Err()
		}
		var ne net.Error
		var dns *net.DNSError
		var cert *tls.CertificateVerificationError
		switch {
		case errors.As(err, &dns):
			return 0, 0, nil, &Error{Kind: Network, Detail: "DNS"}
		case errors.As(err, &cert):
			return 0, 0, nil, &Error{Kind: Network, Detail: "TLS certificate"}
		case errors.As(err, &ne) && ne.Timeout():
			return 0, 0, nil, &Error{Kind: Network, Detail: "timeout", Cause: context.DeadlineExceeded}
		default:
			return 0, 0, nil, &Error{Kind: Network, Detail: "connection"}
		}
	}
	defer func() { _ = res.Body.Close() }()
	delay := RetryAfter(res.Header.Get("Retry-After"), time.Now())
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		maxBytes = min(maxBytes, 16384)
	}
	limit := maxBytes
	if limit < 1<<62 {
		limit++
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, limit))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if err != nil && req.Context().Err() != nil {
			return 0, 0, nil, req.Context().Err()
		}
		if err != nil || int64(len(body)) > maxBytes {
			body = nil
		}
		return res.StatusCode, delay, body, nil
	}
	if err != nil {
		if req.Context().Err() != nil {
			return 0, 0, nil, req.Context().Err()
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return 0, 0, nil, &Error{Kind: Network, Detail: "timeout", Cause: context.DeadlineExceeded}
		}
		return 0, 0, nil, &Error{Kind: Network}
	}
	if int64(len(body)) > maxBytes {
		return 0, 0, nil, &Error{Kind: Protocol}
	}
	return res.StatusCode, delay, body, nil
}

func JSON(data []byte, dest any) error {
	if err := json.Unmarshal(data, dest); err != nil {
		return &Error{Kind: Protocol}
	}
	return nil
}

func Null(data json.RawMessage) bool {
	return len(data) == 0 || bytes.Equal(bytes.TrimSpace(data), []byte("null"))
}
