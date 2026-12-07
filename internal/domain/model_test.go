package domain

import (
	"strings"
	"testing"
	"time"
)

func TestRulesAndListingStats(t *testing.T) {
	rank := 0
	r := Rule{Side: "sell", Rank: &rank, Target: 15, Status: "online", MinQuantity: 2}
	order := Order{Side: "sell", Platinum: 15, Quantity: 2, Rank: &rank, User: User{Status: "ingame"}}
	if !r.Matches(order) {
		t.Fatal("sell at the threshold should qualify")
	}
	more := order
	more.Platinum = 17
	wrongRank := order
	wrongRank.Rank = nil
	offline := order
	offline.User.Status = "offline"
	lowStock := order
	lowStock.Quantity = 1
	bid := order
	bid.Side, bid.Platinum = "buy", 14
	for _, o := range []Order{more, wrongRank, offline, lowStock, bid} {
		if r.Matches(o) {
			t.Errorf("false match: %+v", o)
		}
	}
	snapshot := Summarize(r, []Order{order, more, wrongRank, offline, lowStock, bid})
	if snapshot.Sell.Count != 2 || *snapshot.Sell.Min != 15 || *snapshot.Sell.Max != 17 ||
		*snapshot.Sell.Mean != 16 || *snapshot.Sell.Median != 16 || *snapshot.Buy.Max != 14 {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	r.Side = "buy"
	if r.Matches(bid) {
		t.Fatal("buy below the target")
	}
	bid.Platinum = 15
	if !r.Matches(bid) {
		t.Fatal("buy at the threshold")
	}
}

func TestNotification(t *testing.T) {
	collected := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	rank := 0
	r := Rule{Side: "sell", Target: 15}
	o := Order{Side: "sell", Platinum: 12, Quantity: 4, PerTrade: 2, Rank: &rank, User: User{Name: "Trader", Status: "ingame"}}
	text := Notification(Item{Slug: "rolling_guard", Name: "翻滚防护"}, r, o, collected)
	for _, want := range []string{"翻滚防护", "12 p", "15 p", "-3 p", "Trader（ingame）", "库存：4", "每笔 2 件",
		"Rank：0", "https://warframe.market/items/rolling_guard", "/w Trader Hi! I'd like to buy 2x", "2026-12-07T00:00:00Z"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	o.Rank, o.Side = nil, "buy"
	text = Notification(Item{Slug: "torid", Name: "Torid"}, r, o, collected)
	if strings.Contains(text, "Mod Rank") || !strings.Contains(text, "I'd like to sell") {
		t.Errorf("wrong buy message: %q", text)
	}
}
