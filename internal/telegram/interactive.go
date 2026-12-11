package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Keyboard [][]Button

const (
	Primary = "primary"
	Success = "success"
	Danger  = "danger"
)

type Button struct {
	Text  string    `json:"text"`
	Style string    `json:"style,omitempty"`
	Data  string    `json:"callback_data,omitempty"`
	URL   string    `json:"url,omitempty"`
	Copy  *CopyText `json:"copy_text,omitempty"`
}
type CopyText struct {
	Text string `json:"text"`
}
type markup struct {
	Inline Keyboard `json:"inline_keyboard"`
}

type User struct {
	ID  int64 `json:"id"`
	Bot bool  `json:"is_bot"`
}
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}
type Message struct {
	ID   int64  `json:"message_id"`
	From *User  `json:"from"`
	Chat Chat   `json:"chat"`
	Text string `json:"text"`
}
type Callback struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}
type Update struct {
	ID       int64     `json:"update_id"`
	Message  *Message  `json:"message"`
	Callback *Callback `json:"callback_query"`
}
type Command struct {
	Name        string `json:"command"`
	Description string `json:"description"`
}

func (c *Client) BotID() string {
	id, _, ok := strings.Cut(c.token, ":")
	if !ok {
		return ""
	}
	return id
}
func (c *Client) LockKey() string {
	if c.token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("formawatch-telegram-lock:" + c.token))
	return hex.EncodeToString(sum[:16])
}
func (c *Client) RecipientID() int64              { id, _ := strconv.ParseInt(c.recipient, 10, 64); return id }
func (c *Client) WithHTTP(h *http.Client) *Client { copy := *c; copy.http = h; return &copy }

func (c *Client) Identity(ctx context.Context) (string, error) {
	var me struct {
		Bot  bool   `json:"is_bot"`
		Name string `json:"username"`
	}
	err := c.call(ctx, "getMe", struct{}{}, &me)
	if err == nil && (!me.Bot || me.Name == "") {
		err = c.protocolError()
	}
	return me.Name, err
}

func (c *Client) GetUpdates(ctx context.Context, offset int64, timeout time.Duration) ([]Update, error) {
	var result []Update
	err := c.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": max(0, int(timeout.Seconds())), "limit": 20,
		"allowed_updates": []string{"message", "callback_query"}}, &result)
	return result, err
}

func (c *Client) GetWebhookInfo(ctx context.Context) (bool, error) {
	var result struct {
		URL string `json:"url"`
	}
	err := c.call(ctx, "getWebhookInfo", struct{}{}, &result)
	return result.URL != "", err
}

func (c *Client) SetCommands(ctx context.Context, commands []Command) error {
	return c.boolean(ctx, "setMyCommands", map[string]any{"commands": commands, "scope": map[string]string{"type": "all_private_chats"}})
}

func (c *Client) SendKeyboard(ctx context.Context, chat int64, text string, keys Keyboard) (int64, error) {
	if chat == 0 {
		return 0, errors.New("telegram chat ID is required")
	}
	return c.send(ctx, strconv.FormatInt(chat, 10), text, keys)
}

func (c *Client) send(ctx context.Context, chat, text string, keys Keyboard) (int64, error) {
	payload := map[string]any{"chat_id": chat, "text": text, "parse_mode": "HTML", "link_preview_options": map[string]bool{"is_disabled": true}}
	if len(keys) > 0 {
		payload["reply_markup"] = markup{keys}
	}
	var result struct {
		ID int64 `json:"message_id"`
	}
	err := c.call(ctx, "sendMessage", payload, &result)
	if errors.Is(err, errParseEntities) {
		usePlainRetry(payload, text)
		err = c.call(ctx, "sendMessage", payload, &result)
	}
	if err == nil && result.ID <= 0 {
		err = c.protocolError()
	}
	return result.ID, err
}

func (c *Client) EditText(ctx context.Context, chat, id int64, text string, keys Keyboard) error {
	payload := map[string]any{"chat_id": chat, "message_id": id, "text": text, "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true}, "reply_markup": markup{nonNil(keys)}}
	var result any
	err := c.call(ctx, "editMessageText", payload, &result)
	if errors.Is(err, errParseEntities) {
		usePlainRetry(payload, text)
		err = c.call(ctx, "editMessageText", payload, &result)
	}
	return err
}

func usePlainRetry(payload map[string]any, text string) {
	delete(payload, "parse_mode")
	// Older formatted notices can contain literal angle-bracket nicknames.
	// Only flatten messages built by the new expandable-card format.
	if strings.Contains(text, "<blockquote expandable>") {
		payload["text"] = StripHTML(text)
	}
}
func (c *Client) EditMarkup(ctx context.Context, chat, id int64, keys Keyboard) error {
	var result any
	return c.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": chat, "message_id": id,
		"reply_markup": markup{nonNil(keys)}}, &result)
}

func nonNil(keys Keyboard) Keyboard {
	if keys == nil {
		return Keyboard{}
	}
	return keys
}

func (c *Client) Answer(ctx context.Context, id, text string) error {
	if runes := []rune(text); len(runes) > 200 {
		text = string(runes[:199]) + "…"
	}
	return c.boolean(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text})
}
func (c *Client) boolean(ctx context.Context, method string, payload any) error {
	var result bool
	err := c.call(ctx, method, payload, &result)
	if err == nil && !result {
		err = c.protocolError()
	}
	return err
}
