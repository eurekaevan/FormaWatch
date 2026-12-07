package bot

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"formawatch/internal/config"
	"formawatch/internal/httpx"
	"formawatch/internal/market"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

type Bot struct {
	Config          config.Config
	Store           *storage.Store
	Market          *market.Client
	Out, Poll       *telegram.Client
	Log             *slog.Logger
	Version         string
	Destination     string
	Started         time.Time
	Changed         chan<- struct{}
	Refresh         chan struct{}
	username        string
	limits          map[int64]*rate.Limiter
	mu              sync.Mutex
	polling, recent string
	requested       time.Time
}

type reply struct {
	Chat     int64
	Message  int64
	Callback string
	Text     string
	Toast    string
	Keys     telegram.Keyboard
}

func (b *Bot) state(polling, recent string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.polling = polling
	if recent != "" {
		b.recent = recent
	}
}

func (b *Bot) CatalogLoop(ctx context.Context) {
	fallback := time.Minute
	delay := time.Duration(0)
	at, err := b.Store.CatalogAt(ctx)
	if err == nil && !at.IsZero() {
		delay = max(0, time.Until(at.Add(b.Config.Telegram.CatalogInterval.Duration)))
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-b.Refresh:
		case <-timer.C:
		}
		q := b.query("", nil, "all")
		items, err := b.Market.Catalog(ctx, q)
		if err == nil {
			err = b.Store.ReplaceCatalog(ctx, items, time.Now())
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.Log.Warn("catalog_refresh_failed", "error", err)
			delay = fallback
			fallback = min(2*fallback, time.Hour)
		} else {
			b.Log.Info("catalog_refreshed", "items", len(items))
			delay = b.Config.Telegram.CatalogInterval.Duration
			fallback = time.Minute
		}
		timer.Reset(delay)
	}
}

func (b *Bot) Run(ctx context.Context) {
	id := b.Out.BotID()
	b.limits = make(map[int64]*rate.Limiter)
	checked := time.Time{}
	registered := false
	var registration time.Time
	var attempt int
	for ctx.Err() == nil {
		err := func() error {
			if time.Since(checked) >= time.Minute {
				active, err := b.Out.GetWebhookInfo(ctx)
				if err != nil {
					return err
				}
				if active {
					return errWebhook
				}
				checked = time.Now()
			}
			if !registered && time.Since(registration) >= time.Minute {
				registration = time.Now()
				name, err := b.Out.Identity(ctx)
				if err != nil {
					return err
				}
				b.username = name
				if err = b.Out.SetCommands(ctx, registry); err == nil {
					registered = true
				} else if ctx.Err() == nil {
					b.Log.Warn("telegram_command_registration_failed", "error", err)
				}
			}
			if err := b.deliver(ctx); err != nil {
				return err
			}
			offset, at, err := b.Store.Offset(ctx, id)
			if err != nil {
				return err
			}
			// Telegram can assign a new random update ID after a week without new updates.
			if !at.IsZero() && time.Since(at) >= 7*24*time.Hour {
				if err := b.Store.ResetOffset(ctx, id, at); err != nil {
					return err
				}
				offset = 0
			}
			b.state("long polling", "")
			updates, err := b.Poll.GetUpdates(ctx, offset, b.Config.Telegram.PollTimeout.Duration)
			if err != nil {
				return err
			}
			attempt = 0
			slices.SortFunc(updates, func(a, c telegram.Update) int {
				if a.ID < c.ID {
					return -1
				}
				if a.ID > c.ID {
					return 1
				}
				return 0
			})
			for _, u := range updates {
				if u.ID <= 0 || u.ID < offset || u.ID == 1<<63-1 {
					continue
				}
				if err := b.handle(ctx, u); err != nil {
					return err
				}
				offset = u.ID + 1
			}
			return nil
		}()
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		delay := httpx.Delay(b.Config.HTTP, attempt)
		summary := "database or command processing"
		var failure *httpx.Error
		switch {
		case errors.Is(err, errWebhook):
			summary = "webhook configured"
			delay = time.Minute
			checked = time.Time{}
		case errors.As(err, &failure):
			summary = failure.Error()
			delay = max(delay, failure.RetryAfter)
			if failure.Status == http.StatusConflict {
				delay = max(delay, time.Minute)
				checked = time.Time{}
				summary = "HTTP 409: competing consumer or webhook"
			}
		}
		b.state("backoff", summary)
		b.Log.Warn("telegram_poll_retry", "reason", summary, "delay", delay)
		attempt = min(attempt+1, 10)
		if httpx.Wait(ctx, delay) != nil {
			break
		}
	}
	b.state("stopped", "")
}

var errWebhook = errors.New("webhook configured")

func (b *Bot) deliver(ctx context.Context) error {
	for ctx.Err() == nil {
		id, raw, err := b.Store.PendingReply(ctx, b.Out.BotID(), time.Now())
		if err != nil || len(raw) == 0 {
			return err
		}
		var result reply
		if err := json.Unmarshal(raw, &result); err != nil {
			return err
		}
		if result.Callback != "" {
			// Callback answers are best effort. A callback can expire before a durable
			// reply is sent, particularly after a process restart.
			_ = b.Out.Answer(ctx, result.Callback, result.Toast)
		}
		if result.Text != "" {
			if result.Message > 0 {
				err = b.Out.EditText(ctx, result.Chat, result.Message, result.Text, result.Keys)
				var failure *httpx.Error
				if errors.As(err, &failure) && failure.Status == http.StatusBadRequest {
					_, err = b.Out.SendKeyboard(ctx, result.Chat, result.Text, result.Keys)
				}
			} else {
				_, err = b.Out.SendKeyboard(ctx, result.Chat, result.Text, result.Keys)
			}
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				var failure *httpx.Error
				if !errors.As(err, &failure) || failure.Retryable() {
					return err
				}
				b.Log.Warn("telegram_reply_failed", "error", failure)
			}
		}
		if err := b.Store.CompleteReply(ctx, b.Out.BotID(), id); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (b *Bot) allowed(user telegram.User, chat telegram.Chat) bool {
	t := b.Config.Telegram
	return !user.Bot && user.ID > 0 && user.ID == chat.ID && chat.Type == "private" &&
		slices.Contains(t.AllowedUserIDs, user.ID) && (len(t.AllowedChatIDs) == 0 || slices.Contains(t.AllowedChatIDs, chat.ID))
}

func (b *Bot) handle(ctx context.Context, u telegram.Update) error {
	now := time.Now()
	offset, _, err := b.Store.Offset(ctx, b.Out.BotID())
	if err != nil || u.ID < offset {
		return err
	}
	var user telegram.User
	var msg *telegram.Message
	var data, callback string
	switch {
	case u.Callback != nil:
		user, msg, data, callback = u.Callback.From, u.Callback.Message, u.Callback.Data, u.Callback.ID
	case u.Message != nil && u.Message.From != nil:
		user, msg = *u.Message.From, u.Message
	}
	id := b.Out.BotID()
	action := storage.BotAction{}
	if msg != nil && b.allowed(user, msg.Chat) {
		key := storage.BotKey{Bot: id, User: user.ID, Chat: msg.Chat.ID}
		action.Key, action.Expires = key, now.Add(b.Config.Telegram.ConversationTTL.Duration)
		if b.limits == nil {
			b.limits = make(map[int64]*rate.Limiter)
		}
		l := b.limits[user.ID]
		if l == nil {
			l = rate.NewLimiter(rate.Limit(b.Config.Telegram.CommandRate), 4)
			b.limits[user.ID] = l
		}
		response := reply{Chat: key.Chat, Callback: callback}
		if !l.Allow() {
			if callback != "" {
				response.Toast = "操作太快，请稍候"
			}
		} else {
			raw, err := b.Store.Session(ctx, key, now)
			if err != nil {
				return err
			}
			var session session
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &session); err != nil {
					return err
				}
			}
			i := interaction{bot: b, key: key, now: now, session: session, result: response}
			if callback != "" {
				i.result.Message = msg.ID
				err = i.callback(ctx, data)
			} else {
				err = i.input(ctx, msg.Text)
			}
			if err != nil {
				return err
			}
			action.SaveSession, action.Preference, action.Rule = i.save, i.pref, i.change
			if i.save && i.session.Step != "" {
				action.Session, err = json.Marshal(i.session)
				if err != nil {
					return err
				}
			}
			response = i.result
		}
		if response.Text != "" || response.Callback != "" {
			action.Reply, _ = json.Marshal(response)
			action.Conflict, _ = json.Marshal(reply{Chat: key.Chat, Callback: callback, Text: "规则已更新或删除。请使用 /list 获取最新规则。"})
			action.LimitReply, _ = json.Marshal(reply{Chat: key.Chat, Callback: callback, Text: "达到监控数量上限。"})
		}
	}
	changed, err := b.Store.CommitUpdate(ctx, id, u.ID, action, time.Now())
	if changed {
		select {
		case b.Changed <- struct{}{}:
		default:
		}
	}
	return err
}

func splitCommand(input, username string) (string, []string, bool) {
	fields := strings.Fields(input)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return "", nil, false
	}
	name, target, _ := strings.Cut(strings.TrimPrefix(fields[0], "/"), "@")
	if target != "" && !strings.EqualFold(target, username) {
		return "", nil, true
	}
	return strings.ToLower(name), fields[1:], true
}

func token() string { return rand.Text()[:20] }

func (b *Bot) NotificationKeys(ctx context.Context, chat int64, id string, rev int64, slug, text string, newLow bool) telegram.Keyboard {
	if id == "" || chat <= 0 || !b.allowed(telegram.User{ID: chat}, telegram.Chat{ID: chat, Type: "private"}) {
		return nil
	}
	key := token()
	err := b.Store.SaveCallback(ctx, b.Out.BotID(), key, chat, id, rev, time.Now().Add(7*24*time.Hour))
	if err != nil {
		b.Log.Warn("telegram_notification_buttons_unavailable")
		return nil
	}
	prefix := "n:" + key + ":"
	edit := telegram.Button{Text: "修改目标价", Data: prefix + "target"}
	if newLow {
		edit = telegram.Button{Text: "重置最低纪录", Data: prefix + "reset-low"}
	}
	keys := telegram.Keyboard{
		{{Text: "当前价格", Data: prefix + "price"}, {Text: "查看规则", Data: prefix + "detail"}},
		{edit, {Text: "暂停规则", Data: prefix + "pause"}},
		{{Text: "Warframe Market", URL: itemURL(slug)}},
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "/w ") && len([]rune(line)) <= 256 {
			keys[2] = append(keys[2], telegram.Button{Text: "复制联系指令", Copy: &telegram.CopyText{Text: line}})
			break
		}
	}
	return keys
}

func parseInt(raw string) (int, bool) { n, err := strconv.Atoi(raw); return n, err == nil }
