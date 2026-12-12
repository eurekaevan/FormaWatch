package market

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/httpx"
	"formawatch/internal/metrics"
)

type Client struct {
	base, agent   string
	http          *http.Client
	settings      config.HTTP
	probeInterval time.Duration
	limiter       *rate.Limiter
	slot          chan struct{}
	snapshots     snapshots
	historyMu     sync.Mutex
	history       map[domain.Query]historyCache
	healthMu      sync.Mutex
	health        Health
	blockedUntil  atomic.Int64
	throttleMu    sync.Mutex
	throttleUntil time.Time
}

var errLimiterDeadline = errors.New("market limiter deadline exceeded")

func New(base, version string, h config.HTTP, m config.Market, client *http.Client) *Client {
	return &Client{
		base: base, agent: "FormaWatch/" + version, http: client, settings: h,
		probeInterval: m.ForbiddenProbeInterval.Duration,
		limiter:       rate.NewLimiter(rate.Limit(m.RequestsPerSecond), 1), slot: make(chan struct{}, 1),
	}
}

// RestorePause is called before the scheduler starts.
func (c *Client) RestorePause(until time.Time) {
	if until.IsZero() {
		c.blockedUntil.Store(0)
		return
	}
	c.blockedUntil.Store(until.UnixNano())
}

func (c *Client) forbiddenRemaining() time.Duration {
	until := c.blockedUntil.Load()
	if until <= 0 {
		return 0
	}
	return max(0, time.Until(time.Unix(0, until)))
}

func (c *Client) throttleRemaining() time.Duration {
	c.throttleMu.Lock()
	until := c.throttleUntil
	c.throttleMu.Unlock()
	if until.IsZero() {
		return 0
	}
	return max(0, time.Until(until))
}

func (c *Client) noteThrottle(wait time.Duration) {
	if wait <= 0 {
		return
	}
	until := time.Now().Add(wait)
	c.throttleMu.Lock()
	if until.After(c.throttleUntil) {
		c.throttleUntil = until
	}
	c.throttleMu.Unlock()
}

func (c *Client) PauseRemaining() time.Duration {
	return max(c.forbiddenRemaining(), c.throttleRemaining())
}

// LimiterSpacing returns the nominal spacing between rate-limited requests.
func (c *Client) LimiterSpacing() time.Duration {
	if c.limiter == nil {
		return 0
	}
	limit := float64(c.limiter.Limit())
	if limit <= 0 {
		return 0
	}
	return time.Duration(float64(time.Second) / limit)
}

type earlyRequest struct{}

func (c *Client) Item(ctx context.Context, q domain.Query) (domain.Item, error) {
	var data struct {
		ID        string `json:"id"`
		Slug      string `json:"slug"`
		MaxRank   *int   `json:"maxRank"`
		Languages map[string]struct {
			Name string `json:"name"`
		} `json:"i18n"`
	}
	err := c.get(ctx, "/v2/item/"+url.PathEscape(q.Slug), q, &data, func() error {
		if data.ID == "" || data.Slug != q.Slug || (data.MaxRank != nil && (*data.MaxRank < 0 || *data.MaxRank > 255)) {
			return &httpx.Error{Kind: httpx.Protocol}
		}
		return nil
	})
	if err != nil {
		return domain.Item{}, fmt.Errorf("item metadata: %w", err)
	}
	name := data.Languages[q.Language].Name
	if name == "" {
		name = data.Languages["en"].Name
	}
	if name == "" {
		name = data.Slug
	}
	return domain.Item{ID: data.ID, Slug: data.Slug, Name: name, MaxRank: data.MaxRank, EnglishName: data.Languages["en"].Name, ChineseName: data.Languages["zh-hans"].Name}, nil
}

func (c *Client) Orders(ctx context.Context, q domain.Query) ([]domain.Order, string, error) {
	path := "/v2/orders/item/" + url.PathEscape(q.Slug)
	var valid []domain.Order
	var version string
	var err error
	if q.Source == "top" {
		var data struct {
			Buy  []domain.Order `json:"buy"`
			Sell []domain.Order `json:"sell"`
		}
		path += "/top"
		if q.Rank >= 0 {
			path += "?rank=" + strconv.Itoa(q.Rank)
		}
		version, err = c.fetch(ctx, path, q, &data, func() error {
			if data.Buy == nil || data.Sell == nil {
				return &httpx.Error{Kind: httpx.Protocol}
			}
			for _, o := range data.Buy {
				if o.Side != "buy" {
					return &httpx.Error{Kind: httpx.Protocol}
				}
			}
			for _, o := range data.Sell {
				if o.Side != "sell" {
					return &httpx.Error{Kind: httpx.Protocol}
				}
			}
			var validateErr error
			valid, validateErr = filterOrders(append(data.Buy, data.Sell...))
			return validateErr
		})
	} else {
		var orders []domain.Order
		version, err = c.fetch(ctx, path, q, &orders, func() error {
			var validateErr error
			valid, validateErr = filterOrders(orders)
			return validateErr
		})
	}
	if err != nil {
		return nil, "", fmt.Errorf("orders: %w", err)
	}
	return valid, version, nil
}

func filterOrders(orders []domain.Order) ([]domain.Order, error) {
	seen := make(map[string]bool, len(orders))
	valid := make([]domain.Order, 0, len(orders))
	for _, o := range orders {
		if o.ID == "" || seen[o.ID] || (o.Side != "buy" && o.Side != "sell") ||
			(o.Rank != nil && *o.Rank < 0) || o.UpdatedAt.IsZero() || o.User.Name == "" || o.User.Status == "" {
			return nil, &httpx.Error{Kind: httpx.Protocol}
		}
		seen[o.ID] = true
		if o.Platinum < 1 || o.Platinum > 900000 || o.Quantity < 1 || o.Quantity > 9999 || o.PerTrade < 0 || o.PerTrade > o.Quantity {
			continue
		}
		valid = append(valid, o)
	}
	return valid, nil
}

func (c *Client) get(ctx context.Context, path string, q domain.Query, data any, validate func() error) error {
	_, err := c.fetch(ctx, path, q, data, validate)
	return err
}

func (c *Client) fetch(ctx context.Context, path string, q domain.Query, data any, validate func() error) (string, error) {
	for attempt := 0; ; attempt++ {
		version, err := c.once(ctx, path, q, data, validate, attempt)
		var failure *httpx.Error
		if ctx.Value(earlyRequest{}) != nil || ctx.Value(idleRequest{}) != nil || !errors.As(err, &failure) || !failure.Retryable() || attempt >= c.settings.MaxRetries ||
			failure.RetryAfter > c.settings.RetryMax.Duration {
			return version, err
		}
		if err := httpx.Wait(ctx, max(httpx.Delay(c.settings, attempt), failure.RetryAfter)); err != nil {
			return "", err
		}
	}
}

func (c *Client) once(ctx context.Context, path string, q domain.Query, data any, validate func() error, attempt int) (_ string, result error) {
	waitDone := metrics.Time(ctx, metrics.MarketWait)
	idle := ctx.Value(idleRequest{}) != nil
	legacy := strings.HasPrefix(path, "/v1/")
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if idle {
		select {
		case c.slot <- struct{}{}:
		default:
			return "", ErrIdleBudget
		}
	} else {
		select {
		case c.slot <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	defer func() { <-c.slot }()
	if remaining := c.forbiddenRemaining(); remaining > 0 {
		return "", &httpx.Error{Kind: httpx.Paused, RetryAfter: remaining}
	}
	if remaining := c.throttleRemaining(); remaining > 0 {
		if idle {
			return "", ErrIdleBudget
		}
		if ctx.Value(earlyRequest{}) != nil || remaining > c.settings.RetryMax.Duration {
			return "", &httpx.Error{Kind: httpx.Paused, RetryAfter: remaining}
		}
		if err := httpx.Wait(ctx, remaining); err != nil {
			return "", err
		}
		if remaining := c.forbiddenRemaining(); remaining > 0 {
			return "", &httpx.Error{Kind: httpx.Paused, RetryAfter: remaining}
		}
	}
	if idle {
		if !c.limiter.Allow() {
			return "", ErrIdleBudget
		}
	} else if err := c.limiter.Wait(ctx); err != nil {
		if ctx.Err() == nil {
			return "", fmt.Errorf("market limiter: %w: %w", errLimiterDeadline, err)
		}
		return "", fmt.Errorf("market limiter: %w", err)
	}
	waitDone()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return "", fmt.Errorf("build market request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Platform", q.Platform)
	req.Header.Set("Crossplay", strconv.FormatBool(q.Crossplay))
	req.Header.Set("Language", q.Language)
	req.Header.Set("User-Agent", c.agent)
	result = errSnapshotInterrupted
	defer func() {
		if result != nil {
			metrics.Inc(ctx, metrics.MarketFailure)
		} else {
			metrics.Inc(ctx, metrics.MarketSuccess)
		}
		if result != nil && ctx.Err() != nil {
			return
		}
		if !legacy {
			c.record(result)
		}
	}()
	metrics.Inc(ctx, metrics.MarketRequests)
	netDone := metrics.Time(ctx, metrics.MarketRequest)
	status, delay, body, err := httpx.Do(c.http, req, 16<<20)
	netDone()
	switch {
	case status == 403:
		metrics.Inc(ctx, metrics.Market403)
	case status == 429:
		metrics.Inc(ctx, metrics.Market429)
	case status >= 500 && status < 600:
		metrics.Inc(ctx, metrics.Market5xx)
	}
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		failure := httpx.StatusError(status, delay)
		switch failure.Kind {
		case httpx.Forbidden:
			// The legacy API can be forbidden independently of the v2 order routes.
			if !legacy {
				c.blockedUntil.Store(time.Now().Add(c.probeInterval).UnixNano())
				failure.RetryAfter = c.probeInterval
			}
		case httpx.Throttled:
			failure.RetryAfter = max(delay, httpx.Delay(c.settings, attempt))
			c.noteThrottle(failure.RetryAfter)
		}
		return "", failure
	}
	var envelope struct {
		Version string          `json:"apiVersion"`
		Data    json.RawMessage `json:"data"`
		Payload json.RawMessage `json:"payload"`
		Error   json.RawMessage `json:"error"`
	}
	if err := httpx.JSON(body, &envelope); err != nil {
		return "", err
	}
	if !httpx.Null(envelope.Error) {
		return "", &httpx.Error{Kind: httpx.Business}
	}
	if legacy {
		if httpx.Null(envelope.Payload) {
			return "", &httpx.Error{Kind: httpx.Protocol}
		}
		if err := httpx.JSON(envelope.Payload, data); err != nil {
			return "", err
		}
		if validate != nil {
			if err := validate(); err != nil {
				return "", err
			}
		}
		return "v1", nil
	}
	if len(envelope.Version) == 0 || len(envelope.Version) > 64 || httpx.Null(envelope.Data) {
		return "", &httpx.Error{Kind: httpx.Protocol}
	}
	if err := httpx.JSON(envelope.Data, data); err != nil {
		return "", err
	}
	if validate != nil {
		if err := validate(); err != nil {
			return "", err
		}
	}
	return envelope.Version, nil
}
