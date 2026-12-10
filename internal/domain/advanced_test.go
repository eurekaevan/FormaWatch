package domain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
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

func TestReplayMatchesV060(t *testing.T) {
	for seed := range uint64(16) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 7))
			warm := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			start := warm.Add(30 * 24 * time.Hour)
			end := start.Add(45 * 24 * time.Hour)
			var points []PricePoint
			for n := range 80 * 48 {
				at := warm.Add(time.Duration(n) * PriceBucket)
				price := 100
				if seed%4 != 0 {
					price += rng.IntN(31) - 15
					if n%61 == 0 {
						price -= 40
					}
				}
				if n%53 == 0 {
					price = 0
				}
				if seed%4 == 2 && (rng.IntN(4) == 0 || n > 2000 && n < 2350) {
					continue
				}
				if seed%4 == 3 {
					at = at.Add(time.Duration(rng.IntN(40))*time.Minute + time.Duration(n%60)*time.Second)
				}
				points = append(points, PricePoint{at, price})
				if n%257 == 0 {
					points = append(points, points[len(points)-1])
				}
			}
			rng.Shuffle(len(points), func(i, j int) { points[i], points[j] = points[j], points[i] })
			o := ReplayOptions{WarmFrom: warm, From: start, To: end, MinCoverage: float64(seed%3) / 3}
			var variants []ReplayOptions
			for _, r := range []Rule{
				{Mode: Threshold, Side: "sell", Target: 97},
				{Mode: Threshold, Side: "buy", Target: 103},
				{Mode: NewLow, Side: "sell"},
				{Mode: NewHigh, Side: "buy"},
				{Mode: RollingLow, Side: "sell", Signal: SignalPolicy{Days: 1}},
				{Mode: RollingLow, Side: "sell", Signal: SignalPolicy{Days: 7}},
				{Mode: RollingLow, Side: "sell", Signal: SignalPolicy{Days: 30}},
				{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: 1}},
				{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: 7, Percentile: 33}},
				{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: 30}},
				{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: 30, Discount: 20}},
				{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: 30, Percentile: 50}},
			} {
				r.Cooldown = 75 * time.Minute
				o.Rule = r
				variants = append(variants, o)
			}
			want, err := replaySignalsV060(t.Context(), points, variants)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ReplaySignals(t.Context(), points, variants)
			if err != nil {
				t.Fatal(err)
			}
			for n := range want {
				// Both paths use the same Type 7 interpolation and accumulation
				// order. Compare all floating-point outputs exactly.
				if !reflect.DeepEqual(want[n], got[n]) {
					t.Fatalf("variant %d (%s): results differ, signals=%d/%d ready=%d/%d", n, variants[n].Rule.Mode,
						len(got[n].Signals), len(want[n].Signals), got[n].Ready, want[n].Ready)
				}
			}
		})
	}
}

func FuzzReplayMatchesV060(f *testing.F) {
	var typical []byte
	for n := range 96 {
		typical = append(typical, byte(10+n%8), 4)
	}
	f.Add(typical, uint8(0), 1, 10, 0.0)
	f.Add(typical, uint8(1), 1, 0, 0.1)
	f.Add([]byte{10, 4, 19, 0}, uint8(0), 1, 50, 0.0)
	f.Add([]byte{0, 16, 9, 8, 20, 12}, uint8(2), 0, 0, 1.0)
	f.Add([]byte{}, uint8(0), 6, 101, -1.0)

	f.Fuzz(func(t *testing.T, data []byte, mode uint8, days, percentile int, coverage float64) {
		if len(data) > 512 {
			t.Skip()
		}
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		at := base
		points := make([]PricePoint, 0, len(data)/2)
		for i := 1; i < len(data); i += 2 {
			at = at.Add(time.Duration(int8(data[i])) * 15 * time.Minute)
			points = append(points, PricePoint{At: at, Price: int(data[i-1])})
		}
		rule := Rule{
			Mode: [...]WatchMode{SmartLow, RollingLow, Threshold, NewLow, NewHigh}[mode%5],
			Side: "sell", Target: 13, Cooldown: 90 * time.Minute,
			Signal: SignalPolicy{Days: days, Percentile: percentile},
		}
		if rule.Mode == NewHigh {
			rule.Side = "buy"
		}
		opts := ReplayOptions{Rule: rule, WarmFrom: base, From: base.Add(12 * time.Hour), To: base.Add(72 * time.Hour), MinCoverage: coverage}
		variants := []ReplayOptions{opts}
		if rule.Mode == SmartLow {
			opts.Rule.Signal.Discount = 25
			variants = append(variants, opts)
		}
		want, wantErr := replaySignalsV060(t.Context(), points, variants)
		got, gotErr := ReplaySignals(t.Context(), points, variants)
		if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || !reflect.DeepEqual(got, want) {
			t.Fatalf("replay differs from v0.6.0: mode=%s, days=%d, percentile=%d, points=%d, errors=%v / %v",
				rule.Mode, days, percentile, len(points), gotErr, wantErr)
		}
	})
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
		Rule:     Rule{Mode: SmartLow, Side: "sell", Signal: SignalPolicy{Days: 1, MinSamples: 10, CoverageHours: 6, Discount: 15, MinChange: 2, Percentile: 10}},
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

func BenchmarkReplayWorkloads(b *testing.B) {
	warm := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	from, to := warm.Add(30*24*time.Hour), warm.Add(120*24*time.Hour)
	points := make([]PricePoint, 120*48)
	for n := range points {
		price := 100 + n%47
		if n%5 == 0 || n > 850 && n < 930 {
			price = 0
		}
		points[n] = PricePoint{warm.Add(time.Duration(n)*PriceBucket + time.Duration(n%17)*time.Minute), price}
	}
	for _, test := range []struct {
		mode             WatchMode
		window, variants int
	}{
		{Threshold, 0, 1}, {NewLow, 0, 1}, {NewHigh, 0, 1}, {RollingLow, 1, 1},
		{RollingLow, 30, 4}, {SmartLow, 1, 1}, {SmartLow, 7, 12}, {SmartLow, 30, 12},
	} {
		b.Run(fmt.Sprintf("%s-%dd-%d", test.mode, test.window, test.variants), func(b *testing.B) {
			var variants []ReplayOptions
			for n := range test.variants {
				r := Rule{Mode: test.mode, Side: "sell", Target: 110}
				if test.mode == NewHigh {
					r.Side = "buy"
				}
				r.Signal.Days = test.window
				if test.mode == SmartLow {
					r.Signal.Discount, r.Signal.Percentile = 8+n, 10+n%3
				}
				variants = append(variants, ReplayOptions{Rule: r, WarmFrom: warm, From: from, To: to, MinCoverage: .65})
			}
			for b.Loop() {
				if _, err := ReplaySignals(b.Context(), points, variants); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func FuzzFIFOCostConservation(f *testing.F) {
	f.Add(uint32(5), uint32(7), uint32(2), uint32(3), false)
	f.Add(uint32(1000000000), uint32(1000000000), uint32(1000000000), uint32(1), true)
	f.Add(uint32(11), uint32(0), uint32(13), uint32(30), false)
	f.Fuzz(func(t *testing.T, size, amount, nextSize, sold uint32, unknown bool) {
		a, b := int64(size%1_000_000_000)+1, int64(nextSize%1_000_000_000)+1
		cost, zero := int64(amount%1_000_000_001), int64(0)
		q := 1 + int64(sold)%(a+b)
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		item := PositionItem{ItemID: "fixture", Slug: "fixture"}
		var other *int64
		if !unknown {
			other = &zero
		}
		book, err := RebuildLedger([]Trade{
			{ID: "first", Item: item, Kind: TradeBuy, At: start, Quantity: a, Platinum: &cost},
			{ID: "next", Item: item, Kind: TradeOpening, At: start.Add(time.Hour), Quantity: b, Platinum: other},
			{ID: "sale", Item: item, Kind: TradeSell, At: start.Add(2 * time.Hour), Quantity: q, Platinum: &cost},
		}, true)
		if err != nil {
			t.Fatal(err)
		}
		used := min(q, a)
		want := cost * used / a
		first, pos, sale := book.Allocations[0], book.Positions[0], book.Sales[0]
		if first.PurchaseID != "first" || first.Quantity != used || *first.Cost != want ||
			pos.Quantity+q != a+b || pos.KnownCost+want != cost {
			t.Fatalf("quantity, cost or FIFO invariant failed: %+v", book)
		}
		if q > a {
			next := book.Allocations[1]
			if next.PurchaseID != "next" || next.Quantity != q-a || (next.Cost == nil) != unknown {
				t.Fatalf("second allocation %+v", next)
			}
		}
		if q > a && unknown {
			if sale.PnL != nil || pos.UnknownQuantity+sale.UnknownQuantity != b {
				t.Fatalf("unknown costs: %+v %+v", pos, sale)
			}
		} else if sale.PnL == nil || *sale.PnL != cost-want {
			t.Fatalf("known cost sale: %+v", sale)
		}
	})
}
