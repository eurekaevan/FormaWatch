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
	"formawatch/internal/domain"
	"formawatch/internal/httpx"
	"formawatch/internal/market"
	"formawatch/internal/metrics"
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

type Bot struct {
	Realtime         *scheduler.Realtime
	Config           config.Config
	Store            *storage.Store
	Market           *market.Client
	Out, Poll        *telegram.Client
	Log              *slog.Logger
	Version          string
	Destination      string
	BackupStatusPath string
	Started          time.Time
	Changed          chan<- struct{}
	Refresh          chan struct{}
	username         string
	limits           map[int64]*rate.Limiter
	mu               sync.Mutex
	polling, recent  string
	requested        time.Time
	quotes           chan quoteTask
	analysis         chan quoteTask
	quoteMu          sync.Mutex
	quoteJobs        map[storage.BotKey]runningQuote
}

type reply struct {
	Chat       int64
	Message    int64
	Callback   string
	Text       string
	Toast      string
	Keys       telegram.Keyboard
	Generation string
	NewMessage bool `json:",omitempty"`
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
	quotes, stopQuotes := b.startQuoteWorkers(ctx)
	defer stopQuotes()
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
				name, err := b.Out.Identity(ctx)
				if err != nil {
					return err
				}
				b.username = name
				registration = time.Now()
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
			updates, err := b.pollUpdates(ctx, offset, quotes)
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
				if err := b.deliver(ctx); err != nil {
					return err
				}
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
			b.Log.Warn("telegram_corrupt_reply_discarded", "update_id", id, "error", err)
			if delErr := b.Store.CompleteReply(ctx, b.Out.BotID(), id); delErr != nil {
				return delErr
			}
			continue
		}
		if result.Callback != "" {
			// Callback answers are best effort. A callback can expire before a durable
			// reply is sent, particularly after a process restart.
			_ = b.Out.Answer(ctx, result.Callback, result.Toast)
		}
		key := storage.BotKey{Bot: b.Out.BotID(), User: result.Chat, Chat: result.Chat}
		var sent int64
		if result.Text != "" {
			text := fitMessage(result.Text)
			message := result.Message
			if result.Generation != "" {
				nav, err := b.Store.Navigation(ctx, key)
				if err != nil {
					return err
				}
				if result.Generation != nav.Generation {
					if err := b.Store.CompleteReply(ctx, key.Bot, id); err != nil {
						return err
					}
					continue
				}
				if !result.NewMessage {
					message = nav.Message
				}
			}
			if result.NewMessage {
				message = 0
			}
			if message > 0 {
				err = b.Out.EditText(ctx, result.Chat, message, text, result.Keys)
				if errors.Is(err, telegram.ErrEditUnavailable) {
					sent, err = b.Out.SendKeyboard(ctx, result.Chat, text, result.Keys)
				}
			} else {
				sent, err = b.Out.SendKeyboard(ctx, result.Chat, text, result.Keys)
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
		if err := b.Store.CompleteNavigationReply(ctx, key, id, sent); err != nil {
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

func (b *Bot) handle(ctx context.Context, u telegram.Update) (result error) {
	defer metrics.Time(ctx, metrics.TelegramUpdate)()
	defer func() {
		if u.Callback != nil && result != nil && ctx.Err() == nil {
			metrics.Inc(ctx, metrics.CallbackErrors)
		}
	}()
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
	var quote *quoteTask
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
		var oldKeys telegram.Keyboard
		if !l.Allow() {
			if callback != "" {
				response.Toast = "操作太快，请稍候"
			} else if strings.TrimSpace(msg.Text) != "" {
				nav, err := b.Store.Navigation(ctx, key)
				if err != nil {
					return err
				}
				raw, err := b.Store.Session(ctx, key, now)
				if err != nil {
					return err
				}
				var last session
				if len(raw) > 0 {
					if err = json.Unmarshal(raw, &last); err != nil {
						b.Log.Warn("telegram_corrupt_session_reset", "user", key.User, "error", err)
						last = navigatorSession()
					}
				}
				response.Generation = nav.Generation
				if msg.ID > 0 && nav.Message > 0 && msg.ID > nav.Message+1 {
					response.NewMessage = true
				}
				response.Text = "操作太快，请稍候再试。"
				if last.LastText != "" {
					response.Text = fitMessage(response.Text + "\n\n" + last.LastText)
					response.Keys = last.LastKeys
				}
			}
		} else {
			raw, err := b.Store.Session(ctx, key, now)
			if err != nil {
				return err
			}
			var session session
			corrupt := false
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &session); err != nil {
					b.Log.Warn("telegram_corrupt_session_reset", "user", key.User, "error", err)
					session = navigatorSession()
					corrupt = true
				}
			}
			nav, err := b.Store.Navigation(ctx, key)
			if err != nil {
				return err
			}
			oldKeys = session.LastKeys
			i := interaction{bot: b, key: key, now: now, session: session, result: response, nav: nav, save: corrupt}
			if raw != nil && session.Version != sessionVersion {
				i.session = navigatorSession()
				i.save = true
			}
			if callback != "" {
				i.callbackMessage = msg.ID
				err = i.callback(ctx, data)
			} else {
				if msg.ID > 0 && nav.Message > 0 && msg.ID > nav.Message+1 {
					i.result.NewMessage = true
				}
				err = i.input(ctx, msg.Text)
			}
			if err != nil {
				return err
			}
			action.SaveSession, action.Preference, action.Rule = i.save, i.pref, i.change
			action.Trade = i.tradeChange
			action.Digest = i.digest
			if i.tradeChange != nil {
				action.ResolveTrade = func(err error) ([]byte, []byte, error) {
					_ = i.view(tradeError(err), "menu", []choice{button("我的交易", "cmd trade"), button("主菜单", "cmd start")})
					return i.marshal()
				}
			}
			action.Collections, action.Batch = i.collections, i.batch
			action.RealtimeEnabled = i.realtimeEnabled
			if i.result.Text != "" {
				i.result.Generation = token()
				action.Generation = i.result.Generation
			}
			if i.resolveRule != nil {
				action.ResolveRule = func(r domain.Rule) ([]byte, []byte, error) {
					i.resolveRule(r)
					return i.marshal()
				}
			}
			if i.resolveBatch != nil {
				action.ResolveBatch = func(ok, conflict int) ([]byte, []byte, error) {
					i.resolveBatch(ok, conflict)
					return i.marshal()
				}
			}
			if i.save && i.session.Step != "" {
				action.Session, err = json.Marshal(i.session)
				if err != nil {
					return err
				}
			}
			if (i.quoteRequested || i.orderRequested || i.analysisKind != "") && b.quotes != nil {
				quote = &quoteTask{page: i, update: u.ID}
			}
			response = i.result
		}
		if response.Text != "" || response.Callback != "" {
			action.Reply, _ = json.Marshal(response)
			action.Conflict, _ = json.Marshal(reply{Chat: key.Chat, Callback: callback, Generation: response.Generation, NewMessage: response.NewMessage, Text: "规则已更新或删除。请使用 /list 获取最新规则。", Keys: oldKeys})
			action.LimitReply, _ = json.Marshal(reply{Chat: key.Chat, Callback: callback, Generation: response.Generation, NewMessage: response.NewMessage, Text: "达到监控数量上限。", Keys: oldKeys})
		}
	}
	changed, err := b.Store.CommitUpdate(ctx, id, u.ID, action, time.Now())
	if err == nil && action.Generation != "" && b.quotes != nil {
		b.cancelQuote(action.Key, "")
		if quote != nil {
			taskCtx, cancel := context.WithCancel(ctx)
			quote.ctx = taskCtx
			job := runningQuote{generation: action.Generation, cancel: cancel}
			if quote.heavy() {
				job.kind, job.queuedAt = quote.page.analysisKind, time.Now()
			}
			b.registerQuote(action.Key, job)
			if !b.enqueueQuote(*quote) {
				err = b.finishQuote(ctx, *quote, "分析队列已满，请稍后重试。")
			}
		}
	}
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

func (b *Bot) NotificationText(ctx context.Context, chat int64, text string) string {
	if chat <= 0 {
		return text
	}
	key := storage.BotKey{Bot: b.Out.BotID(), User: chat, Chat: chat}
	return (&interaction{bot: b, key: key}).localizedNotice(ctx, text)
}

func (i *interaction) localizedNotice(ctx context.Context, text string) string {
	lines := strings.Split(text, "\n")
	for n, line := range lines {
		for _, marker := range []string{"采集时间</b>：", "采集时间："} {
			prefix, rest, ok := strings.Cut(line, marker)
			if !ok {
				continue
			}
			trimmed := strings.TrimSpace(rest)
			suffix := ""
			if cut, hadQuote := strings.CutSuffix(trimmed, "</blockquote>"); hadQuote {
				trimmed = strings.TrimSpace(cut)
				suffix = "</blockquote>"
			}
			if at, err := time.Parse(time.RFC3339, trimmed); err == nil {
				lines[n] = prefix + marker + at.In(i.location(ctx)).Format("2006-01-02 15:04:05 MST") + suffix
			}
			break
		}
	}
	return strings.Join(lines, "\n")
}

func (b *Bot) NotificationKeys(ctx context.Context, chat int64, n storage.Notification, text string) telegram.Keyboard {
	id, slug, newLow := n.RuleID, n.Slug, n.NewLow
	if id == "" || chat <= 0 || !b.allowed(telegram.User{ID: chat}, telegram.Chat{ID: chat, Type: "private"}) {
		return nil
	}
	key := token()
	err := b.Store.SaveCallback(ctx, b.Out.BotID(), key, chat, storage.CallbackBinding{RuleID: id, Revision: n.Revision, EventID: n.EventID, EventKind: n.EventKind}, time.Now().Add(7*24*time.Hour))
	if err != nil {
		b.Log.Warn("telegram_notification_buttons_unavailable")
		return nil
	}
	prefix := "n:" + key + ":"
	r, ruleErr := b.Store.Rule(ctx, id, false)
	edit := telegram.Button{Text: "🎯 修改目标价", Data: prefix + "target"}
	switch {
	case newLow || ruleErr == nil && r.WatchMode() == domain.NewLow:
		edit = telegram.Button{Text: "🔄 重置最低纪录", Data: prefix + "reset-low"}
	case ruleErr == nil && r.WatchMode() == domain.NewHigh:
		edit = telegram.Button{Text: "🔄 重置最高纪录", Data: prefix + "reset-high"}
	case ruleErr == nil && r.WatchMode().Intelligent():
		edit = telegram.Button{Text: "⚙️ 调整设置", Data: prefix + "edit"}
	}
	label := "✅ 已购入"
	if ruleErr == nil && r.Side == "buy" {
		label = "✅ 已售出"
	}
	keys := telegram.Keyboard{
		{{Text: "🔄 刷新价格", Data: prefix + "price"}, {Text: "📋 查看监控", Data: prefix + "detail"}},
		{edit, {Text: "⏸ 暂停监控", Data: prefix + "pause"}, {Text: label, Data: prefix + "complete"}},
		{{Text: "🌐 Warframe Market", URL: itemURL(slug)}},
	}
	for _, line := range strings.Split(text, "\n") {
		plain := strings.TrimSpace(telegram.StripHTML(line))
		if strings.HasPrefix(plain, "/w ") && utf16Len(plain) <= 256 {
			keys[2] = append(keys[2], telegram.Button{Text: "📋 复制联系指令", Copy: &telegram.CopyText{Text: plain}})
			break
		}
	}
	return keys
}

func parseInt(raw string) (int, bool) { n, err := strconv.Atoi(raw); return n, err == nil }

func utf16Len(text string) int { return telegram.UTF16Len(text) }

// fitMessage caps outgoing HTML text within Telegram's 4096 UTF-16 code unit limit.
func fitMessage(text string) string {
	return telegram.FitHTML(text, 4096, "\n…（内容过长已截断）")
}

func esc(s string) string { return telegram.Escape(s) }

func markSelected(active bool, label string) string {
	if active {
		return "✓ " + label
	}
	return label
}

func lifecycleIcon(r domain.Rule) string {
	switch r.Lifecycle() {
	case "active":
		return "🟢"
	case "paused":
		return "⏸"
	case "completed":
		return "✅"
	default:
		return "🗑"
	}
}

func safeStoredNotice(text string) string {
	if strings.Contains(text, "<b>") || strings.Contains(text, "<blockquote>") {
		return text
	}
	return esc(text)
}
