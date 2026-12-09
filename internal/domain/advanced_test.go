package domain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestOpportunityProvenanceQualityAndBounds(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(4 * 24 * time.Hour)
	points := make([]PricePoint, 192)
	for n := range points {
		points[n] = PricePoint{start.Add(time.Duration(n) * PriceBucket), 100 + n%3}
	}
	q := AssessQuality(points, start, end, 230)
	if q.Grade != Strong || q.Coverage != 1 || q.LongestGap != PriceBucket || q.Samples != 230 {
		t.Fatal(q)
	}
	sparse := AssessQuality([]PricePoint{points[0], points[len(points)-1]}, start, end, 2)
	if sparse.Grade != Limited || sparse.LongestGap != 191*PriceBucket || sparse.Span != 191*PriceBucket {
		t.Fatal(sparse)
	}
	if empty := AssessQuality(nil, start, end, 0); empty.Grade != Insufficient || empty.LongestGap != end.Sub(start) {
		t.Fatal(empty)
	}
	rank, other := 0, 10
	r := Rule{Slug: "rolling_guard", Status: "any", Rank: &rank, PerTrade: 2}
	orders := []Order{
		{ID: "ask", Side: "sell", Rank: &rank, PerTrade: 2, Quantity: 4, Platinum: 75, User: User{ID: "a", Status: "ingame"}},
		{ID: "ask2", Side: "sell", Rank: &rank, PerTrade: 2, Quantity: 3, Platinum: 78, User: User{ID: "a", Status: "online"}},
		{ID: "ask3", Side: "sell", Rank: &rank, PerTrade: 2, Quantity: 2, Platinum: 95, User: User{ID: "b", Status: "offline"}},
		{ID: "bid", Side: "buy", Rank: &rank, PerTrade: 2, Quantity: 7, Platinum: 130, User: User{ID: "c", Status: "ingame"}},
		{ID: "bid2", Side: "buy", Rank: &rank, PerTrade: 2, Quantity: 2, Platinum: 112, User: User{ID: "d", Status: "online"}},
		{ID: "wrong_rank", Side: "sell", Rank: &other, PerTrade: 2, Quantity: 9, Platinum: 1},
		{ID: "wrong_unit", Side: "sell", Rank: &rank, PerTrade: 1, Quantity: 9, Platinum: 1},
		{ID: "partial_package", Side: "sell", Rank: &rank, PerTrade: 2, Quantity: 1, Platinum: 1},
	}
	depth := VisibleDepth(r, orders)
	if depth.Sell.Orders != 3 || depth.Sell.Parties != 2 || depth.Sell.NextPrice != 95 || depth.Sell.NearQuantity != 7 || depth.Spread == nil || *depth.Spread != -55 {
		t.Fatal(depth)
	}
	// Current and future prices never influence the historical baseline.
	points = append(points, PricePoint{end, 1}, PricePoint{end.Add(time.Minute), 1})
	for _, side := range []string{"buy", "sell"} {
		o := ScoreOpportunity(r, side, "manual", end, end, depth, points, q, 0)
		if o.Score == nil || *o.Score < 80 || *o.Score > 100 || o.History.Median != 101 || o.History.Count != 192 || o.EffectiveWeight != 100 || o.Advantage == nil || *o.Advantage <= 0 {
			t.Fatal(o)
		}
		if again := ScoreOpportunity(r, side, "manual", end, end, depth, points, q, 0); !reflect.DeepEqual(again, o) {
			t.Fatal("not deterministic")
		}
		stale := ScoreOpportunity(r, side, "manual", end, end.Add(31*time.Minute), depth, points, q, 0)
		if stale.Score != nil || stale.Fresh || stale.Components[3].Score != nil {
			t.Fatal(stale)
		}
	}
	missing := VisibleDepth(r, orders[:1])
	partial := ScoreOpportunity(r, "sell", "manual", end, end, missing, points, q, 0)
	if missing.Spread != nil || partial.Score == nil || partial.EffectiveWeight != 65 || partial.Components[1].Score != nil {
		t.Fatal(partial)
	}
	limited := ScoreOpportunity(r, "sell", "manual", end, end, missing, points[:2], sparse, 0)
	if limited.Score != nil || limited.Components[0].Score != nil || limited.Advantage == nil {
		t.Fatal(limited)
	}
}

func TestReplayBoundariesWarmupAndFuture(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	point := func(hours int, p int) PricePoint { return PricePoint{start.Add(time.Duration(hours) * time.Hour), p} }
	points := []PricePoint{point(3, 10), point(0, 100), point(1, 90), point(1, 90), point(2, 80), point(4, 30)}
	o := ReplayOptions{Rule: Rule{Mode: NewLow, Side: "sell", Cooldown: 24 * time.Hour}, WarmFrom: start, From: point(1, 0).At, To: point(3, 0).At}
	res, err := ReplaySignals(t.Context(), points, []ReplayOptions{o})
	if err != nil {
		t.Fatal(err)
	}
	r := res[0]
	if r.Evaluated != 2 || len(r.Signals) != 2 || r.Signals[0].Baseline != 100 || r.Signals[1].Baseline != 90 || *r.FirstWait != 0 || r.Signals[1].Later[0] == nil || r.Signals[1].Later[1] != nil {
		t.Fatalf("%+v", r)
	}
	o.To = point(5, 0).At
	longer, err := ReplaySignals(t.Context(), points, []ReplayOptions{o})
	if err != nil || len(longer[0].Signals) != 3 {
		t.Fatal(longer, err)
	}
	for n, s := range r.Signals {
		want := longer[0].Signals[n]
		if want.PricePoint != s.PricePoint || want.Baseline != s.Baseline {
			t.Fatalf("earlier result changed: %+v %+v", s, want)
		}
	}
	o.Rule.Mode, o.Rule.Side, o.Rule.Cooldown = NewHigh, "buy", 0
	up := []PricePoint{point(0, 5), point(1, 8), point(2, 8), point(3, 9)}
	high, err := ReplaySignals(t.Context(), up, []ReplayOptions{o})
	if err != nil || len(high[0].Signals) != 2 || high[0].StateSuppressed != 1 || high[0].Best != 9 {
		t.Fatal(high, err)
	}
	conflict := append(up, point(1, 16))
	if _, err := ReplaySignals(t.Context(), conflict, []ReplayOptions{o}); err == nil {
		t.Fatal("ambiguous timestamp accepted")
	}
}

func TestReplaySmartRollingThresholdAndCancellation(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	point := func(n, p int) PricePoint { return PricePoint{start.Add(time.Duration(n) * PriceBucket), p} }
	var points []PricePoint
	for n := range 48 {
		points = append(points, point(n, 100))
	}
	for n, p := range []int{80, 80, 82, 90, 78, 65} {
		points = append(points, point(48+n, p))
	}
	base := ReplayOptions{Rule: Rule{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: 1, MinSamples: 10, CoverageHours: 6, Discount: 15, MinChange: 2, Percentile: 10}}, WarmFrom: start, From: point(48, 0).At, To: point(54, 0).At}
	strict := base
	strict.Rule.Signal.Discount = 25
	rolling := base
	rolling.Rule.Mode = RollingLow
	rolling.Rule.Signal = SignalPolicy{Days: 1, MinSamples: 10, CoveragePercent: 50}
	threshold := base
	threshold.Rule.Mode = Threshold
	threshold.Rule.Signal = SignalPolicy{}
	threshold.Rule.Target = 85
	threshold.Rule.Cooldown = 2 * time.Hour
	res, err := ReplaySignals(t.Context(), points, []ReplayOptions{base, strict, rolling, threshold})
	if err != nil {
		t.Fatal(err)
	}
	if a := res[0]; len(a.Signals) != 3 || a.StateSuppressed != 2 || a.Signals[0].Baseline != 100 || a.Signals[1].Price != 78 {
		t.Fatalf("smart=%+v", a)
	}
	policy := base.Rule.SignalSettings()
	_, reason := policy.SmartSignal(80, 0, 100, 100)
	if res[0].Signals[0].Reason != reason || len(res[1].Signals) != 1 || len(res[2].Signals) != 3 || res[3].CooldownSuppressed != 2 || res[3].StateSuppressed != 1 {
		t.Fatalf("comparison=%+v", res)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = ReplaySignals(ctx, points, []ReplayOptions{base}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err = ReplaySignals(ctx, points, []ReplayOptions{base}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err = ReplaySignals(t.Context(), make([]PricePoint, MaxReplayPoints+1), []ReplayOptions{base}); err == nil {
		t.Fatal("point limit ignored")
	}
	if _, err = ReplaySignals(t.Context(), points, make([]ReplayOptions, MaxReplayVariants+1)); err == nil {
		t.Fatal("parameter limit ignored")
	}
}

func TestFIFOConservationAcrossDisposals(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	item := PositionItem{ItemID: "item", Slug: "saryn_prime_set"}
	for quantity := int64(1); quantity <= 50; quantity++ {
		for total := int64(0); total <= 61; total += 3 {
			trades := []Trade{{ID: "initial", Item: item, At: start, Kind: TradeBuy, Quantity: quantity, Platinum: &total}}
			var revenue int64
			for left := quantity; left > 0; {
				q := min(left, left%5+1)
				amount := q * 5
				revenue += amount
				trades = append(trades, Trade{ID: fmt.Sprint(left), Item: item, Kind: TradeSell, At: start.Add(time.Duration(quantity-left+1) * time.Hour), Quantity: q, Platinum: &amount})
				left -= q
				partial, err := RebuildLedger(trades, true)
				if err != nil {
					t.Fatal(err)
				}
				pos := partial.Positions[0]
				var allocated, disposed int64
				for _, a := range partial.Allocations {
					allocated += *a.Cost
					disposed += a.Quantity
				}
				if allocated+pos.KnownCost != total || disposed+pos.Quantity != quantity || pos.Realized != revenue-allocated || pos.Quantity != left {
					t.Fatalf("stock/cost failed %d %d %v", quantity, total, pos)
				}
			}
		}
	}
}

func BenchmarkReplay90Days(b *testing.B) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	points := make([]PricePoint, 120*48)
	for n := range points {
		points[n] = PricePoint{start.Add(time.Duration(n) * PriceBucket), 100 + int(math.Sin(float64(n)/29)*30)}
	}
	for _, window := range []int{7, 30} {
		b.Run(fmt.Sprintf("smart-%dd-4-variants", window), func(b *testing.B) {
			var variants []ReplayOptions
			for _, discount := range []int{10, 15, 20, 25} {
				variants = append(variants, ReplayOptions{Rule: Rule{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: window, Discount: discount}}, WarmFrom: start, From: start.Add(30 * 24 * time.Hour), To: start.Add(120 * 24 * time.Hour)})
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ReplaySignals(b.Context(), points, variants); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestDomainAuditRegressions(t *testing.T) {
	// 1. AssessQuality handles mixed time zones in the same 30m bucket and unsorted points.
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	tz := time.FixedZone("UTC+8", 8*3600)
	mixed := []PricePoint{
		{At: start.Add(45 * time.Minute), Price: 100},
		{At: start.Add(10 * time.Minute).In(tz), Price: 90},
		{At: start.Add(5 * time.Minute), Price: 95},
	}
	q := AssessQuality(mixed, start, end, 3)
	if q.Buckets != 2 || q.ExpectedBuckets != 4 {
		t.Fatalf("mixed tz/unsorted buckets=%d expected=%d", q.Buckets, q.ExpectedBuckets)
	}
	// 2. ReplaySignals rejects NaN MinCoverage, resets SmartLow anomaly across outage, and uses higher_bid for NewHigh.
	if _, err := ReplaySignals(t.Context(), mixed, []ReplayOptions{{
		Rule: Rule{Mode: NewLow, Side: "sell"}, WarmFrom: start, From: start, To: end, MinCoverage: math.NaN(),
	}}); err == nil {
		t.Fatal("accepted NaN MinCoverage")
	}
	var outagePoints []PricePoint
	for n := range 24 {
		outagePoints = append(outagePoints, PricePoint{start.Add(time.Duration(n) * PriceBucket), 100})
	}
	outagePoints = append(outagePoints, PricePoint{start.Add(24 * PriceBucket), 75}) // enters anomaly=75
	afterOutage := start.Add(4 * 24 * time.Hour)
	for n := range 24 {
		outagePoints = append(outagePoints, PricePoint{afterOutage.Add(time.Duration(n) * PriceBucket), 100})
	}
	outagePoints = append(outagePoints, PricePoint{afterOutage.Add(24 * PriceBucket), 75}) // must trigger again, not stay suppressed by stale anomaly=75
	res, err := ReplaySignals(t.Context(), outagePoints, []ReplayOptions{{
		Rule: Rule{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: 1, MinSamples: 10, CoverageHours: 6, Discount: 15, MinChange: 2, Percentile: 10}},
		WarmFrom: start, From: start.Add(24 * PriceBucket), To: afterOutage.Add(25 * PriceBucket),
	}})
	if err != nil || len(res[0].Signals) != 2 {
		t.Fatalf("smart replay outage anomaly reset failed: %+v %v", res, err)
	}
	highRes, err := ReplaySignals(t.Context(), []PricePoint{{start, 10}, {start.Add(time.Hour), 20}}, []ReplayOptions{{
		Rule: Rule{Mode: NewHigh, Side: "buy"}, WarmFrom: start, From: start, To: end,
	}})
	if err != nil || len(highRes[0].Signals) != 1 || highRes[0].Signals[0].Reason != "higher_bid" {
		t.Fatalf("NewHigh replay reason: %+v %v", highRes, err)
	}
	// 3. RebuildLedger rejects invalid trades and out-of-order timestamps.
	item := PositionItem{ItemID: "i1", Slug: "test"}
	p10 := int64(10)
	for _, bad := range [][]Trade{
		{{ID: "t1", Item: item, Kind: TradeBuy, Quantity: 0, Platinum: &p10, At: start}},
		{{ID: "t1", Item: item, Kind: TradeBuy, Quantity: 1, Platinum: nil, At: start}},
		{
			{ID: "t1", Item: item, Kind: TradeBuy, Quantity: 1, Platinum: &p10, At: start.Add(time.Hour)},
			{ID: "t2", Item: item, Kind: TradeBuy, Quantity: 1, Platinum: &p10, At: start},
		},
	} {
		if _, err := RebuildLedger(bad, false); !errors.Is(err, ErrTradeInvalid) {
			t.Fatalf("accepted invalid ledger input: %v", err)
		}
	}
	// 4. TradeCommand rejects NBSP/control chars and non-positive prices; VisibleDepth skips anonymous orders.
	if cmd := TradeCommand("Item", Order{Side: "sell", Platinum: 10, User: User{Name: "Bad\u00a0User"}}); cmd != "" {
		t.Fatalf("NBSP username allowed in TradeCommand: %q", cmd)
	}
	if cmd := TradeCommand("Item", Order{Side: "sell", Platinum: 0, User: User{Name: "GoodUser"}}); cmd != "" {
		t.Fatalf("zero platinum allowed in TradeCommand: %q", cmd)
	}
	depth := VisibleDepth(Rule{Status: "any", MinQuantity: 1}, []Order{
		{ID: "anon", Side: "sell", Platinum: 5, Quantity: 99, User: User{Status: "ingame"}},
		{ID: "real", Side: "sell", Platinum: 10, Quantity: 1, User: User{ID: "u1", Name: "Real", Status: "ingame"}},
	})
	if depth.Sell.Orders != 1 || depth.Sell.Quantity != 1 || depth.Sell.Best.ID != "real" || depth.Sell.Concentration != 1 {
		t.Fatalf("anonymous order leaked into depth: %+v", depth.Sell)
	}
}
