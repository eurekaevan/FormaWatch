package domain

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	PriceBucket        = 30 * time.Minute
	QuoteFreshness     = 30 * time.Minute
	OpportunityVersion = "1"
)

type QualityGrade int

const (
	Insufficient QualityGrade = iota
	Limited
	Adequate
	Strong
)

func (g QualityGrade) String() string {
	labels := [...]string{"数据不足", "有限数据", "数据较充分", "数据充分"}
	if g < 0 || int(g) >= len(labels) {
		return "未知"
	}
	return labels[g]
}

type DataQuality struct {
	Grade                             QualityGrade
	Samples, Buckets, ExpectedBuckets int
	First, Last, From, To             time.Time
	Span, LongestGap                  time.Duration
	Coverage                          float64
	Legacy                            bool
	Policy                            string
}

// AssessQuality covers every UTC half-hour bucket intersecting [from,to).
// Gap includes the leading and trailing portions of the requested window.
func AssessQuality(points []PricePoint, from, to time.Time, samples int) DataQuality {
	q := DataQuality{Samples: samples, From: from, To: to}
	if !from.Before(to) {
		return q
	}
	if !slices.IsSortedFunc(points, func(a, b PricePoint) int { return a.At.Compare(b.At) }) {
		points = slices.Clone(points)
		slices.SortFunc(points, func(a, b PricePoint) int { return a.At.Compare(b.At) })
	}
	q.ExpectedBuckets = int(to.UTC().Add(-time.Nanosecond).Truncate(PriceBucket).Sub(from.UTC().Truncate(PriceBucket))/PriceBucket) + 1
	previous := from
	var lastBucket time.Time
	for _, point := range points {
		if point.Price <= 0 || point.At.Before(previous) || !point.At.Before(to) {
			continue
		}
		bucket := point.At.UTC().Truncate(PriceBucket)
		if q.Buckets == 0 {
			q.First = point.At
		}
		if q.Buckets == 0 || !bucket.Equal(lastBucket) {
			q.Buckets++
			lastBucket = bucket
		}
		q.LongestGap = max(q.LongestGap, point.At.Sub(previous))
		previous, q.Last = point.At, point.At
	}
	q.LongestGap = max(q.LongestGap, to.Sub(previous))
	q.Coverage = float64(q.Buckets) / float64(q.ExpectedBuckets)
	if q.Buckets == 0 {
		return q
	}
	q.Span = q.Last.Sub(q.First)
	q.Grade = Limited
	if q.Buckets >= 30 && q.Span >= 24*time.Hour && q.Coverage >= .5 {
		q.Grade = Adequate
	}
	if q.Grade == Adequate && q.Span >= 72*time.Hour && q.Coverage >= .8 && q.LongestGap <= 6*time.Hour {
		q.Grade = Strong
	}
	return q
}

type PriceLevel struct{ Price, Orders, Quantity int }

type DepthSide struct {
	Best                                                       Order
	Orders, Parties, Quantity, NearQuantity, AtBest, NextPrice int
	Median, Concentration                                      float64
	Levels                                                     []PriceLevel // Best first, independently for each side.
}

type MarketDepth struct {
	Buy, Sell      DepthSide
	Spread         *int
	RelativeSpread *float64
}

func VisibleDepth(r Rule, orders []Order) MarketDepth {
	var result MarketDepth
	for _, side := range []string{"buy", "sell"} {
		depth := &result.Sell
		direction := 1
		if side == "buy" {
			depth, direction = &result.Buy, -1
		}
		parties := map[string]Order{}
		partyStock := map[string]int{}
		levels := map[int]PriceLevel{}
		for _, o := range orders {
			if o.Side != side || o.Quantity < r.TradeUnit() || !r.SeriesOrder(o) {
				continue
			}
			party := "id:" + o.User.ID
			if o.User.ID == "" {
				if o.User.Name == "" {
					continue
				}
				party = "name:" + strings.ToLower(o.User.Name)
			}
			depth.Orders++
			depth.Quantity += o.Quantity
			if depth.Best.Platinum == 0 || cmp.Compare(o.Platinum, depth.Best.Platinum)*direction < 0 ||
				o.Platinum == depth.Best.Platinum && o.ID < depth.Best.ID {
				depth.Best = o
			}
			level := levels[o.Platinum]
			level.Price = o.Platinum
			level.Orders++
			level.Quantity += o.Quantity
			levels[o.Platinum] = level
			partyStock[party] += o.Quantity
			prior, exists := parties[party]
			if !exists || cmp.Compare(o.Platinum, prior.Platinum)*direction < 0 {
				parties[party] = o
			}
		}
		depth.Parties = len(parties)
		prices := make([]float64, 0, len(parties))
		for party, order := range parties {
			prices = append(prices, float64(order.Platinum))
			depth.Concentration = max(depth.Concentration, float64(partyStock[party])/float64(depth.Quantity))
		}
		slices.Sort(prices)
		if len(prices) > 0 {
			depth.Median = quantile(prices, .5)
		}
		if len(prices) > 1 {
			if direction == 1 {
				depth.NextPrice = int(prices[1])
			} else {
				depth.NextPrice = int(prices[len(prices)-2])
			}
		}
		for _, level := range levels {
			depth.Levels = append(depth.Levels, level)
			if math.Abs(float64(level.Price-depth.Best.Platinum)) <= float64(max(1, depth.Best.Platinum/20)) {
				depth.NearQuantity += level.Quantity
			}
			if level.Price == depth.Best.Platinum {
				depth.AtBest = level.Orders
			}
		}
		slices.SortFunc(depth.Levels, func(a, b PriceLevel) int { return cmp.Compare(a.Price, b.Price) * direction })
	}
	if result.Buy.Orders > 0 && result.Sell.Orders > 0 {
		spread := result.Sell.Best.Platinum - result.Buy.Best.Platinum
		relative := 2 * float64(spread) / (float64(result.Sell.Best.Platinum) + float64(result.Buy.Best.Platinum))
		result.Spread, result.RelativeSpread = &spread, &relative
	}
	return result
}

type ScoreComponent struct {
	Name   string
	Weight int
	Score  *float64
}

type Opportunity struct {
	Version, Side, Series, QuoteSource string
	QuoteAt, CalculatedAt              time.Time
	Fresh                              bool
	Quality                            DataQuality
	History                            Distribution
	Price                              int
	Advantage, Percentile              *float64
	Components                         []ScoreComponent
	Score                              *float64
	EffectiveWeight                    int
	Depth                              MarketDepth
}

// ScoreOpportunity uses the listing direction (sell asks for a purchase).
// The caller supplies a comparable reference interval ending before the quote.
func ScoreOpportunity(r Rule, side, source string, quoteAt, now time.Time, depth MarketDepth, points []PricePoint, quality DataQuality, referencePrice int) Opportunity {
	o := Opportunity{Version: OpportunityVersion, Side: side, Series: r.SeriesKey(side), QuoteSource: source,
		QuoteAt: quoteAt, CalculatedAt: now, Quality: quality, Depth: depth}
	o.Fresh = !quoteAt.IsZero() && !quoteAt.After(now) && now.Sub(quoteAt) <= QuoteFreshness
	book, opposite, direction := depth.Sell, depth.Buy, -1.0
	if side == "buy" {
		book, opposite, direction = depth.Buy, depth.Sell, 1
	}
	o.Price = book.Best.Platinum
	if o.Price == 0 {
		o.Price = referencePrice
	}
	comparable := make([]PricePoint, 0, len(points))
	for _, point := range points {
		if point.Price > 0 && point.At.Before(quoteAt) {
			comparable = append(comparable, point)
		}
	}
	if !slices.IsSortedFunc(comparable, func(a, b PricePoint) int { return a.At.Compare(b.At) }) {
		slices.SortFunc(comparable, func(a, b PricePoint) int { return a.At.Compare(b.At) })
	}
	o.History = SummarizePrices(comparable)
	o.Components = []ScoreComponent{{Name: "历史价格", Weight: 50}, {Name: "报价竞争力", Weight: 20}, {Name: "可见深度", Weight: 15}, {Name: "订单条件", Weight: 15}}
	if o.Price <= 0 {
		return o
	}
	bound := func(v float64) *float64 { val := min(100, max(0, v)); return &val }
	if o.History.Median > 0 {
		advantage := direction * (float64(o.Price) - o.History.Median) / o.History.Median
		var rank float64
		for _, p := range comparable {
			if p.Price < o.Price {
				rank++
			} else if p.Price == o.Price {
				rank += .5
			}
		}
		rank /= float64(len(comparable))
		o.Advantage, o.Percentile = &advantage, &rank
		if quality.Grade >= Adequate && len(comparable) >= 30 {
			desirable := rank
			if direction < 0 {
				desirable = 1 - rank
			}
			o.Components[0].Score = bound(50*desirable + .5**bound(50 + 250*advantage))
		}
	}
	if book.Parties >= 2 && book.Median > 0 && book.NextPrice > 0 {
		versusMedian := direction * (float64(o.Price) - book.Median) / book.Median
		versusNext := direction * (float64(o.Price) - float64(book.NextPrice)) / float64(book.NextPrice)
		o.Components[1].Score = bound(50 + 250*(versusMedian+versusNext)/2)
	}
	if book.Parties > 0 && opposite.Parties > 0 {
		o.Components[2].Score = bound(10*float64(min(5, book.Parties)) + 6*float64(min(5, opposite.Parties)) + 20*(1-book.Concentration))
	}
	if o.Fresh && book.Orders > 0 {
		value := 70.0
		switch book.Best.User.Status {
		case "ingame":
			value = 100
		case "offline":
			value = 40
		}
		o.Components[3].Score = &value
	}
	var sum float64
	for _, c := range o.Components {
		if c.Score != nil {
			o.EffectiveWeight += c.Weight
			sum += *c.Score * float64(c.Weight)
		}
	}
	if o.Fresh && o.Components[0].Score != nil {
		o.Score = bound(sum / float64(o.EffectiveWeight))
	}
	return o
}
