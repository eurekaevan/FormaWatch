package ws

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"formawatch/internal/domain"
)

const URL = "wss://ws.warframe.market/socket"

const (
	subscribe   = "@wfm|cmd/subscribe/newOrders"
	unsubscribe = "@wfm|cmd/unsubscribe/newOrders"
	newOrder    = "@wfm|event/subscriptions/newOrder"
)

type State string

const (
	Disabled     State = "Disabled"
	Idle         State = "Idle"
	Connecting   State = "Connecting"
	Subscribing  State = "Subscribing"
	Connected    State = "Connected"
	Reconnecting State = "Reconnecting"
	Degraded     State = "Degraded"
	Blocked      State = "Blocked"
	Stopping     State = "Stopping"
)

type Subscription struct {
	Platform  string `json:"platform"`
	Crossplay bool   `json:"crossplay"`
}

type Event struct {
	domain.Order
	ItemID    string    `json:"itemId"`
	CreatedAt time.Time `json:"createdAt"`
	Visible   bool      `json:"visible"`
	User      struct {
		Platform  string `json:"platform"`
		Crossplay *bool  `json:"crossplay"`
		Status    string `json:"status"`
	} `json:"user"`
	PerTrade   *int      `json:"perTrade"`
	Received   time.Time `json:"-"`
	Generation uint64    `json:"-"`
}

func (e Event) valid() bool {
	if !e.Visible || len(e.ID) == 0 || len(e.ID) > 128 || len(e.ItemID) > 128 ||
		(e.Side != "buy" && e.Side != "sell") || e.Platinum < 1 || e.Platinum > 900000 ||
		e.Quantity < 1 || e.Quantity > 9999 || len(e.Subtype) > 64 ||
		e.CreatedAt.IsZero() || e.UpdatedAt.Before(e.CreatedAt) ||
		(e.PerTrade != nil && (*e.PerTrade < 0 || *e.PerTrade > e.Quantity)) {
		return false
	}
	switch e.User.Platform {
	case "", "pc", "ps4", "xbox", "switch", "mobile":
	default:
		return false
	}
	switch e.User.Status {
	case "", "online", "ingame":
	default:
		return false
	}
	for _, attr := range []*int{e.Rank, e.Charges, e.AmberStars, e.CyanStars} {
		if attr != nil && (*attr < 0 || *attr > 255) {
			return false
		}
	}
	return true
}

type Status struct {
	State                                   State
	LastHandshake, LastConnected, LastEvent time.Time
	Subscriptions                           int
	Reconnects, Received, Invalid, Unknown  uint64
	Error                                   string
}

type Client struct {
	OnConnected              func(uint64)
	Endpoint, Agent          string
	HTTP                     *http.Client
	ConnectTimeout, Debounce time.Duration

	mu        sync.Mutex
	status    Status
	desired   map[Subscription]bool
	confirmed map[Subscription]bool
	changed   chan struct{}
}

func New(agent string, httpClient *http.Client, timeout, debounce time.Duration) *Client {
	return &Client{Endpoint: URL, Agent: agent, HTTP: httpClient, ConnectTimeout: timeout, Debounce: debounce,
		status: Status{State: Idle}, changed: make(chan struct{}, 1)}
}

func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

func (c *Client) Available(s Subscription) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.confirmed[s]
}

func (c *Client) SetSubscriptions(next []Subscription) {
	desired := make(map[Subscription]bool, len(next))
	for _, s := range next {
		if s.Platform == "switch" {
			s.Crossplay = false
		}
		desired[s] = true
	}
	c.mu.Lock()
	if maps.Equal(c.desired, desired) {
		c.mu.Unlock()
		return
	}
	c.desired = desired
	c.mu.Unlock()
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

func (c *Client) snapshot() map[Subscription]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.desired
}

func (c *Client) state(s State) {
	c.mu.Lock()
	c.status.State = s
	c.mu.Unlock()
}

type envelope struct {
	Route   string          `json:"route"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type failure struct {
	message string
	retry   time.Duration
	blocked bool
}

func (f *failure) Error() string { return f.message }

func (c *Client) Run(ctx context.Context, accept func(Event), marketPause func() time.Duration) {
	defer c.state(Stopping)
	var attempts uint64
	var consecutiveFailures int
	backoff := time.Second
	var blockedUntil time.Time
	for ctx.Err() == nil {
		if len(c.snapshot()) == 0 {
			c.state(Idle)
			select {
			case <-ctx.Done():
			case <-c.changed:
			}
			continue
		}
		delay := time.Until(blockedUntil)
		if marketPause != nil {
			delay = max(delay, marketPause())
		}
		if delay > 0 {
			c.state(Blocked)
			timer := time.NewTimer(min(delay, 5*time.Second))
			select {
			case <-ctx.Done():
			case <-c.changed:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		if attempts > 0 {
			c.mu.Lock()
			c.status.Reconnects++
			c.mu.Unlock()
		}
		attempts++
		c.state(Connecting)
		start := time.Now()
		err := c.session(ctx, attempts, accept, marketPause)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			backoff = time.Second
			consecutiveFailures = 0
			continue
		}
		if time.Since(start) >= time.Minute {
			backoff = time.Second
			consecutiveFailures = 0
		}
		consecutiveFailures++
		wait := backoff/2 + time.Duration(rand.Int64N(int64(backoff/2)+1))
		backoff = min(2*backoff, 120*time.Second)
		state := Reconnecting
		if consecutiveFailures >= 3 {
			state = Degraded
		}
		var rejected *failure
		if errors.As(err, &rejected) {
			if rejected.blocked {
				state = Blocked
				wait = max(wait, rejected.retry, 2*time.Minute)
				blockedUntil = time.Now().Add(wait)
			} else {
				wait = max(wait, rejected.retry)
			}
		}
		c.mu.Lock()
		c.status.State, c.status.Error = state, err.Error()
		c.mu.Unlock()
		timer := time.NewTimer(wait)
		waiting := true
		for waiting && ctx.Err() == nil && len(c.snapshot()) != 0 {
			select {
			case <-ctx.Done():
			case <-c.changed:
			case <-timer.C:
				waiting = false
			}
		}
		timer.Stop()
	}
}

func (c *Client) session(ctx context.Context, generation uint64, accept func(Event), marketPause func() time.Duration) error {
	dialCtx, cancel := context.WithTimeout(ctx, c.ConnectTimeout)
	socket, response, err := websocket.Dial(dialCtx, c.Endpoint, &websocket.DialOptions{
		HTTPClient: c.HTTP, HTTPHeader: http.Header{"User-Agent": {c.Agent}}, Subprotocols: []string{"wfm"},
	})
	cancel()
	if err != nil {
		if response != nil {
			var retry time.Duration
			if header := strings.TrimSpace(response.Header.Get("Retry-After")); header != "" {
				if delay, parseErr := strconv.Atoi(header); parseErr == nil {
					retry = time.Duration(max(0, min(delay, 86400))) * time.Second
				} else if errors.Is(parseErr, strconv.ErrRange) && !strings.HasPrefix(header, "-") {
					retry = 24 * time.Hour
				} else if date, parseErr := http.ParseTime(header); parseErr == nil {
					retry = max(0, min(24*time.Hour, time.Until(date)))
				}
			}
			code := response.StatusCode
			return &failure{fmt.Sprintf("WebSocket handshake HTTP %d", code), retry,
				code == 401 || code == 403 || code == 429 || response.Header.Get("Cf-Mitigated") == "challenge"}
		}
		// Handshake diagnostics from the library may contain response content.
		var cert *tls.CertificateVerificationError
		var dns *net.DNSError
		switch {
		case errors.Is(dialCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
			return errors.New("WebSocket connection timed out")
		case errors.As(err, &cert):
			return errors.New("WebSocket TLS certificate verification failed")
		case errors.As(err, &dns):
			return errors.New("WebSocket DNS lookup failed")
		default:
			return errors.New("WebSocket connection failed")
		}
	}
	defer func() { _ = socket.CloseNow() }()
	if socket.Subprotocol() != "wfm" {
		return errors.New("WebSocket server did not negotiate wfm")
	}
	c.mu.Lock()
	c.status.LastHandshake = time.Now()
	c.confirmed = make(map[Subscription]bool)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.confirmed, c.status.Subscriptions = nil, 0
		c.mu.Unlock()
	}()

	socket.SetReadLimit(16 << 10)
	readCtx, stopRead := context.WithCancel(context.WithoutCancel(ctx))
	readerDone := make(chan struct{})
	var closing atomic.Bool
	var readErr error
	responses := make(chan error, 1)
	var pending envelope
	var pendingScope Subscription
	go func() {
		defer close(readerDone)
		for {
			kind, raw, err := socket.Read(readCtx)
			if err != nil {
				readErr = err
				return
			}
			var env envelope
			if kind != websocket.MessageText || json.Unmarshal(raw, &env) != nil || env.Route == "" {
				c.mu.Lock()
				c.status.Invalid++
				c.mu.Unlock()
				continue
			}
			switch {
			case env.Route == newOrder:
				var event Event
				valid := json.Unmarshal(env.Payload, &event) == nil && event.valid()
				c.mu.Lock()
				c.status.Received++
				if !valid {
					c.status.Invalid++
				}
				event.Received, event.Generation = time.Now(), generation
				confirmed := c.status.Subscriptions > 0
				if valid && confirmed && !closing.Load() {
					c.status.LastEvent = event.Received
				}
				c.mu.Unlock()
				if valid && confirmed && !closing.Load() {
					accept(event)
				}
			case strings.HasSuffix(env.Route, ":ok") || strings.HasSuffix(env.Route, ":error") ||
				env.Route == "@wfm|protect/error" || strings.HasPrefix(env.Route, "@ws:error/cmd/"):
				c.mu.Lock()
				switch {
				case env.Route == "@wfm|protect/error":
					refused := &failure{message: "WebSocket public subscription refused", blocked: true}
					if pending.ID != "" {
						pending = envelope{}
						responses <- refused
					}
					c.mu.Unlock()
					readErr = refused
					return
				case strings.HasPrefix(env.Route, "@ws:error/cmd/") && pending.ID != "" && (env.ID == "" || env.ID == pending.ID):
					pending = envelope{}
					responses <- errors.New("WebSocket subscription command rejected")
					c.mu.Unlock()
				case pending.ID == "" || env.ID != pending.ID:
					c.status.Unknown++
					c.mu.Unlock()
				case env.Route == pending.Route+":ok":
					if pending.Route == subscribe {
						c.confirmed[pendingScope] = true
						c.status.LastConnected = time.Now()
					} else {
						delete(c.confirmed, pendingScope)
					}
					c.status.Subscriptions = len(c.confirmed)
					pending = envelope{}
					responses <- nil
					c.mu.Unlock()
				case env.Route == pending.Route+":error":
					pending = envelope{}
					responses <- errors.New("WebSocket subscription command rejected")
					c.mu.Unlock()
				default:
					c.status.Unknown++
					c.mu.Unlock()
				}
			default:
				c.mu.Lock()
				c.status.Unknown++
				c.mu.Unlock()
			}
		}
	}()
	defer func() {
		stopRead()
		<-readerDone
	}()
	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	var nextID int
	var debounce <-chan time.Time
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	syncNeeded := true
	announced := false
	closeGracefully := func() {
		closing.Store(true)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = socket.Close(websocket.StatusNormalClosure, "")
		}()
		closeTimer := time.NewTimer(500 * time.Millisecond)
		defer closeTimer.Stop()
		select {
		case <-done:
		case <-closeTimer.C:
			stopRead()
			_ = socket.CloseNow()
			<-done
		}
	}
	for {
		if ctx.Err() != nil {
			c.state(Stopping)
			closeGracefully()
			return ctx.Err()
		}
		if marketPause != nil {
			if pause := marketPause(); pause >= 30*time.Second {
				return &failure{message: "REST market access paused", retry: pause, blocked: true}
			}
		}
		if syncNeeded {
			desired := c.snapshot()
			var target Subscription
			var route string
			c.mu.Lock()
			for current := range c.confirmed {
				if !desired[current] {
					target, route = current, unsubscribe
					break
				}
			}
			if route == "" {
				for wanted := range desired {
					if !c.confirmed[wanted] {
						target, route = wanted, subscribe
						break
					}
				}
			}
			c.mu.Unlock()
			if route == "" && len(desired) == 0 {
				closeGracefully()
				return nil
			}
			if route != "" {
				c.state(Subscribing)
				nextID++
				id := strconv.Itoa(nextID)
				payload, _ := json.Marshal(target)
				request := envelope{Route: route, ID: id, Payload: payload}
				c.mu.Lock()
				pending, pendingScope = request, target
				c.mu.Unlock()
				commandCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				err := wsjson.Write(commandCtx, socket, request)
				if err == nil {
					select {
					case err = <-responses:
					case <-readerDone:
						select {
						case err = <-responses:
						default:
							var rejected *failure
							if errors.As(readErr, &rejected) {
								err = rejected
							} else {
								err = errors.New("WebSocket closed during subscription update")
							}
						}
					case <-commandCtx.Done():
						err = errors.New("WebSocket command acknowledgement timed out")
					}
				} else {
					select {
					case r := <-responses:
						if r != nil {
							err = r
						} else {
							err = errors.New("WebSocket command write failed")
						}
					case <-readerDone:
						var rejected *failure
						if errors.As(readErr, &rejected) {
							err = rejected
						} else {
							err = errors.New("WebSocket command write failed")
						}
					default:
						err = errors.New("WebSocket command write failed")
					}
				}
				cancel()
				if err != nil {
					return err
				}
				continue
			}
			c.mu.Lock()
			c.status.State, c.status.Error = Connected, ""
			c.mu.Unlock()
			syncNeeded = false
			if !announced && c.OnConnected != nil {
				announced = true
				c.OnConnected(generation)
			}
		}
		select {
		case <-ctx.Done():
		case <-readerDone:
			var rejected *failure
			if errors.As(readErr, &rejected) {
				return rejected
			}
			return fmt.Errorf("WebSocket read ended (close code %d)", websocket.CloseStatus(readErr))
		case <-c.changed:
			timer.Reset(c.Debounce)
			debounce = timer.C
		case <-debounce:
			debounce, syncNeeded = nil, true
		case <-heartbeat.C:
			ping, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := socket.Ping(ping)
			cancel()
			if err != nil {
				return errors.New("WebSocket heartbeat failed")
			}
		}
	}
}
