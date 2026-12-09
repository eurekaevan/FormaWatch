package market

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/httpx"
)

type Client struct {
	base, agent   string
	http          *http.Client
	settings      config.HTTP
	probeInterval time.Duration
	limiter       *rate.Limiter
	slot          chan struct{}
	snapshots     snapshots
	healthMu      sync.Mutex
	health        Health
	blockedUntil  atomic.Int64
}

func New(base, version string, h config.HTTP, m config.Market, client *http.Client) *Client {
	return &Client{
		base: base, agent: "FormaWatch/" + version, http: client, settings: h,
		probeInterval: m.ForbiddenProbeInterval.Duration,
		limiter:       rate.NewLimiter(rate.Limit(m.RequestsPerSecond), 1), slot: make(chan struct{}, 1),
	}
}

// RestorePause is called before the scheduler starts.
func (c *Client) RestorePause(until time.Time) {
	c.blockedUntil.Store(until.UnixNano())
}

func (c *Client) PauseRemaining() time.Duration {
	return max(0, time.Until(time.Unix(0, c.blockedUntil.Load())))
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
	err := c.get(ctx, "/v2/item/"+url.PathEscape(q.Slug), q, &data)
	if err != nil {
		return domain.Item{}, fmt.Errorf("item metadata: %w", err)
	}
	if data.ID == "" || data.Slug != q.Slug || (data.MaxRank != nil && *data.MaxRank < 0) {
		return domain.Item{}, &httpx.Error{Kind: httpx.Protocol}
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
	var orders []domain.Order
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
		version, err = c.fetch(ctx, path, q, &data)
		if err == nil {
			if data.Buy == nil || data.Sell == nil {
				return nil, "", &httpx.Error{Kind: httpx.Protocol}
			}
			for _, o := range data.Buy {
				if o.Side != "buy" {
					return nil, "", &httpx.Error{Kind: httpx.Protocol}
				}
			}
			for _, o := range data.Sell {
				if o.Side != "sell" {
					return nil, "", &httpx.Error{Kind: httpx.Protocol}
				}
			}
			orders = append(data.Buy, data.Sell...)
		}
	} else {
		version, err = c.fetch(ctx, path, q, &orders)
	}
	if err != nil {
		return nil, "", fmt.Errorf("orders: %w", err)
	}
	seen := make(map[string]bool, len(orders))
	valid := make([]domain.Order, 0, len(orders))
	for _, o := range orders {
		if o.ID == "" || seen[o.ID] || (o.Side != "buy" && o.Side != "sell") ||
			(o.Rank != nil && *o.Rank < 0) || o.UpdatedAt.IsZero() || o.User.Name == "" || o.User.Status == "" {
			return nil, "", &httpx.Error{Kind: httpx.Protocol}
		}
		seen[o.ID] = true
		if o.Platinum < 1 || o.Platinum > 900000 || o.Quantity < 1 || o.Quantity > 9999 || o.PerTrade < 0 || o.PerTrade > o.Quantity {
			continue
		}
		valid = append(valid, o)
	}
	return valid, version, nil
}

func (c *Client) get(ctx context.Context, path string, q domain.Query, data any) error {
	_, err := c.fetch(ctx, path, q, data)
	return err
}

func (c *Client) fetch(ctx context.Context, path string, q domain.Query, data any) (string, error) {
	for attempt := 0; ; attempt++ {
		version, err := c.once(ctx, path, q, data, attempt)
		var failure *httpx.Error
		if ctx.Value(earlyRequest{}) != nil || !errors.As(err, &failure) || !failure.Retryable() || attempt >= c.settings.MaxRetries ||
			failure.RetryAfter > c.settings.RetryMax.Duration {
			return version, err
		}
		if err := httpx.Wait(ctx, max(httpx.Delay(c.settings, attempt), failure.RetryAfter)); err != nil {
			return "", err
		}
	}
}

func (c *Client) once(ctx context.Context, path string, q domain.Query, data any, attempt int) (_ string, result error) {
	select {
	case c.slot <- struct{}{}:
		defer func() { <-c.slot }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if remaining := c.PauseRemaining(); remaining > 0 {
		return "", &httpx.Error{Kind: httpx.Paused, RetryAfter: remaining}
	}
	if err := c.limiter.Wait(ctx); err != nil {
		return "", fmt.Errorf("market limiter: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return "", fmt.Errorf("build market request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Platform", q.Platform)
	req.Header.Set("Crossplay", strconv.FormatBool(q.Crossplay))
	req.Header.Set("Language", q.Language)
	req.Header.Set("User-Agent", c.agent)
	defer func() { c.record(result) }()
	status, delay, body, err := httpx.Do(c.http, req, 16<<20)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		failure := httpx.StatusError(status, delay)
		switch failure.Kind {
		case httpx.Forbidden:
			c.blockedUntil.Store(time.Now().Add(c.probeInterval).UnixNano())
			failure.RetryAfter = c.probeInterval
		case httpx.Throttled:
			failure.RetryAfter = max(delay, httpx.Delay(c.settings, attempt))
			c.blockedUntil.Store(time.Now().Add(failure.RetryAfter).UnixNano())
		}
		return "", failure
	}
	var envelope struct {
		Version string          `json:"apiVersion"`
		Data    json.RawMessage `json:"data"`
		Error   json.RawMessage `json:"error"`
	}
	if err := httpx.JSON(body, &envelope); err != nil {
		return "", err
	}
	if !httpx.Null(envelope.Error) {
		return "", &httpx.Error{Kind: httpx.Business}
	}
	if len(envelope.Version) == 0 || len(envelope.Version) > 64 || httpx.Null(envelope.Data) {
		return "", &httpx.Error{Kind: httpx.Protocol}
	}
	return envelope.Version, httpx.JSON(envelope.Data, data)
}
