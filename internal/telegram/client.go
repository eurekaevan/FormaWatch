package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"formawatch/internal/httpx"
)

var (
	ErrEditUnavailable = errors.New("message cannot be edited")
	ErrCallbackExpired = errors.New("callback query expired")
	errParseEntities   = errors.New("telegram parse entities error")
)

type Client struct {
	base, token, recipient string
	http                   *http.Client
	outgoingUntil          *atomic.Int64
	availability           *atomic.Int32
}

func New(base, token, recipient string, client *http.Client) *Client {
	return &Client{base: strings.TrimRight(base, "/"), token: token, recipient: recipient, http: client, outgoingUntil: &atomic.Int64{}, availability: &atomic.Int32{}}
}

func (c *Client) protocolError() error {
	c.availability.Store(-1)
	return &httpx.Error{Kind: httpx.Protocol}
}

func (c *Client) Availability() string {
	switch c.availability.Load() {
	case 1:
		return "ok"
	case -1:
		return "unavailable"
	default:
		return "pending"
	}
}

func (c *Client) GetMe(ctx context.Context) error {
	var me struct {
		Bot bool `json:"is_bot"`
	}
	if err := c.call(ctx, "getMe", struct{}{}, &me); err != nil {
		return err
	}
	if !me.Bot {
		return c.protocolError()
	}
	return nil
}

func (c *Client) GetChat(ctx context.Context) error {
	var chat struct {
		ID int64 `json:"id"`
	}
	if err := c.call(ctx, "getChat", map[string]string{"chat_id": c.recipient}, &chat); err != nil {
		return err
	}
	if chat.ID == 0 || strconv.FormatInt(chat.ID, 10) != c.recipient {
		return c.protocolError()
	}
	return nil
}

func (c *Client) Send(ctx context.Context, text string) (int64, error) {
	return c.send(ctx, c.recipient, text, nil)
}

func (c *Client) call(ctx context.Context, method string, payload, result any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return errors.New("cannot encode Telegram request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+c.token+"/"+method, bytes.NewReader(raw))
	if err != nil {
		return errors.New("cannot construct Telegram request")
	}
	req.Header.Set("Content-Type", "application/json")
	return c.request(ctx, method, req, result)
}

func (c *Client) request(ctx context.Context, method string, req *http.Request, result any) (outcome error) {
	defer func() {
		if ctx.Err() != nil {
			return
		}
		if outcome == nil {
			c.availability.Store(1)
		} else if !errors.Is(outcome, ErrEditUnavailable) && !errors.Is(outcome, ErrCallbackExpired) && !errors.Is(outcome, errParseEntities) {
			c.availability.Store(-1)
		}
	}()
	outgoing := strings.HasPrefix(method, "send") || method == "editMessageText" || method == "editMessageReplyMarkup" || method == "answerCallbackQuery"
	if outgoing {
		if after := time.Until(time.UnixMilli(c.outgoingUntil.Load())); after > 0 {
			return httpx.StatusError(http.StatusTooManyRequests, after)
		}
	}
	req.Header.Set("Accept", "application/json")
	limit := int64(1 << 20)
	if method == "getUpdates" {
		limit = 4 << 20
	}
	status, delay, body, err := httpx.Do(c.http, req, limit)
	if err != nil {
		return err
	}
	var envelope struct {
		Description string          `json:"description"`
		OK          *bool           `json:"ok"`
		Code        int             `json:"error_code"`
		Result      json.RawMessage `json:"result"`
		Parameters  struct {
			RetryAfter int64 `json:"retry_after"`
		} `json:"parameters"`
	}
	decodeErr := httpx.JSON(body, &envelope)
	delay = max(delay, httpx.Seconds(envelope.Parameters.RetryAfter))
	if status == http.StatusTooManyRequests || envelope.Code == http.StatusTooManyRequests {
		delay = max(delay, time.Second)
		if outgoing {
			until := time.Now().Add(delay).UnixMilli()
			for prior := c.outgoingUntil.Load(); until > prior; prior = c.outgoingUntil.Load() {
				if c.outgoingUntil.CompareAndSwap(prior, until) {
					break
				}
			}
		}
	}
	if method == "answerCallbackQuery" && (status == http.StatusBadRequest || envelope.Code == http.StatusBadRequest) {
		description := strings.TrimPrefix(strings.ToLower(envelope.Description), "bad request: ")
		if strings.Contains(description, "query is too old") || strings.Contains(description, "query id is invalid") {
			return ErrCallbackExpired
		}
	}
	if (method == "sendMessage" || method == "editMessageText" || method == "sendPhoto" || method == "sendDocument") &&
		(status == http.StatusBadRequest || envelope.Code == http.StatusBadRequest) {
		description := strings.TrimPrefix(strings.ToLower(envelope.Description), "bad request: ")
		if strings.Contains(description, "can't parse entities") {
			return errParseEntities
		}
	}
	if (method == "editMessageText" || method == "editMessageReplyMarkup") &&
		(status == http.StatusBadRequest || envelope.Code == http.StatusBadRequest) {
		description := strings.TrimPrefix(strings.ToLower(envelope.Description), "bad request: ")
		switch {
		case strings.HasPrefix(description, "message is not modified"):
			return nil
		case description == "message to edit not found", description == "message can't be edited",
			description == "message identifier is not specified", description == "there is no text in the message to edit",
			description == "message_id_invalid", description == "message is too old":
			return ErrEditUnavailable
		}
	}
	if status < 200 || status >= 300 {
		return httpx.StatusError(status, delay)
	}
	if decodeErr != nil || envelope.OK == nil {
		return &httpx.Error{Kind: httpx.Protocol}
	}
	if !*envelope.OK {
		if envelope.Code == http.StatusTooManyRequests || envelope.Code >= 500 && envelope.Code <= 599 {
			return httpx.StatusError(envelope.Code, delay)
		}
		return &httpx.Error{Kind: httpx.Business, Status: envelope.Code}
	}
	if httpx.Null(envelope.Result) {
		return &httpx.Error{Kind: httpx.Protocol}
	}
	return httpx.JSON(envelope.Result, result)
}
