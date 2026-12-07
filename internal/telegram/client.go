package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"formawatch/internal/httpx"
)

type Client struct {
	base, token, recipient string
	http                   *http.Client
}

func New(base, token, recipient string, client *http.Client) *Client {
	return &Client{base: base, token: token, recipient: recipient, http: client}
}

func (c *Client) GetMe(ctx context.Context) error {
	var me struct {
		Bot bool `json:"is_bot"`
	}
	if err := c.call(ctx, "getMe", struct{}{}, &me); err != nil {
		return err
	}
	if !me.Bot {
		return &httpx.Error{Kind: httpx.Protocol}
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
	if chat.ID == 0 {
		return &httpx.Error{Kind: httpx.Protocol}
	}
	return nil
}

func (c *Client) Send(ctx context.Context, text string) (int64, error) {
	var result struct {
		MessageID int64 `json:"message_id"`
	}
	err := c.call(ctx, "sendMessage", struct {
		Chat    string `json:"chat_id"`
		Text    string `json:"text"`
		Preview struct {
			Disabled bool `json:"is_disabled"`
		} `json:"link_preview_options"`
	}{Chat: c.recipient, Text: text, Preview: struct {
		Disabled bool `json:"is_disabled"`
	}{Disabled: true}}, &result)
	if err == nil && result.MessageID <= 0 {
		err = &httpx.Error{Kind: httpx.Protocol}
	}
	return result.MessageID, err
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
	req.Header.Set("Accept", "application/json")
	status, delay, body, err := httpx.Do(c.http, req, 1<<20)
	if err != nil {
		return err
	}
	var envelope struct {
		OK         *bool           `json:"ok"`
		Code       int             `json:"error_code"`
		Result     json.RawMessage `json:"result"`
		Parameters struct {
			RetryAfter int64 `json:"retry_after"`
		} `json:"parameters"`
	}
	decodeErr := httpx.JSON(body, &envelope)
	delay = max(delay, httpx.Seconds(envelope.Parameters.RetryAfter))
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
