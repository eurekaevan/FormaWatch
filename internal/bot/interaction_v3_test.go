package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
	"formawatch/internal/testhttp"
)

func interactionFixture(t *testing.T) (*Bot, *dialogue) {
	t.Helper()
	b, _ := fixture(t)
	var items []market.CatalogItem
	err := json.Unmarshal([]byte(`[
	{"id":"set","slug":"burston_prime_set","i18n":{"en":{"name":"Burston Prime Set"},"zh-hans":{"name":"伯斯顿 Prime 整套"}}},
	{"id":"mod","slug":"rolling_guard","maxRank":10,"i18n":{"en":{"name":"Rolling Guard"},"zh-hans":{"name":"翻滚防护"}}},
	{"id":"variant","slug":"relic","maxCharges":3,"subtypes":["a","b"],"i18n":{"en":{"name":"Test Relic"}}}]`), &items)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Store.ReplaceCatalog(t.Context(), items, time.Now()); err != nil {
		t.Fatal(err)
	}
	b.Config.Telegram.CommandRate = 5
	return b, &dialogue{t: t, b: b}
}

func (d *dialogue) text(text string) reply {
	d.t.Helper()
	d.b.limits = nil
	return d.send(text)
}
func (d *dialogue) press(r reply, label string) reply {
	d.t.Helper()
	d.b.limits = nil
	return d.click(d.button(r, label), owner)
}

func FuzzCallbackData(f *testing.F) {
	const sessionToken = "session-token"
	f.Add("s:"+sessionToken+":0", true)
	f.Add("s:"+sessionToken+":0", false)
	f.Add("s:"+sessionToken+":-1", true)
	f.Add("s:"+sessionToken+":18446744073709551616", true)
	f.Add("n:unknown:complete", true)
	f.Add("nav:open:cmd start", true)
	f.Add("nav:open:cmd help", true)
	f.Add("nav:open:cmd help", false)
	f.Add("nav:new:cmd help", false)
	f.Add("nav:new:cmd pause", true)
	f.Add("s:"+strings.Repeat("a", 63)+":0", true)

	b, _ := fixture(f)
	f.Fuzz(func(t *testing.T, data string, currentMessage bool) {
		if len(data) > 4096 {
			t.Skip()
		}
		i := interaction{bot: b, key: storage.BotKey{Bot: "fixture", Chat: 42}, now: time.Now()}
		i.session.Token, i.session.Actions = sessionToken, []string{"cmd help"}
		i.nav.Message = 7
		if currentMessage {
			i.callbackMessage = i.nav.Message
		}
		if err := i.callback(t.Context(), data); err != nil {
			t.Fatal(err)
		}
		suffix, sessionRoute := strings.CutPrefix(data, "s:"+sessionToken+":")
		index, err := strconv.ParseInt(suffix, 10, 64)
		wantNavigation := currentMessage && sessionRoute && len(data) <= 64 && err == nil && index == 0
		route, action, _ := strings.Cut(strings.TrimPrefix(data, "nav:"), ":")
		if strings.HasPrefix(data, "nav:") && navigationAction(action) {
			wantNavigation = route == "new" || currentMessage && route == "open"
		}
		if wantNavigation {
			if !i.save || i.result.Text == "" || len(i.result.Keys) == 0 || i.result.Toast != "" {
				t.Fatal("valid callback did not open the bound page")
			}
		} else if i.save || i.result.Toast == "" || i.result.Text != "" {
			t.Fatal("invalid callback changed the current page")
		}
	})
}

func TestItemFirstQuickWatchAndPreferences(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	item := d.text("伯斯顿 Prime 整套")
	if !strings.Contains(item.Text, "市场暂不可用") {
		t.Fatal(item.Text)
	}
	old := d.button(item, "盯新低价")
	created := d.press(item, "盯新低价")
	if !strings.Contains(created.Text, "等待首次有效价格采样") {
		t.Fatal(created.Text)
	}
	b.limits = nil
	if replay := d.click(old, owner); replay.Toast == "" {
		t.Fatal("previous navigation button accepted")
	}
	rules, err := b.Store.Rules(ctx)
	if err != nil || len(rules) != 1 || !rules[0].Enabled || rules[0].WatchMode() != domain.NewLow || rules[0].Interval != time.Minute {
		t.Fatal(rules, err)
	}
	original := rules[0]
	state, err := b.Store.LowState(ctx, original.ID)
	if err != nil || state.Initial != 0 {
		t.Fatal(state, err)
	}

	settings := d.text("/settings")
	if response := d.press(settings, "2m"); !strings.Contains(response.Text, "2m") {
		t.Fatal(response.Text)
	}
	input := d.text("/settings")
	d.press(input, "时区")
	if response := d.text("invalid-zone"); !strings.Contains(response.Text, "IANA") {
		t.Fatal(response.Text)
	}
	if response := d.text("Asia/Taipei"); !strings.Contains(response.Text, "Asia/Taipei") {
		t.Fatal(response.Text)
	}
	item = d.text("rolling_guard")
	item = d.press(item, "10")
	target := d.press(item, "设置目标价")
	d.press(target, "我要卖出")
	if response := d.text("torid"); !strings.Contains(response.Text, "整数") {
		t.Fatal(response.Text)
	}
	if response := d.text("75"); !strings.Contains(response.Text, "75 p") {
		t.Fatal(response.Text)
	}
	rules, err = b.Store.Rules(ctx)
	if err != nil || len(rules) != 2 {
		t.Fatal(rules, err)
	}
	for _, r := range rules {
		if r.ID == original.ID {
			if r.Interval != time.Minute {
				t.Fatal(r)
			}
		} else if r.Rank == nil || *r.Rank != 10 || r.Target != 75 || r.Side != "buy" || r.Interval != 2*time.Minute {
			t.Fatal(r)
		}
	}
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	p, err := (&interaction{bot: b, key: key}).preferences(ctx)
	if err != nil || p.Zone != "Asia/Taipei" {
		t.Fatal(p, err)
	}
	other, err := (&interaction{bot: b, key: storage.BotKey{Bot: key.Bot, User: 99, Chat: 99}}).preferences(ctx)
	if err != nil || other.Zone != "" || len(other.Watch) > 0 {
		t.Fatal(other, err)
	}
	b.Config.Telegram.DefaultTimezone = "Asia/Tokyo"
	user := &interaction{bot: b, key: key}
	if got := user.location(ctx).String(); got != "Asia/Taipei" {
		t.Fatalf("personal timezone overridden: %s", got)
	}
	restore := d.press(d.text("/settings"), "恢复默认值")
	d.press(restore, "确认恢复")
	if got := user.location(ctx).String(); got != "Asia/Tokyo" {
		t.Fatalf("default timezone not restored: %s", got)
	}
	p, err = user.preferences(ctx)
	if err != nil || p.Zone != "" || len(p.Watch) > 0 {
		t.Fatal(p, err)
	}
}

func TestQuickWatchDuplicatesUndoAndLifecycle(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	item := d.text("burston_prime_set")
	creation := d.press(item, "盯新低价")
	rules, err := b.Store.Rules(ctx)
	if err != nil || len(rules) != 1 {
		t.Fatal(rules, err)
	}
	r := rules[0]
	if err := b.Store.ChangeRule(ctx, storage.RuleChange{Rule: r}, time.Now()); err != nil {
		t.Fatal(err)
	}
	undo := d.press(creation, "撤销创建")
	if !strings.Contains(undo.Text, "已变更") {
		t.Fatal(undo.Text)
	}
	r, err = b.Store.Rule(ctx, r.ID, false)
	if err != nil || r.Revision != 2 {
		t.Fatal(r, err)
	}
	r.Enabled = false
	if err = b.Store.ChangeRule(ctx, storage.RuleChange{Rule: r}, time.Now()); err != nil {
		t.Fatal(err)
	}
	item = d.text("burston_prime_set")
	detail := d.press(item, "查看监控")
	if !strings.Contains(detail.Text, "已暂停") {
		t.Fatal(detail.Text)
	}
	detail = d.press(detail, "恢复")
	if !strings.Contains(detail.Text, "运行中") {
		t.Fatal(detail.Text)
	}

	r, err = b.Store.Rule(ctx, r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	o := domain.Order{ID: "original", Side: "sell", Quantity: 1, Platinum: 38, User: domain.User{Name: "Seller", Status: "ingame"}}
	at := time.Now().Add(time.Minute)
	if _, err = b.Store.Observe(ctx, r, domain.Item{Slug: r.Slug, Name: "Burston Prime Set"}, "test", []domain.Order{o}, at, "dest", false); err != nil {
		t.Fatal(err)
	}
	o.Platinum = 32
	if _, err = b.Store.Observe(ctx, r, domain.Item{Slug: r.Slug, Name: "Burston Prime Set"}, "test", []domain.Order{o}, at.Add(time.Second), "dest", false); err != nil {
		t.Fatal(err)
	}
	keys := b.NotificationKeys(ctx, owner, storage.Notification{RuleID: r.ID, Revision: r.Revision, Slug: r.Slug, NewLow: true}, "historical\n/w Seller Hi!")
	if keys[0][0].Copy == nil {
		t.Fatal(keys)
	}
	b.limits = nil
	done := d.click(keys[2][2].Data, owner)
	if !strings.Contains(done.Text, "已完成") || !strings.Contains(done.Text, "历史观测最低 32 p") {
		t.Fatal(done.Text)
	}
	alerts, _, err := b.Store.Alerts(ctx, "new_low", time.Now().Add(-time.Hour), 0, 10)
	if err != nil || len(alerts) != 1 || alerts[0].State != "cancelled" || *alerts[0].Price != 32 {
		t.Fatal(alerts, err)
	}
	if result := d.press(done, "重新激活"); !strings.Contains(result.Text, "运行中") || !strings.Contains(result.Text, "历史观测最低 32 p") {
		t.Fatal(result.Text)
	}
	if dash := d.text("/list"); !strings.Contains(dash.Text, "Burston Prime Set") || !strings.Contains(dash.Text, "历史最低 32 p") {
		t.Fatal(dash.Text)
	}
}

func TestVariantsFavoritesRecentSearchAndBatch(t *testing.T) {
	b, d := interactionFixture(t)
	r := d.text("Test Relic")
	r = d.press(r, "3")
	r = d.press(r, "a")
	r = d.press(r, "收藏商品")
	if !strings.Contains(r.Text, "已收藏") {
		t.Fatal(r.Text)
	}
	d.press(r, "盯新低价")
	r = d.text("relic")
	r = d.press(r, "0")
	r = d.press(r, "b")
	d.press(r, "收藏商品")
	list := d.press(d.text("/start"), "收藏商品")
	if !strings.Contains(list.Keys[0][0].Text, "Test Relic") {
		t.Fatal(list)
	}
	list = d.press(list, "下一页")
	if !strings.Contains(list.Keys[0][0].Text, "1 条监控") {
		t.Fatal(list.Keys)
	}
	d.press(list, "取消收藏")
	r = d.text("relic")
	r = d.press(r, "0")
	r = d.press(r, "b")
	d.press(r, "盯新低价")
	rules, err := b.Store.Rules(t.Context())
	if err != nil || len(rules) != 2 {
		t.Fatal(rules, err)
	}
	r = d.press(d.text("/list"), "批量管理")
	r = d.press(r, "暂停全部运行中规则")
	if !strings.Contains(r.Text, "2 条监控") {
		t.Fatal(r.Text)
	}
	mutated := rules[0]
	mutated.Interval = 2 * time.Minute
	if err = b.Store.ChangeRule(t.Context(), storage.RuleChange{Rule: mutated}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r = d.press(r, "确认暂停")
	if !strings.Contains(r.Text, "成功 1 条") || !strings.Contains(r.Text, "变更 1 条") {
		t.Fatal(r.Text)
	}
	r = d.press(d.text("/search"), "最近搜索")
	r = d.press(r, "清除历史")
	d.press(r, "确认清除")
	entries, _, err := b.Store.Collection(t.Context(), storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}, "search", 0, 20)
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestNavigationEditsPersistsAndRecovers(t *testing.T) {
	b, _ := interactionFixture(t)
	ctx := t.Context()
	var sends, edits atomic.Int32
	b.Out = telegram.New(testhttp.URL, "123:fake", "4294967297", testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			n := sends.Add(1)
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, 39+n)
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			var request struct {
				ID int64 `json:"message_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.ID != 42 {
				t.Errorf("edit=%v err=%v", request, err)
			}
			w.WriteHeader(http.StatusBadRequest)
			detail := "message is not modified"
			switch edits.Add(1) {
			case 2:
				detail = "can't parse inline keyboard button"
			case 3:
				detail = "message to edit not found"
			}
			_, _ = fmt.Fprintf(w, `{"ok":false,"error_code":400,"description":"Bad Request: %s"}`, detail)
		case strings.HasSuffix(r.URL.Path, "/answerCallbackQuery"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		default:
			t.Errorf("unexpected Telegram API: %s", r.URL.Path)
		}
	}))
	put := func(id int64, text string) {
		t.Helper()
		b.limits = nil
		u := telegram.Update{ID: id, Message: &telegram.Message{From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: owner, Type: "private"}, Text: text}}
		if err := b.handle(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := b.deliver(ctx); err != nil {
			t.Fatal(err)
		}
	}
	put(1, "/start")
	db, err := storage.Open(ctx, b.Config.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	b.Store = db
	put(2, "/search")
	put(3, "/settings")
	if sends.Load() != 3 || edits.Load() != 0 {
		t.Fatal(sends.Load(), edits.Load())
	}
	for id := int64(4); id <= 6; id++ {
		u := telegram.Update{ID: id, Callback: &telegram.Callback{ID: "callback", Data: "nav:open:cmd start", From: telegram.User{ID: owner}, Message: &telegram.Message{ID: 42, Chat: telegram.Chat{ID: owner, Type: "private"}}}}
		if err := b.handle(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := b.deliver(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if sends.Load() != 4 || edits.Load() != 3 {
		t.Fatal(sends.Load(), edits.Load())
	}
	key := storage.BotKey{Bot: b.Out.BotID(), Chat: owner, User: owner}
	nav, err := b.Store.Navigation(ctx, key)
	if err != nil || nav.Message != 43 || nav.Generation == "" {
		t.Fatal(nav, err)
	}
}

func TestOperationalPagesUseLocalStateAndCancelOnlyCurrentSession(t *testing.T) {
	b, _ := interactionFixture(t)
	now := time.Now()
	backupAt := now.Add(-time.Hour).UTC()
	b.BackupStatusPath = filepath.Join(t.TempDir(), ".backup-status")
	if err := os.WriteFile(b.BackupStatusPath, []byte(backupAt.Format(time.RFC3339)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	ctx := metrics.Start(t.Context(), now.Add(-10*time.Minute))
	b.Started, b.Version = now.Add(-10*time.Minute), "0.7.0"
	b.state("降级", "本地测试")
	metrics.SetBudget(ctx, 1)
	metrics.SetSchedule(ctx, metrics.Schedule{ActiveRules: 100, QueryGroups: 100, PendingRules: 96, RunningChecks: 1, PollingRPS: 100.0 / 60, UnsharedRPS: 100.0 / 60})
	metrics.Inc(ctx, metrics.NotifyFailure)
	metrics.Inc(ctx, metrics.NotifyRetries)
	metrics.Add(ctx, metrics.JobsRunning, 1)
	metrics.Add(ctx, metrics.JobsQueued, 2)
	metrics.Observe(ctx, metrics.EarlyConfirm, 900*time.Millisecond)
	metrics.Observe(ctx, metrics.SQLiteQuery, 5*time.Millisecond)
	if err := b.Store.QueueMarketAlert(ctx, "fixture", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.MaintenanceDone(ctx); err != nil {
		t.Fatal(err)
	}
	var marketRequests int
	settings := b.Config.Market
	settings.RequestsPerSecond = 1000
	b.Market = market.New(testhttp.URL, b.Version, b.Config.HTTP, settings, testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		marketRequests++
		if marketRequests == 1 {
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[]}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	b.Market.EnableCache(time.Minute)
	query := domain.Query{Slug: "fixture", Source: "all"}
	sample, err := b.Market.FreshSnapshot(ctx, query)
	if err != nil || sample.At.IsZero() {
		t.Fatalf("fixture response=%+v: %v", sample, err)
	}
	if cached, err := b.Market.Snapshot(ctx, query); err != nil || !cached.Cached || !cached.At.Equal(sample.At) {
		t.Fatalf("fixture cache response=%+v: %v", cached, err)
	}
	if _, _, err := b.Market.Orders(ctx, query); err == nil {
		t.Fatal("missing simulated market failure")
	}

	const messageID = 40
	var page reply
	var toast string
	var sends, edits, acknowledgements int
	b.Out = telegram.New(testhttp.URL, "123:fixture", fmt.Sprint(owner), testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/answerCallbackQuery"):
			var ack struct{ Text string }
			if err := json.NewDecoder(r.Body).Decode(&ack); err != nil {
				t.Error(err)
			}
			toast = ack.Text
			acknowledgements++
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case strings.HasSuffix(r.URL.Path, "/sendMessage"), strings.HasSuffix(r.URL.Path, "/editMessageText"):
			var message struct {
				ID       int64 `json:"message_id"`
				Text     string
				Keyboard struct {
					Keys telegram.Keyboard `json:"inline_keyboard"`
				} `json:"reply_markup"`
			}
			if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
				t.Error(err)
			}
			page.Text, page.Keys = message.Text, message.Keyboard.Keys
			switch message.ID {
			case 0:
				sends++
			case messageID:
				edits++
			default:
				t.Errorf("unexpected navigation message %d", message.ID)
			}
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, messageID)
		default:
			t.Errorf("unexpected Telegram request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	_, stopWorkers := b.startQuoteWorkers(ctx)
	defer stopWorkers()
	var update int64
	step := func(u telegram.Update) {
		t.Helper()
		update++
		u.ID = update
		b.limits = nil
		if err := b.handle(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := b.deliver(ctx); err != nil {
			t.Fatal(err)
		}
	}
	chat := telegram.Chat{ID: owner, Type: "private"}
	step(telegram.Update{Message: &telegram.Message{From: &telegram.User{ID: owner}, Chat: chat, Text: "/status"}})
	requireText := func(parts ...string) {
		t.Helper()
		plain := telegram.StripHTML(page.Text)
		for _, part := range parts {
			if !strings.Contains(plain, part) {
				t.Fatalf("missing %q in %q", part, page.Text)
			}
		}
	}
	requireText("FormaWatch v0.7.0", "SQLite 可读", "HTTP 403", "Telegram 降级", "待发提醒 1", "RSS",
		"最近有效响应 "+sample.At.UTC().Format("01-02 15:04:05 MST"))
	d := dialogue{t: t, b: b}
	click := func(data string, user, message int64) {
		t.Helper()
		step(telegram.Update{Callback: &telegram.Callback{ID: fmt.Sprint(update + 1), Data: data, From: telegram.User{ID: user},
			Message: &telegram.Message{ID: message, Chat: chat}}})
	}
	current := d.button(page, "性能诊断")
	click(current, owner+1, messageID)
	if acknowledgements != 0 || edits != 0 {
		t.Fatal("unauthorized callback interacted with the status page")
	}
	click(current, owner, messageID-1)
	if acknowledgements != 1 || edits != 0 || !strings.Contains(toast, "失效") {
		t.Fatalf("old message opened diagnostics: toast=%q edits=%d", toast, edits)
	}
	for _, view := range []struct {
		button string
		parts  []string
	}{
		{"性能诊断", []string{"已到期规则 96", "缓存命中率 50.0%", "基础需求已超过预算", "P95", "样本较少"}},
		{"存储诊断", []string{"SQLite", "WAL", "最近清理", "最近 PASSIVE", "最近确认的升级备份 " + backupAt.Format("01-02 15:04:05 MST")}},
		{"最近异常", []string{"403 / 429 / 5xx：1 / 0 / 0", "Telegram 失败尝试 1 · 重试 1"}},
	} {
		click(d.button(page, view.button), owner, messageID)
		requireText(view.parts...)
		click(d.button(page, "运行状态"), owner, messageID)
	}
	job, cancel := context.WithCancel(ctx)
	defer cancel()
	other, cancelOther := context.WithCancel(ctx)
	defer cancelOther()
	queued, cancelQueued := context.WithCancel(ctx)
	defer cancelQueued()
	otherKey := storage.BotKey{Bot: b.Out.BotID(), User: owner + 1, Chat: owner + 1}
	queuedKey := storage.BotKey{Bot: b.Out.BotID(), User: owner + 2, Chat: owner + 2}
	b.registerQuote(otherKey, runningQuote{generation: "other-job", kind: "replay-compare", queuedAt: now.Add(-time.Minute), startedAt: now.Add(-30 * time.Second), cancel: cancelOther})
	b.registerQuote(queuedKey, runningQuote{generation: "queued-job", kind: "screen-run", queuedAt: now.Add(-10 * time.Second), cancel: cancelQueued})
	click(d.button(page, "分析任务"), owner, messageID)
	requireText("运行 1 · 等候 2", "运行 · 参数比较 · 已执行", "排队 · 市场筛选 · 已等待")
	if strings.Contains(page.Text, "other-job") || strings.Contains(page.Text, fmt.Sprint(otherKey.User)) {
		t.Fatalf("status exposed an internal job identifier: %q", page.Text)
	}
	ownerKey := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	b.registerQuote(ownerKey, runningQuote{generation: "owner-job", cancel: cancel})
	click(d.button(page, "取消本会话任务"), owner, messageID)
	requireText("已请求取消本会话")
	if job.Err() == nil || other.Err() != nil || queued.Err() != nil || marketRequests != 2 || sends != 1 || edits != 8 {
		t.Fatalf("job=%v other=%v queued=%v market=%d sends=%d edits=%d", job.Err(), other.Err(), queued.Err(), marketRequests, sends, edits)
	}
}

func TestLateQuoteCannotReplaceNewPage(t *testing.T) {
	b, d := interactionFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, testhttp.Client(
		func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":{"buy":[],"sell":[]},"error":null}`)
		}))
	results, stop := b.startQuoteWorkers(ctx)
	defer stop()
	if pending := d.text("burston_prime_set"); !strings.Contains(pending.Text, "正在获取挂牌价") {
		t.Fatal(pending.Text)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("market request not started")
	}
	if newer := d.text("/settings"); !strings.Contains(newer.Text, "偏好设置") {
		t.Fatal(newer.Text)
	}
	close(release)
	select {
	case task := <-results:
		if err := b.finishQuote(ctx, task, ""); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not finish")
	}
	_, raw, err := b.Store.PendingReply(ctx, b.Out.BotID(), time.Now())
	if err != nil || raw != nil {
		t.Fatal(string(raw), err)
	}
}

func TestQuickCreateLimitDoesNotReportSuccess(t *testing.T) {
	b, d := interactionFixture(t)
	b.Config.Telegram.MaxRules = 1
	d.press(d.text("burston_prime_set"), "盯新低价")
	mod := d.press(d.text("rolling_guard"), "0")
	response := d.press(mod, "盯新低价")
	if !strings.Contains(response.Text, "数量上限") || strings.Contains(response.Text, "已创建") {
		t.Fatal(response.Text)
	}
	rules, err := b.Store.Rules(t.Context())
	if err != nil || len(rules) != 1 {
		t.Fatal(rules, err)
	}
}

func TestQuoteRefreshUsesRuleFiltersAndOrderCopy(t *testing.T) {
	b, d := interactionFixture(t)
	var requests atomic.Int32
	client := testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2/orders/item/rolling_guard") {
			t.Errorf("unexpected query %s", r.URL.Path)
		}
		requests.Add(1)
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[
		 {"id":"right","updatedAt":"2026-12-07T00:00:00Z","type":"sell","rank":10,"platinum":21,"quantity":2,"user":{"ingameName":"Seller","status":"ingame"}},
		 {"id":"wrong","updatedAt":"2026-12-07T00:00:00Z","type":"sell","rank":0,"platinum":4,"quantity":2,"user":{"ingameName":"DifferentRank","status":"ingame"}},
		 {"id":"website","updatedAt":"2026-12-07T00:00:00Z","type":"buy","rank":10,"platinum":16,"quantity":2,"user":{"ingameName":"WebsiteBuyer","status":"online"}},
		 {"id":"wrong-status","updatedAt":"2026-12-07T00:00:00Z","type":"sell","rank":10,"platinum":2,"quantity":2,"user":{"ingameName":"Offline","status":"offline"}}
	 ],"error":null}`)
	})
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, client)
	b.Market.EnableCache(time.Minute)
	result := d.text("/watch rolling_guard new_low 10")
	if !strings.Contains(result.Text, "已添加") {
		t.Fatal(result.Text)
	}
	rules, err := b.Store.Rules(t.Context())
	if err != nil || len(rules) != 1 {
		t.Fatal(rules, err)
	}
	r := rules[0]
	keys := b.NotificationKeys(t.Context(), owner, storage.Notification{RuleID: r.ID, Revision: r.Revision, Slug: r.Slug, NewLow: true}, "historical")
	b.limits = nil
	result = d.click(keys[1][0].Data, owner)
	if !strings.Contains(result.Text, "最低卖价 21 p") || strings.Contains(result.Text, "DifferentRank") || strings.Contains(result.Text, "Offline") {
		t.Fatal(result.Text)
	}
	for _, want := range []string{
		"游戏内在线 · 最低卖价 21 p（1 单）",
		"网站在线 · 最低卖价 —（0 单） · 最高买价 16 p（1 单）",
		"离线 · 最低卖价 2 p（1 单）",
	} {
		if !strings.Contains(result.Text, want) {
			t.Fatalf("missing %q in %s", want, result.Text)
		}
	}
	result = d.press(result, "刷新价格")
	if requests.Load() != 2 {
		t.Fatal(requests.Load())
	}
	result = d.press(result, "查看订单")
	if !strings.Contains(result.Text, "完整可见订单") || strings.Contains(result.Text, "/top") {
		t.Fatal(result.Text)
	}
	var copy string
	for _, row := range result.Keys {
		for _, key := range row {
			if key.Copy != nil && strings.HasPrefix(key.Copy.Text, "/w Seller ") {
				copy = key.Copy.Text
			}
		}
	}
	if !strings.Contains(copy, "/w Seller") || !strings.Contains(copy, "(rank 10)") || requests.Load() != 2 {
		t.Fatal(copy, result.Text, requests.Load())
	}
}

func TestIntelligentModesAndAdvancedSettings(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	settings := d.text("/settings")
	if got := d.press(settings, "灵敏"); !strings.Contains(got.Text, "10%") {
		t.Fatal(got.Text)
	}
	item := d.text("burston_prime_set")
	menu := d.press(item, "智能监控")
	newRolling := d.press(menu, "滚动低价 · 卖单（7 天）")
	if !strings.Contains(newRolling.Text, "正在积累历史数据，暂未达到滚动监控条件") {
		t.Fatal(newRolling.Text)
	}
	item = d.press(newRolling, "返回商品")
	menu = d.press(item, "智能监控")
	advanced := d.press(menu, "高级设置")
	draft := d.press(advanced, "智能低价")
	if !strings.Contains(draft.Text, "10%") {
		t.Fatal(draft.Text)
	}
	draft = d.press(draft, "30 天")
	draft = d.press(draft, "保守 25%")
	newSmart := d.press(draft, "创建监控")
	if !strings.Contains(newSmart.Text, "30 天") {
		t.Fatal(newSmart.Text)
	}
	item = d.press(newSmart, "返回商品")
	menu = d.press(item, "智能监控")
	newHigh := d.press(menu, "历史新高 · 买单")
	detail := d.press(newHigh, "查看监控")
	if !strings.Contains(detail.Text, "等待首个有效买单") {
		t.Fatal(detail.Text)
	}
	paused := d.press(detail, "暂停")
	resumed := d.press(paused, "恢复")
	completed := d.press(resumed, "完成监控")
	active := d.press(completed, "重新激活")
	reset := d.press(active, "重置最高纪录")
	if reset = d.press(reset, "确认"); !strings.Contains(reset.Text, "已重置最高纪录") {
		t.Fatal(reset.Text)
	}
	rules, err := b.Store.Rules(ctx)
	if err != nil || len(rules) != 3 {
		t.Fatalf("rules: %+v %v", rules, err)
	}
	for _, r := range rules {
		switch r.WatchMode() {
		case domain.NewHigh:
			if r.Side != "buy" || !r.Enabled || !r.CompletedAt.IsZero() || r.Revision != 6 {
				t.Fatalf("high: %+v", r)
			}
		case domain.SmartLow:
			if r.SignalSettings().Discount != 25 || r.SignalSettings().Days != 30 {
				t.Fatalf("smart: %+v", r)
			}
		case domain.RollingLow:
			if r.SignalSettings().Days != 7 {
				t.Fatalf("rolling: %+v", r)
			}
		default:
			t.Fatalf("unexpected rule: %+v", r)
		}
	}
}

func TestMarketHistoryNavigationAndScope(t *testing.T) {
	b, d := interactionFixture(t)
	var statisticsCalls atomic.Int32
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	hour := now.Truncate(time.Hour)
	h := testhttp.Client(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/items/rolling_guard/statistics":
			statisticsCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"payload":{"statistics_closed":{"90days":[
			  {"datetime":%q,"mod_rank":10,"min_price":30,"max_price":34,"median":32.5,"volume":12},
			  {"datetime":%q,"mod_rank":0,"min_price":80,"max_price":80,"median":80,"volume":900},
			  {"datetime":%q,"mod_rank":10,"min_price":40,"max_price":40,"median":40,"volume":700}
			],"48hours":[]},"statistics_live":{"90days":[],"48hours":[
			  {"datetime":%q,"mod_rank":10,"order_type":"buy","min_price":28,"max_price":28,"median":28,"volume":4}
			]}}}`, day.Add(-24*time.Hour).Format(time.RFC3339), day.Add(-24*time.Hour).Format(time.RFC3339),
				day.Add(24*time.Hour).Format(time.RFC3339), hour.Add(-2*time.Hour).Format(time.RFC3339))
		case "/v2/orders/item/rolling_guard", "/v2/orders/item/rolling_guard/top":
			if strings.HasSuffix(req.URL.Path, "/top") {
				_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":{"buy":[],"sell":[]},"error":null}`)
			} else {
				_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[],"error":null}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, h)
	item := d.press(d.text("rolling_guard"), "10")
	menu := d.press(item, "市场分析")
	if statisticsCalls.Load() != 0 {
		t.Fatal("opening the analysis menu fetched statistics")
	}
	history := d.press(menu, "市场历史")
	for _, want := range []string{"Warframe Market Statistics", "Rank 10", "关单量 12", "32.5 p", "1/90 桶", "获取时间", "·▄"} {
		if !strings.Contains(history.Text, want) {
			t.Fatalf("missing %q: %s", want, history.Text)
		}
	}
	short := d.press(history, "48 小时")
	for _, want := range []string{"站内关单</b> · 0/48 桶 · 暂无数据", "买单挂牌</b> · 1/48 桶", "28 p", "卖单挂牌</b> · 0/48 桶 · 暂无数据"} {
		if !strings.Contains(short.Text, want) {
			t.Fatalf("missing %q: %s", want, short.Text)
		}
	}
	d.press(d.press(short, "市场分析"), "历史行情")
	if statisticsCalls.Load() != 1 {
		t.Fatalf("statistics requests=%d, want one cache miss", statisticsCalls.Load())
	}

	stars, other := 2, 0
	sculpture := market.MarketHistory{Closed: map[string][]market.HistoryBucket{"90days": {
		{At: day, AmberStars: &other, CyanStars: &other},
		{At: day, AmberStars: &stars, CyanStars: &stars},
	}}}
	variant, found := selectHistoryVariant(sculpture, domain.Rule{AmberStars: &stars})
	if !found || variant.AmberStars != 2 || variant.CyanStars != 2 {
		t.Fatalf("incorrect sculpture variant: %+v found=%v", variant, found)
	}
}

func TestStatisticsFeedsScheduledDigestScreenerAndAttachments(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Hour)
	day := now.Truncate(24 * time.Hour)
	closed := map[string][]map[string]any{}
	for _, source := range []struct {
		key              string
		end              time.Time
		step             time.Duration
		window, volume   int
		recent, previous float64
	}{
		{"48hours", now, time.Hour, 24, 3, 15, 10},
		{"90days", day, 24 * time.Hour, 7, 4, 37.5, 25},
	} {
		for n := 2 * source.window; n >= 0; n-- {
			price := source.recent
			if n > source.window {
				price = source.previous
			}
			if n == 0 {
				price = 999 // Open bucket must never enter the report, PNG or CSV.
			}
			row := map[string]any{"datetime": source.end.Add(-time.Duration(n) * source.step), "min_price": price,
				"max_price": price, "median": price, "volume": source.volume}
			closed[source.key] = append(closed[source.key], row)
		}
	}
	stats := map[string]any{"payload": map[string]any{
		"statistics_closed": closed,
		"statistics_live":   map[string][]any{"48hours": {}, "90days": {}},
	}}
	var statCalls, orderCalls atomic.Int32
	m := b.Config.Market
	m.RequestsPerSecond = 1000
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, m, testhttp.Client(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/items/burston_prime_set/statistics" {
			statCalls.Add(1)
			if err := json.NewEncoder(w).Encode(stats); err != nil {
				t.Error(err)
			}
			return
		}
		orderCalls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	rule := domain.Rule{Slug: "burston_prime_set", Platform: "pc", Crossplay: true, Side: "sell", Source: "all"}
	body, err := json.Marshal(rule)
	if err != nil {
		t.Fatal(err)
	}
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	p := storage.DigestPreference{User: owner, Cadence: "daily", Zone: "UTC", Minute: now.Hour() * 60, Pool: "favorite", Enabled: true}
	d.id++
	if _, err := b.Store.CommitUpdate(ctx, key.Bot, d.id, storage.BotAction{Key: key, Digest: &p,
		Collections: []storage.CollectionChange{{Kind: "favorite", Entry: rule.Slug, Body: string(body)}}}, now); err != nil {
		t.Fatal(err)
	}
	p, err = b.Store.DigestPreference(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.prepareDigest(ctx, p, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Store.ClaimDigest(ctx, key.Bot, "destination", now); err != nil || n.ID != 0 || statCalls.Load() != 1 {
		t.Fatalf("prewarm must fetch once without sending: %+v %v", n, err)
	}
	if err := b.prepareDigest(ctx, p, now); err != nil {
		t.Fatal(err)
	}
	n, err := b.Store.ClaimDigest(ctx, key.Bot, "destination", now)
	if err != nil || n.ID == 0 {
		t.Fatalf("daily report missing: %+v %v", n, err)
	}
	for _, want := range []string{"+50.0%", "关单量 <code>72</code>", "15.00 p", "覆盖 24/24 桶"} {
		if !strings.Contains(n.Text, want) {
			t.Fatalf("daily report missing %q: %s", want, n.Text)
		}
	}
	if !strings.Contains(n.Text, "https://warframe.market/items/burston_prime_set/statistics") ||
		!strings.Contains(n.Text, "<blockquote expandable><b>排行详情</b>") {
		t.Fatal(n.Text)
	}
	// The weekly market section uses daily buckets and shares the response.
	p.Cadence = "weekly"
	i := interaction{bot: b, key: key, now: now, session: session{Item: rule}}
	weekly, err := i.digestText(ctx, p, []domain.Rule{rule}, false, now)
	if err != nil || !strings.Contains(weekly, "关单量 <code>28</code>") || !strings.Contains(weekly, "37.50 p") ||
		!strings.Contains(weekly, "覆盖 7/7 桶") || strings.Contains(weekly, "999") {
		t.Fatal(weekly, err)
	}
	screen := d.press(d.press(d.press(d.text("/start"), "市场机会"), "收藏"), "市场涨跌与活跃度")
	screen = d.press(screen, "上涨")
	if !strings.Contains(screen.Text, "匹配 1") || !strings.Contains(screen.Text, "+50.0%") {
		t.Fatal(screen.Text)
	}
	if screen = d.press(screen, "下跌"); !strings.Contains(screen.Text, "匹配 0") {
		t.Fatal(screen.Text)
	}
	i.analysisKind, i.analysisPeriod = "market-chart", "7d"
	i.loadAnalysis(ctx)
	if !strings.HasPrefix(string(i.analysisMedia), "\x89PNG\r\n\x1a\n") {
		t.Fatal(i.analysisText)
	}
	i.analysisKind = "market-export"
	i.loadAnalysis(ctx)
	csv := string(i.analysisMedia)
	if !strings.Contains(csv, "warframe_market_statistics,burston_prime_set,pc,true") ||
		!strings.Contains(csv, ",37.5,37.5,37.5,4") || strings.Contains(csv, ",999,") {
		t.Fatal(csv)
	}
	// A reference price compares an exact single-unit quote without rewriting its score.
	o := domain.Opportunity{Fresh: true, QuoteAt: now, Price: 30}
	basis := i.opportunityMarketReference(ctx, rule, o, now)
	if !strings.Contains(basis, "37.50 p") || !strings.Contains(basis, "-20.0%") || o.Score != nil {
		t.Fatal(basis)
	}
	rule.PerTrade = 2
	if basis := i.opportunityMarketReference(ctx, rule, o, now); strings.Contains(basis, "当前挂牌较关单参考价") {
		t.Fatal(basis)
	}
	if statCalls.Load() != 1 || orderCalls.Load() != 0 {
		t.Fatalf("expected one shared statistics response and no order requests, got %d and %d", statCalls.Load(), orderCalls.Load())
	}
}

func TestItemAndIntelligentAlertsExposeNativeContactButtons(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	h := testhttp.Client(func(w http.ResponseWriter, req *http.Request) {
		if !strings.Contains(req.URL.Path, "/v2/orders/item/burston_prime_set") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":{"buy":[
			{"id":"buyer","type":"buy","platinum":75,"quantity":1,"updatedAt":"2026-12-01T00:00:00Z","user":{"ingameName":"Buyer","status":"ingame"}}
		],"sell":[
			{"id":"seller","type":"sell","platinum":80,"quantity":1,"updatedAt":"2026-12-01T00:00:00Z","user":{"ingameName":"<Seller>","status":"ingame"}}
		]},"error":null}`)
	})
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, h)
	item := d.text("burston_prime_set")
	if !strings.Contains(item.Text, "<blockquote expandable><b>📌 精选挂牌") ||
		len(item.Keys) == 0 || len(item.Keys[0]) != 2 || item.Keys[0][0].Style != telegram.Primary ||
		item.Keys[0][0].Copy == nil || !strings.HasPrefix(item.Keys[0][0].Copy.Text, "/w <Seller> ") ||
		item.Keys[0][1].Copy == nil || !strings.HasPrefix(item.Keys[0][1].Copy.Text, "/w Buyer ") {
		t.Fatal(item)
	}
	orderPage := d.press(item, "查看订单")
	if !strings.Contains(orderPage.Text, "1/1 页") || len(orderPage.Keys[0]) != 2 ||
		orderPage.Keys[0][0].Copy == nil || orderPage.Keys[0][1].Copy == nil {
		t.Fatal(orderPage)
	}
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	rawSession, err := b.Store.Session(ctx, key, time.Now())
	var session session
	if err != nil || json.Unmarshal(rawSession, &session) != nil || session.Quote == nil {
		t.Fatal("missing item quote", err)
	}
	session.Quote.At = time.Now().Add(-2 * domain.QuoteFreshness)
	i := interaction{bot: b, key: key, now: time.Now(), session: session}
	if err := i.itemPage(ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, row := range i.result.Keys {
		for _, btn := range row {
			if btn.Copy != nil {
				t.Fatal("stale quote offered a contact button")
			}
		}
	}

	r := domain.Rule{ID: "smart-layout", Slug: "burston_prime_set", Mode: domain.SmartLow, Side: "sell", Enabled: true}
	if err := b.Store.BootstrapRules(ctx, []domain.Rule{r}, "dest", time.Now()); err != nil {
		t.Fatal(err)
	}
	o := domain.Order{Side: "sell", Platinum: 80, Quantity: 1, User: domain.User{Name: "<Seller>", Status: "ingame"}}
	notice := domain.IntelligenceNotification(domain.Item{Name: "伯斯顿 Prime 整套", EnglishName: "Burston Prime Set"}, r, o,
		time.Now(), 100, 36, 3*time.Hour, domain.Distribution{Median: 100, P10: 85}, 85, "entered_discount_zone")
	keys := b.NotificationKeys(ctx, owner, storage.Notification{RuleID: r.ID, Slug: r.Slug, Revision: 1}, notice)
	if !strings.Contains(notice, "<blockquote expandable>") || len(keys) != 3 ||
		keys[0][0].Copy == nil || !strings.HasPrefix(keys[0][0].Copy.Text, "/w <Seller> ") ||
		keys[2][2].Style != telegram.Success {
		t.Fatalf("notice=%s keys=%+v", notice, keys)
	}
}

func TestMarketAnalysisHistoryDepthAndStandaloneMedia(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	var photos, documents atomic.Int32
	h := testhttp.Client(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/sendPhoto"), strings.HasSuffix(req.URL.Path, "/sendDocument"):
			if err := req.ParseMultipartForm(2 << 20); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			field := "photo"
			if strings.HasSuffix(req.URL.Path, "/sendDocument") {
				field = "document"
			}
			file, _, err := req.FormFile(field)
			if err != nil {
				t.Error(err)
			} else {
				defer func() { _ = file.Close() }()
				header := make([]byte, 8)
				_, err := file.Read(header)
				if req.FormValue("chat_id") != fmt.Sprint(owner) || err != nil {
					t.Errorf("multipart recipient=%s error=%v", req.FormValue("chat_id"), err)
				}
				if field == "photo" {
					if string(header) != "\x89PNG\r\n\x1a\n" {
						t.Errorf("photo header: %q", header)
					}
					photos.Add(1)
				} else {
					if string(header) != "collecte" {
						t.Errorf("CSV header: %q", header)
					}
					documents.Add(1)
				}
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":901}}`)
		case strings.Contains(req.URL.Path, "/v2/orders/item/"):
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[
			 {"id":"sell","type":"sell","platinum":80,"quantity":7,"updatedAt":"2026-06-01T00:00:00Z","user":{"ingameName":"Seller","status":"ingame"}},
			 {"id":"buy","type":"buy","platinum":90,"quantity":5,"updatedAt":"2026-06-01T00:00:00Z","user":{"ingameName":"Buyer","status":"online"}},
			 {"id":"bulk","type":"sell","platinum":10,"quantity":12,"perTrade":3,"updatedAt":"2026-06-01T00:00:00Z","user":{"ingameName":"Bulk","status":"ingame"}}],"error":null}`)
		default:
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":900}}`)
		}
	})
	b.Out = telegram.New(testhttp.URL, "123:fake", fmt.Sprint(owner), h)
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, h)
	item := d.text("burston_prime_set")
	menu := d.press(item, "市场分析")
	depth := d.press(menu, "市场深度")
	depthPlain := telegram.StripHTML(depth.Text)
	for _, want := range []string{"价差 -10 p", "卖单 1", "卖家 1", "库存 7 件", "可能无法同时成交"} {
		if !strings.Contains(depthPlain, want) {
			t.Fatalf("depth missing %q: %s", want, depth.Text)
		}
	}
	menu = d.press(depth, "市场分析")
	menu = d.press(menu, "完整可见订单系列")
	history := d.press(menu, "历史行情")
	if !strings.Contains(history.Text, "实测最低 80 p") || !strings.Contains(history.Text, "实测最低 90 p") {
		t.Fatal(history.Text)
	}
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	nav, err := b.Store.Navigation(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := b.Store.Session(ctx, key, time.Now())
	var session session
	if err != nil || json.Unmarshal(raw, &session) != nil {
		t.Fatalf("read session: %v", err)
	}
	trend := interaction{bot: b, key: key, now: time.Now(), session: session, analysisKind: "trend", analysisPeriod: "7d"}
	rule := trend.analysisRule()
	sampleTime := func(side string) string {
		history, err := b.Store.ReadSeries(ctx, rule.SeriesKey(side), trend.now.Add(-24*time.Hour), trend.now)
		if err != nil || history.Last.IsZero() {
			t.Fatalf("%s market sample missing: %v", side, err)
		}
		return trend.time(ctx, history.Last)
	}
	buyAt, sellAt := sampleTime("buy"), sampleTime("sell")
	trend.loadAnalysis(ctx)
	for _, captured := range []string{buyAt, sellAt} {
		if !strings.Contains(trend.analysisText, "最近有效采样 "+captured) {
			t.Fatal(trend.analysisText)
		}
	}
	for _, kind := range []string{"chart", "export"} {
		i := interaction{bot: b, key: key, now: time.Now(), session: session, analysisKind: kind, analysisPeriod: "7d"}
		i.loadAnalysis(ctx)
		if len(i.analysisMedia) == 0 {
			t.Fatal(i.analysisText)
		}
		if kind == "chart" && !strings.Contains(i.analysisText, "最近有效采样 · 买单 "+buyAt+" · 卖单 "+sellAt) {
			t.Fatal(i.analysisText)
		}
		i.result.Generation = "stale-generation"
		if err := b.finishQuote(ctx, quoteTask{page: i}, ""); err != nil {
			t.Fatal(err)
		}
		i.sendAnalysisMedia(ctx)
	}
	after, err := b.Store.Navigation(ctx, key)
	if err != nil || after != nav || photos.Load() != 1 || documents.Load() != 1 {
		t.Fatalf("navigation=%+v before=%+v, photos=%d documents=%d err=%v", after, nav, photos.Load(), documents.Load(), err)
	}
}

func TestDepthCountsAccountIdentityAndFallbackNames(t *testing.T) {
	rule := domain.Rule{Status: "any", MinQuantity: 1}
	var orders []domain.Order
	for _, owner := range []domain.User{
		{ID: "a", Name: "Alice", Status: "ingame"},
		{ID: "b", Name: "Alice", Status: "ingame"},
		{ID: "a", Name: "Renamed", Status: "ingame"},
		{Name: "Legacy", Status: "ingame"},
		{Name: "legacy", Status: "ingame"},
	} {
		orders = append(orders, domain.Order{Side: "sell", Platinum: 80, Quantity: 2, User: owner})
	}
	if got := depthText(rule, orders); !strings.Contains(got, "卖单 5 · 卖家 3 · 库存 10 件") {
		t.Fatal(got)
	}
}

func TestRealtimePreferenceToggleAndRuleExecution(t *testing.T) {
	b, d := interactionFixture(t)
	settings := d.press(d.text("/settings"), "实时监控")
	if !strings.Contains(settings.Text, "Disabled") || !strings.Contains(settings.Text, "机会预览 关闭") {
		t.Fatal(settings.Text)
	}
	settings = d.press(settings, "默认混合")
	if !strings.Contains(settings.Text, "默认 hybrid") {
		t.Fatal(settings.Text)
	}
	d.press(settings, "开启机会预览")
	list := d.text("/watch rolling_guard sell 20 0")
	if !strings.Contains(list.Text, "已添加监控") {
		t.Fatal(list.Text)
	}
	rules, err := b.Store.Rules(t.Context())
	if err != nil || len(rules) != 1 || rules[0].ExecutionMode() != "hybrid" {
		t.Fatal(rules, err)
	}
	r := rules[0]
	detail := d.text("/list " + r.ID)
	if !strings.Contains(detail.Text, "执行 hybrid") || !strings.Contains(detail.Text, "仅周期监控") {
		t.Fatal(detail.Text)
	}
	detail = d.press(detail, "切换至 polling")
	if !strings.Contains(detail.Text, "已切换执行方式") {
		t.Fatal(detail.Text)
	}
	current, err := b.Store.Rule(t.Context(), r.ID, false)
	if err != nil || current.ExecutionMode() != "polling" || current.Revision != r.Revision+1 {
		t.Fatal(current, err)
	}
	b.Realtime = scheduler.NewRealtime(ws.New("FormaWatch/test", nil, time.Second, 0), b.Store, b.Config.Realtime,
		b.Config.Market.RequestsPerSecond, b.Market.PauseRemaining, b.Log)
	settings = d.press(d.text("/settings"), "实时监控")
	settings = d.press(d.press(settings, "关闭实时连接"), "确认")
	if enabled, err := b.Store.RealtimeEnabled(t.Context()); err != nil || enabled {
		t.Fatal(enabled, err)
	}
	d.press(d.press(settings, "启用实时连接"), "确认")
	if enabled, err := b.Store.RealtimeEnabled(t.Context()); err != nil || !enabled {
		t.Fatal(enabled, err)
	}
}

func TestTelegramInteractionAuditFixes(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()

	// 1. Preferences: switch and offline auto-adjust coupled crossplay/source fields.
	prefs := d.press(d.text("/settings"), "监控过滤")
	if got := d.press(prefs, "switch"); !strings.Contains(got.Text, "偏好已保存") || !strings.Contains(got.Text, "SWITCH · 关闭跨平台") {
		t.Fatalf("switch preference failed: %s", got.Text)
	}
	prefs = d.press(d.text("/settings"), "监控过滤")
	if got := d.press(prefs, "离线"); !strings.Contains(got.Text, "偏好已保存") || !strings.Contains(got.Text, "离线") {
		t.Fatalf("offline preference failed: %s", got.Text)
	}
	d.press(d.press(d.text("/settings"), "恢复默认值"), "确认恢复")

	// 2. Intelligent rule: notification buttons do not offer target edit, and item quote filters work.
	item := d.text("burston_prime_set")
	d.press(d.press(item, "智能监控"), "智能低价")
	rules, err := b.Store.Rules(ctx)
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
	r := rules[0]
	keys := b.NotificationKeys(ctx, owner, storage.Notification{RuleID: r.ID, Revision: r.Revision, Slug: r.Slug, NewLow: false}, "alert\n/w Seller Hi!")
	if strings.Contains(keys[2][0].Text, "目标价") || !strings.HasSuffix(keys[2][0].Data, ":edit") {
		t.Fatalf("unexpected intelligent alert button: %+v", keys[2][0])
	}
	// Clicking notification button from another message sends a fresh nav message with toast.
	b.limits = nil
	res := d.step(telegram.Update{Callback: &telegram.Callback{
		ID: "cb-alert", Data: keys[2][1].Data, From: telegram.User{ID: owner},
		Message: &telegram.Message{ID: 500, Chat: telegram.Chat{ID: owner, Type: "private"}},
	}})
	if !res.NewMessage || res.Toast != "已暂停监控" || !strings.Contains(res.Text, "已暂停") {
		t.Fatalf("notification pause UX: %+v", res)
	}
	// Navigating from intelligent rule -> current price -> quote filter does not fail on Signal/PerTrade.
	price := d.press(res, "当前价格")
	filters := d.press(price, "报价过滤")
	if filtered := d.press(filters, "在线"); strings.Contains(filtered.Text, "statistical") || strings.Contains(filtered.Text, "per_trade") {
		t.Fatalf("quote filter broken from intelligent rule: %s", filtered.Text)
	}

	// 3. /history <slug> 7d routes intelligent rule to analysis (price_samples), not listing_snapshots.
	now := time.Now().Truncate(time.Millisecond)
	if err := b.Store.RecordPriceSample(ctx, r, market.Snapshot{
		At: now.Add(-time.Hour), Version: "test",
		Orders: []domain.Order{{ID: "s1", Side: "sell", Platinum: 42, Quantity: 2, User: domain.User{Name: "Seller", Status: "ingame"}}},
	}); err != nil {
		t.Fatal(err)
	}
	histList := d.text("/history burston_prime_set 7d")
	hist := d.press(histList, "伯斯顿")
	if !strings.Contains(hist.Text, "实测最低 42 p") {
		t.Fatalf("slug-history did not read price_samples for intelligent rule: %s", hist.Text)
	}

	// 4. fitMessage caps >4096 UTF-16 messages cleanly.
	oversized := fitMessage(strings.Repeat("价", 5000))
	if len([]rune(oversized)) > 4096 || !strings.Contains(oversized, "已截断") {
		t.Fatalf("fitMessage failed: len=%d", len([]rune(oversized)))
	}

	// 5. Corrupt bot_replies row is discarded instead of poisoning deliver().
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	if _, err := b.Store.CommitUpdate(ctx, key.Bot, 9999, storage.BotAction{
		Key: key, Reply: []byte("{corrupt"), Expires: time.Now().Add(time.Hour),
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := b.deliver(ctx); err != nil {
		t.Fatalf("deliver stalled on corrupt reply: %v", err)
	}
	if _, raw, err := b.Store.PendingReply(ctx, key.Bot, time.Now()); err != nil || len(raw) != 0 {
		t.Fatalf("corrupt reply was not cleared: raw=%q err=%v", raw, err)
	}
}

func TestNotificationCompletesMonitoringAndOldTradesAreReadOnly(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	rule := domain.Rule{ID: "trade-buy", Slug: "burston_prime_set", Side: "sell", Source: "all", Platform: "pc", Crossplay: true, Status: "ingame", MinQuantity: 1, Target: 40, Enabled: true, Interval: time.Minute, Cooldown: time.Minute}
	if err := b.Store.BootstrapRules(ctx, []domain.Rule{rule}, "destination", time.Now()); err != nil {
		t.Fatal(err)
	}
	rule, err := b.Store.Rule(ctx, rule.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	eventID := int64(73)
	keys := b.NotificationKeys(ctx, owner, storage.Notification{RuleID: rule.ID, Revision: rule.Revision, Slug: rule.Slug, EventKind: "price_event", EventID: &eventID}, "市场挂牌 36 p")
	if keys[2][2].Text != "✅ 完成监控" {
		t.Fatal(keys)
	}
	d.click(keys[2][2].Data, owner)
	done, err := b.Store.Rule(ctx, rule.ID, false)
	if err != nil || done.Lifecycle() != "completed" || done.TradePrice != nil {
		t.Fatal(done, err)
	}
	if rows, err := b.Store.Trades(ctx, key); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if stale := d.click(keys[2][2].Data, owner); stale.Toast == "" {
		t.Fatal("completed rule accepted a stale notification", stale)
	}
	// An upgraded database may contain transactions recorded by previous versions.
	trade := domain.Trade{ID: "old-buy", Item: domain.PositionItem{Slug: rule.Slug, ItemID: "set"},
		Kind: domain.TradeBuy, Quantity: 2, Platinum: new(int64(20)), At: time.Now(), Notes: "@sheet",
		RuleID: rule.ID, EventKind: "price_event", EventID: &eventID}
	if err := b.Store.SaveTrade(ctx, key, storage.TradeChange{Trade: trade}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if response := d.text("/trade buy burston_prime_set 1 15"); !strings.Contains(response.Text, "交易录入已停止") {
		t.Fatal(response)
	}
	archive := d.text("/trade")
	journal := d.press(archive, "交易历史")
	detail := d.press(journal, "burston_prime_set")
	if !strings.Contains(archive.Text, "只读") || !strings.Contains(detail.Text, "总白金 20 p") {
		t.Fatal(archive, detail)
	}
	for _, row := range detail.Keys {
		for _, button := range row {
			if strings.Contains(button.Text, "更正") || strings.Contains(button.Text, "撤销") {
				t.Fatal(detail)
			}
		}
	}
	// A persisted callback from the old UI must no longer write.
	old := interaction{bot: b, key: key, now: time.Now()}
	if err := old.action(ctx, "ledger-void old-buy"); err != nil || old.result.Toast == "" {
		t.Fatal(old.result, err)
	}
	rows, err := b.Store.Trades(ctx, key)
	if err != nil || len(rows) != 1 || rows[0].Revision != 1 || rows[0].Voided {
		t.Fatal(rows, err)
	}
	analysis := interaction{bot: b, key: key, now: time.Now(), analysisKind: "ledger-export", analysisPeriod: "trades"}
	analysis.loadLedgerExport(ctx)
	if csv := string(analysis.analysisMedia); !strings.Contains(csv, "'@sheet") || !strings.Contains(csv, "price_event,73") {
		t.Fatal(csv)
	}
}

func TestCustomPoolDoesNotFetchAndDigestFollowsLocalDate(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	var calls atomic.Int32
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, testhttp.Client(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(503) }))
	menu := d.press(d.text("/start"), "市场机会")
	d.press(menu, "新建商品池")
	d.text("组合一")
	item := d.text("rolling_guard")
	item = d.press(item, "0")
	pool := d.press(item, "商品池")
	d.press(pool, "组合一")
	reads := calls.Load()
	menu = d.press(d.text("/start"), "市场机会")
	options := d.press(menu, "组合一")
	result := d.press(options, "查看本地结果")
	if calls.Load() != reads || !strings.Contains(result.Text, "检查 1 个") || !strings.Contains(result.Text, "评分未知") {
		t.Fatal(result.Text, calls.Load(), reads)
	}
	options = d.press(result, "返回筛选")
	options = d.press(options, "高评分")
	result = d.press(options, "查看本地结果")
	if !strings.Contains(result.Text, "匹配 0 个") || calls.Load() != reads {
		t.Fatal(result.Text, calls.Load(), reads)
	}
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	entries, _, err := b.Store.Collection(ctx, key, "custom/组合一", 0, 10)
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	key.User++
	entries, _, err = b.Store.Collection(ctx, key, "custom/组合一", 0, 10)
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	p := storage.DigestPreference{Cadence: "weekly", Zone: "Asia/Taipei", Minute: 7*60 + 45}
	now := time.Date(2026, 12, 6, 23, 50, 0, 0, time.UTC)
	period, scheduled := digestPeriod(p, now)
	if period != "weekly/2026-12-07" || !scheduled.Equal(now.Add(-5*time.Minute)) {
		t.Fatal(period, scheduled)
	}
	for _, later := range []time.Time{now.Add(2 * time.Hour), now.Add(24 * time.Hour)} {
		if period, _ := digestPeriod(p, later); period != "" {
			t.Fatal(period)
		}
	}
	p.Cadence, p.Zone, p.Minute = "daily", "America/New_York", 75
	a, _ := digestPeriod(p, time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC))
	bKey, _ := digestPeriod(p, time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC))
	if a != "daily/2026-11-01" || a != bKey {
		t.Fatal(a, bKey)
	}
	p.Minute = 150
	afterDST := time.Date(2026, 3, 9, 6, 30, 0, 0, time.UTC)
	if key, at := digestPeriod(p, afterDST); key != "daily/2026-03-09" || !at.Equal(afterDST) {
		t.Fatal(key, at)
	}
}

func TestReplayEntryDoesNotMutateUntilConfirmed(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	start := time.Now().UTC().Truncate(domain.PriceBucket).Add(-8 * 24 * time.Hour)
	r := domain.Rule{ID: "replay", Slug: "burston_prime_set", Language: "en", Mode: domain.SmartLow, Side: "sell", Source: "all", Platform: "pc", Crossplay: true, Status: "ingame", MinQuantity: 1, Enabled: true, Interval: time.Minute, Cooldown: time.Minute}
	if err := b.Store.BootstrapRules(ctx, []domain.Rule{r}, "dest", time.Now()); err != nil {
		t.Fatal(err)
	}
	original, err := b.Store.Rule(ctx, r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for n := range 60 {
		price := 100
		if n > 58 {
			price = 80
		}
		sample := market.Snapshot{At: start.Add(time.Duration(n) * domain.PriceBucket), Version: "fixture", Source: market.Scheduled, Orders: []domain.Order{{ID: "seller", Side: "sell", Quantity: 1, Platinum: price, User: domain.User{Status: "ingame"}}}}
		if err := b.Store.RecordPriceSample(ctx, r, sample); err != nil {
			t.Fatal(err)
		}
	}
	menu := d.press(d.text("/list"), "Burston Prime Set")
	options := d.press(menu, "策略回测")
	result := d.press(options, "比较参数")
	if !strings.Contains(result.Text, "折价 10%") || !strings.Contains(result.Text, "折价 25%") || !strings.Contains(result.Text, "挂牌信号回放") {
		t.Fatal(result.Text)
	}
	if before, err := b.Store.Rule(ctx, r.ID, false); err != nil || before.Revision != original.Revision || before.Signal != original.Signal {
		t.Fatal(before, err)
	}
	notify, _, err := b.Store.Claim(ctx, "dest", time.Now())
	if err != nil || notify.ID != 0 {
		t.Fatal(notify, err)
	}
	confirm := d.press(result, "应用方案 2")
	if !strings.Contains(confirm.Text, "折价 10%") {
		t.Fatal(confirm.Text)
	}
	if response := d.press(confirm, "确认应用"); !strings.Contains(response.Text, "已应用") {
		t.Fatal(response.Text)
	}
	if after, err := b.Store.Rule(ctx, r.ID, false); err != nil || after.Revision != original.Revision+1 || after.SignalSettings().Discount != 10 {
		t.Fatal(after, err)
	}
}

func BenchmarkLocalScreener(b *testing.B) {
	for _, count := range []int{10, 50, 100} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			bot, _ := fixture(b)
			ctx := b.Context()
			now := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)
			rules := make([]domain.Rule, count)
			for n := range rules {
				r := domain.Rule{Slug: fmt.Sprintf("variant_%03d", n), Status: "ingame", Source: "all", Platform: "pc", Language: "en", Crossplay: true, MinQuantity: 1}
				rules[n] = r
				for slot := range 170 {
					at := now.Add(time.Duration(slot-170) * domain.PriceBucket)
					sample := market.Snapshot{At: at, Version: "bench", Source: market.Scheduled, Orders: []domain.Order{{ID: "seller", Side: "sell", Platinum: 100 + slot%19, Quantity: 1, User: domain.User{Name: "Seller", Status: "ingame"}}}}
					if err := bot.Store.RecordPriceSample(ctx, r, sample); err != nil {
						b.Fatal(err)
					}
				}
				sample := market.Snapshot{At: now.Add(-time.Minute), Version: "bench", Source: market.Manual, Orders: []domain.Order{{ID: "seller", Side: "sell", Platinum: 80, Quantity: 1, User: domain.User{Name: "Seller", Status: "ingame"}}}}
				if err := bot.Store.RecordPriceSample(ctx, r, sample); err != nil {
					b.Fatal(err)
				}
			}
			worker := interaction{bot: bot, key: storage.BotKey{Bot: bot.Out.BotID(), User: owner, Chat: owner}}
			b.ReportAllocs()
			for b.Loop() {
				result, err := worker.localScreen(ctx, rules, "sell", screenFilter{Score: 70, Sort: "score", AllowPartial: true}, now)
				if err != nil || len(result) != count {
					b.Fatal(len(result), err)
				}
			}
			b.ReportMetric(float64(count), "variants/op")
		})
	}
}

func BenchmarkLocalScreenerMixedQuality(b *testing.B) {
	for _, count := range []int{10, 50, 100} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			bot, _ := fixture(b)
			ctx := b.Context()
			network := testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[
				{"id":"ask1","type":"sell","platinum":80,"quantity":2,"updatedAt":"2026-01-01T00:00:00Z","user":{"ingameName":"A","status":"ingame"}},
				{"id":"ask2","type":"sell","platinum":95,"quantity":2,"updatedAt":"2026-01-01T00:00:00Z","user":{"ingameName":"B","status":"ingame"}},
				{"id":"bid","type":"buy","platinum":72,"quantity":2,"updatedAt":"2026-01-01T00:00:00Z","user":{"ingameName":"C","status":"ingame"}}]}`)
			})
			settings := bot.Config.Market
			settings.RequestsPerSecond = 1000 // Seed the cache through an in-process transport.
			bot.Market = market.New(testhttp.URL, "bench", bot.Config.HTTP, settings, network)
			bot.Market.EnableCache(time.Minute)
			rules := make([]domain.Rule, count)
			kinds := make(map[string]int, count)
			start := time.Now().UTC()
			for n := range rules {
				r := domain.Rule{Slug: fmt.Sprintf("mixed_%03d", n), Status: "ingame", Source: "all", Platform: "pc", Language: "en", Crossplay: true, MinQuantity: 1}
				rules[n] = r
				kind := n % 4
				kinds[r.Slug] = kind
				if kind == 3 { // No historical observations or quote.
					continue
				}
				quotedAt := start.Add(-time.Minute)
				if kind == 2 {
					quotedAt = quotedAt.Add(-2 * time.Hour)
				}
				for slot := range 170 {
					at := quotedAt.Truncate(domain.PriceBucket).Add(time.Duration(slot-170) * domain.PriceBucket)
					sample := market.Snapshot{At: at, Version: "bench", Source: market.Scheduled, Orders: []domain.Order{{
						ID: "seller", Side: "sell", Platinum: 100 + slot%19, Quantity: 1, User: domain.User{Name: "Seller", Status: "ingame"},
					}}}
					if err := bot.Store.RecordPriceSample(ctx, r, sample); err != nil {
						b.Fatal(err)
					}
				}
				if kind == 0 { // A real snapshot in the client cache supplies visible market depth.
					if _, err := bot.Market.FreshSnapshot(ctx, r.Query()); err != nil {
						b.Fatal(err)
					}
					continue
				}
				sample := market.Snapshot{At: quotedAt, Version: "bench", Source: market.Manual, Orders: []domain.Order{{
					ID: "seller", Side: "sell", Platinum: 80, Quantity: 1, User: domain.User{Name: "Seller", Status: "ingame"},
				}}}
				if err := bot.Store.RecordPriceSample(ctx, r, sample); err != nil {
					b.Fatal(err)
				}
			}
			now := time.Now()
			worker := interaction{bot: bot, key: storage.BotKey{Bot: bot.Out.BotID(), User: owner, Chat: owner}}
			filter := screenFilter{Sort: "score"}
			rows, err := worker.localScreen(ctx, rules, "sell", filter, now)
			if err != nil || len(rows) != count {
				b.Fatalf("found %d variants, want %d: %v", len(rows), count, err)
			}
			for _, row := range rows {
				o := row.Score
				kind := kinds[row.Rule.Slug]
				if (o.Score != nil) != (kind < 2) || (o.EffectiveWeight == 100) != (kind == 0) ||
					o.Fresh != (kind < 2) || o.QuoteAt.IsZero() != (kind == 3) {
					b.Fatalf("fixture kind %d for %s was not exercised: weight=%d quoted=%s fresh=%v", kind, row.Rule.Slug, o.EffectiveWeight, o.QuoteAt, o.Fresh)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := worker.localScreen(ctx, rules, "sell", filter, now); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(count), "variants/op")
		})
	}
}

func TestExpiredAnalysisNeverUploadsAndFullQueueReplies(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	var uploads atomic.Int32
	b.Out = telegram.New(testhttp.URL, "123:fake", fmt.Sprint(owner), testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendDocument") {
			uploads.Add(1)
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":222}}`)
	}))
	b.quotes = make(chan quoteTask, 8)
	b.quoteJobs = make(map[storage.BotKey]runningQuote)
	for range cap(b.quotes) {
		b.quotes <- quoteTask{}
	}
	pending := d.text("burston_prime_set")
	if !strings.Contains(pending.Text, "正在获取挂牌价") {
		t.Fatal(pending.Text)
	}
	id, raw, err := b.Store.PendingReply(ctx, b.Out.BotID(), time.Now())
	if err != nil || id != -d.id || !strings.Contains(string(raw), "分析队列已满") || len(b.quoteJobs) != 0 {
		t.Fatal(id, string(raw), err)
	}
	if err = b.Store.CompleteReply(ctx, b.Out.BotID(), id); err != nil {
		t.Fatal(err)
	}
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	_, err = b.Store.CommitUpdate(ctx, key.Bot, d.id+1, storage.BotAction{Key: key, SaveSession: true, Session: []byte(`{}`), Generation: "expired", Expires: time.Now().Add(-time.Second)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	i := interaction{bot: b, key: key, analysisKind: "ledger-export", analysisPeriod: "trades", analysisMedia: []byte("must,stay,private"), result: reply{Generation: "expired"}}
	if err = b.finishQuote(ctx, quoteTask{page: i, update: d.id + 1}, ""); err != nil || uploads.Load() != 0 {
		t.Fatal(err, uploads.Load())
	}
}

func TestScreenRequiresOptInForPartialScoreThreshold(t *testing.T) {
	now := time.Now()
	partial := screenRow{Score: domain.Opportunity{Score: new(float64(80)), EffectiveWeight: 50, Fresh: true, QuoteAt: now}}
	f := screenFilter{Score: 70}
	if screenMatches(f, partial, now) {
		t.Fatal("partial score passed the full-score threshold")
	}
	f.AllowPartial = true
	if !screenMatches(f, partial, now) {
		t.Fatal("explicit partial score was hidden")
	}
	full := partial
	full.Score.EffectiveWeight = 100
	full.Score.Score = new(float64(75))
	if screenCompare(full, partial, "score") >= 0 {
		t.Fatal("partial score outranked a full score")
	}
}

func TestBotAuditRegressions(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}

	// 1. Corrupt bot_preferences JSON and TOML-drifted incompatible preferences recover instead of bricking /settings.
	_, err := b.Store.CommitUpdate(ctx, key.Bot, d.id+1000, storage.BotAction{Key: key, Preference: []byte("{corrupt")}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	d.id += 1000
	if msg := d.text("/settings"); !strings.Contains(msg.Text, "偏好设置") {
		t.Fatalf("corrupt preferences bricked /settings: %+v", msg)
	}
	prefJSON, _ := json.Marshal(preferences{Version: 1, Watch: []string{"crossplay=true"}})
	_, err = b.Store.CommitUpdate(ctx, key.Bot, d.id+1, storage.BotAction{Key: key, Preference: prefJSON}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	d.id++
	origPlatform, origCrossplay := b.Config.Market.Platform, b.Config.Market.Crossplay
	b.Config.Market.Platform, b.Config.Market.Crossplay = "switch", false
	if msg := d.text("/settings"); !strings.Contains(msg.Text, "偏好设置") {
		t.Fatalf("TOML-drifted incompatible preferences bricked /settings: %+v", msg)
	}
	b.Config.Market.Platform, b.Config.Market.Crossplay = origPlatform, origCrossplay

	// 2. digestPeriod wraps across midnight for both daily and weekly schedules.
	day2 := time.Date(2026, 9, 8, 0, 15, 0, 0, time.UTC) // Tuesday 00:15 UTC; Monday was 2026-09-07
	if period, _ := digestPeriod(storage.DigestPreference{Cadence: "daily", Minute: 23*60 + 30, Zone: "UTC"}, day2); period != "daily/2026-09-07" {
		t.Fatalf("daily midnight wrap period=%q", period)
	}
	if period, _ := digestPeriod(storage.DigestPreference{Cadence: "weekly", Minute: 23*60 + 30, Zone: "UTC"}, day2); period != "weekly/2026-09-07" {
		t.Fatalf("weekly midnight wrap period=%q", period)
	}

	// 3. applyQuoteFilter clears hybrid Execution so switching to offline succeeds; subtype=none clears Subtype.
	hybrid := domain.Rule{ID: "h1", Slug: "burston_prime_set", Side: "sell", Source: "all", Platform: "pc", Language: "en", Crossplay: true, Status: "ingame", MinQuantity: 1, Target: 50, Interval: time.Minute, Enabled: true, Execution: "hybrid"}
	it := interaction{bot: b, key: key, now: time.Now(), session: session{Version: sessionVersion, Item: hybrid}}
	if err := it.applyQuoteFilter(ctx, []string{"status=offline", "source=all"}); err != nil || it.session.Item.Status != "offline" {
		t.Fatalf("applyQuoteFilter failed on hybrid rule: status=%q err=%v", it.session.Item.Status, err)
	}
	r := domain.Rule{Subtype: "intact"}
	if err := applyFields(&r, []string{"subtype=none"}); err != nil || r.Subtype != "" {
		t.Fatalf("subtype=none did not clear Subtype: %q err=%v", r.Subtype, err)
	}

	// 4. screenFilter distinguishes explicit percentile=0 from unset.
	itScreen := interaction{bot: b, key: key, now: time.Now()}
	if err := itScreen.screenEdit("percentile=0"); err != nil {
		t.Fatal(err)
	}
	pct := 0.5
	row := screenRow{Score: domain.Opportunity{Side: "sell", Percentile: &pct}}
	if screenMatches(itScreen.session.ScreenFilter, row, time.Now()) {
		t.Fatal("explicit percentile=0 matched 50th percentile row")
	}

	// 5. nextVariant on non-ranked item (relic) uses search back button instead of rank-view.
	relic, err := b.Store.CatalogItem(ctx, "relic")
	if err != nil {
		t.Fatal(err)
	}
	itVar := interaction{bot: b, key: key, now: time.Now(), session: session{Version: sessionVersion, Mode: "watch", Search: "relic", Draft: domain.Rule{Slug: "relic"}}}
	if err := itVar.nextVariant(ctx, relic); err != nil {
		t.Fatal(err)
	}
	if len(itVar.session.Actions) == 0 || itVar.session.Actions[0] == "rank-view" {
		t.Fatalf("non-ranked item nextVariant still loops to rank-view: %v", itVar.session.Actions)
	}

	// 6. finishQuote resets NewMessage=false when completing a non-media item quote.
	b.quotes = make(chan quoteTask, 8)
	b.quoteJobs = make(map[storage.BotKey]runningQuote)
	defer func() { b.quotes, b.quoteJobs = nil, nil }()
	_, err = b.Store.CommitUpdate(ctx, key.Bot, d.id+1, storage.BotAction{Key: key, SaveSession: true, Session: []byte(`{}`), Generation: "gen-edit", Expires: time.Now().Add(time.Hour)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	d.id++
	page := interaction{bot: b, key: key, now: time.Now(), session: session{Version: sessionVersion, Item: hybrid}, result: reply{Chat: key.Chat, Generation: "gen-edit", NewMessage: true}}
	if err := b.finishQuote(ctx, quoteTask{page: page, update: d.id}, ""); err != nil {
		t.Fatal(err)
	}
	_, raw, err := b.Store.PendingReply(ctx, key.Bot, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var finished reply
	if err := json.Unmarshal(raw, &finished); err != nil || finished.NewMessage {
		t.Fatalf("finishQuote kept NewMessage=true for non-media quote: %+v %v", finished, err)
	}

	// 7. LockConsumer accepts LockKey hex and rejects raw short numeric ID.
	if _, err := LockConsumer("12345"); err == nil {
		t.Fatal("LockConsumer accepted short numeric ID")
	}
	unlock, err := LockConsumer(b.Out.LockKey())
	if err != nil {
		t.Fatalf("LockConsumer rejected valid LockKey: %v", err)
	}
	unlock()
}

func TestHeavyQueueSaturationPreservesLightQuotesAndRecoversFromPanic(t *testing.T) {
	b, _ := interactionFixture(t)
	ctx, stop := context.WithTimeout(t.Context(), 4*time.Second)
	defer stop()
	started := make(chan struct{})
	var request atomic.Int64
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP,
		config.Market{RequestsPerSecond: 100}, testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "analysis") && request.Add(1) == 1 {
				close(started)
				<-r.Context().Done()
				panic("private request payload")
			}
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[]}`)
		}))
	b.Market.EnableCache(time.Minute)
	now := time.Now()
	rule := domain.Rule{Slug: "burston_prime_set", Side: "sell", Source: "all", Platform: "pc", Language: "en", Status: "ingame", MinQuantity: 1}
	if _, err := b.Market.QuoteSnapshot(ctx, rule.Query(), false); err != nil {
		t.Fatal(err)
	}
	results, closeWorkers := b.startQuoteWorkers(ctx)
	defer closeWorkers()
	taskFor := func(user int64, kind, slug string) (quoteTask, context.CancelFunc) {
		key := storage.BotKey{Bot: b.Out.BotID(), User: user, Chat: user}
		gen := fmt.Sprint("work-", user)
		if _, err := b.Store.CommitUpdate(ctx, key.Bot, user, storage.BotAction{Key: key, SaveSession: true, Session: []byte(`{}`), Generation: gen, Expires: now.Add(time.Hour)}, now); err != nil {
			t.Fatal(err)
		}
		taskCtx, cancel := context.WithCancel(ctx)
		b.registerQuote(key, runningQuote{generation: gen, kind: kind, queuedAt: now, cancel: cancel})
		r := rule
		r.Slug = slug
		return quoteTask{ctx: taskCtx, update: user, page: interaction{bot: b, key: key, now: now,
			session: session{Item: r}, result: reply{Generation: gen}, analysisKind: kind, analysisPeriod: "sell"}}, cancel
	}
	long, cancel := taskFor(1, "opportunity", "analysis")
	defer cancel()
	if !b.enqueueQuote(long) {
		t.Fatal("first analysis rejected")
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("analysis did not reach transport")
	}
	for user := int64(2); user < 7; user++ {
		task, cancel := taskFor(user, "opportunity", "analysis")
		defer cancel()
		accepted := b.enqueueQuote(task)
		if accepted != (user < 6) {
			t.Fatalf("unexpected acceptance at queue depth %d", user-1)
		}
		if !accepted {
			b.cancelQuote(task.page.key, task.page.result.Generation)
		}
	}
	if work := b.analysisWorkLines(time.Now()); len(work) != 5 || !strings.HasPrefix(work[0], "运行 · 机会评分 · 已执行") ||
		!strings.HasPrefix(work[1], "排队 · 机会评分 · 已等待") {
		t.Fatalf("unexpected work under saturation: %q", work)
	}
	light, cancelLight := taskFor(7, "", rule.Slug)
	defer cancelLight()
	if !b.enqueueQuote(light) {
		t.Fatal("light quote rejected under isolated analysis queue saturation")
	}
	select {
	case got := <-results:
		if got.update != light.update {
			t.Fatalf("light quote was blocked: got completion for %d", got.update)
		}
	case <-ctx.Done():
		t.Fatal("light quote did not complete")
	}
	cancel()
	var sawPanic, sawNext bool
	for !sawPanic || !sawNext {
		select {
		case got := <-results:
			sawPanic = sawPanic || got.update == long.update && got.notice != ""
			sawNext = sawNext || got.update == 2
		case <-ctx.Done():
			t.Fatalf("worker did not report panic and continue: panic=%t next=%t", sawPanic, sawNext)
		}
	}
	b.quoteMu.Lock()
	completed := b.quoteJobs[long.page.key]
	b.quoteMu.Unlock()
	if completed.kind != "" {
		t.Fatal("finished worker still appeared as active")
	}
}

func TestBotAuditRegressionsRoundTwo(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}

	// 1. digestPeriod midnight wrap returns the previous civil day’s scheduled time.
	day2 := time.Date(2026, 9, 8, 0, 15, 0, 0, time.UTC)
	period, scheduled := digestPeriod(storage.DigestPreference{Cadence: "daily", Minute: 23*60 + 30, Zone: "UTC"}, day2)
	wantScheduled := time.Date(2026, 9, 7, 23, 30, 0, 0, time.UTC)
	if period != "daily/2026-09-07" || !scheduled.Equal(wantScheduled) {
		t.Fatalf("midnight wrap digestPeriod = (%q, %s), want (daily/2026-09-07, %s)", period, scheduled, wantScheduled)
	}

	// 2. opportunity ignores legacy/non-REST ReferenceQuote instead of zeroing a valid cached snapshot.
	now := time.Now().Truncate(time.Second)
	rule := domain.Rule{ID: "opp", Slug: "burston_prime_set", Mode: domain.Threshold, Side: "sell", Source: "all", Platform: "pc", Crossplay: true, Language: "en", Status: "any", MinQuantity: 1, Target: 50, Interval: time.Minute, Enabled: true}
	cached := market.Snapshot{
		At:     now.Add(-time.Minute),
		Source: market.Manual,
		Orders: []domain.Order{{ID: "s1", Side: "sell", Platinum: 45, Quantity: 2, User: domain.User{Name: "Seller", Status: "ingame"}}},
	}
	legacyPrice := 99
	legacyRef := storage.ReferenceQuote{At: now, Source: "legacy", Price: &legacyPrice}
	it := interaction{bot: b, key: key, now: now}
	opp, _, err := it.opportunity(ctx, rule, "sell", cached, legacyRef, now)
	if err != nil || opp.Price != 45 {
		t.Fatalf("legacy ReferenceQuote corrupted valid snapshot: opp=%+v err=%v", opp, err)
	}

	// 3. preferenceValue rejects invalid group and rejects interval/cooldown on quote group.
	for _, bad := range []struct{ kind, val string }{
		{"invalid/platform", "pc"},
		{"quote/interval", "30s"},
		{"quote/cooldown", "5m"},
	} {
		it := interaction{bot: b, key: key, now: now}
		if err := it.preferenceValue(ctx, bad.kind, bad.val); err != nil {
			t.Fatal(err)
		}
		if len(it.pref) != 0 || !strings.Contains(it.result.Text, "无效") {
			t.Fatalf("accepted invalid preference %s=%s: %q", bad.kind, bad.val, it.result.Text)
		}
	}

	// 4. localizedNotice rewrites both HTML and legacy timestamps; NotificationKeys unescapes HTML whisper.
	if err := (&interaction{bot: b, key: key, now: now}).preferenceValue(ctx, "zone", "Asia/Taipei"); err != nil {
		t.Fatal(err)
	}
	d.press(d.text("/settings"), "时区")
	d.text("Asia/Taipei")
	htmlNotice := "<blockquote>🕒 <b>采集时间</b>：2026-12-07T00:00:00Z</blockquote>\n<code>/w &lt;Seller&gt; Hi!</code>"
	localized := b.NotificationText(ctx, owner, htmlNotice)
	if !strings.Contains(localized, "2026-12-07 08:00:00 CST</blockquote>") {
		t.Fatalf("HTML localizedNotice failed: %q", localized)
	}
	legacyLocalized := b.NotificationText(ctx, owner, "采集时间：2026-12-07T00:00:00Z")
	if !strings.Contains(legacyLocalized, "采集时间：2026-12-07 08:00:00 CST") {
		t.Fatalf("legacy localizedNotice failed: %q", legacyLocalized)
	}
	if err := b.Store.BootstrapRules(ctx, []domain.Rule{rule}, "dest", now); err != nil {
		t.Fatal(err)
	}
	keys := b.NotificationKeys(ctx, owner, storage.Notification{RuleID: rule.ID, Revision: 1, Slug: "burston_prime_set"}, localized)
	if len(keys) < 3 || len(keys[0]) < 2 || keys[0][0].Copy == nil || keys[0][0].Copy.Text != "/w <Seller> Hi!" {
		t.Fatalf("NotificationKeys did not extract unescaped whisper: %+v", keys)
	}

	// 5. ops errors shows 正常 instead of blank Market status when healthy.
	status := d.text("/status")
	errs := d.press(status, "最近异常")
	if !strings.Contains(errs.Text, "Market 正常") {
		t.Fatalf("ops errors printed blank Market status: %q", errs.Text)
	}
}

func TestQuoteAndOrdersRespectTradeUnitAndSource(t *testing.T) {
	b, d := interactionFixture(t)
	client := testhttp.Client(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v2/orders/item/burston_prime_set" {
			t.Errorf("unexpected source %s", req.URL.Path)
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[
			{"id":"single","type":"buy","platinum":20,"quantity":1,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Single","status":"online"}},
			{"id":"bulk","type":"buy","platinum":80,"perTrade":4,"quantity":8,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Bulk","status":"online"}}
		]}`)
	})
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, client)
	b.Market.EnableCache(time.Minute)
	for _, tc := range []struct {
		mode                    domain.WatchMode
		unit                    int
		price, player, excluded string
	}{
		{domain.NewHigh, 1, "20 p", "Single", "Bulk"},
		{domain.NewHigh, 4, "80 p / 4 件", "Bulk", "Single"},
		{domain.Threshold, 0, "80 p / 4 件", "Bulk", ""},
	} {
		r := domain.Rule{ID: fmt.Sprintf("watch-%d", tc.unit), Slug: "burston_prime_set", Mode: tc.mode, Side: "buy", Source: "all", Platform: "pc", Language: "en", Status: "online", PerTrade: tc.unit, MinQuantity: 1, Interval: time.Minute, Enabled: true}
		if tc.mode == domain.Threshold {
			r.Target = 20
		}
		if err := b.Store.ChangeRule(t.Context(), storage.RuleChange{Rule: r}, time.Now()); err != nil {
			t.Fatal(err)
		}
		card := d.press(d.text("/list "+r.ID), "当前价格")
		if strings.Count(card.Text, "最高买价 "+tc.price) != 2 || !strings.Contains(card.Text, tc.player) || tc.excluded != "" && strings.Contains(card.Text, tc.excluded) {
			t.Fatal(card.Text)
		}
		orders := d.press(card, "查看订单")
		if !strings.Contains(orders.Text, "完整可见订单") || !strings.Contains(orders.Text, tc.price) || tc.excluded != "" && strings.Contains(orders.Text, tc.excluded) {
			t.Fatal(orders.Text)
		}
		if tc.unit == 4 {
			filtered := d.press(d.press(d.press(orders, "返回商品"), "报价过滤"), "游戏内")
			if !strings.Contains(filtered.Text, "当前筛选 · 游戏内在线") || !strings.Contains(filtered.Text, "当前筛选条件下暂无订单") || !strings.Contains(filtered.Text, "网站在线 · 最低卖价 —（0 单） · 最高买价 80 p / 4 件（1 单）") {
				t.Fatal(filtered.Text)
			}
		}
	}
}

func TestLoadingPageSurvivesHintsAndFavorite(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	b.quotes = make(chan quoteTask, 1)
	b.quoteJobs = make(map[storage.BotKey]runningQuote)
	pending := d.text("burston_prime_set")
	queued := func() quoteTask {
		t.Helper()
		select {
		case task := <-b.quotes:
			return task
		default:
			t.Fatal("missing background task")
			return quoteTask{}
		}
	}
	task := queued()
	key := task.page.key
	for _, input := range []string{"/foo", strings.Repeat("长", 65)} {
		r := d.text(input)
		if !r.NewMessage || r.Generation != "" || strings.Contains(r.Text, "正在获取") || len(r.Keys) == 0 {
			t.Fatalf("bad hint: %+v", r)
		}
	}
	fav := d.press(pending, "收藏商品")
	if task.ctx.Err() != nil || fav.Generation != pending.Generation || !strings.Contains(fav.Text, "正在获取") {
		t.Fatal("favorite replaced pending quote", fav)
	}
	task.page.session.Quote = summarizeItemQuote(task.page.session.Item, market.Snapshot{At: time.Now(), Orders: []domain.Order{
		{ID: "offer", Side: "sell", Quantity: 1, Platinum: 28, User: domain.User{Name: "Trader", Status: "online"}},
	}})
	finish := func(task quoteTask) reply {
		t.Helper()
		if err := b.finishQuote(ctx, task, ""); err != nil {
			t.Fatal(err)
		}
		id, raw, err := b.Store.PendingReply(ctx, key.Bot, time.Now())
		var got reply
		if err != nil || id != -task.update || json.Unmarshal(raw, &got) != nil || got.NewMessage {
			t.Fatalf("completion: %d %s %v", id, raw, err)
		}
		if err := b.Store.CompleteReply(ctx, key.Bot, id); err != nil {
			t.Fatal(err)
		}
		return got
	}
	final := finish(task)
	if !strings.Contains(final.Text, "28 p") || strings.Contains(final.Text, "正在获取") {
		t.Fatal(final.Text)
	}
	d.button(final, "取消收藏")
	// Token stayed stable across favorite + background completion, so pre-completion buttons remain valid.
	menu := d.press(fav, "市场分析")
	analysis := d.press(menu, "市场价格图表")
	if !strings.Contains(analysis.Text, "正在准备") {
		t.Fatal(analysis)
	}
	task = queued()
	d.text("/foo")
	if task.ctx.Err() != nil {
		t.Fatal("hint cancelled analysis")
	}
	b.Out = telegram.New(testhttp.URL, "123:fake", fmt.Sprint(owner), testhttp.Client(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasSuffix(req.URL.Path, "/sendPhoto") {
			t.Errorf("unexpected method: %s", req.URL.Path)
		}
		if _, err := fmt.Fprint(w, `{"ok":true,"result":{"message_id":45}}`); err != nil {
			t.Error(err)
		}
	}))
	task.page.analysisMedia = []byte("chart")
	task.page.sendAnalysisMedia(ctx)
	if r := finish(task); !strings.Contains(r.Text, "已发送独立附件") || strings.Contains(r.Text, "正在准备") {
		t.Fatal(r)
	}
}

func TestExpiredNavigationAndPrivateActions(t *testing.T) {
	b, d := interactionFixture(t)
	menu := d.text("/start")
	expire := func() {
		t.Helper()
		if err := b.Store.PruneBot(t.Context(), time.Now().Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	if r := d.press(menu, "搜索商品"); !strings.Contains(r.Text, "请输入") {
		t.Fatal(r)
	}
	item := d.text("burston_prime_set")
	expire()
	if r := d.press(item, "收藏商品"); !strings.Contains(r.Toast, "失效") {
		t.Fatal("expired action", r)
	}
	if r := d.click("nav:open:favorite", owner); !strings.Contains(r.Toast, "失效") {
		t.Fatal("unbound write", r)
	}
	if r := d.press(item, "主菜单"); !strings.Contains(r.Text, "FormaWatch") {
		t.Fatal(r)
	}
	keys := b.NotificationKeys(t.Context(), owner, storage.Notification{Digest: true}, "")
	if len(keys) != 1 || len(keys[0]) != 3 {
		t.Fatal("missing digest navigation", keys)
	}
	if r := d.press(reply{Keys: keys}, "简报设置"); !r.NewMessage || !strings.Contains(r.Text, "简报") {
		t.Fatal(r)
	}
}

func TestPoisonUpdateAndCancellation(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	u := telegram.Update{ID: 1, Message: &telegram.Message{From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: owner, Type: "private"}, Text: "/start"}}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for n := 0; n < 4; n++ {
		if err := b.handle(cancelled, u); err == nil {
			t.Fatal("cancelled request accepted")
		}
	}
	client := b.Market
	b.Market = nil // panic while rendering the menu, before committing the update
	for n := 1; n <= 3; n++ {
		err := b.handle(ctx, u)
		if (err != nil) != (n < 3) {
			t.Fatalf("attempt %d: %v", n, err)
		}
		offset, _, err := b.Store.Offset(ctx, b.Out.BotID())
		if err != nil || n < 3 && offset != 0 || n == 3 && offset != 2 {
			t.Fatal(offset, err)
		}
	}
	b.Market = client
	d.id = 1
	if r := d.text("/start"); !strings.Contains(r.Text, "FormaWatch") {
		t.Fatal(r)
	}
}

func TestEnglishNavigationAndLocalRecoveryTime(t *testing.T) {
	b, d := interactionFixture(t)
	settings := d.text("/settings locale en")
	if !strings.Contains(settings.Text, "Watch defaults") {
		t.Fatal(settings.Text)
	}
	menu := d.press(settings, "Main menu")
	if !strings.Contains(menu.Text, "Price alerts today") {
		t.Fatal(menu.Text)
	}
	if r := d.press(menu, "Search items"); !strings.Contains(r.Text, "Enter a Chinese or English") {
		t.Fatal(r)
	}
	item := d.text("burston_prime_set")
	d.button(item, "Refresh prices")
	if !strings.Contains(item.Text, "Market unavailable") {
		t.Fatal(item.Text)
	}
	b.Config.Telegram.DefaultTimezone = "Asia/Taipei"
	text := b.NotificationText(t.Context(), owner, "🕒 <b>试探恢复时间</b>：<code>2026-01-01T00:00:00Z</code> 之后低频试探恢复。</blockquote>")
	if !strings.Contains(text, "08:00:00") || strings.Contains(text, "T00:00:00Z") {
		t.Fatal(text)
	}
}

func TestAuditFixesV080(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()

	// 1. Settings marks ✓ on 60s default and 2m intervals.
	settings := d.text("/settings")
	d.button(settings, "✓ 60s")
	settings = d.press(settings, "2m")
	d.button(settings, "✓ 2m")

	// 2. Digest renders in digest_preferences.zone rather than general timezone.
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	i := interaction{bot: b, key: key, now: now}
	p := storage.DigestPreference{Cadence: "daily", Minute: 20 * 60, Zone: "Asia/Taipei", Pool: "favorite"}
	digestBody, err := i.digestText(ctx, p, nil, false, now)
	if err != nil || !strings.Contains(digestBody, "Asia/Taipei") || !strings.Contains(digestBody, "20:00") {
		t.Fatalf("digestText ignored digest zone: %s (err=%v)", digestBody, err)
	}

	// 3. Complete notification button emits Toast (Chinese & English).
	b.Config.Telegram.MaxRules = 1
	d.press(d.text("burston_prime_set"), "盯新低价")
	rules, err := b.Store.Rules(ctx)
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
	nKeys := b.NotificationKeys(ctx, owner, storage.Notification{RuleID: rules[0].ID, Revision: rules[0].Revision, Slug: rules[0].Slug, NewLow: true}, "alert")
	completeRes := d.step(telegram.Update{Callback: &telegram.Callback{
		ID: "cb-complete", Data: nKeys[2][2].Data, From: telegram.User{ID: owner},
		Message: &telegram.Message{ID: 600, Chat: telegram.Chat{ID: owner, Type: "private"}},
	}})
	if completeRes.Toast != "已完成监控" {
		t.Fatalf("complete toast = %q, want 已完成监控", completeRes.Toast)
	}

	// 4. ErrRuleLimit returns localized standalone reply without overwriting navigation generation.
	d.text("/settings locale en")
	navBefore, err := b.Store.Navigation(ctx, key)
	if err != nil || navBefore.Generation == "" {
		t.Fatalf("navBefore = %+v err=%v", navBefore, err)
	}
	limitReply := d.text("/watch rolling_guard sell 100 0")
	if !limitReply.NewMessage || limitReply.Generation != "" || !strings.Contains(limitReply.Text, "Watch limit reached") || len(limitReply.Keys) == 0 {
		t.Fatalf("bad English limit reply: %+v", limitReply)
	}
	navAfter, err := b.Store.Navigation(ctx, key)
	if err != nil || navAfter.Generation != navBefore.Generation {
		t.Fatalf("limit reply overwrote navigation generation: %q -> %q", navBefore.Generation, navAfter.Generation)
	}

	// 5. /edit rejects explicit =0 on positive signal/per_trade fields, and replay enforces 365d cooldown cap.
	b.Config.Telegram.MaxRules = 10
	d.text("/settings locale zh-hans")
	badEdit := d.text("/edit " + rules[0].ID + " window_days=0")
	if !strings.Contains(badEdit.Text, "无效") {
		t.Fatalf("window_days=0 was not rejected: %s", badEdit.Text)
	}
	badPerTrade := d.text("/edit " + rules[0].ID + " per_trade=0")
	if !strings.Contains(badPerTrade.Text, "无效") {
		t.Fatalf("per_trade=0 was not rejected: %s", badPerTrade.Text)
	}
	ri := interaction{bot: b, key: key, now: now, session: session{Replay: rules[0]}}
	if err := ri.replaySet(ctx, []string{"cooldown=8761h"}); err != nil || !strings.Contains(ri.result.Text, "0s–365d") {
		t.Fatalf("replay accepted cooldown > 365d: text=%q err=%v", ri.result.Text, err)
	}

	// 6. refreshMarketPool preserves Language header on statistics requests.
	var gotLang atomic.Value
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		gotLang.Store(r.Header.Get("Language"))
		_, _ = fmt.Fprint(w, `{"payload":{"statistics_closed":{"48hours":[],"90days":[]},"statistics_live":{"48hours":[],"90days":[]}}}`)
	}))
	i.refreshMarketPool(ctx, rules)
	if lang, _ := gotLang.Load().(string); lang == "" {
		t.Fatalf("refreshMarketPool sent empty Language header")
	}

	// 7. /status -> ops jobs preserves the user's running job until ops cancel is clicked.
	_, stopWorkers := b.startQuoteWorkers(ctx)
	jobCtx, jobCancel := context.WithCancel(ctx)
	defer jobCancel()
	b.registerQuote(key, runningQuote{generation: "running-gen", kind: "replay", queuedAt: now.Add(-10 * time.Second), startedAt: now.Add(-5 * time.Second), cancel: jobCancel})
	statusPage := d.text("/status")
	jobsPage := d.press(statusPage, "分析任务")
	if jobCtx.Err() != nil {
		t.Fatal("opening /status -> ops jobs prematurely cancelled the user's own job")
	}
	if !strings.Contains(jobsPage.Text, "策略回测") {
		t.Fatalf("ops jobs did not list running job: %s", jobsPage.Text)
	}
	d.press(jobsPage, "取消本会话任务")
	if jobCtx.Err() == nil {
		t.Fatal("ops cancel did not cancel the user's running job")
	}
	stopWorkers()

	// 8. English quote filter translates status labels (no raw "ingame") & attachment notice uses newline separator.
	d.text("/settings locale en")
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/top") {
			_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":{"buy":[],"sell":[{"id":"s1","type":"sell","platinum":42,"quantity":1,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Tenno","status":"ingame"}}]},"error":null}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"test","data":[{"id":"s1","type":"sell","platinum":42,"quantity":1,"updatedAt":"2026-12-07T00:00:00Z","user":{"ingameName":"Tenno","status":"ingame"}}],"error":null}`)
	}))
	enPrefs := d.press(d.text("/settings"), "Quote filters")
	d.press(enPrefs, "In game")
	enItem := d.text("burston_prime_set")
	if strings.Contains(enItem.Text, "Current filter · ingame") || !strings.Contains(enItem.Text, "Current filter · In game") {
		t.Fatalf("English quote status not translated: %s", enItem.Text)
	}
	b.Out = telegram.New(testhttp.URL, "123:fake", fmt.Sprint(owner), testhttp.Client(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":99}}`)
	}))
	att := interaction{bot: b, key: key, analysisKind: "ledger-export", analysisText: "done", analysisMedia: []byte("csv")}
	att.sendAnalysisMedia(ctx)
	if !strings.HasPrefix(att.analysisText, "done\n") {
		t.Fatalf("missing newline separator before attachment notice: %q", att.analysisText)
	}
}

func TestBatchFiltersPreviewAndConflict(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	b.Config.Telegram.WatchPageSize = 1
	base, err := b.Config.Rule(config.Watch{ID: "a", Slug: "rolling_guard", Side: "sell", Target: 17, Status: "ingame", Source: "all"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		r := base
		r.ID = id
		switch id {
		case "b":
			r.Enabled = false
			r.Mode = domain.NewLow
			r.Target = 0
		case "c":
			r.Status = "online"
		case "d":
			r.Slug = "burston_prime_set"
		case "e":
			r.Side = "buy"
		}
		if err := b.Store.ChangeRule(ctx, storage.RuleChange{Rule: r}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string) domain.Rule {
		t.Helper()
		r, err := b.Store.Rule(ctx, id, false)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := b.Store.ChangeRule(ctx, storage.RuleChange{Rule: read("f"), Complete: true}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r := d.press(d.text("/list"), "批量管理")
	r = d.press(r, "卖单")
	d.press(r, "搜索")
	r = d.text("翻滚防护")
	if !strings.Contains(r.Text, "当前筛选 3 条") {
		t.Fatal(r.Text)
	}
	r = d.press(r, "翻滚防护")
	r = d.press(r, "下一页")
	r = d.press(r, "翻滚防护")
	if !strings.Contains(r.Text, "共选 2 条") {
		t.Fatal(r.Text)
	}
	r = d.press(r, "全选筛选结果")
	r = d.press(r, "批量修改")
	r = d.press(r, "在线状态")
	r = d.press(r, "网站或游戏内在线")
	if !strings.Contains(r.Text, "需要修改 2 条") || !strings.Contains(r.Text, "无需修改 1 条") || !strings.Contains(r.Text, "1 条监控将重建价格基准") || read("b").Status != "ingame" {
		t.Fatal(r.Text)
	}
	a := read("a")
	a.Target = 22
	if err := b.Store.ChangeRule(ctx, storage.RuleChange{Rule: a}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r = d.press(r, "确认修改")
	if !strings.Contains(r.Text, "成功 1 条") || !strings.Contains(r.Text, "变更 1 条") {
		t.Fatal(r.Text)
	}
	if a, low := read("a"), read("b"); a.Status != "ingame" || a.Target != 22 || low.Enabled || low.Status != "online" || low.Mode != domain.NewLow {
		t.Fatal(a, low)
	}
	for id, revision := range map[string]int64{"c": 1, "d": 1, "e": 1, "f": 2} {
		if got := read(id); got.Revision != revision {
			t.Fatal(got)
		}
	}
}

func TestBatchSettingsAndIncompatibleRules(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	for n := range 7 {
		r, err := b.Config.Rule(config.Watch{ID: fmt.Sprintf("rule-%d", n), Slug: "rolling_guard", Side: "sell", Target: 17, Status: "online", Source: "all"})
		if err != nil {
			t.Fatal(err)
		}
		if n == 6 {
			r.Mode = domain.NewLow
			r.Target = 0
		}
		if err := b.Store.ChangeRule(ctx, storage.RuleChange{Rule: r}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	edit := func(field string) reply {
		t.Helper()
		r := d.press(d.text("/list"), "批量管理")
		r = d.press(r, "全选筛选结果")
		return d.press(d.press(r, "批量修改"), field)
	}
	r := d.press(edit("订单来源"), "/top")
	r = d.press(r, "下一页")
	if !strings.Contains(r.Text, "新低价监控仅支持") || !strings.Contains(r.Text, "不兼容 1 条") {
		t.Fatal(r.Text)
	}
	d.press(r, "确认修改 6 条")
	for _, setting := range [][2]string{{"监控周期", "90s"}, {"通知冷却", "0s"}, {"最低数量", "3"}} {
		edit(setting[0])
		if setting[0] == "监控周期" {
			bad := d.text("oops")
			if !strings.Contains(bad.Text, "无效") {
				t.Fatal(bad.Text)
			}
		}
		d.press(d.text(setting[1]), "确认修改 7 条")
	}
	d.press(d.press(edit("执行方式"), "混合加速"), "确认修改 7 条")
	d.press(d.press(edit("实时优先级"), "2"), "确认修改 7 条")
	r = d.press(edit("在线状态"), "离线")
	if !strings.Contains(r.Text, "不兼容 7 条") {
		t.Fatal(r.Text)
	}
	d.press(r, "取消")
	d.press(edit("暂停"), "确认暂停 7 条")
	d.press(edit("恢复"), "确认恢复 7 条")
	rules, err := b.Store.Rules(ctx)
	if err != nil || len(rules) != 7 {
		t.Fatal(rules, err)
	}
	for _, r := range rules {
		if !r.Enabled || r.Status != "online" || r.Interval != 90*time.Second || r.Cooldown != 0 || r.MinQuantity != 3 || r.Execution != "hybrid" || r.Priority != 2 || (r.Source == "all") != (r.Mode == domain.NewLow) {
			t.Fatal(r)
		}
	}
}

func TestParseDigestTime(t *testing.T) {
	for _, tc := range []struct {
		in     string
		minute int
		ok     bool
	}{
		{"08:15", 8*60 + 15, true},
		{"9:30", 9*60 + 30, true},
		{"19：30", 19*60 + 30, true},
		{"19", 19 * 60, true},
		{"0", 0, true},
		{"00:00", 0, true},
		{"23:59", 23*60 + 59, true},
		{"24:00", 0, false},
		{"25:00", 0, false},
		{"19:60", 0, false},
		{"9:5", 0, false},
		{"+9:30", 0, false},
		{"-1", 0, false},
		{"09:30:00", 0, false},
		{"", 0, false},
	} {
		got, ok := parseDigestTime(tc.in)
		if ok != tc.ok || got != tc.minute {
			t.Fatalf("parseDigestTime(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.minute, tc.ok)
		}
	}
}

func TestDigestSettingsImmediateSaveAndCommands(t *testing.T) {
	b, d := interactionFixture(t)
	b.Config.Telegram.DefaultTimezone = "Asia/Taipei"
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	read := func() storage.DigestPreference {
		t.Helper()
		p, err := b.Store.DigestPreference(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	hasNav := func(r reply, data string) bool {
		for _, row := range r.Keys {
			for _, btn := range row {
				if btn.Data == data {
					return true
				}
			}
		}
		return false
	}
	// Empty pools fall back to favorite.
	r := d.text("/digest")
	if !strings.Contains(r.Text, "商品池为空") || !strings.Contains(r.Text, "Asia/Taipei") || read().Revision != 0 {
		t.Fatal(r)
	}
	// Adding an active watch makes first-time digest auto-select active instead of empty favorite.
	if r := d.text("/watch rolling_guard sell 15 0"); !strings.Contains(r.Text, "已添加监控") {
		t.Fatal(r)
	}
	r = d.text("/digest")
	if !strings.Contains(r.Text, "活跃监控 · 1") || !strings.Contains(r.Text, "推荐设置") || read().Revision != 0 {
		t.Fatal(r)
	}
	// Previewing before saving does not persist, and offers one-tap enable on the preview page.
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, testhttp.Client(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	r = d.press(r, "立即预览")
	if !strings.Contains(r.Text, "活跃监控") || !strings.Contains(r.Text, "Asia/Taipei") || read().Revision != 0 {
		t.Fatal(r, read())
	}
	r = d.press(r, "启用简报")
	saved := read()
	if !saved.Enabled || saved.Zone != "Asia/Taipei" || saved.Minute != 19*60 || saved.Pool != "active" || saved.Revision != 1 {
		t.Fatal(saved)
	}
	// Existing schedule keeps its own timezone when default timezone changes, and edits save immediately.
	b.Config.Telegram.DefaultTimezone = "UTC"
	r = d.press(d.press(r, "推送频率"), "每周一")
	if p := read(); p.Cadence != "weekly" || p.Zone != "Asia/Taipei" || p.Revision != saved.Revision+1 {
		t.Fatal(p)
	}
	d.press(r, "推送时间")
	if bad := d.text("25:00"); !strings.Contains(bad.Text, "HH:MM") || !hasNav(bad, "nav:new:digest") {
		t.Fatal(bad)
	}
	r = d.text("9：30")
	if p := read(); p.Minute != 9*60+30 || !strings.Contains(r.Text, "09:30") || !strings.Contains(r.Text, "已保存") {
		t.Fatal(p, r)
	}
	d.press(r, "推送时区")
	if bad := d.text("Local"); !strings.Contains(bad.Text, "IANA") || !hasNav(bad, "nav:new:digest") {
		t.Fatal(bad)
	}
	r = d.text("Europe/London")
	if p := read(); p.Zone != "Europe/London" || !strings.Contains(r.Text, "Europe/London") {
		t.Fatal(p, r)
	}
	// Enabled digest rejects switching to an empty pool.
	r = d.press(d.press(r, "商品池"), "收藏商品 · 0")
	if !strings.Contains(r.Text, "不能切换为空商品池") || read().Pool != "active" || !read().Enabled {
		t.Fatal(r, read())
	}
	// Slash commands: preview, off, 3-arg config (keeps zone), 4-arg bare custom pool name, on.
	if prev := d.text("/digest preview"); !strings.Contains(prev.Text, "7d") || !strings.Contains(prev.Text, "Europe/London") {
		t.Fatal(prev)
	}
	d.text("/digest off")
	if read().Enabled {
		t.Fatal(read())
	}
	d.press(d.press(d.text("/start"), "市场机会"), "新建商品池")
	d.text("常用池")
	if bad := d.text("/digest bad"); !strings.Contains(bad.Text, "/digest daily|weekly") || !hasNav(bad, "nav:new:digest") {
		t.Fatal(bad)
	}
	d.text("/digest daily 19 常用池")
	if p := read(); p.Enabled || p.Cadence != "daily" || p.Minute != 19*60 || p.Zone != "Europe/London" || p.Pool != "custom/常用池" {
		t.Fatal(p)
	}
	d.text("/digest daily 8:15 Asia/Tokyo active")
	if p := read(); p.Enabled || p.Cadence != "daily" || p.Minute != 8*60+15 || p.Zone != "Asia/Tokyo" || p.Pool != "active" {
		t.Fatal(p)
	}
	d.text("/digest on")
	if !read().Enabled {
		t.Fatal(read())
	}
}

func TestDigestPoolPickerCatchupAndLastDelivery(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	d.press(d.press(d.text("/start"), "市场机会"), "新建商品池")
	d.text("组合一")
	// Selecting an empty custom pool while disabled saves immediately.
	r := d.press(d.press(d.text("/start"), "市场简报"), "商品池")
	r = d.press(r, "组合一 · 0")
	if !strings.Contains(r.Text, "商品池为空") || !strings.Contains(r.Text, "已保存") {
		t.Fatal(r)
	}
	p, err := b.Store.DigestPreference(ctx, key)
	if err != nil || p.Pool != "custom/组合一" || p.Enabled || p.Revision != 1 {
		t.Fatal(p, err)
	}
	r = d.press(d.text("rolling_guard"), "0")
	d.press(d.press(r, "商品池"), "组合一")
	r = d.press(d.text("/start"), "市场简报")
	if !strings.Contains(r.Text, "组合一 · 1") {
		t.Fatal(r)
	}
	r = d.press(d.press(r, "推送频率"), "每周一")
	r = d.press(d.press(r, "推送时区"), "Asia/Taipei")
	r = d.press(r, "启用")
	p, err = b.Store.DigestPreference(ctx, key)
	if err != nil || p.Pool != "custom/组合一" || p.Cadence != "weekly" || p.Zone != "Asia/Taipei" || !p.Enabled {
		t.Fatal(p, err)
	}
	i := interaction{bot: b, key: key, now: time.Date(2026, 12, 6, 23, 30, 0, 0, time.UTC)}
	if next, err := i.nextDigest(ctx, p, false); err != nil || next != "2026-12-07 19:00" {
		t.Fatal(next, err)
	}
	i.now = i.now.Add(12 * time.Hour)
	if next, err := i.nextDigest(ctx, p, false); err != nil || !strings.Contains(next, "补发") {
		t.Fatal(next, err)
	}
	// Saving an enabled schedule inside the 2-hour catch-up window shows the catch-up notice.
	i.digest = &p
	if err := i.digestSettings(ctx, p, false, "1", false, false); err != nil || !strings.Contains(i.result.Text, "两小时补发窗口") {
		t.Fatalf("missing catch-up hint: %q (%v)", i.result.Text, err)
	}
	i.digest = nil
	if err := b.Store.QueueDigest(ctx, key, p, "weekly/2026-12-07", "test", i.now); err != nil {
		t.Fatal(err)
	}
	if next, err := i.nextDigest(ctx, p, true); err != nil || !strings.Contains(next, "补发") {
		t.Fatal(next, err)
	}
	if next, err := i.nextDigest(ctx, p, false); err != nil || !strings.Contains(next, "已排队") {
		t.Fatal(next, err)
	}
	if err := i.digestSettings(ctx, p, false, "1", false, false); err != nil || !strings.Contains(i.result.Text, "最近投递") || !strings.Contains(i.result.Text, "排队中") {
		t.Fatalf("missing queued delivery line: %q (%v)", i.result.Text, err)
	}
	n, err := b.Store.ClaimDigest(ctx, key.Bot, "dest", i.now)
	if err != nil || n.ID == 0 {
		t.Fatal(n, err)
	}
	if err = b.Store.Complete(ctx, n, "dest", "sent", 42, "", time.Time{}, time.Time{}, i.now); err != nil {
		t.Fatal(err)
	}
	if err := i.digestSettings(ctx, p, false, "1", false, false); err != nil || !strings.Contains(i.result.Text, "已发送") {
		t.Fatalf("missing sent delivery line: %q (%v)", i.result.Text, err)
	}
	p.Minute = 21 * 60
	if next, err := i.nextDigest(ctx, p, true); err != nil || next != "2026-12-14 21:00" {
		t.Fatal(next, err)
	}
	// Legacy holdings pool: cannot enable, can pause or switch directly to a non-empty pool.
	legacy := storage.DigestPreference{Cadence: "daily", Zone: "UTC", Minute: 19 * 60, Pool: "holdings", Enabled: true}
	d.id++
	if _, err := b.Store.CommitUpdate(ctx, key.Bot, d.id, storage.BotAction{Key: key, Digest: &legacy}, i.now); err != nil {
		t.Fatal(err)
	}
	r = d.text("/digest")
	if !strings.Contains(r.Text, "原商品池已停用") {
		t.Fatal(r)
	}
	r = d.press(d.press(r, "商品池"), "组合一 · 1")
	p, err = b.Store.DigestPreference(ctx, key)
	if err != nil || p.Pool != "custom/组合一" || !p.Enabled || !strings.Contains(r.Text, "已保存") {
		t.Fatal(p, r, err)
	}
}

func TestConfigFlowAuditFixesAllModules(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	hasBtn := func(r reply, substr string) bool {
		for _, row := range r.Keys {
			for _, btn := range row {
				if strings.Contains(btn.Text, substr) || btn.Data == substr {
					return true
				}
			}
		}
		return false
	}

	// 1. Preferences: stay in pref-group, hide conflicting buttons, offer presets, and /cancel returns cleanly.
	pg := d.press(d.text("/settings"), "监控过滤")
	if len(pg.Keys) == 0 || len(pg.Keys[0]) != 5 {
		t.Fatalf("redundant platform text input button still present: %+v", pg.Keys)
	}
	pg = d.press(pg, "switch")
	if !strings.Contains(pg.Text, "监控默认过滤") || !strings.Contains(pg.Text, "偏好已保存") || hasBtn(pg, "开启跨平台") {
		t.Fatalf("switch pref-group UX: %s %+v", pg.Text, pg.Keys)
	}
	pg = d.press(pg, "离线")
	if !strings.Contains(pg.Text, "监控默认过滤") || hasBtn(pg, "有限样本") {
		t.Fatalf("offline pref-group UX: %s %+v", pg.Text, pg.Keys)
	}
	mq := d.press(pg, "最低库存")
	if !hasBtn(mq, "5") {
		t.Fatalf("missing min_quantity presets: %+v", mq.Keys)
	}
	if back := d.text("/cancel"); !strings.Contains(back.Text, "监控默认过滤") {
		t.Fatalf("cancel from watch/min_quantity left pref-group: %s", back.Text)
	}
	tz := d.press(d.text("/settings"), "时区")
	if !hasBtn(tz, "Asia/Taipei") {
		t.Fatalf("missing timezone presets: %+v", tz.Keys)
	}
	if badTZ := d.text("Local"); !hasBtn(badTZ, "nav:new:cmd cancel") {
		t.Fatalf("text error missing return button: %+v", badTZ.Keys)
	}
	d.press(d.press(d.text("/settings"), "恢复默认值"), "确认恢复")

	// 2. Detail in-place execution/priority edits, dashboard stay-in-place toggle, completed hides edit, SignalSettings confirmation.
	d.text("/watch rolling_guard sell 15 0")
	// Duplicate /watch detected via Unique=true.
	if dup := d.text("/watch rolling_guard sell 15 0"); !strings.Contains(dup.Text, "已有等价监控") {
		t.Fatalf("duplicate /watch not detected: %s", dup.Text)
	}
	list := d.text("/list")
	if paused := d.press(list, "⏸ 暂停"); !strings.Contains(paused.Text, "我的监控") || paused.Toast != "已暂停监控" {
		t.Fatalf("dashboard pause left dashboard: %+v", paused)
	}
	list = d.text("/list")
	detail := d.press(list, "翻滚防护")
	detail = d.press(detail, "恢复")
	detail = d.press(detail, "切换至 hybrid")
	if !strings.Contains(detail.Text, "已切换执行方式") || !hasBtn(detail, "实时优先级 0") {
		t.Fatalf("execution toggle did not stay on detail: %+v", detail)
	}
	detail = d.press(detail, "实时优先级 0")
	if !strings.Contains(detail.Text, "实时任务优先级") || !hasBtn(detail, "实时优先级 1") {
		t.Fatalf("priority toggle did not stay on detail: %+v", detail)
	}
	done := d.press(detail, "完成监控")
	if hasBtn(done, "修改目标价") || hasBtn(done, "修改规则") {
		t.Fatalf("completed rule still offers edit buttons: %+v", done.Keys)
	}

	// 3. Intelligent watch: SmartLow 1d auto-clamp, SignalSettings edit confirmation, NewHigh help omits statistical fields.
	item := d.text("burston_prime_set")
	smartCfg := d.press(d.press(d.press(item, "智能监控"), "高级设置"), "智能低价")
	d.press(smartCfg, "输入参数")
	smartCfg = d.text("coverage_hours=36 min_samples=60")
	smartCfg = d.press(smartCfg, "1 天")
	if !strings.Contains(smartCfg.Text, "窗口 <code>1 天</code>") {
		t.Fatalf("SmartLow 1d failed to auto-clamp coverage/samples: %s", smartCfg.Text)
	}
	created := d.press(smartCfg, "创建监控")
	smartDetail := d.press(created, "查看监控")
	editSmart := d.press(smartDetail, "策略参数")
	editSmart = d.press(editSmart, "7 天")
	confirmSmart := d.press(editSmart, "保存策略参数")
	if !strings.Contains(confirmSmart.Text, "确认应用新策略参数") {
		t.Fatalf("SignalSettings edit did not ask confirmation: %s", confirmSmart.Text)
	}
	appliedSmart := d.press(confirmSmart, "确认")
	if !strings.Contains(appliedSmart.Text, "已更新监控") || !hasBtn(appliedSmart, "策略参数") {
		t.Fatalf("confirm-low-edit did not stay on detail: %+v", appliedSmart)
	}
	nhCfg := d.press(d.press(d.press(d.text("burston_prime_set"), "智能监控"), "高级设置"), "历史新高")
	nhHelp := d.press(nhCfg, "输入参数")
	if strings.Contains(nhHelp.Text, "window_days") {
		t.Fatalf("NewHigh help leaked statistical fields: %s", nhHelp.Text)
	}
	if backNH := d.text("/cancel"); !strings.Contains(backNH.Text, "参数配置") {
		t.Fatalf("cancel from signal-input failed: %s", backNH.Text)
	}

	// 4. Multi-attribute item-back + Screener: variantKey dedupe, checkmark & stay on screen-add, screen-create from screen-add, screen-items removal, incremental screenEdit.
	it := d.text("/search relic")
	if hasBtn(it, "其他等级") {
		t.Fatalf("redundant Other rank button still rendered: %+v", it.Keys)
	}
	it = d.press(it, "0") // charges=0 -> subtype
	if !strings.Contains(it.Text, "变体") {
		t.Fatalf("expected subtype step: %s", it.Text)
	}
	it = d.press(it, "返回") // item-back returns to charges instead of exiting item
	if !strings.Contains(it.Text, "充能次数") {
		t.Fatalf("multi-attribute item-back did not return to previous attribute: %s", it.Text)
	}
	it = d.press(d.text("/search rolling_guard"), "0")
	addPage := d.press(it, "商品池")
	d.press(addPage, "新建商品池")
	createdPool := d.text("自选池")
	if !hasBtn(createdPool, "加入当前商品") || !hasBtn(createdPool, "返回商品") {
		t.Fatalf("screen-create from screen-add lost item context: %+v", createdPool.Keys)
	}
	added := d.press(createdPool, "加入当前商品")
	if !strings.Contains(added.Text, "已加入商品池 自选池") || !hasBtn(added, "✓ 🗂 自选池 · 1") {
		t.Fatalf("screen-add did not stay or mark selected: %s %+v", added.Text, added.Keys)
	}
	// Changing quote filter and opening screen-add still sees the same variant as already in pool (no duplicate).
	it = d.press(added, "返回商品")
	it = d.press(d.press(it, "报价过滤"), "游戏内")
	addAgain := d.press(it, "商品池")
	if !hasBtn(addAgain, "✓ 🗂 自选池 · 1") {
		t.Fatalf("filter change broke variantKey match in screen-add: %+v", addAgain.Keys)
	}
	opts := d.press(d.press(d.text("/start"), "市场机会"), "自选池")
	d.press(opts, "筛选与排序")
	opts = d.text("score=70")
	d.press(opts, "筛选与排序")
	opts = d.text("parties=2")
	if !strings.Contains(opts.Text, "评分 ≥70") || !strings.Contains(opts.Text, "交易方 ≥2") {
		t.Fatalf("incremental screenEdit lost prior filter: %s", opts.Text)
	}
	d.press(opts, "筛选与排序")
	opts = d.text("reset")
	if !strings.Contains(opts.Text, "无附加条件") {
		t.Fatalf("screenEdit reset did not clear filters: %s", opts.Text)
	}
	itemsPage := d.press(opts, "管理池内商品")
	itemsPage = d.press(itemsPage, "移出")
	if !strings.Contains(itemsPage.Text, "暂无商品") {
		t.Fatalf("screen-item-remove failed: %s", itemsPage.Text)
	}
	entries, _, err := b.Store.Collection(ctx, key, "custom/自选池", 0, 10)
	if err != nil || len(entries) != 0 {
		t.Fatalf("custom pool not empty after removal: %+v %v", entries, err)
	}

	// 5. Replay: mode-aware edit help (no per_trade), rejects target in non-threshold, side toggle, hides dead apply buttons, respects RetentionDays.
	b.Config.Database.RetentionDays = 7
	rMenu := d.press(d.press(d.text("/list"), "伯斯顿"), "策略回测")
	if hasBtn(rMenu, "30 天") || !hasBtn(rMenu, "7 天") {
		t.Fatalf("replay periods ignored RetentionDays=7: %+v", rMenu.Keys)
	}
	rEdit := d.press(rMenu, "参数设置")
	if strings.Contains(rEdit.Text, "per_trade") {
		t.Fatalf("replay-edit help leaked per_trade: %s", rEdit.Text)
	}
	if badTarget := d.text("target=50"); !strings.Contains(badTarget.Text, "仅固定阈值模式支持 target") {
		t.Fatalf("replaySet accepted target on smart_low: %s", badTarget.Text)
	}
	rThresh := d.press(d.press(rEdit, "返回回测"), "固定阈值")
	if !hasBtn(rThresh, "买单") || !hasBtn(rThresh, "卖单") {
		t.Fatalf("threshold replay missing side toggle: %+v", rThresh.Keys)
	}
	rBuy := d.press(rThresh, "买单")
	rRun := d.press(rBuy, "开始回测")
	if hasBtn(rRun, "应用方案") {
		t.Fatalf("dead apply button rendered after mode/side change: %+v", rRun.Keys)
	}

	// 6. Batch: target shown, clear search keeps filter, /cancel preserves selection, upfront validation.
	b.Config.Database.RetentionDays = 90
	d.text("/watch rolling_guard sell 25 0")
	bm := d.press(d.text("/list"), "批量管理")
	if !hasBtn(bm, "≤25p") {
		t.Fatalf("batch selection missing target price: %+v", bm.Keys)
	}
	bm = d.press(bm, "全选筛选结果")
	d.press(bm, "搜索")
	bm = d.text("rolling")
	if !hasBtn(bm, "清除搜索") {
		t.Fatalf("batch search missing clear button: %+v", bm.Keys)
	}
	bm = d.press(bm, "清除搜索")
	ba := d.press(bm, "批量修改")
	bi := d.press(ba, "监控周期")
	if !hasBtn(bi, "60s") {
		t.Fatalf("batch-input missing interval presets: %+v", bi.Keys)
	}
	backToActions := d.text("/cancel")
	if !strings.Contains(backToActions.Text, "批量修改") {
		t.Fatalf("cancel from batch-input lost batch context: %s", backToActions.Text)
	}
	d.press(backToActions, "监控周期")
	bp := d.text("interval=45s")
	if !strings.Contains(bp.Text, "45s") {
		t.Fatalf("batch-input did not strip field= prefix: %s", bp.Text)
	}
}

func TestEnglishLocaleCoversAllFlowsWithoutCJKLeaks(t *testing.T) {
	b, d := interactionFixture(t)
	ctx := t.Context()
	key := storage.BotKey{Bot: b.Out.BotID(), User: owner, Chat: owner}
	now := time.Now().UTC().Truncate(time.Minute)

	// Use English-only catalog items so any CJK rune in rendered UI/body/buttons is a genuine localization leak.
	var items []market.CatalogItem
	if err := json.Unmarshal([]byte(`[
	{"id":"set","slug":"burston_prime_set","bulkTradable":true,"i18n":{"en":{"name":"Burston Prime Set"}}},
	{"id":"mod","slug":"rolling_guard","maxRank":10,"i18n":{"en":{"name":"Rolling Guard"}}},
	{"id":"variant","slug":"relic","maxCharges":3,"subtypes":["a","b"],"i18n":{"en":{"name":"Test Relic"}}}]`), &items); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.ReplaceCatalog(ctx, items, now); err != nil {
		t.Fatal(err)
	}

	// Provide mock market responses for quotes, full orders, and statistics.
	b.Config.Market.RequestsPerSecond = 50
	b.Market = market.New(testhttp.URL, "test", b.Config.HTTP, b.Config.Market, testhttp.Client(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/statistics") {
			t1 := now.Add(-24 * time.Hour).Format(time.RFC3339)
			t2 := now.Add(-1 * time.Hour).Format(time.RFC3339)
			_, _ = fmt.Fprintf(w, `{"payload":{"statistics_closed":{"48hours":[{"datetime":%q,"volume":5,"min_price":40,"max_price":50,"median":45,"mod_rank":0},{"datetime":%q,"volume":8,"min_price":42,"max_price":52,"median":48,"mod_rank":0}],"90days":[{"datetime":%q,"volume":12,"min_price":40,"max_price":55,"median":46,"mod_rank":0},{"datetime":%q,"volume":15,"min_price":42,"max_price":56,"median":49,"mod_rank":0}]},"statistics_live":{"48hours":[{"datetime":%q,"order_type":"sell","volume":4,"min_price":44,"max_price":52,"median":47,"mod_rank":0},{"datetime":%q,"order_type":"buy","volume":3,"min_price":35,"max_price":40,"median":38,"mod_rank":0}],"90days":[]}}}`, t1, t2, t1, t2, t2, t2)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/top") {
			_, _ = fmt.Fprintf(w, `{"apiVersion":"test","data":{"buy":[{"id":"b1","type":"buy","platinum":38,"quantity":2,"perTrade":1,"updatedAt":%q,"user":{"ingameName":"BuyerOne","status":"ingame"}}],"sell":[{"id":"s1","type":"sell","platinum":45,"quantity":3,"perTrade":1,"updatedAt":%q,"user":{"ingameName":"SellerOne","status":"ingame"}}]},"error":null}`, now.Format(time.RFC3339), now.Format(time.RFC3339))
			return
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"test","data":[{"id":"s1","type":"sell","platinum":45,"quantity":3,"perTrade":1,"updatedAt":%q,"user":{"ingameName":"SellerOne","status":"ingame"}},{"id":"s2","type":"sell","platinum":48,"quantity":2,"perTrade":1,"updatedAt":%q,"user":{"ingameName":"SellerTwo","status":"online"}},{"id":"b1","type":"buy","platinum":38,"quantity":2,"perTrade":1,"updatedAt":%q,"user":{"ingameName":"BuyerOne","status":"ingame"}}],"error":null}`, now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339))
	}))

	hasCJK := func(s string) bool {
		for _, r := range s {
			if (r >= 0x4E00 && r <= 0x9FFF) || strings.ContainsRune("，。：（）【】、；！？「」『』", r) {
				return true
			}
		}
		return false
	}
	assertEnglishText := func(label, s string) {
		t.Helper()
		if hasCJK(s) {
			t.Fatalf("%s leaked CJK in en mode:\n%s", label, s)
		}
	}
	assertEnglish := func(label string, r reply) reply {
		t.Helper()
		assertEnglishText(label+" text", r.Text)
		assertEnglishText(label+" toast", r.Toast)
		for ri, row := range r.Keys {
			for bi, btn := range row {
				// The language selector button intentionally displays "简体中文".
				if btn.Text == "简体中文" {
					continue
				}
				assertEnglishText(fmt.Sprintf("%s button[%d][%d]", label, ri, bi), btn.Text)
			}
		}
		return r
	}

	// Switch to English locale and verify settings, preferences, and realtime sub-pages.
	assertEnglish("settings-locale-en", d.text("/settings locale en"))
	st := assertEnglish("settings", d.text("/settings"))
	assertEnglish("pref-zone", d.press(st, "Time zone"))
	assertEnglish("pref-zone-err", d.text("Local"))
	pg := assertEnglish("pref-watch", d.press(d.text("/settings"), "Watch filters"))
	assertEnglish("pref-watch-minqty", d.press(pg, "Minimum stock"))
	assertEnglish("pref-watch-cancel", d.text("/cancel"))
	assertEnglish("pref-quote", d.press(d.text("/settings"), "Quote filters"))
	assertEnglish("pref-cooldown", d.press(d.text("/settings"), "Cooldown"))
	assertEnglish("pref-realtime", d.press(d.text("/settings"), "Real-time monitoring"))
	assertEnglish("pref-restore-confirm", d.press(d.text("/settings"), "Restore defaults"))

	// Main menu, help, diagnostics/status/ops pages.
	assertEnglish("start", d.text("/start"))
	assertEnglish("help", d.text("/help"))
	status := assertEnglish("status", d.text("/status"))
	assertEnglish("ops-perf", d.press(status, "Performance"))
	assertEnglish("ops-storage", d.press(d.text("/status"), "Storage"))
	jobs := assertEnglish("ops-jobs", d.press(d.text("/status"), "Analysis jobs"))
	assertEnglish("ops-cancel", d.press(jobs, "Cancel current job"))
	assertEnglish("ops-errors", d.press(d.text("/status"), "Recent errors"))

	// Search, multi-attribute item, item card, orders, filters, favorites, collections.
	relic := assertEnglish("search-relic", d.text("/search relic"))
	relic = assertEnglish("relic-charges", d.press(relic, "0"))
	relic = assertEnglish("relic-subtype", d.press(relic, "a"))
	assertEnglish("relic-attrs", d.press(relic, "Change variant"))

	item := assertEnglish("item-burston", d.text("burston_prime_set"))
	assertEnglish("item-orders", d.press(item, "Orders"))
	item = assertEnglish("item-back-orders", d.text("burston_prime_set"))
	item = assertEnglish("item-favorite", d.press(item, "Favorites"))
	fPage := assertEnglish("item-filters", d.press(item, "Quote filters"))
	assertEnglish("item-filter-minqty", d.press(fPage, "Minimum stock"))
	assertEnglish("item-filter-err", d.text("not-a-number"))
	assertEnglish("item-filter-cancel", d.text("/cancel"))
	assertEnglish("item-quick-target", d.press(d.text("/price burston_prime_set"), "Set target"))
	qt := d.press(d.text("/price burston_prime_set"), "Set target")
	assertEnglish("item-quick-side", d.press(qt, "Buy"))
	assertEnglish("item-quick-err", d.text("0"))
	assertEnglish("item-quick-created", d.text("40"))
	assertEnglish("collections-fav", d.press(d.text("/start"), "Favorites"))
	srch := assertEnglish("collections-search", d.press(d.text("/search"), "Recent searches"))
	assertEnglish("collections-visit", d.press(srch, "Recently viewed"))
	assertEnglish("collections-clear-prompt", d.press(srch, "Clear history"))

	// Watch wizard, smart watch, watchlist dashboard, detail, technical, edit, history, alerts, batch.
	d.text("/watch burston_prime_set new_low")
	im := assertEnglish("smart-menu", d.press(d.text("burston_prime_set"), "Smart watches"))
	ic := assertEnglish("smart-settings", d.press(im, "Advanced settings"))
	ic = assertEnglish("smart-config", d.press(ic, "Smart low"))
	assertEnglish("smart-input", d.press(ic, "Edit parameters"))
	assertEnglish("smart-created", d.press(d.text("/cancel"), "Create watch"))
	assertEnglish("watch-err", d.text("/watch burston_prime_set sell notanumber"))

	// Record price samples for local history, trend, chart, export, opportunity, and replay.
	rules, err := b.Store.Rules(ctx)
	if err != nil || len(rules) == 0 {
		t.Fatalf("rules = %v err=%v", rules, err)
	}
	for k := 48; k >= 1; k-- {
		at := now.Add(-time.Duration(k) * 30 * time.Minute)
		sample := market.Snapshot{
			At: at, Source: market.Scheduled,
			Orders: []domain.Order{
				{ID: fmt.Sprintf("s-%d", k), Side: "sell", Platinum: 42 + k%6, Quantity: 2, PerTrade: 1, User: domain.User{Name: "SellerOne", Status: "ingame"}},
				{ID: fmt.Sprintf("b-%d", k), Side: "buy", Platinum: 34 + k%5, Quantity: 2, PerTrade: 1, User: domain.User{Name: "BuyerOne", Status: "ingame"}},
			},
		}
		for _, r := range rules {
			if err := b.Store.RecordPriceSample(ctx, r, sample); err != nil {
				t.Fatal(err)
			}
		}
	}

	dash := assertEnglish("dashboard", d.text("/list"))
	assertEnglish("dashboard-sort", d.press(dash, "Sort"))
	dash = d.text("/list")
	detail := assertEnglish("rule-detail", d.press(dash, "Burston Prime Set"))
	assertEnglish("rule-technical", d.press(detail, "Technical details"))
	assertEnglish("rule-edit-prompt", d.press(d.press(d.text("/list"), "Burston Prime Set"), "Edit watch"))
	assertEnglish("rule-edit-err", d.text("badfield=1"))
	assertEnglish("rule-history", d.text("/history "+rules[0].ID+" 7d"))

	// Analysis menu: market history, market chart, market export, depth, local history, trend, chart, export, opportunity.
	am := assertEnglish("analysis-menu", d.press(d.text("burston_prime_set"), "Market analysis"))
	assertEnglish("analysis-mkt-hist", d.press(am, "Market history"))
	assertEnglish("analysis-mkt-chart", d.press(d.press(d.text("burston_prime_set"), "Market analysis"), "Market chart"))
	assertEnglish("analysis-mkt-export", d.press(d.press(d.text("burston_prime_set"), "Market analysis"), "Export statistics"))
	assertEnglish("analysis-depth", d.press(d.press(d.text("burston_prime_set"), "Market analysis"), "Market depth"))
	lh := assertEnglish("analysis-local-hist", d.press(d.press(d.text("burston_prime_set"), "Market analysis"), "Local history"))
	assertEnglish("analysis-local-trend", d.press(lh, "Local trends"))
	assertEnglish("analysis-local-chart", d.press(lh, "Local chart"))
	assertEnglish("analysis-local-export", d.press(d.press(d.text("burston_prime_set"), "Market analysis"), "Export samples"))
	assertEnglish("analysis-opp-buy", d.press(d.press(d.text("burston_prime_set"), "Market analysis"), "Buy opportunities"))
	assertEnglish("analysis-opp-sell", d.press(d.press(d.text("burston_prime_set"), "Market analysis"), "Sell opportunities"))

	// Replay / backtest.
	rm := assertEnglish("replay-menu", d.press(d.press(d.text("/price burston_prime_set"), "Market analysis"), "Backtest"))
	assertEnglish("replay-edit", d.press(rm, "Parameters"))
	assertEnglish("replay-edit-err", d.text("cooldown=99999h"))
	assertEnglish("replay-edit-cancel", d.text("/cancel"))
	rm = d.press(d.press(d.text("/price burston_prime_set"), "Market analysis"), "Backtest")
	rr := assertEnglish("replay-run", d.press(rm, "Run backtest"))
	assertEnglish("replay-compare", d.press(rr, "Compare parameters"))
	assertEnglish("replay-chart", d.press(rr, "Chart"))
	assertEnglish("replay-csv", d.press(rr, "Signals CSV"))

	// Screener & custom pools.
	sc := assertEnglish("screener", d.press(d.text("/start"), "Market opportunities"))
	assertEnglish("screen-create-prompt", d.press(sc, "New item pool"))
	assertEnglish("screen-create-err", d.text("bad pool name"))
	cp := assertEnglish("screen-created", d.text("core"))
	so := assertEnglish("screen-options", d.press(cp, "Open pool"))
	assertEnglish("screen-edit-prompt", d.press(so, "Filter and sort"))
	assertEnglish("screen-edit-err", d.text("score=999"))
	so = assertEnglish("screen-edit-ok", d.text("score=50 sort=score"))
	assertEnglish("screen-run", d.press(so, "Local results"))
	assertEnglish("screen-market", d.press(d.press(d.press(d.text("/start"), "Market opportunities"), "Active watches"), "Market movers"))
	assertEnglish("screen-items", d.press(d.press(d.press(d.text("/start"), "Market opportunities"), "core"), "Manage items"))
	assertEnglish("screen-delete-prompt", d.press(d.press(d.press(d.text("/start"), "Market opportunities"), "core"), "Delete pool"))

	// Market digest settings, errors, preview, and scheduled prepareDigest.
	dg := assertEnglish("digest-settings", d.text("/digest"))
	assertEnglish("digest-cadence", d.press(dg, "Frequency"))
	dg = assertEnglish("digest-cadence-set", d.press(d.press(d.text("/digest"), "Frequency"), "Every Monday"))
	assertEnglish("digest-time", d.press(dg, "Time"))
	assertEnglish("digest-time-err", d.text("25:99"))
	dg = assertEnglish("digest-time-set", d.text("19:30"))
	assertEnglish("digest-zone", d.press(dg, "Time zone"))
	assertEnglish("digest-pool", d.press(d.text("/digest"), "Item pools"))
	assertEnglish("digest-preview", d.press(d.text("/digest"), "Preview now"))
	assertEnglish("digest-enable", d.text("/digest on"))
	pref, err := b.Store.DigestPreference(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	// Trigger prepareDigest inside a Monday 19:35 UTC slot matching the weekly 19:30 schedule.
	pref.Zone = "UTC"
	schedAt := time.Date(2026, 12, 7, 19, 35, 0, 0, time.UTC)
	if err := b.prepareDigest(ctx, pref, schedAt); err != nil {
		t.Fatal(err)
	}
	claimedDigest, err := b.Store.ClaimDigest(ctx, key.Bot, "dest", schedAt)
	if err != nil || claimedDigest.ID == 0 {
		t.Fatalf("ClaimDigest = %+v err=%v", claimedDigest, err)
	}
	assertEnglishText("scheduled-digest", claimedDigest.Text)
	if !strings.Contains(claimedDigest.Text, "Market digest") {
		t.Fatalf("scheduled digest did not render in English: %s", claimedDigest.Text)
	}

	// Batch management.
	bm := assertEnglish("batch-menu", d.press(d.text("/list"), "Batch actions"))
	bm = assertEnglish("batch-select-all", d.press(bm, "Select all matches"))
	ba := assertEnglish("batch-actions", d.press(bm, "Edit selected"))
	bf := assertEnglish("batch-field-source", d.press(ba, "Order source"))
	assertEnglish("batch-preview", d.press(bf, "Top sample"))

	// Read-only trade archive.
	price := int64(45)
	if err := b.Store.SaveTrade(ctx, key, storage.TradeChange{Trade: domain.Trade{
		ID: "tr-en-1", Item: domain.PositionItem{ItemID: "set", Slug: "burston_prime_set"},
		Kind: domain.TradeBuy, Quantity: 2, Platinum: &price, At: now.Add(-time.Hour), RecordedAt: now,
	}}, now); err != nil {
		t.Fatal(err)
	}
	la := assertEnglish("ledger-archive", d.text("/trade"))
	lj := assertEnglish("ledger-journal", d.press(la, "Trade history"))
	assertEnglish("ledger-detail", d.press(lj, "Buy"))
	assertEnglish("ledger-export", d.press(d.text("/trade"), "Trades CSV"))

	// Watch wizard (rank -> watch-mode -> side -> target -> filters -> save).
	wz := assertEnglish("wizard-rank", d.text("/watch rolling_guard"))
	wz = assertEnglish("wizard-mode", d.press(wz, "0"))
	wz = assertEnglish("wizard-side", d.press(wz, "Fixed target"))
	assertEnglish("wizard-target", d.press(wz, "Ask"))
	wz = assertEnglish("wizard-filters", d.text("25"))
	assertEnglish("wizard-saved", d.press(wz, "Save watch"))

	// Alerts page, alert detail, and NotificationText/NotificationKeys localization for all 4 alert types.
	if err := b.Store.QueueMarketAlert(ctx, "dest", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	itemInfo := domain.Item{Slug: "burston_prime_set", Name: "Burston Prime Set", EnglishName: "Burston Prime Set"}
	order := domain.Order{ID: "ord1", Side: "sell", Platinum: 39, Quantity: 3, PerTrade: 2, User: domain.User{Name: "TennoTrader", Status: "ingame"}}
	thresholdNotice := domain.Notification(itemInfo, rules[0], order, now)
	newLowNotice := domain.NewLowNotification(itemInfo, order, 50, 44, now)
	smartRule := rules[0]
	smartRule.Mode = domain.SmartLow
	smartNotice := domain.IntelligenceNotification(itemInfo, smartRule, order, now, 48.5, 20, 24*time.Hour, domain.Distribution{Median: 48.5, P10: 41.0}, 41.0, "entered_discount_zone")
	n403, _, err := b.Store.Claim(ctx, "dest", now)
	if err != nil {
		t.Fatal(err)
	}
	rtSnap := market.Snapshot{Source: market.Realtime, Confirmation: market.Confirmation{Source: market.Realtime, OrderIDs: map[string]struct{}{"ord1": {}}}}
	rtTriggeredSnap := market.Snapshot{Source: market.Realtime, Confirmation: market.Confirmation{Source: market.Realtime}}
	reconcileSnap := market.Snapshot{Source: market.Reconciliation, Confirmation: market.Confirmation{Source: market.Reconciliation}}
	for name, raw := range map[string]string{
		"threshold-alert":   thresholdNotice,
		"newlow-alert":      newLowNotice,
		"smart-alert":       smartNotice,
		"market403-alert":   n403.Text,
		"rt-direct-alert":   rtSnap.Notice(thresholdNotice, "ord1"),
		"rt-trigger-alert":  rtTriggeredSnap.Notice(thresholdNotice, "ord1"),
		"rt-reconcile-alert": reconcileSnap.Notice(thresholdNotice, "ord1"),
	} {
		localized := b.NotificationText(ctx, owner, raw)
		assertEnglishText(name, localized)
		if strings.Contains(raw, "/w TennoTrader") && !strings.Contains(localized, "/w TennoTrader") {
			t.Fatalf("%s modified whisper command:\n%s", name, localized)
		}
	}
	nKeys := b.NotificationKeys(ctx, owner, storage.Notification{RuleID: rules[0].ID, Revision: rules[0].Revision, Slug: rules[0].Slug}, thresholdNotice)
	for ri, row := range nKeys {
		for bi, btn := range row {
			assertEnglishText(fmt.Sprintf("notification-key[%d][%d]", ri, bi), btn.Text)
		}
	}
	var threshRule domain.Rule
	for _, r := range rules {
		if r.WatchMode() == domain.Threshold && r.Slug == "burston_prime_set" {
			threshRule = r
			break
		}
	}
	if _, err := b.Store.Observe(ctx, threshRule, itemInfo, "v1", []domain.Order{order}, now, "dest", false); err != nil {
		t.Fatal(err)
	}
	ap := assertEnglish("alerts-page", d.press(d.text("/start"), "Recent alerts"))
	assertEnglish("alert-detail", d.press(ap, "Burston Prime Set"))
}
