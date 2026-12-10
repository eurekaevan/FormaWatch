package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

var pcOrders = Subscription{Platform: "pc", Crossplay: true}

const validOrder = `{"id":"order-1","itemId":"item-1","type":"sell","platinum":40,"quantity":2,"perTrade":1,"rank":0,"charges":1,"amberStars":2,"cyanStars":3,"subtype":"intact","visible":true,"createdAt":"2026-12-09T00:00:00Z","updatedAt":"2026-12-09T00:00:00Z","user":{"platform":"pc","crossplay":true,"status":"ingame"}}`

func FuzzNewOrderFrame(f *testing.F) {
	frame := func(payload string) []byte {
		return []byte(`{"route":"` + newOrder + `","payload":` + payload + `}`)
	}
	f.Add(frame(validOrder))
	f.Add(frame(strings.Replace(validOrder, `"quantity":2`, `"quantity":10000`, 1)))
	f.Add(frame(`null`))
	f.Add([]byte(`{"route":`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 16<<10 {
			t.Skip()
		}
		var env envelope
		if json.Unmarshal(raw, &env) != nil || env.Route != newOrder {
			return
		}
		var event Event
		if json.Unmarshal(env.Payload, &event) != nil || !event.valid() {
			return
		}
		if !event.Visible || event.ID == "" || event.Platinum <= 0 || event.Quantity <= 0 ||
			event.CreatedAt.IsZero() || event.UpdatedAt.Before(event.CreatedAt) {
			t.Fatal("invalid listing accepted as a realtime candidate")
		}
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		var roundTrip Event
		if err := json.Unmarshal(encoded, &roundTrip); err != nil || !roundTrip.valid() ||
			event.ID != roundTrip.ID || event.ItemID != roundTrip.ItemID || event.Side != roundTrip.Side ||
			event.Platinum != roundTrip.Platinum || event.Quantity != roundTrip.Quantity {
			t.Fatal("round trip changed the validated listing")
		}
	})
}

func fixtureClient(server *httptest.Server) *Client {
	c := New("FormaWatch/test", server.Client(), time.Second, 5*time.Millisecond)
	c.Endpoint = server.URL + "/socket"
	return c
}

func waitStatus(t *testing.T, c *Client, condition func(Status) bool) Status {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		status := c.Status()
		if condition(status) {
			return status
		}
		select {
		case <-tick.C:
		case <-timer.C:
			t.Fatalf("WebSocket status did not reach the expected state: %+v", status)
		}
	}
}

func await[T any](t *testing.T, signal <-chan T) T {
	t.Helper()
	select {
	case got := <-signal:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("WebSocket fixture timed out")
		var zero T
		return zero
	}
}

func expectCommand(ctx context.Context, socket *websocket.Conn, route string, scope Subscription) (envelope, error) {
	var request envelope
	if err := wsjson.Read(ctx, socket, &request); err != nil {
		return request, err
	}
	var got Subscription
	if err := json.Unmarshal(request.Payload, &got); err != nil {
		return request, err
	}
	if request.ID == "" || request.Route != route || got != scope {
		return request, fmt.Errorf("unexpected command %s %q %+v, want %s %+v", request.Route, request.ID, got, route, scope)
	}
	return request, nil
}

func acceptFixture(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	if r.URL.Path != "/socket" || r.Header.Get("User-Agent") != "FormaWatch/test" || r.Header.Get("Sec-WebSocket-Protocol") != "wfm" {
		w.WriteHeader(http.StatusBadRequest)
		return nil, errors.New("unexpected path, User-Agent or requested subprotocol")
	}
	return websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"wfm"}})
}

func TestTLSSubscriptionLifecycle(t *testing.T) {
	ack := make(chan struct{})
	pong := make(chan error, 1)
	finished := make(chan error, 1)
	switchOrders := Subscription{Platform: "switch"}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finished <- func() error {
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			socket, err := acceptFixture(w, r)
			if err != nil {
				return err
			}
			defer func() { _ = socket.CloseNow() }()
			initial, err := expectCommand(ctx, socket, subscribe, pcOrders)
			if err != nil {
				return err
			}
			message := envelope{Route: newOrder, Payload: json.RawMessage(validOrder)}
			for _, frame := range []envelope{
				{Route: subscribe + ":ok", ID: "unmatched"},
				{Route: unsubscribe + ":ok", ID: initial.ID},
				{Route: "@wfm|event/unknown"},
				{Route: newOrder, Payload: json.RawMessage(`{"visible":false}`)},
				message,
			} {
				if err := wsjson.Write(ctx, socket, frame); err != nil {
					return err
				}
			}
			if err := socket.Write(ctx, websocket.MessageText, []byte("{")); err != nil {
				return err
			}
			select {
			case <-ack:
			case <-ctx.Done():
				return ctx.Err()
			}
			if err := wsjson.Write(ctx, socket, envelope{Route: subscribe + ":ok", ID: initial.ID}); err != nil {
				return err
			}
			if err := wsjson.Write(ctx, socket, message); err != nil {
				return err
			}

			// The fixture reads the next command while waiting for a Pong.
			go func() { pong <- socket.Ping(ctx) }()
			next, err := expectCommand(ctx, socket, subscribe, switchOrders)
			if err != nil {
				return err
			}
			if err := wsjson.Write(ctx, socket, envelope{Route: subscribe + ":ok", ID: next.ID}); err != nil {
				return err
			}
			for _, scope := range []Subscription{pcOrders, switchOrders} {
				cmd, err := expectCommand(ctx, socket, unsubscribe, scope)
				if err != nil {
					return err
				}
				if err := wsjson.Write(ctx, socket, envelope{Route: unsubscribe + ":ok", ID: cmd.ID}); err != nil {
					return err
				}
			}
			_, _, err = socket.Read(ctx)
			if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				return fmt.Errorf("expected normal client close: %w", err)
			}
			return nil
		}()
	}))
	defer server.Close()
	c := fixtureClient(server)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan Event, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx, func(event Event) { events <- event }, nil)
	}()

	c.SetSubscriptions([]Subscription{pcOrders, pcOrders})
	before := waitStatus(t, c, func(s Status) bool { return s.Invalid == 2 && s.Received == 2 })
	if before.State != Subscribing || before.Subscriptions != 0 || before.LastHandshake.IsZero() ||
		!before.LastConnected.IsZero() || before.Unknown != 3 || len(events) != 0 {
		t.Fatalf("unexpected state before valid acknowledgement: %+v, events=%d", before, len(events))
	}

	close(ack)
	received := await(t, events)
	if received.ID != "order-1" || received.ItemID != "item-1" || received.Generation != 1 ||
		received.Platinum != 40 || received.Received.IsZero() || received.User.Status != "ingame" ||
		received.PerTrade == nil || *received.PerTrade != 1 || received.Rank == nil || *received.Rank != 0 ||
		received.Charges == nil || *received.Charges != 1 || received.AmberStars == nil || *received.AmberStars != 2 ||
		received.CyanStars == nil || *received.CyanStars != 3 || received.Subtype != "intact" {
		t.Fatalf("incorrect order payload: %+v", received)
	}
	waitStatus(t, c, func(s Status) bool { return s.State == Connected && s.Subscriptions == 1 })
	if err := await(t, pong); err != nil {
		t.Fatalf("standard Ping/Pong: %v", err)
	}

	c.SetSubscriptions([]Subscription{pcOrders, switchOrders, {Platform: "switch", Crossplay: true}})
	waitStatus(t, c, func(s Status) bool { return s.State == Connected && s.Subscriptions == 2 })
	if !c.Available(pcOrders) || !c.Available(switchOrders) {
		t.Fatal("acknowledged subscriptions are unavailable")
	}
	c.SetSubscriptions([]Subscription{switchOrders})
	waitStatus(t, c, func(s Status) bool { return s.State == Connected && s.Subscriptions == 1 })
	if c.Available(pcOrders) || !c.Available(switchOrders) {
		t.Fatal("unsubscribe removed the wrong subscription")
	}
	c.SetSubscriptions(nil)
	waitStatus(t, c, func(s Status) bool { return s.State == Idle && s.Subscriptions == 0 })
	cancel()
	await(t, done)
	if err := await(t, finished); err != nil {
		t.Fatal(err)
	}
}

func TestUnsafeHandshakes(t *testing.T) {
	for _, test := range []struct {
		name          string
		status        int
		challenge     bool
		untrusted     bool
		dnsFailure    bool
		noSubprotocol bool
		timeout       bool
		want          string
		blocked       bool
	}{
		{name: "forbidden", status: 403, want: "HTTP 403", blocked: true},
		{name: "limited", status: 429, want: "HTTP 429", blocked: true},
		{name: "challenge", status: 503, challenge: true, want: "HTTP 503", blocked: true},
		{name: "unavailable", status: 503, want: "HTTP 503"},
		{name: "untrusted TLS certificate", untrusted: true, want: "TLS certificate verification failed"},
		{name: "DNS failure", dnsFailure: true, want: "DNS lookup failed"},
		{name: "missing wfm subprotocol", noSubprotocol: true, want: "did not negotiate wfm"},
		{name: "connection timeout", timeout: true, want: "connection timed out"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case test.timeout:
					<-r.Context().Done()
				case test.noSubprotocol:
					socket, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = socket.CloseNow() }()
					ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
					defer cancel()
					_, _, _ = socket.Read(ctx)
				default:
					if test.challenge {
						w.Header().Set("Cf-Mitigated", "challenge")
					}
					w.Header().Set("Retry-After", "180")
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte("private response text"))
				}
			}))
			defer server.Close()
			c := fixtureClient(server)
			if test.untrusted {
				c.HTTP = &http.Client{}
			}
			if test.dnsFailure {
				c.HTTP = &http.Client{Transport: &http.Transport{
					DialContext: func(context.Context, string, string) (net.Conn, error) {
						return nil, &net.DNSError{Err: "lookup failed", Name: "fixture.invalid", IsNotFound: true}
					},
				}}
			}
			if test.timeout {
				c.ConnectTimeout = 100 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := c.session(ctx, 1, func(Event) { t.Error("unsafe handshake delivered event") }, nil)
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "private response text") {
				t.Fatalf("handshake error = %v, want %q", err, test.want)
			}
			var rejected *failure
			isFailure := errors.As(err, &rejected)
			if test.blocked && (!isFailure || !rejected.blocked || rejected.retry != 180*time.Second) ||
				!test.blocked && isFailure && rejected.blocked {
				t.Fatalf("incorrect failure class: %+v", rejected)
			}
			if c.Status().Subscriptions != 0 {
				t.Fatal("failed handshake enabled a subscription")
			}
		})
	}
}

func TestSubscriptionRejectionAndAcknowledgementDeadline(t *testing.T) {
	for _, test := range []struct {
		name, response, want string
		timeout              bool
	}{
		{name: "route rejection", response: subscribe + ":error", want: "command rejected"},
		{name: "protection refusal", response: "@wfm|protect/error", want: "public subscription refused"},
		{name: "unmatched acknowledgement", response: subscribe + ":ok", want: "acknowledgement timed out", timeout: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				socket, err := acceptFixture(w, r)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = socket.CloseNow() }()
				ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				defer cancel()
				req, err := expectCommand(ctx, socket, subscribe, pcOrders)
				if err != nil {
					t.Error(err)
					return
				}
				if test.timeout {
					req.ID = "unmatched"
				}
				if err := wsjson.Write(ctx, socket, envelope{Route: test.response, ID: req.ID}); err != nil {
					t.Error(err)
				}
				_, _, _ = socket.Read(ctx)
			}))
			defer server.Close()
			c := fixtureClient(server)
			c.SetSubscriptions([]Subscription{pcOrders})
			ctx := t.Context()
			if test.timeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 250*time.Millisecond)
				defer cancel()
			}
			err := c.session(ctx, 1, func(Event) { t.Error("failed subscription delivered event") }, nil)
			if err == nil || !strings.Contains(err.Error(), test.want) || c.Available(pcOrders) {
				t.Fatalf("subscription state %+v, error %v, want %q", c.Status(), err, test.want)
			}
		})
	}
}

func TestReconnectAfterOversizedMessage(t *testing.T) {
	var connections atomic.Int32
	oversized := make(chan websocket.StatusCode, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generation := connections.Add(1)
		socket, err := acceptFixture(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = socket.CloseNow() }()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		req, err := expectCommand(ctx, socket, subscribe, pcOrders)
		if err == nil {
			err = wsjson.Write(ctx, socket, envelope{Route: subscribe + ":ok", ID: req.ID})
		}
		if err != nil {
			t.Error(err)
			return
		}
		if generation == 1 {
			if err := socket.Write(ctx, websocket.MessageText, []byte(strings.Repeat("x", 17<<10))); err != nil {
				t.Error(err)
				return
			}
			_, _, err := socket.Read(ctx)
			oversized <- websocket.CloseStatus(err)
		} else {
			if err := wsjson.Write(ctx, socket, envelope{Route: newOrder, Payload: json.RawMessage(validOrder)}); err != nil {
				t.Error(err)
				return
			}
			_, _, _ = socket.Read(ctx)
		}
	}))
	defer server.Close()
	c := fixtureClient(server)
	c.SetSubscriptions([]Subscription{pcOrders})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan Event, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx, func(event Event) { events <- event }, nil)
	}()
	if status := await(t, oversized); status != websocket.StatusMessageTooBig {
		t.Fatalf("oversized WebSocket frame was closed with status %d", status)
	}
	if event := await(t, events); event.Generation != 2 {
		t.Fatalf("event received from generation %d, want 2", event.Generation)
	}
	waitStatus(t, c, func(s Status) bool { return s.State == Connected && s.Subscriptions == 1 && s.Reconnects == 1 })
	cancel()
	await(t, done)
	if c.Status().Subscriptions != 0 {
		t.Fatal("subscription remains confirmed after cancellation")
	}
}

func TestBlockedBackoffSurvivesIdle(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Retry-After", "360")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	c := fixtureClient(server)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx, func(Event) { t.Error("blocked client delivered event") }, nil)
	}()

	c.SetSubscriptions([]Subscription{pcOrders})
	waitStatus(t, c, func(s Status) bool { return s.State == Blocked })
	c.SetSubscriptions(nil)
	waitStatus(t, c, func(s Status) bool { return s.State == Idle })
	c.SetSubscriptions([]Subscription{pcOrders})
	waitStatus(t, c, func(s Status) bool { return s.State == Blocked })
	if got := attempts.Load(); got != 1 {
		t.Fatalf("switching to idle bypassed provider backoff with %d attempts", got)
	}
	cancel()
	await(t, done)
}

func TestOrderValidation(t *testing.T) {
	for _, test := range []struct {
		name, field, replacement string
	}{
		{"invalid side", `"type":"sell"`, `"type":"swap"`},
		{"negative price", `"platinum":40`, `"platinum":-1`},
		{"out-of-range price", `"platinum":40`, `"platinum":900001`},
		{"unsupported platform", `"platform":"pc"`, `"platform":"unknown"`},
		{"offline seller", `"status":"ingame"`, `"status":"offline"`},
		{"non-public order", `"visible":true`, `"visible":false`},
		{"empty order ID", `"id":"order-1"`, `"id":""`},
		{"invalid rank", `"rank":0`, `"rank":-1`},
		{"too few units", `"perTrade":1`, `"perTrade":3`},
		{"malformed creation time", `"createdAt":"2026-12-09T00:00:00Z"`, `"createdAt":"tomorrow"`},
		{"creation after update", `"createdAt":"2026-12-09T00:00:00Z"`, `"createdAt":"2026-12-10T00:00:00Z"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var order Event
			raw := strings.Replace(validOrder, test.field, test.replacement, 1)
			if err := json.Unmarshal([]byte(raw), &order); err == nil && order.valid() {
				t.Fatal("invalid order accepted")
			}
		})
	}

	var optional Event
	raw := `{"id":"order-2","type":"sell","visible":true,"quantity":1,"platinum":30,"createdAt":"2026-12-09T00:00:00Z","updatedAt":"2026-12-09T00:00:00Z"}`
	if err := json.Unmarshal([]byte(raw), &optional); err != nil || !optional.valid() {
		t.Fatalf("documented optional fields became required: %+v, err=%v", optional, err)
	}
	if optional.ItemID != "" || optional.PerTrade != nil || optional.User.Status != "" {
		t.Fatal("optional order fields were synthesized")
	}
}

func TestQuietSubscriptionSurvivesHeartbeat(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	ping := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"wfm"},
			OnPingReceived: func(_ context.Context, _ []byte) bool {
				select {
				case ping <- struct{}{}:
				default:
				}
				return true
			}})
		if err != nil {
			return
		}
		defer func() { _ = socket.CloseNow() }()
		req, err := expectCommand(ctx, socket, subscribe, pcOrders)
		if err != nil {
			return
		}
		if err := wsjson.Write(ctx, socket, envelope{Route: req.Route + ":ok", ID: req.ID}); err != nil {
			return
		}
		<-socket.CloseRead(ctx).Done()
	}))
	defer server.Close()
	client := fixtureClient(server)
	client.SetSubscriptions([]Subscription{pcOrders})
	stopped := make(chan struct{})
	go func() { defer close(stopped); client.Run(ctx, func(Event) {}, nil) }()
	defer func() { cancel(); <-stopped }()
	waitStatus(t, client, func(s Status) bool { return s.State == Connected })
	select {
	case <-ping:
	case <-ctx.Done():
		t.Fatal("client did not send its heartbeat")
	}
	status := client.Status()
	if status.State != Connected || status.Subscriptions != 1 || status.Reconnects != 0 || !status.LastEvent.IsZero() {
		t.Fatalf("quiet server wrongly marked unavailable: %+v", status)
	}
}

func TestProtectErrorImmediateCloseAndIDLessCmdError(t *testing.T) {
	t.Run("protect error with immediate close", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			socket, err := acceptFixture(w, r)
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			req, err := expectCommand(ctx, socket, subscribe, pcOrders)
			if err != nil {
				return
			}
			_ = wsjson.Write(ctx, socket, envelope{Route: "@wfm|protect/error", ID: req.ID})
			_ = socket.CloseNow()
		}))
		defer server.Close()
		c := fixtureClient(server)
		c.SetSubscriptions([]Subscription{pcOrders})
		err := c.session(t.Context(), 1, func(Event) {}, nil)
		var rejected *failure
		if !errors.As(err, &rejected) || !rejected.blocked {
			t.Fatalf("protect/error with immediate close lost blocked failure: %v", err)
		}
	})
	t.Run("ws cmd error without id rejects immediately", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			socket, err := acceptFixture(w, r)
			if err != nil {
				return
			}
			defer func() { _ = socket.CloseNow() }()
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if _, err := expectCommand(ctx, socket, subscribe, pcOrders); err != nil {
				return
			}
			_ = wsjson.Write(ctx, socket, envelope{Route: "@ws:error/cmd/invalid"})
			_, _, _ = socket.Read(ctx)
		}))
		defer server.Close()
		c := fixtureClient(server)
		c.SetSubscriptions([]Subscription{pcOrders})
		start := time.Now()
		err := c.session(t.Context(), 1, func(Event) {}, nil)
		if err == nil || !strings.Contains(err.Error(), "rejected") || time.Since(start) > time.Second {
			t.Fatalf("id-less cmd error waited or failed wrongly: err=%v elapsed=%s", err, time.Since(start))
		}
	})
}

func TestCloseGracefullyUnresponsivePeerAndDegradedEscalation(t *testing.T) {
	t.Run("unresponsive peer aborts close within timeout", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			socket, err := acceptFixture(w, r)
			if err != nil {
				return
			}
			defer func() { _ = socket.CloseNow() }()
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			req, err := expectCommand(ctx, socket, subscribe, pcOrders)
			if err != nil {
				return
			}
			_ = wsjson.Write(ctx, socket, envelope{Route: subscribe + ":ok", ID: req.ID})
			// Deliberately stop reading so the server never responds to the client's Close frame.
			<-release
		}))
		defer server.Close()
		c := fixtureClient(server)
		c.SetSubscriptions([]Subscription{pcOrders})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.Run(ctx, func(Event) {}, nil)
		}()
		waitStatus(t, c, func(s Status) bool { return s.State == Connected })
		start := time.Now()
		cancel()
		await(t, done)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("closeGracefully stalled for %s against unresponsive peer", elapsed)
		}
	})

	t.Run("transient failures start Reconnecting and escalate to Degraded", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()
		c := fixtureClient(server)
		c.SetSubscriptions([]Subscription{pcOrders})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.Run(ctx, func(Event) {}, nil)
		}()
		first := waitStatus(t, c, func(s Status) bool { return s.State == Reconnecting })
		if first.Error == "" {
			t.Fatalf("expected error in Reconnecting status: %+v", first)
		}
		degraded := waitStatus(t, c, func(s Status) bool { return s.State == Degraded })
		if attempts.Load() < 3 || degraded.Reconnects < 2 {
			t.Fatalf("degraded too early: attempts=%d status=%+v", attempts.Load(), degraded)
		}
		cancel()
		await(t, done)
	})
}
