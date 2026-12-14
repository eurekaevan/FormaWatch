package bot

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	limits           map[rateKey]*rate.Limiter
	failedUpdate     int64
	failures         int
	mu               sync.Mutex
	polling, recent  string
	requested        time.Time
	quotes           chan quoteTask
	analysis         chan quoteTask
	quoteMu          sync.Mutex
	quoteJobs        map[storage.BotKey]runningQuote
}

type rateKey struct {
	user   int64
	button bool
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
	b.limits = make(map[rateKey]*rate.Limiter)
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
		if !b.allowed(telegram.User{ID: result.Chat}, telegram.Chat{ID: result.Chat, Type: "private"}) {
			if err := b.Store.CompleteReply(ctx, b.Out.BotID(), id); err != nil {
				return err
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
		// Standalone notices must not redirect a pending quote to the notice.
		if result.Generation == "" {
			sent = 0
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

// Updates are consumed serially. A malformed update must not block the queue,
// but a shared database or network outage is never a reason to discard it.
func (b *Bot) handle(ctx context.Context, u telegram.Update) error {
	if u.ID != b.failedUpdate {
		b.failedUpdate, b.failures = u.ID, 0
	}
	err := b.processUpdate(ctx, u)
	if err == nil {
		b.failures = 0
		return nil
	}
	var dbErr interface{ Code() int }
	var httpErr *httpx.Error
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, sql.ErrConnDone) || errors.As(err, &dbErr) || errors.As(err, &httpErr) {
		return err
	}
	b.failures++
	b.Log.Warn("telegram_update_failed", "update_id", u.ID, "attempt", b.failures, "error_type", fmt.Sprintf("%T", err))
	if b.failures < 3 {
		return err
	}
	if _, commitErr := b.Store.CommitUpdate(ctx, b.Out.BotID(), u.ID, storage.BotAction{}, time.Now()); commitErr != nil {
		return commitErr
	}
	b.Log.Error("telegram_update_skipped", "update_id", u.ID, "attempts", b.failures)
	return nil
}

func (b *Bot) processUpdate(ctx context.Context, u telegram.Update) (result error) {
	defer metrics.Time(ctx, metrics.TelegramUpdate)()
	defer func() {
		if r := recover(); r != nil {
			result = fmt.Errorf("telegram update panic: %T", r)
			b.Log.Error("telegram_update_panic", "update_id", u.ID, "panic_type", fmt.Sprintf("%T", r))
		}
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
	preserveJob := false
	if msg != nil && b.allowed(user, msg.Chat) {
		key := storage.BotKey{Bot: id, User: user.ID, Chat: msg.Chat.ID}
		action.Key, action.Expires = key, now.Add(b.Config.Telegram.ConversationTTL.Duration)
		if b.limits == nil {
			b.limits = make(map[rateKey]*rate.Limiter)
		}
		bucket := rateKey{user.ID, callback != ""}
		l := b.limits[bucket]
		if l == nil {
			l = rate.NewLimiter(rate.Limit(b.Config.Telegram.CommandRate), 8)
			b.limits[bucket] = l
		}
		i := interaction{bot: b, key: key, now: now}
		i.english = i.locale(ctx) == "en"
		response := reply{Chat: key.Chat, Callback: callback, NewMessage: callback == ""}
		if b.failures == 0 && !l.Allow() {
			if callback != "" {
				response.Toast = i.ui("操作太快，请稍候")
			} else if strings.TrimSpace(msg.Text) != "" {
				response.Text = i.ui("操作太快，请稍候再试。")
				response.Keys = telegram.Keyboard{{{Text: i.ui("🏠 主菜单"), Data: "nav:new:cmd start"}}}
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
			i.session, i.result, i.nav, i.save = session, response, nav, corrupt
			if raw != nil && session.Version != sessionVersion {
				i.session = navigatorSession()
				i.save = true
			}
			if callback != "" {
				b.quoteMu.Lock()
				job, ok := b.quoteJobs[key]
				b.quoteMu.Unlock()
				i.loading = ok && job.generation == nav.Generation
				i.callbackMessage = msg.ID
				err = i.callback(ctx, data)
				i.result.Toast = i.ui(i.result.Toast)
			} else {
				err = i.input(ctx, msg.Text)
			}
			if err != nil {
				return err
			}
			action.SaveSession, action.Preference, action.Rule = i.save, i.pref, i.change
			action.Digest = i.digest
			action.Collections, action.Batch = i.collections, i.batch
			action.RealtimeEnabled = i.realtimeEnabled
			if i.keepPage {
				if callback != "" {
					i.result.Generation = nav.Generation
				}
			} else if i.result.Text != "" {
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
			preserveJob = i.preserveJob
		}
		if response.Text != "" || response.Callback != "" {
			conflictKeys := telegram.Keyboard{{{Text: i.ui("📋 监控列表"), Data: "nav:new:cmd list"}, {Text: i.ui("🏠 主菜单"), Data: "nav:new:cmd start"}}}
			action.Reply, _ = json.Marshal(response)
			action.Conflict, _ = json.Marshal(reply{Chat: key.Chat, Callback: callback, NewMessage: true, Text: i.ui("规则已更新或删除。请使用 /list 获取最新规则。"), Keys: conflictKeys})
			action.LimitReply, _ = json.Marshal(reply{Chat: key.Chat, Callback: callback, NewMessage: true, Text: i.ui("达到监控数量上限。"), Keys: conflictKeys})
		}
	}
	changed, err := b.Store.CommitUpdate(ctx, id, u.ID, action, time.Now())
	if err == nil && action.Generation != "" && b.quotes != nil {
		cancelJob := !preserveJob
		if cancelJob && action.Rule != nil && !changed {
			if nav, navErr := b.Store.Navigation(ctx, action.Key); navErr == nil && nav.Generation != action.Generation {
				cancelJob = false
			}
		}
		if cancelJob {
			b.cancelQuote(action.Key, "")
		}
		if quote != nil {
			taskCtx, cancel := context.WithCancel(ctx)
			quote.ctx = taskCtx
			job := runningQuote{generation: action.Generation, cancel: cancel}
			if quote.heavy() {
				job.kind, job.queuedAt = quote.page.analysisKind, time.Now()
			}
			b.registerQuote(action.Key, job)
			if !b.enqueueQuote(*quote) {
				err = b.finishQuote(ctx, *quote, quote.page.tr("分析队列已满，请稍后重试。", "Analysis queue is full. Please try again later."))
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
	i := interaction{bot: b, key: key}
	i.english = i.locale(ctx) == "en"
	return i.localizedNotice(ctx, text)
}

var (
	noticePriceReplacer = strings.NewReplacer(
		"本轮最低挂牌价：", "Lowest ask: ",
		"当前挂牌价：", "Current price: ",
		"挂牌价：", "Price: ",
		"</b> / 笔（目标 ", "</b> (Target ",
		"</b> / 笔（", "</b> (",
		"</b> / 笔", "</b>",
		" 件）", "/trade)",
		"）", ")",
	)
	noticeDropReplacer = strings.NewReplacer(
		"<b>本次跌幅</b>：", "<b>This drop</b>: ",
		"<b>累计跌幅</b>：", "<b>Total drop</b>: ",
		"（", " (",
		"）", ")",
	)
	noticeMetaReplacer = strings.NewReplacer(
		"<b>价格基准</b>：此前观测最低 ", "<b>Baseline</b>: Previous low ",
		" · 初始监控 ", " · Initial ",
		"<b>此前基准</b>：", "<b>Previous baseline</b>: ",
		"<b>历史分布</b>：历史中位数 ", "<b>History</b>: Median ",
		" · 低于中位数 ", " · Below median ",
		"<b>触发分位 ", "<b>Trigger percentile ",
		"</b>：", "</b>: ",
		"<b>样本覆盖</b>：", "<b>Coverage</b>: ",
		" 天 · 有效样本 ", "d · Valid samples ",
		" · 时间覆盖 ", " · Time coverage ",
		"<b>Mod Rank</b>：", "<b>Mod Rank</b>: ",
		"<b>Rank</b>：", "<b>Rank</b>: ",
	)
	noticeReasons = map[string]string{
		"高于此前记录的最高买价": "Above previous record high bid",
		"严格低于窗口内最低卖价": "Strictly below window lowest ask",
		"首次进入异常低价区间": "Entered abnormal discount zone",
		"异常区间内进一步降价": "Further price drop in discount zone",
	}
	noticeStatuses = [][2]string{
		{"（游戏内在线）", " (In game)"},
		{"（网站在线）", " (Online)"},
		{"（离线）", " (Offline)"},
	}
)

func localizeNoticeLineEnglish(line string, zone *time.Location) string {
	if strings.HasPrefix(line, "<code>/w ") || strings.HasPrefix(line, "🔗 <a href=") {
		return line
	}
	switch line {
	case "⚠️ <b>FormaWatch · 市场访问受限（HTTP 403）</b>":
		return "⚠️ <b>FormaWatch · Market access limited (HTTP 403)</b>"
	case "<blockquote>Warframe Market API 返回 HTTP 403，已自动暂停请求。":
		return "<blockquote>Warframe Market API returned HTTP 403; requests are paused automatically."
	case "⚡ <b>实时发现</b> · <i>发现来源：实时新订单 · 确认来源：REST 市场快照</i>":
		return "⚡ <b>Real-time match</b> · <i>Detected: live order · Confirmed: REST market snapshot</i>"
	case "<i>⚡ 触发来源：实时事件触发检查 · 确认来源：REST 市场快照</i>":
		return "<i>⚡ Trigger: real-time event check · Confirmed: REST market snapshot</i>"
	case "<i>🔄 触发来源：实时连接恢复校准 · 确认来源：REST 市场快照</i>":
		return "<i>🔄 Trigger: reconnect sync · Confirmed: REST market snapshot</i>"
	}
	if _, rest, ok := strings.Cut(line, "试探恢复时间</b>：<code>"); ok {
		if stamp, _, closed := strings.Cut(rest, "</code>"); closed {
			if at, err := time.Parse(time.RFC3339, stamp); err == nil {
				return "🕒 <b>Probe resume</b>: low-rate probes resume after <code>" + at.In(zone).Format("2006-01-02 15:04:05 MST") + "</code>.</blockquote>"
			}
		}
		return line
	}
	if body, ok := strings.CutPrefix(line, "🔔 <b>"); ok {
		if item, matched := strings.CutSuffix(body, " · 卖单达标</b>"); matched {
			return "🔔 <b>" + item + " · Ask target met</b>"
		}
		if item, matched := strings.CutSuffix(body, " · 买单达标</b>"); matched {
			return "🔔 <b>" + item + " · Bid target met</b>"
		}
		return line
	}
	if body, ok := strings.CutPrefix(line, "📉 <b>新低价 · "); ok {
		body = strings.TrimPrefix(body, "简体中文名称暂无 / ")
		return "📉 <b>New low · " + body
	}
	for _, h := range [][2]string{
		{"📈 <b>历史新高 · ", "📈 <b>New high · "},
		{"📉 <b>滚动低价 · ", "📉 <b>Rolling low · "},
		{"🎯 <b>智能低价 · ", "🎯 <b>Smart low · "},
	} {
		if body, ok := strings.CutPrefix(line, h[0]); ok {
			return h[1] + body
		}
	}
	if strings.HasPrefix(line, "💰 <b>") {
		return noticePriceReplacer.Replace(line)
	}
	if strings.HasPrefix(line, "📊 <b>本次跌幅</b>：") {
		return noticeDropReplacer.Replace(line)
	}
	if body, ok := strings.CutPrefix(line, "💡 <i>"); ok {
		if reason, closed := strings.CutSuffix(body, "</i>"); closed {
			if en, found := noticeReasons[reason]; found {
				return "💡 <i>" + en + "</i>"
			}
		}
		return line
	}
	for _, actor := range [][2]string{
		{"👤 <b>玩家</b>：", "👤 <b>Player</b>: "},
		{"👤 <b>卖家</b>：", "👤 <b>Seller</b>: "},
	} {
		rest, ok := strings.CutPrefix(line, actor[0])
		if !ok {
			continue
		}
		var playerPart, stockPrefix, stockRest string
		if left, right, split := strings.Cut(rest, " · 📦 <b>库存</b>："); split {
			playerPart, stockPrefix, stockRest = left, " · 📦 <b>Stock</b>: ", right
		} else if left, right, split := strings.Cut(rest, "· 可见库存 <code>"); split {
			playerPart, stockPrefix, stockRest = left, " · Visible stock <code>", right
		} else {
			return line
		}
		for _, st := range noticeStatuses {
			if prefix, matched := strings.CutSuffix(playerPart, st[0]); matched {
				playerPart = prefix + st[1]
				break
			}
		}
		if qty, tail, ok := strings.Cut(stockRest, "（每笔 "); ok {
			if unit, restTail, closed := strings.Cut(tail, " 件）"); closed {
				stockRest = qty + " (" + unit + "/trade)" + restTail
			}
		}
		return actor[1] + playerPart + stockPrefix + stockRest
	}
	if line == "<blockquote expandable>挂牌详情" {
		return "<blockquote expandable>Listing details"
	}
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
		formatted := trimmed
		if at, err := time.Parse(time.RFC3339, trimmed); err == nil {
			formatted = at.In(zone).Format("2006-01-02 15:04:05 MST")
		}
		enMarker := "Collected: "
		if strings.HasSuffix(marker, "</b>：") {
			enMarker = "Collected</b>: "
		}
		return prefix + enMarker + formatted + suffix
	}
	if strings.HasPrefix(line, "<blockquote expandable>📌 <b>价格基准</b>：") ||
		strings.HasPrefix(line, "<blockquote expandable>📊 <b>此前基准</b>：") ||
		strings.HasPrefix(line, "📈 <b>历史分布</b>：") ||
		strings.HasPrefix(line, "🎚 <b>触发分位 ") ||
		strings.HasPrefix(line, "🗂 <b>样本覆盖</b>：") ||
		strings.HasPrefix(line, "⭐ <b>Mod Rank</b>：") ||
		strings.HasPrefix(line, "⭐ <b>Rank</b>：") {
		return noticeMetaReplacer.Replace(line)
	}
	return line
}

func (i *interaction) localizedNotice(ctx context.Context, text string) string {
	lines := strings.Split(text, "\n")
	zone := i.location(ctx)
	if i.english {
		for n, line := range lines {
			lines[n] = localizeNoticeLineEnglish(line, zone)
		}
		return strings.Join(lines, "\n")
	}
	for n, line := range lines {
		if prefix, rest, ok := strings.Cut(line, "试探恢复时间</b>：<code>"); ok {
			stamp, tail, closed := strings.Cut(rest, "</code>")
			if at, err := time.Parse(time.RFC3339, stamp); closed && err == nil {
				lines[n] = prefix + "试探恢复时间</b>：<code>" + at.In(zone).Format("2006-01-02 15:04:05 MST") + "</code>" + tail
			}
			continue
		}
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
				lines[n] = prefix + marker + at.In(zone).Format("2006-01-02 15:04:05 MST") + suffix
			}
			break
		}
	}
	return strings.Join(lines, "\n")
}

func (b *Bot) NotificationKeys(ctx context.Context, chat int64, n storage.Notification, text string) telegram.Keyboard {
	if chat <= 0 || !b.allowed(telegram.User{ID: chat}, telegram.Chat{ID: chat, Type: "private"}) {
		return nil
	}
	i := interaction{bot: b, key: storage.BotKey{Bot: b.Out.BotID(), User: chat, Chat: chat}}
	i.english = i.locale(ctx) == "en"
	if n.Digest {
		return telegram.Keyboard{{
			{Text: i.ui("🔥 市场机会"), Data: "nav:new:screener"},
			{Text: i.ui("📰 简报设置"), Data: "nav:new:digest"},
			{Text: i.ui("🏠 主菜单"), Data: "nav:new:cmd start"},
		}}
	}
	id, slug, newLow := n.RuleID, n.Slug, n.NewLow
	if id == "" {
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
	keys := telegram.Keyboard{
		{{Text: "🌐 Warframe Market", URL: itemURL(slug)}},
		{{Text: "🔄 刷新价格", Data: prefix + "price"}, {Text: "📋 查看监控", Data: prefix + "detail"}},
		{edit, {Text: "⏸ 暂停监控", Data: prefix + "pause"}, {Text: "✅ 完成监控", Data: prefix + "complete", Style: telegram.Success}},
	}
	for _, line := range strings.Split(text, "\n") {
		plain := strings.TrimSpace(telegram.StripHTML(line))
		if strings.HasPrefix(plain, "/w ") && utf16Len(plain) <= 256 {
			keys[0] = append([]telegram.Button{{Text: "📋 复制联系指令", Style: telegram.Primary, Copy: &telegram.CopyText{Text: plain}}}, keys[0]...)
			break
		}
	}
	for _, row := range keys {
		for n := range row {
			row[n].Text = i.ui(row[n].Text)
		}
	}
	return keys
}

func parseInt(raw string) (int, bool) { n, err := strconv.Atoi(raw); return n, err == nil }

func utf16Len(text string) int { return telegram.UTF16Len(text) }

// fitMessage caps outgoing HTML text within Telegram's 4096 UTF-16 code unit limit.
func fitMessage(text string) string {
	return fitMessageLocalized(text, false)
}

func fitMessageLocalized(text string, english bool) string {
	suffix := "\n…（内容过长已截断）"
	if english {
		suffix = "\n… (truncated)"
	}
	return telegram.FitHTML(text, 4096, suffix)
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
	if strings.Contains(text, "<b>") || strings.Contains(text, "<blockquote>") || strings.Contains(text, "<blockquote expandable>") {
		return text
	}
	return esc(text)
}
