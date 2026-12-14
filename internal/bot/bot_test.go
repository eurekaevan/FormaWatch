package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/monitor"
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
	"formawatch/internal/testhttp"
)

const itemJSON = `{"id":"item","slug":"rolling_guard","maxRank":10,"i18n":{"en":{"name":"Rolling Guard"},"zh-hans":{"name":"翻滚防护"}}}`

func fixture(t testing.TB) (*Bot, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`[telegram]
 enabled=true
 interactive=true
 allowed_user_ids=[4294967297]
 allowed_chat_ids=[4294967297]
 search_page_size=1
 [market]
 order_source="top"
 `), 0600); err != nil {
		t.Fatal(err)
	}
	c, _, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(t.Context(), c.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var item, other market.CatalogItem
	if err := json.Unmarshal([]byte(itemJSON), &item); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(itemJSON, "rolling_guard", "second_guard")), &other); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceCatalog(t.Context(), []market.CatalogItem{item, other}, time.Now()); err != nil {
		t.Fatal(err)
	}
	client := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/item/rolling_guard":
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":`+itemJSON+`,"error":null}`)
		case r.URL.Path == "/v2/orders/item/rolling_guard/top" && r.URL.Query().Get("rank") == "0":
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":{"buy":[],"sell":[{"id":"good","type":"sell","rank":0,"platinum":8,"quantity":2,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"<Seller>","status":"online"}},{"id":"other","type":"sell","rank":10,"platinum":1,"quantity":2,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Mixed","status":"ingame"}}]},"error":null}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	out := telegram.New(testhttp.URL, "123:fake", "4294967297", client)
	return &Bot{Config: c, Store: db, Market: market.New(testhttp.URL, "test", c.HTTP, c.Market, client),
		Out: out, Poll: out, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "0.2.0",
		Started: time.Now(), Changed: make(chan struct{}, 1), Refresh: make(chan struct{}, 1), username: "forma"}, c.Database.Path
}

type dialogue struct {
	t  *testing.T
	b  *Bot
	id int64
}

const owner int64 = 4294967297

func (d *dialogue) send(text string) reply {
	return d.step(telegram.Update{Message: &telegram.Message{From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: owner, Type: "private"}, Text: text}})
}
func (d *dialogue) click(data string, user int64) reply {
	return d.step(telegram.Update{Callback: &telegram.Callback{ID: "callback", Data: data, From: telegram.User{ID: user}, Message: &telegram.Message{ID: 1, Chat: telegram.Chat{ID: owner, Type: "private"}}}})
}
func (d *dialogue) step(u telegram.Update) reply {
	d.t.Helper()
	d.id++
	u.ID = d.id
	ctx := d.t.Context()
	if err := d.b.handle(ctx, u); err != nil {
		d.t.Fatal(err)
	}
	id, raw, err := d.b.Store.PendingReply(ctx, d.b.Out.BotID(), time.Now())
	if err != nil {
		d.t.Fatal(err)
	}
	var result reply
	if len(raw) != 0 {
		if id != d.id {
			d.t.Fatalf("reply for %d, want %d", id, d.id)
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			d.t.Fatal(err)
		}
		if err := d.b.Store.CompleteReply(ctx, d.b.Out.BotID(), id); err != nil {
			d.t.Fatal(err)
		}
	}
	return result
}
func (d *dialogue) button(r reply, label string) string {
	d.t.Helper()
	for _, row := range r.Keys {
		for _, key := range row {
			if strings.Contains(key.Text, label) {
				if len(key.Data) > 64 {
					d.t.Fatal("oversized callback")
				}
				return key.Data
			}
		}
	}
	d.t.Fatalf("button %q absent from %q", label, r.Text)
	return ""
}

func TestConversationAuthorizationPaginationAndRateLimit(t *testing.T) {
	b, _ := fixture(t)
	d := dialogue{t: t, b: b}
	menu := d.send("/start@forma")
	old := d.button(menu, "搜索商品")
	if r := d.click(old, 99); r.Text != "" || r.Toast != "" {
		t.Fatal("unauthorized callback returned business information")
	}
	if r := d.step(telegram.Update{Message: &telegram.Message{From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: owner, Type: "group"}, Text: "/status"}}); r.Text != "" {
		t.Fatal("group authorized")
	}
	d.click(old, owner)
	search := d.send("翻滚")
	if d.button(search, "下一页") == "" {
		t.Fatal("missing pagination")
	}
	nextPage := d.click(d.button(search, "下一页"), owner)
	if !strings.Contains(nextPage.Text, "2/2") {
		t.Fatal(nextPage.Text)
	}
	for n := 2; n < 8; n++ {
		label := "上一页"
		if n%2 == 1 {
			label = "下一页"
		}
		nextPage = d.click(d.button(nextPage, label), owner)
		if nextPage.Toast != "" {
			t.Fatal("premature button limit", nextPage)
		}
	}
	if r := d.click(d.button(nextPage, "上一页"), owner); r.Toast != "操作太快，请稍候" {
		t.Fatal("expected per-user rate limiting", r)
	}
	if r := d.send("/start"); !strings.Contains(r.Text, "FormaWatch") {
		t.Fatal("button usage blocked text", r)
	}
}

func TestWatchWizardAndNotifications(t *testing.T) {
	b, path := fixture(t)
	d := dialogue{t: t, b: b}
	scriptedSend := func(text string) reply { b.limits = nil; return d.send(text) }
	scriptedClick := func(data string) reply { b.limits = nil; return d.click(data, owner) }
	scriptedSend("/watch")
	search := scriptedSend("ROLLNG guard")
	rank := scriptedClick(d.button(search, "Rolling Guard"))
	mode := scriptedClick(d.button(rank, "0"))
	side := scriptedClick(d.button(mode, "固定目标价格"))
	scriptedClick(d.button(side, "卖单"))
	if r := scriptedSend("invalid"); !strings.Contains(r.Text, "整数") {
		t.Fatal(r.Text)
	}
	filters := scriptedSend("15")
	save := d.button(filters, "保存监控")
	if r := scriptedClick(save); !strings.Contains(r.Text, "已添加") {
		t.Fatal(r.Text)
	}
	if r := scriptedClick(save); r.Toast == "" {
		t.Fatal("old confirm accepted")
	}
	rules, err := b.Store.Rules(t.Context())
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules=%v error=%v", rules, err)
	}
	r := rules[0]
	if r.Rank == nil || *r.Rank != 0 || r.Target != 15 || r.Side != "sell" || !r.Enabled {
		t.Fatalf("%+v", r)
	}
	replay := telegram.Update{ID: d.id - 1, Message: &telegram.Message{From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: owner, Type: "private"}, Text: "/pause " + r.ID}}
	if err := b.handle(t.Context(), replay); err != nil {
		t.Fatal(err)
	}
	keys := b.NotificationKeys(t.Context(), owner, storage.Notification{RuleID: r.ID, Revision: r.Revision, Slug: r.Slug, NewLow: false}, "sample\n/w Player Hi!")
	if len(keys) != 3 || keys[0][0].Copy == nil {
		t.Fatal(keys)
	}
	edit := scriptedClick(keys[2][0].Data)
	if !strings.Contains(edit.Text, "目标") {
		t.Fatal(edit.Text)
	}
	if response := scriptedSend("12"); !strings.Contains(response.Text, "已更新") {
		t.Fatal(response.Text)
	}
	if response := scriptedClick(keys[2][1].Data); response.Toast == "" {
		t.Fatal("stale notification accepted")
	}
	scriptedSend("/pause " + r.ID)
	db, err := storage.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	b.Store = db
	rules, err = db.Rules(t.Context())
	if err != nil || len(rules) != 1 || rules[0].Enabled || rules[0].Target != 12 || rules[0].Revision != 3 {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
	offset, _, err := db.Offset(t.Context(), b.Out.BotID())
	if err != nil || offset != d.id+1 {
		t.Fatalf("offset=%d err=%v", offset, err)
	}
	scriptedSend("/resume " + r.ID)
	confirmation := scriptedSend("/unwatch " + r.ID)
	scriptedClick(d.button(confirmation, "确认删除"))
	rules, err = db.Rules(t.Context())
	if err != nil || len(rules) != 0 {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
}

func TestPriceOneRankAndCommandParsing(t *testing.T) {
	b, _ := fixture(t)
	d := dialogue{t: t, b: b}
	if cmd, args, ok := splitCommand("/PRICE@forma rolling_guard 0", "Forma"); !ok || cmd != "price" || len(args) != 2 {
		t.Fatalf("%s %v %t", cmd, args, ok)
	}
	if r := d.send("/price@another rolling_guard 0"); r.Text != "" {
		t.Fatal(r.Text)
	}
	if r := d.send("/price rolling_guard wrong"); !strings.Contains(r.Text, "0–10") {
		t.Fatal(r.Text)
	}
	r := d.send("/price rolling_guard 0")
	if strings.Contains(r.Text, "Mixed") || !strings.Contains(r.Text, "最低卖价 8 p") || !strings.Contains(r.Text, "/top 有限订单样本") ||
		!strings.Contains(r.Text, "平台状态挂牌价</b> · 全部状态 · /top 有限样本") ||
		!strings.Contains(r.Text, "网站在线 · 最低卖价 8 p（1 单）") ||
		!strings.Contains(r.Text, "&lt;Seller&gt; · 网站在线") || strings.Contains(r.Text, "<Seller>") {
		t.Fatal(r.Text)
	}
}

func TestPollingRecoversAndPersistsOffset(t *testing.T) {
	b, _ := fixture(t)
	b.Config.HTTP.RetryBase.Duration = time.Millisecond
	b.Config.HTTP.RetryMax.Duration = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var polls atomic.Int32
	checked := make(chan struct{})
	h := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot123:fake/getWebhookInfo":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"url":""}}`)
		case "/bot123:fake/getMe":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"username":"forma","is_bot":true}}`)
		case "/bot123:fake/setMyCommands":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot123:fake/sendMessage":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":5}}`)
		case "/bot123:fake/getUpdates":
			var payload struct {
				Offset  int64
				Timeout int
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Timeout != 30 {
				t.Errorf("bad long poll %+v %v", payload, err)
			}
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				_, _ = fmt.Fprint(w, `{"ok":true,"result":[{"update_id":10,"message":{"message_id":5,"from":{"id":4294967297},"chat":{"id":4294967297,"type":"private"},"text":"/start"}},{"update_id":10}]}`)
			default:
				if payload.Offset != 11 {
					t.Errorf("offset=%d", payload.Offset)
				}
				close(checked)
				<-r.Context().Done()
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	b.Out = telegram.New(testhttp.URL, "123:fake", "4294967297", h)
	b.Poll = b.Out
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	select {
	case <-checked:
	case <-time.After(3 * time.Second):
		t.Fatal("poller failed to recover")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("poller did not shut down")
	}
}

func TestTelegramRuleStartsSchedulerAndQueuesAlert(t *testing.T) {
	b, _ := fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	changed := make(chan struct{}, 1)
	b.Changed = changed
	engine := monitor.Engine{Store: b.Store, Market: b.Market, Log: b.Log, MetadataTTL: time.Hour, Destination: "chat"}
	workDone := make(chan error, 1)
	stopped := make(chan error, 1)
	go func() {
		stopped <- scheduler.RunDynamic(ctx, nil, 1, changed, b.Store.Rules, func(ctx context.Context, rules []domain.Rule) error {
			err := engine.Check(ctx, rules)
			workDone <- err
			return err
		}, nil)
	}()
	defer func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Error("workers did not shut down")
		}
	}()
	d := dialogue{t: t, b: b}
	if r := d.send("/watch rolling_guard sell 15 0 status=any"); !strings.Contains(r.Text, "已添加") {
		t.Fatal(r.Text)
	}
	select {
	case err := <-workDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("watch rule was not scheduled")
	}
	n, _, err := b.Store.Claim(ctx, "chat", time.Now())
	if err != nil || n.ID == 0 || n.RuleID == "" || !strings.Contains(n.Text, "挂牌价：8") || strings.Contains(n.Text, "Mixed") {
		t.Fatalf("notification=%+v err=%v", n, err)
	}
	if keys := b.NotificationKeys(ctx, owner, n, n.Text); len(keys) < 2 || keys[1][0].Data == "" {
		t.Fatal(keys)
	}
}

func TestConfiguredWebhookDoesNotConsumeUpdates(t *testing.T) {
	b, _ := fixture(t)
	checked := make(chan struct{})
	h := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot123:fake/getWebhookInfo" {
			t.Errorf("unexpected Telegram method while webhook exists")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"url":"https://example.invalid/webhook"}}`)
		close(checked)
	})
	b.Out = telegram.New(testhttp.URL, "123:fake", "4294967297", h)
	b.Poll = b.Out
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	select {
	case <-checked:
	case <-time.After(time.Second):
		t.Fatal("webhook not checked")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("webhook wait did not stop")
	}
}

func TestNewLowWizardAndResetConfirmation(t *testing.T) {
	b, _ := fixture(t)
	d := dialogue{t: t, b: b}
	send := func(text string) reply { b.limits = nil; return d.send(text) }
	click := func(result reply, label string) reply { b.limits = nil; return d.click(d.button(result, label), owner) }
	send("/watch")
	search := send("rolling guard")
	rank := click(search, "Rolling Guard")
	mode := click(rank, "0")
	filters := click(mode, "新低价监控")
	if !strings.Contains(filters.Text, "完整可见卖单") || strings.Contains(filters.Text, "请输入目标价格") {
		t.Fatal(filters.Text)
	}
	if r := click(filters, "保存监控"); !strings.Contains(r.Text, "已添加") {
		t.Fatal(r.Text)
	}
	rules, err := b.Store.Rules(t.Context())
	if err != nil || len(rules) != 1 || rules[0].Target != 0 || rules[0].WatchMode() != domain.NewLow || rules[0].Source != "all" || rules[0].Status != "online" {
		t.Fatal(rules, err)
	}
	r := rules[0]
	sample := domain.Order{ID: "seller-order", User: domain.User{Name: "Seller", Status: "ingame"}, Side: "sell", Rank: r.Rank, Platinum: 100, Quantity: 1}
	if _, err := b.Store.Observe(t.Context(), r, domain.Item{Slug: r.Slug}, "test", []domain.Order{sample}, time.Now(), "", false); err != nil {
		t.Fatal(err)
	}
	detail := send("/list " + r.ID)
	if !strings.Contains(detail.Text, "历史观测最低 100 p") {
		t.Fatal(detail.Text)
	}
	confirmation := click(detail, "重置最低纪录")
	if s, err := b.Store.LowState(t.Context(), r.ID); err != nil || s.Lowest != 100 {
		t.Fatal(s, err)
	}
	if !strings.Contains(click(confirmation, "确认").Text, "已重置") {
		t.Fatal("reset did not commit")
	}
	if s, err := b.Store.LowState(t.Context(), r.ID); err != nil || s.Initial != 0 {
		t.Fatal(s, err)
	}
	if response := send("/watch rolling_guard new_low 0"); !strings.Contains(response.Text, "已有等价监控") {
		t.Fatal(response.Text)
	}
	if response := send("/watch rolling_guard new_low 1"); !strings.Contains(response.Text, "已添加新低价") {
		t.Fatal(response.Text)
	}
	edit := send("/edit " + r.ID + " status=ingame")
	if !strings.Contains(edit.Text, "可比性") {
		t.Fatal(edit.Text)
	}
}

func TestRevokedReplyDiscardedBeforeCallbackOrMessage(t *testing.T) {
	b, _ := fixture(t)
	ctx := t.Context()
	b.Out = telegram.New(testhttp.URL, "123:fake", "4294967297", testhttp.Client(func(http.ResponseWriter, *http.Request) {
		t.Error("sent a reply after authorization was revoked")
	}))
	if err := b.handle(ctx, telegram.Update{ID: 1, Message: &telegram.Message{
		Chat: telegram.Chat{ID: owner, Type: "private"}, From: &telegram.User{ID: owner}, Text: "/start",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := b.Store.PendingReply(ctx, b.Out.BotID(), time.Now()); err != nil || len(raw) == 0 {
		t.Fatal("expected pending reply", err)
	}
	b.Config.Telegram.AllowedUserIDs = nil
	if err := b.deliver(ctx); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := b.Store.PendingReply(ctx, b.Out.BotID(), time.Now()); err != nil || len(raw) != 0 {
		t.Fatal("revoked reply still queued", err)
	}
}
