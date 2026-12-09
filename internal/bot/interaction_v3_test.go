package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/market/ws"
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
	restore := d.press(d.text("/settings"), "恢复默认值")
	d.press(restore, "确认恢复")
	p, err = (&interaction{bot: b, key: key}).preferences(ctx)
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
	keys := b.NotificationKeys(ctx, owner, r.ID, r.Revision, r.Slug, "historical\n/w Seller Hi!", true)
	if keys[2][1].Copy == nil {
		t.Fatal(keys)
	}
	b.limits = nil
	done := d.click(keys[1][2].Data, owner)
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
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.ID != 40 {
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
	if sends.Load() != 1 || edits.Load() != 2 {
		t.Fatal(sends.Load(), edits.Load())
	}
	put(4, "/list")
	key := storage.BotKey{Bot: b.Out.BotID(), Chat: owner, User: owner}
	nav, err := b.Store.Navigation(ctx, key)
	if err != nil || nav.Message != 41 || nav.Generation == "" {
		t.Fatal(nav, err)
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
	keys := b.NotificationKeys(t.Context(), owner, r.ID, r.Revision, r.Slug, "historical", true)
	b.limits = nil
	result = d.click(keys[0][0].Data, owner)
	if !strings.Contains(result.Text, "最低卖价 21 p") || strings.Contains(result.Text, "DifferentRank") || strings.Contains(result.Text, "Offline") {
		t.Fatal(result.Text)
	}
	result = d.press(result, "刷新价格")
	if requests.Load() != 2 {
		t.Fatal(requests.Load())
	}
	result = d.press(result, "查看订单")
	var copy string
	for _, row := range result.Keys {
		for _, key := range row {
			if key.Copy != nil {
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
	if got := d.press(settings, "Sensitive"); !strings.Contains(got.Text, "10%") {
		t.Fatal(got.Text)
	}
	item := d.text("burston_prime_set")
	menu := d.press(item, "智能监控")
	newRolling := d.press(menu, "滚动低价 · 7 天")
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
	draft = d.press(draft, "Conservative 25%")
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
	completed := d.press(resumed, "已售出")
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
	for _, want := range []string{"价差 -10 p", "卖单 1", "卖家 1", "库存 7 件", "可能无法同时成交"} {
		if !strings.Contains(depth.Text, want) {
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
	for _, kind := range []string{"chart", "export"} {
		i := interaction{bot: b, key: key, now: time.Now(), session: session, analysisKind: kind, analysisPeriod: "7d"}
		i.loadAnalysis(ctx)
		if len(i.analysisMedia) == 0 {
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
	settings = d.press(settings, "关闭实时连接")
	if enabled, err := b.Store.RealtimeEnabled(t.Context()); err != nil || enabled {
		t.Fatal(enabled, err)
	}
	d.press(settings, "启用实时连接")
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
	keys := b.NotificationKeys(ctx, owner, r.ID, r.Revision, r.Slug, "alert\n/w Seller Hi!", false)
	if strings.Contains(keys[1][0].Text, "目标价") || !strings.HasSuffix(keys[1][0].Data, ":edit") {
		t.Fatalf("unexpected intelligent alert button: %+v", keys[1][0])
	}
	// Clicking notification button from another message sends a fresh nav message with toast.
	b.limits = nil
	res := d.step(telegram.Update{Callback: &telegram.Callback{
		ID: "cb-alert", Data: keys[1][1].Data, From: telegram.User{ID: owner},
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
