package domain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"
)

const (
	MaxReplayVariants = 12
	MaxReplayPoints   = 127*48 + 1
)

var ReplayHorizons = [...]time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour, 7 * 24 * time.Hour}

type ReplayOptions struct {
	Rule               Rule
	From, To, WarmFrom time.Time
	MinCoverage        float64
}

type ReplaySignal struct {
	PricePoint
	Baseline float64
	Reason   string
	Later    [len(ReplayHorizons)]*float64
}

type ReplayResult struct {
	Baseline                                              []PricePoint
	Options                                               ReplayOptions
	Quality                                               DataQuality
	Evaluated, Ready, StateSuppressed, CooldownSuppressed int
	Signals                                               []ReplaySignal
	DailyFrequency, Average, Median                       float64
	FirstWait                                             *time.Duration
	Best                                                  int
	AverageDeviation                                      *float64
}

// ReplaySignals evaluates selected best-listing observations in [From,To).
// Earlier observations seed state. Forward observations are attached only
// after all signal decisions are complete. There is no simulated execution.
func ReplaySignals(ctx context.Context, input []PricePoint, variants []ReplayOptions) ([]ReplayResult, error) {
	if len(variants) == 0 || len(variants) > MaxReplayVariants || len(input) > MaxReplayPoints {
		return nil, errors.New("replay data or parameter limit exceeded")
	}
	points := slices.Clone(input)
	slices.SortFunc(points, func(a, b PricePoint) int { return a.At.Compare(b.At) })
	valid := points[:0]
	for _, point := range points {
		if point.Price <= 0 || point.At.IsZero() {
			continue
		}
		if len(valid) > 0 && point.At.Equal(valid[len(valid)-1].At) {
			if point.Price != valid[len(valid)-1].Price {
				return nil, errors.New("conflicting observations at one replay timestamp")
			}
			continue
		}
		valid = append(valid, point)
	}
	results := make([]ReplayResult, 0, len(variants))
	for _, o := range variants {
		result, err := replayOne(ctx, valid, o)
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, nil
}

func replayOne(ctx context.Context, points []PricePoint, o ReplayOptions) (ReplayResult, error) {
	r := ReplayResult{Options: o}
	if !o.From.Before(o.To) || o.To.Sub(o.From) > 90*24*time.Hour || o.WarmFrom.After(o.From) || o.To.Sub(o.WarmFrom) > 120*24*time.Hour ||
		math.IsNaN(o.MinCoverage) || o.MinCoverage < 0 || o.MinCoverage > 1 {
		return r, errors.New("invalid replay window or coverage")
	}
	mode, policy := o.Rule.WatchMode(), o.Rule.SignalSettings()
	if err := policy.Validate(mode, 90); err != nil {
		return r, err
	}
	if o.Rule.Side != "buy" && o.Rule.Side != "sell" || mode == Threshold && o.Rule.Target < 1 || mode == NewHigh && o.Rule.Side != "buy" ||
		(mode == NewLow || mode == RollingLow || mode == SmartLow) && o.Rule.Side != "sell" || o.Rule.Cooldown < 0 {
		return r, fmt.Errorf("invalid replay side, target or cooldown for %s", mode)
	}
	first := sort.Search(len(points), func(i int) bool { return !points[i].At.Before(o.WarmFrom) })
	start := sort.Search(len(points), func(i int) bool { return !points[i].At.Before(o.From) })
	end := sort.Search(len(points), func(i int) bool { return !points[i].At.Before(o.To) })
	r.Evaluated = end - start
	r.Quality = AssessQuality(points[start:end], o.From, o.To, r.Evaluated)
	var bucketTransitions []int
	if (mode == RollingLow || mode == SmartLow) && o.MinCoverage > 0 && first < end {
		bucketTransitions = make([]int, end-first)
		prevBucket := points[first].At.UTC().Truncate(PriceBucket)
		for i := first + 1; i < end; i++ {
			b := points[i].At.UTC().Truncate(PriceBucket)
			bucketTransitions[i-first] = bucketTransitions[i-first-1]
			if !b.Equal(prevBucket) {
				bucketTransitions[i-first]++
				prevBucket = b
			}
		}
	}
	var anomaly, prior, record int
	var lastNotice time.Time
	left := first
	var deviation float64
	var deviationCount int
	var prices []float64
	for index := first; index < end; index++ {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		point := points[index]
		inside := index >= start
		var reason string
		var baseline float64
		ready, suppressed := true, false
		switch mode {
		case Threshold:
			baseline = float64(o.Rule.Target)
			matches := point.Price <= o.Rule.Target
			if o.Rule.Side == "buy" {
				matches = point.Price >= o.Rule.Target
			}
			if matches && prior != point.Price {
				reason = "threshold_price"
			}
			suppressed = matches && prior == point.Price
			// A price inside cooldown remains eligible for repolling.
			if !matches || prior != point.Price {
				prior = 0
			}
		case NewLow, NewHigh:
			baseline = float64(record)
			if record == 0 {
				record = point.Price
				ready = false
			} else if mode == NewLow && point.Price < record || mode == NewHigh && point.Price > record {
				record = point.Price
				reason = string(mode)
				if mode == NewHigh {
					reason = "higher_bid"
				}
			} else {
				suppressed = point.Price == record
			}
		case RollingLow, SmartLow:
			boundary := point.At.Add(-policy.Window())
			for left < index && points[left].At.Before(boundary) {
				left++
			}
			history := points[left:index]
			bucketsOK := true
			if o.MinCoverage > 0 {
				distinct := 0
				if len(history) > 0 {
					distinct = 1 + bucketTransitions[index-1-first] - bucketTransitions[left-first]
				}
				bucketsOK = float64(distinct)/float64(policy.Window()/PriceBucket) >= o.MinCoverage
			}
			ready = len(history) > 0 && policy.Ready(len(history), history[len(history)-1].At.Sub(history[0].At), mode) && bucketsOK
			if !ready && mode == SmartLow {
				anomaly = 0
			}
			if ready && mode == RollingLow {
				low := history[0].Price
				for _, p := range history[1:] {
					low = min(low, p.Price)
				}
				baseline = float64(low)
				if point.Price < low {
					reason = "window_low"
				} else {
					suppressed = point.Price == low
				}
			}
			if ready && mode == SmartLow {
				prices = prices[:0]
				for _, p := range history {
					prices = append(prices, float64(p.Price))
				}
				slices.Sort(prices)
				baseline = quantile(prices, .5)
				cut := quantile(prices, float64(policy.Percentile)/100)
				previous := anomaly
				anomaly, reason = policy.SmartSignal(point.Price, anomaly, baseline, cut)
				_, eligible := policy.SmartSignal(point.Price, 0, baseline, cut)
				suppressed = previous > 0 && anomaly == previous && eligible != ""
			}
		default:
			return r, errors.New("unknown replay strategy")
		}
		if ready && inside {
			r.Ready++
			if baseline > 0 {
				r.Baseline = append(r.Baseline, PricePoint{At: point.At, Price: int(baseline + .5)})
			}
		}
		if suppressed && inside {
			r.StateSuppressed++
		}
		if reason == "" {
			continue
		}
		if mode != NewLow && !lastNotice.IsZero() && point.At.Sub(lastNotice) < o.Rule.Cooldown {
			if inside {
				r.CooldownSuppressed++
			}
			continue
		}
		lastNotice = point.At
		if mode == Threshold {
			prior = point.Price
		}
		if inside {
			r.Signals = append(r.Signals, ReplaySignal{PricePoint: point, Baseline: baseline, Reason: reason})
			if baseline > 0 {
				deviation += (float64(point.Price) - baseline) / baseline
				deviationCount++
			}
		}
	}
	r.DailyFrequency = float64(len(r.Signals)) * float64(24*time.Hour) / float64(o.To.Sub(o.From))
	if len(r.Signals) == 0 {
		return r, nil
	}
	wait := r.Signals[0].At.Sub(o.From)
	r.FirstWait = &wait
	triggerPrices := make([]PricePoint, 0, len(r.Signals))
	for n := range r.Signals {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		signal := &r.Signals[n]
		triggerPrices = append(triggerPrices, signal.PricePoint)
		for h, horizon := range ReplayHorizons {
			target := signal.At.Add(horizon)
			j := sort.Search(len(points), func(i int) bool { return !points[i].At.Before(target) })
			if j < len(points) && points[j].At.Sub(target) <= max(PriceBucket, min(horizon/4, 6*time.Hour)) {
				delta := float64(points[j].Price-signal.Price) / float64(signal.Price)
				signal.Later[h] = &delta
			}
		}
	}
	stats := SummarizePrices(triggerPrices)
	r.Average, r.Median, r.Best = stats.Mean, stats.Median, stats.Min
	if o.Rule.Side == "buy" {
		r.Best = stats.Max
	}
	if deviationCount > 0 {
		average := deviation / float64(deviationCount)
		r.AverageDeviation = &average
	}
	return r, nil
}
