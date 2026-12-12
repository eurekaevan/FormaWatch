package chart

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"image/png"
	"testing"
	"time"

	"formawatch/internal/domain"
)

func TestRenderObservedSeries(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	data := Series{
		Sell: []domain.PricePoint{
			{At: start.Add(time.Hour), Price: 105},
			{At: start.Add(2 * time.Hour), Price: 105},
			{At: start.Add(5 * time.Hour), Price: 105},
		},
		Buy:    []domain.PricePoint{{At: start.Add(2 * time.Hour), Price: 85}},
		Events: []domain.PricePoint{{At: start.Add(4 * time.Hour), Price: 95}},
	}
	payload, err := Render(t.Context(), "rolling_guard", "pc / all", start, start.Add(6*time.Hour), data)
	if err != nil {
		t.Fatal(err)
	}
	pngImage, err := png.Decode(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if bounds := pngImage.Bounds(); bounds.Dx() != width || bounds.Dy() != height {
		t.Fatalf("rendered PNG bounds: %v", bounds)
	}
	colors := map[[4]uint32]int{}
	for y := 78; y < height-65; y++ {
		for x := 72; x < width-28; x++ {
			r, g, b, a := pngImage.At(x, y).RGBA()
			colors[[4]uint32{r, g, b, a}]++
		}
	}
	r, g, b, a := ask.RGBA()
	if got := colors[[4]uint32{r, g, b, a}]; got <= 100 || got >= 170 {
		t.Errorf("expected one connected ask segment and a gap, got %d ask pixels", got)
	}
	r, g, b, a = bid.RGBA()
	if got := colors[[4]uint32{r, g, b, a}]; got == 0 {
		t.Error("best bid is missing")
	}
	r, g, b, a = event.RGBA()
	if got := colors[[4]uint32{r, g, b, a}]; got == 0 {
		t.Error("event marker is missing")
	}
}

func BenchmarkRender90Days(b *testing.B) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(90 * 24 * time.Hour)
	data := Series{}
	for step, at := 0, start; at.Before(end); step, at = step+1, at.Add(30*time.Minute) {
		data.Sell = append(data.Sell, domain.PricePoint{At: at, Price: 95 + step%17})
		data.Buy = append(data.Buy, domain.PricePoint{At: at, Price: 70 + step%9})
		if step%120 == 0 {
			data.Events = append(data.Events, domain.PricePoint{At: at, Price: 90 + step%17})
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Render(b.Context(), "synthetic | 90d", "pc | 1 item/trade | all", start, end, data); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRenderFiltersOutOfWindowAndDrawsIsolatedBaseline(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(6 * time.Hour)
	data := Series{
		Sell: []domain.PricePoint{
			{At: start.Add(-time.Hour), Price: 900000}, // outside [from, to]
			{At: start.Add(2 * time.Hour), Price: 0},   // non-positive
			{At: start.Add(time.Hour), Price: 100},
		},
		Baseline: []domain.PricePoint{{At: start.Add(3 * time.Hour), Price: 95}}, // isolated single point
	}
	payload, err := Render(t.Context(), "中文标题 very-long-title-"+string(bytes.Repeat([]byte("a"), 200)), "attr", start, end, data)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	mr, mg, mb, ma := median.RGBA()
	found := false
	for y := 78; y < height-65 && !found; y++ {
		for x := 72; x < width-28; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			if r == mr && g == mg && b == mb && a == ma {
				found = true
				break
			}
		}
	}
	if !found {
		t.Fatal("isolated baseline point was not drawn")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if out, err := Render(cancelled, "cancelled", "attr", start, end, data); !errors.Is(err, context.Canceled) || out != nil {
		t.Fatalf("cancelled Render returned len=%d err=%v, want nil, context.Canceled", len(out), err)
	}
}

func TestSparseChartLegendAndTimeZone(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	points := []domain.PricePoint{{At: start, Price: 50}, {At: start.Add(time.Hour), Price: 55}}
	render := func(at time.Time, events []domain.PricePoint) []byte {
		t.Helper()
		payload, err := Render(t.Context(), "测试商品", "pc", at, at.Add(6*time.Hour), Series{Sell: points, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}
	plain := render(start, nil)
	if bytes.Equal(plain, render(start.In(time.FixedZone("Taipei", 8*3600)), nil)) {
		t.Fatal("timezone ignored")
	}
	for _, tc := range []struct {
		payload []byte
		events  bool
	}{{plain, false}, {render(start, points), true}} {
		im, err := png.Decode(bytes.NewReader(tc.payload))
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for y := height - 28; y < height; y++ {
			for x := 0; x < width; x++ {
				switch color.RGBAModel.Convert(im.At(x, y)) {
				case median, bid:
					t.Fatal("legend contains a missing series")
				case event:
					found = true
				}
			}
		}
		if found != tc.events {
			t.Fatalf("event legend=%v", found)
		}
	}
}

func TestRenderStatisticsFiltersClampsAndASCIIFallback(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(6 * time.Hour)
	if _, err := RenderStatistics(t.Context(), "empty", start, end, time.Hour,
		[]StatisticsPoint{{At: start.Add(-2 * time.Hour), Median: 10}}, nil, nil); err == nil {
		t.Fatal("expected error when all statistics points are outside window")
	}
	payload, err := RenderStatistics(t.Context(), "item | All variants", start, end, time.Hour,
		[]StatisticsPoint{
			{At: start.Add(-3 * time.Hour), Median: 999},
			{At: start.Add(time.Hour), Median: 0},
			{At: start.Add(2 * time.Hour), Median: 40},
			{At: end.Add(3 * time.Hour), Median: 999},
		}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	im, err := png.Decode(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	for y := 70; y < height-65; y++ {
		for x := 0; x < 80; x++ {
			if color.RGBAModel.Convert(im.At(x, y)) == median {
				t.Fatalf("out-of-window trace leaked into left margin at (%d,%d)", x, y)
			}
		}
	}
	if got := asciiFallback("商品汇总 | Rank 5"); got != "???? | Rank 5" {
		t.Fatalf("asciiFallback = %q", got)
	}
}
