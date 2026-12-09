package domain

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
)

// SeriesKey describes the actual query and exact trade attributes. A nil
// attribute in this key means the order field is absent, never a wildcard.
func (r Rule) SeriesKey(side string) string {
	attr := func(value *int) string {
		if value == nil {
			return "-"
		}
		return strconv.Itoa(*value)
	}
	return fmt.Sprintf("v2/%s/%s/%s/%t/%s/%s/%d/%s/%s/%s/%q/%d",
		r.Slug, r.Query().Source, r.Platform, r.Crossplay, side, r.Status, r.MinQuantity,
		attr(r.Rank), attr(r.Charges), attr(r.AmberStars)+"/"+attr(r.CyanStars), r.Subtype, r.TradeUnit())
}

func (r Rule) TradeUnit() int { return max(r.PerTrade, 1) }

func (r Rule) SeriesOrder(o Order) bool {
	return o.Platinum > 0 && o.Quantity >= r.TradeUnit() && r.Eligible(o) && max(o.PerTrade, 1) == r.TradeUnit() &&
		sameAttribute(r.Rank, o.Rank) && sameAttribute(r.Charges, o.Charges) &&
		sameAttribute(r.AmberStars, o.AmberStars) && sameAttribute(r.CyanStars, o.CyanStars) &&
		r.Subtype == o.Subtype
}

type BestListing struct {
	Order Order
	Count int
}

func (r Rule) BestListings(orders []Order) (buy, sell BestListing) {
	for _, o := range orders {
		if !r.SeriesOrder(o) {
			continue
		}
		switch o.Side {
		case "buy":
			if buy.Count == 0 || o.Platinum > buy.Order.Platinum || o.Platinum == buy.Order.Platinum && o.ID < buy.Order.ID {
				buy.Order = o
			}
			buy.Count++
		case "sell":
			if sell.Count == 0 || o.Platinum < sell.Order.Platinum || o.Platinum == sell.Order.Platinum && o.ID < sell.Order.ID {
				sell.Order = o
			}
			sell.Count++
		}
	}
	return buy, sell
}

type PricePoint struct {
	At    time.Time
	Price int
}

type Distribution struct {
	Count              int
	First, Last        PricePoint
	Min, Max           int
	Mean, Median       float64
	P10, P25, P75, P90 float64
	IQR, MAD, StdDev   float64
}

func (d Distribution) Coverage() time.Duration { return d.Last.At.Sub(d.First.At) }

// SummarizePrices takes chronological, valid observations. Quantiles use
// linear interpolation at zero-based index (n-1)*p (Hyndman–Fan type 7).
func SummarizePrices(points []PricePoint) Distribution {
	if len(points) == 0 {
		return Distribution{}
	}
	d := Distribution{Count: len(points), First: points[0], Last: points[len(points)-1]}
	values := make([]float64, len(points))
	for i, point := range points {
		values[i] = float64(point.Price)
		d.Mean += values[i]
	}
	d.Mean /= float64(d.Count)
	slices.Sort(values)
	d.Min, d.Max = int(values[0]), int(values[len(values)-1])
	d.P10, d.P25, d.Median, d.P75, d.P90 = quantile(values, .10), quantile(values, .25), quantile(values, .50), quantile(values, .75), quantile(values, .90)
	d.IQR = d.P75 - d.P25
	for i, value := range values {
		delta := value - d.Mean
		d.StdDev += delta * delta
		values[i] = math.Abs(value - d.Median)
	}
	d.StdDev = math.Sqrt(d.StdDev / float64(d.Count))
	slices.Sort(values)
	d.MAD = quantile(values, .50)
	return d
}

func quantile(values []float64, p float64) float64 {
	index := float64(len(values)-1) * p
	i := int(index)
	return values[i] + (index-float64(i))*(values[min(i+1, len(values)-1)]-values[i])
}

func PriceQuantile(points []PricePoint, percentile int) float64 {
	if len(points) == 0 {
		return 0
	}
	p := float64(min(max(percentile, 0), 100)) / 100
	values := make([]float64, len(points))
	for i, point := range points {
		values[i] = float64(point.Price)
	}
	slices.Sort(values)
	return quantile(values, p)
}
