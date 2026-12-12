// Package chart renders bounded, local PNGs of observed market prices.
package chart

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"

	"formawatch/internal/domain"
)

const (
	width  = 900
	height = 470
	maxGap = 90 * time.Minute
)

var (
	ink    = color.RGBA{26, 38, 57, 255}
	grid   = color.RGBA{218, 227, 237, 255}
	ask    = color.RGBA{14, 111, 121, 255}
	bid    = color.RGBA{49, 91, 185, 255}
	median = color.RGBA{152, 68, 128, 255}
	band   = color.RGBA{227, 213, 232, 255}
	event  = color.RGBA{174, 80, 24, 255}
)

type Series struct {
	Buy, Sell, Events []domain.PricePoint
	Baseline          []domain.PricePoint // Non-nil for replay charts, even without a valid baseline.
}

// Render draws representative observations. Lines and bands break when
// consecutive observations are more than 90 minutes apart.
func Render(ctx context.Context, title, attributes string, from, to time.Time, data Series) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !from.Before(to) {
		return nil, fmt.Errorf("no prices in the chart interval")
	}
	filterPoints := func(in []domain.PricePoint) []domain.PricePoint {
		if in == nil {
			return nil
		}
		out := make([]domain.PricePoint, 0, len(in))
		for _, p := range in {
			if p.Price > 0 && !p.At.Before(from) && !p.At.After(to) {
				out = append(out, p)
			}
		}
		if !slices.IsSortedFunc(out, func(a, b domain.PricePoint) int { return a.At.Compare(b.At) }) {
			slices.SortFunc(out, func(a, b domain.PricePoint) int { return a.At.Compare(b.At) })
		}
		return out
	}
	sell := filterPoints(data.Sell)
	buy := filterPoints(data.Buy)
	events := filterPoints(data.Events)
	baseline := filterPoints(data.Baseline)
	if len(sell)+len(buy) == 0 {
		return nil, fmt.Errorf("no prices in the chart interval")
	}
	const left, right, top, bottom = 72, width - 28, 78, height - 65
	var low, high int
	have := false
	for _, points := range [][]domain.PricePoint{sell, buy, events, baseline} {
		for _, p := range points {
			if !have {
				low, high, have = p.Price, p.Price, true
			} else {
				low, high = min(low, p.Price), max(high, p.Price)
			}
		}
	}
	pad := max(2, (high-low)/12)
	low, high = max(0, low-pad), high+pad
	if high <= low {
		high = low + 1
	}
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	fill(canvas, canvas.Bounds(), color.RGBA{249, 251, 254, 255})
	fill(canvas, image.Rect(left, top, right+1, bottom+1), color.White)
	labelMax(canvas, left, 27, right, title, ink)
	labelMax(canvas, left, 47, right, attributes, ink)
	labelMax(canvas, left, 65, right, "Listing price (p / trade)     Times shown in "+from.Location().String(), ink)
	span := float64(to.Sub(from))
	x := func(at time.Time) int {
		pos := left + int(float64(right-left)*float64(at.Sub(from))/span)
		return min(max(pos, left), right)
	}
	y := func(price float64) int {
		pos := bottom - int(float64(bottom-top)*(price-float64(low))/float64(high-low))
		return min(max(pos, top), bottom)
	}
	for i := 0; i <= 4; i++ {
		price := low + int(int64(high-low)*int64(i)/4)
		h := y(float64(price))
		fill(canvas, image.Rect(left, h, right+1, h+1), grid)
		labelMax(canvas, 8, h+4, left-4, fmt.Sprint(price), ink)
		at := from.Add(time.Duration(span * float64(i) / 4))
		pos := x(at)
		fill(canvas, image.Rect(pos, top, pos+1, bottom), grid)
		labelMax(canvas, min(pos-20, width-82), bottom+20, width-4, at.In(from.Location()).Format("01-02 15:04"), ink)
	}
	points := sell
	if len(points) == 0 {
		points = buy
	}
	var rolling []domain.Distribution
	var err error
	if baseline == nil {
		rolling, err = rollingPrices(ctx, points)
	}
	for i, p := range baseline {
		px, py := x(p.At), y(float64(p.Price))
		if i > 0 && p.At.Sub(baseline[i-1].At) <= maxGap {
			prev := baseline[i-1]
			line(canvas, x(prev.At), y(float64(prev.Price)), px, py, median)
		} else if i+1 == len(baseline) || baseline[i+1].At.Sub(p.At) > maxGap {
			fill(canvas, image.Rect(px-1, py-1, px+2, py+2), median)
		}
	}
	if err != nil {
		return nil, err
	}
	hasBand, hasMedian := false, false
	for i, d := range rolling {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i == 0 || points[i].At.Sub(points[i-1].At) > maxGap {
			continue
		}
		prev := rolling[i-1]
		if d.Count >= 20 && prev.Count >= 20 {
			hasBand = true
			start, end := x(points[i-1].At), x(points[i].At)
			for pos := start; pos <= end; pos++ {
				part := float64(pos-start) / float64(max(1, end-start))
				upper := y(prev.P90 + (d.P90-prev.P90)*part)
				lower := y(prev.P10 + (d.P10-prev.P10)*part)
				fill(canvas, image.Rect(pos, upper, pos+1, lower+1), band)
			}
		}
	}
	for i, d := range rolling {
		if i != 0 && d.Count >= 5 && rolling[i-1].Count >= 5 && points[i].At.Sub(points[i-1].At) <= maxGap {
			hasMedian = true
			line(canvas, x(points[i-1].At), y(rolling[i-1].Median), x(points[i].At), y(d.Median), median)
		}
	}
	for _, side := range []struct {
		points []domain.PricePoint
		color  color.RGBA
	}{{sell, ask}, {buy, bid}} {
		for i, p := range side.points {
			px, py := x(p.At), y(float64(p.Price))
			if i > 0 && p.At.Sub(side.points[i-1].At) <= maxGap {
				last := side.points[i-1]
				line(canvas, x(last.At), y(float64(last.Price)), px, py, side.color)
			}
			fill(canvas, image.Rect(px-1, py-1, px+2, py+2), side.color)
		}
	}
	for _, p := range events {
		px, py := x(p.At), y(float64(p.Price))
		fill(canvas, image.Rect(px-3, py-3, px+4, py+4), event)
	}
	if len(sell) > 0 {
		label(canvas, left, height-14, "Best ask", ask)
	}
	if len(buy) > 0 {
		label(canvas, left+100, height-14, "Best bid", bid)
	}
	if len(baseline) > 0 {
		label(canvas, left+198, height-14, "Replay baseline", median)
	} else if hasMedian {
		name := "24h median"
		if hasBand {
			name += " / P10-P90"
		}
		label(canvas, left+198, height-14, name, median)
	}
	if len(events) > 0 {
		name := "Price event"
		if baseline != nil {
			name = "Replay signal"
		}
		label(canvas, left+380, height-14, name, event)
	}
	label(canvas, left+496, height-14, "Gap > 90 min", ink)
	return encodeChart(ctx, canvas)
}

// StatisticsPoint retains the fractional precision of an upstream bucket median.
type StatisticsPoint struct {
	At     time.Time
	Median float64
}

// RenderStatistics plots sorted, non-overlapping hourly or daily market buckets.
func RenderStatistics(ctx context.Context, title string, from, to time.Time, step time.Duration, closed, buys, sells []StatisticsPoint) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(closed)+len(buys)+len(sells) == 0 || !from.Before(to) || step <= 0 {
		return nil, fmt.Errorf("no prices in the chart interval")
	}
	const left, right, top, bottom = 84, width - 28, 70, height - 65
	filter := func(points []StatisticsPoint) []StatisticsPoint {
		out := make([]StatisticsPoint, 0, len(points))
		for _, point := range points {
			if !point.At.Before(from) && !point.At.After(to) {
				out = append(out, point)
			}
		}
		return out
	}
	traces := []struct {
		points []StatisticsPoint
		color  color.RGBA
		name   string
	}{{filter(closed), median, "Closed-order median"}, {filter(buys), bid, "Buy listing median"}, {filter(sells), ask, "Sell listing median"}}
	low, high := 0.0, 0.0
	have := false
	for _, trace := range traces {
		for _, point := range trace.points {
			if !have {
				low, high, have = point.Median, point.Median, true
				continue
			}
			low, high = min(low, point.Median), max(high, point.Median)
		}
	}
	if !have {
		return nil, fmt.Errorf("no prices in the chart interval")
	}
	pad := max(0.1, (high-low)/12)
	low, high = max(0, low-pad), high+pad
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	fill(canvas, canvas.Bounds(), color.RGBA{249, 251, 254, 255})
	fill(canvas, image.Rect(left, top, right+1, bottom+1), color.White)
	labelMax(canvas, left, 27, right, title, ink)
	bucket := step.String()
	if step%time.Hour == 0 {
		bucket = fmt.Sprintf("%dh", step/time.Hour)
	}
	labelMax(canvas, left, 49, right, fmt.Sprintf("Warframe Market Statistics | platinum | %s buckets | %s", bucket, from.Location()), ink)
	x := func(at time.Time) int {
		pos := left + int(float64(right-left)*float64(at.Sub(from))/float64(to.Sub(from)))
		return min(right, max(left, pos))
	}
	y := func(price float64) int {
		pos := bottom - int(float64(bottom-top)*(price-low)/(high-low))
		return min(bottom, max(top, pos))
	}
	for n := 0; n <= 4; n++ {
		price := low + (high-low)*float64(n)/4
		py := y(price)
		fill(canvas, image.Rect(left, py, right+1, py+1), grid)
		labelMax(canvas, 8, py+4, left-4, fmt.Sprintf("%.2f", price), ink)
		at := from.Add(to.Sub(from) * time.Duration(n) / 4)
		px := x(at)
		fill(canvas, image.Rect(px, top, px+1, bottom), grid)
		labelMax(canvas, min(px-20, width-82), bottom+20, width-4, at.In(from.Location()).Format("01-02 15:04"), ink)
	}
	for n, trace := range traces {
		if len(trace.points) == 0 {
			continue
		}
		for index, point := range trace.points {
			px, py := x(point.At), y(point.Median)
			if index > 0 && point.At.Sub(trace.points[index-1].At) == step {
				prev := trace.points[index-1]
				line(canvas, x(prev.At), y(prev.Median), px, py, trace.color)
			}
			fill(canvas, image.Rect(px-1, py-1, px+2, py+2), trace.color)
		}
		label(canvas, left+n*160, height-14, trace.name, trace.color)
	}
	label(canvas, left+500, height-14, "Missing buckets leave gaps", ink)
	return encodeChart(ctx, canvas)
}

func encodeChart(ctx context.Context, canvas image.Image) ([]byte, error) {
	var output bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&output, canvas); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func rollingPrices(ctx context.Context, points []domain.PricePoint) ([]domain.Distribution, error) {
	result := make([]domain.Distribution, len(points))
	start := 0
	for i, p := range points {
		if i&31 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if i != 0 && p.At.Sub(points[i-1].At) > maxGap {
			start = i
		}
		for p.At.Sub(points[start].At) > 24*time.Hour {
			start++
		}
		result[i] = domain.SummarizePrices(points[start : i+1])
	}
	return result, nil
}

func label(dst draw.Image, x, y int, text string, c color.Color) {
	d := font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: basicfont.Face7x13, Dot: fixed.P(x, y)}
	d.DrawString(text)
}

// HasCJKFont reports whether a local CJK font is available for non-ASCII chart titles.
func HasCJKFont() bool { return cjkFont() != nil }

// Share only immutable font data. Prefer single-font SC faces over large TTC
// collections when available. Each render needs its own glyph cache.
var cjkFont = sync.OnceValue(func() *opentype.Font {
	for _, path := range []string{
		"/usr/share/fonts/google-noto-sans-sc-fonts/NotoSansSC-Regular.otf",
		"/usr/share/fonts/google-droid-sans-fonts/DroidSansFallbackFull.ttf",
		"/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc",
		"/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
		"/usr/share/fonts/noto-cjk/NotoSansCJK-Regular.ttc",
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		family, err := opentype.ParseCollection(data)
		if err != nil {
			continue
		}
		index := 0
		if family.NumFonts() > 2 {
			index = 2
		} // Noto Sans CJK Simplified Chinese
		if f, err := family.Font(index); err == nil {
			return f
		}
	}
	return nil
})

func asciiFallback(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if r >= 0x20 && r <= 0x7e {
			b.WriteByte(byte(r))
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

func labelMax(dst draw.Image, x, y, maxX int, text string, c color.Color) {
	var face font.Face = basicfont.Face7x13
	text = strings.Join(strings.Fields(text), " ")
	if len(text) != utf8.RuneCountInString(text) {
		if f := cjkFont(); f != nil {
			if wide, err := opentype.NewFace(f, &opentype.FaceOptions{Size: 14, DPI: 72}); err == nil {
				defer wide.Close()
				face = wide
			}
		}
		if face == basicfont.Face7x13 {
			text = asciiFallback(text)
		}
	}
	d := font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: face, Dot: fixed.P(x, y)}
	if d.MeasureString(text).Ceil() > maxX-x {
		remaining := fixed.I(maxX-x) - d.MeasureString("...")
		if remaining < 0 {
			return
		}
		for pos, r := range text {
			advance, _ := face.GlyphAdvance(r)
			remaining -= advance
			if remaining < 0 {
				text = text[:pos] + "..."
				break
			}
		}
	}
	d.DrawString(text)
}

func fill(dst draw.Image, r image.Rectangle, c color.Color) {
	draw.Draw(dst, r, image.NewUniform(c), image.Point{}, draw.Src)
}

func line(dst *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	dx := x1 - x0
	sx := 1
	if dx < 0 {
		dx, sx = -dx, -1
	}
	dy := y1 - y0
	sy := 1
	if dy < 0 {
		dy, sy = -dy, -1
	}
	err := dx - dy
	for {
		dst.SetRGBA(x0, y0, c)
		if x0 == x1 && y0 == y1 {
			return
		}
		e2 := 2 * err
		if e2 > -dy {
			err -= dy
			x0 += sx
		}
		if e2 < dx {
			err += dx
			y0 += sy
		}
	}
}
