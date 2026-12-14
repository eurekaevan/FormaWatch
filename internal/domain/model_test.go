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
	for _, want := range []string{"翻滚防护", "12 p", "15 p", "-3 p", "Trader（游戏内在线）", "<b>库存</b>：4", "每笔 2 件",
		"<b>Mod Rank</b>：0", "https://warframe.market/items/rolling_guard", "/w Trader Hi! I'd like to buy 2x", "2026-12-07T00:00:00Z"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	o.User.Name = "<Seller>"
	escaped := Notification(Item{Slug: "rolling_guard", Name: "A & B"}, r, o, collected)
	if strings.Contains(escaped, "<Seller>") || !strings.Contains(escaped, "&lt;Seller&gt;") || !strings.Contains(escaped, "A &amp; B") {
		t.Errorf("notification did not escape HTML: %q", escaped)
	}
	o.User.Name = "Trader"
	o.Rank, o.Side = nil, "buy"
	text = Notification(Item{Slug: "torid", Name: "Torid"}, r, o, collected)
	if strings.Contains(text, "Mod Rank") || !strings.Contains(text, "I'd like to sell") {
		t.Errorf("wrong buy message: %q", text)
	}
}

func TestPriceStatisticsUseTypeSevenQuantiles(t *testing.T) {
	at := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	points := []PricePoint{{At: at, Price: 50}, {At: at.Add(time.Hour), Price: 20}, {At: at.Add(2 * time.Hour), Price: 30}, {At: at.Add(3 * time.Hour), Price: 10}}
	stats := SummarizePrices(points)
	if stats.Min != 10 || stats.Max != 50 || stats.Mean != 27.5 || stats.Median != 25 ||
		stats.P10 != 13 || stats.P25 != 17.5 || stats.P75 != 35 || stats.P90 != 44 ||
		stats.IQR != 17.5 || stats.MAD != 10 || stats.First.Price != 50 || stats.Last.Price != 10 ||
		stats.Coverage() != 3*time.Hour {
		t.Fatalf("statistics: %+v", stats)
	}
	if cutoff := PriceQuantile(points, 40); cutoff != 22 {
		t.Fatalf("configured percentile: %.4g", cutoff)
	}
	policy := (Rule{Mode: SmartLow, Signal: SignalPolicy{Percentile: 40, Discount: 10}}).SignalSettings()
	if _, reason := policy.SmartSignal(22, 0, stats.Median, stats.P10); reason != "" {
		t.Fatal("P10 unexpectedly accepts observation")
	}
	if _, reason := policy.SmartSignal(22, 0, stats.Median, PriceQuantile(points, policy.Percentile)); reason != "entered_discount_zone" {
		t.Fatalf("configured percentile did not trigger: %s", reason)
	}
}

func TestIntelligentRuleQueryForcesAllOrders(t *testing.T) {
	for _, mode := range []WatchMode{NewLow, NewHigh, RollingLow, SmartLow} {
		q := (Rule{Slug: "rolling_guard", Mode: mode, Source: "top", Platform: "pc", Language: "en"}).Query()
		if q.Source != "all" {
			t.Fatalf("mode %s Query().Source = %q, want all", mode, q.Source)
		}
	}
}
