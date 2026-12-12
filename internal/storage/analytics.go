package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/metrics"
)

const analysisBucket = domain.PriceBucket

type SeriesHistory struct {
	Points       []domain.PricePoint
	Samples      int
	Observations int
	First, Last  time.Time
	FirstPrice   int
	Min, Max     int
}

type PriceSample struct {
	At                 time.Time
	Series, APIVersion string
	ObservationSource  string
	Price              *int
	Listings           int
}

// ceilMilli rounds a timestamp up to the smallest millisecond >= t so that
// millisecond-precision SQLite filters match [from, to) at nanosecond resolution.
func ceilMilli(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.Nanosecond()%1e6 != 0 {
		return ms + 1
	}
	return ms
}

// SamplePage exports raw observations, including empty successful responses.
func (s *Store) SamplePage(ctx context.Context, r domain.Rule, from, to time.Time) ([]PriceSample, time.Time, error) {
	defer metrics.Time(ctx, metrics.SQLiteQuery)()
	const limit = 3000
	if !from.Before(to) || to.Sub(from) > 90*24*time.Hour {
		return nil, time.Time{}, fmt.Errorf("price export range must be positive and at most 90 days")
	}
	rows, err := s.reader.QueryContext(ctx, `SELECT series,collected_at,price,listings,api_version,observation_source FROM (
		SELECT * FROM (SELECT * FROM price_samples WHERE series=?1 AND collected_at>=?3 AND collected_at<?4
			ORDER BY collected_at DESC LIMIT ?5)
		UNION ALL
		SELECT * FROM (SELECT * FROM price_samples WHERE series=?2 AND collected_at>=?3 AND collected_at<?4
			ORDER BY collected_at DESC LIMIT ?5)
	) ORDER BY collected_at DESC,series LIMIT ?5`,
		r.SeriesKey("buy"), r.SeriesKey("sell"), ceilMilli(from), ceilMilli(to), limit+1)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = rows.Close() }()
	var page []PriceSample
	for rows.Next() {
		var sample PriceSample
		var at int64
		if err := rows.Scan(&sample.Series, &at, &sample.Price, &sample.Listings, &sample.APIVersion, &sample.ObservationSource); err != nil {
			return nil, time.Time{}, err
		}
		sample.At = time.UnixMilli(at)
		page = append(page, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, err
	}
	if len(page) <= limit {
		return page, time.Time{}, nil
	}
	// Keep both directions at one timestamp on the same page.
	end := limit
	if page[end-1].At.Equal(page[end].At) {
		end--
	}
	return page[:end], page[end-1].At, nil
}

type seriesReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ReadSeries returns the last valid price per UTC half-hour bucket, with real
// timestamps and raw observation counts. The interval is [from,to).
func (s *Store) ReadSeries(ctx context.Context, series string, from, to time.Time) (SeriesHistory, error) {
	defer metrics.Time(ctx, metrics.SQLiteQuery)()
	result, err := readSeries(ctx, s.reader, series, from, to)
	recordSQLiteLock(ctx, err)
	return result, err
}

func readSeries(ctx context.Context, db seriesReader, series string, from, to time.Time) (SeriesHistory, error) {
	var result SeriesHistory
	if !from.Before(to) || to.Sub(from) > 90*24*time.Hour {
		return result, fmt.Errorf("price history range must be positive and at most 90 days")
	}
	rows, err := db.QueryContext(ctx, `SELECT counts.total,counts.valid,counts.first,counts.last,first_sample.price,last_sample.price,counts.low,counts.high
	FROM (SELECT count(*) AS total,count(price) AS valid,min(CASE WHEN price IS NOT NULL THEN collected_at END) AS first,
		max(CASE WHEN price IS NOT NULL THEN collected_at END) AS last,min(price) AS low,max(price) AS high
		FROM price_samples WHERE series=?1 AND collected_at>=?2 AND collected_at<?3 GROUP BY collected_at/?4) counts
	LEFT JOIN price_samples first_sample ON first_sample.series=?1 AND first_sample.collected_at=counts.first
	LEFT JOIN price_samples last_sample ON last_sample.series=?1 AND last_sample.collected_at=counts.last
	ORDER BY counts.last`, series, ceilMilli(from), ceilMilli(to), analysisBucket.Milliseconds())
	if err != nil {
		return result, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var valid, observed int
		var first, last, beginning, price, low, high sql.NullInt64
		if err := rows.Scan(&observed, &valid, &first, &last, &beginning, &price, &low, &high); err != nil {
			return result, err
		}
		result.Samples += valid
		result.Observations += observed
		if price.Valid {
			if result.First.IsZero() {
				result.First = time.UnixMilli(first.Int64)
				result.FirstPrice, result.Min = int(beginning.Int64), int(low.Int64)
			}
			result.Min, result.Max = min(result.Min, int(low.Int64)), max(result.Max, int(high.Int64))
			result.Last = time.UnixMilli(last.Int64)
			result.Points = append(result.Points, domain.PricePoint{At: result.Last, Price: int(price.Int64)})
		}
	}
	return result, rows.Err()
}

func (s *Store) RecordPriceSample(ctx context.Context, r domain.Rule, sample market.Snapshot) error {
	if sample.Cached || sample.Confirmation.IsEarly() {
		return nil
	}
	buy, sell := r.BestListings(sample.Orders)
	return s.transaction(ctx, func(tx *sql.Tx) error {
		return savePriceSample(ctx, tx, r, sample, buy, sell)
	})
}

func savePriceSample(ctx context.Context, tx *sql.Tx, r domain.Rule, sample market.Snapshot, buy, sell domain.BestListing) error {
	if sample.Cached || sample.Confirmation.IsEarly() {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO price_samples(series,collected_at,price,listings,api_version,observation_source)
		VALUES(?,?,NULLIF(?,0),?,?,?),(?,?,NULLIF(?,0),?,?,?)
		ON CONFLICT(series,collected_at) DO UPDATE SET observation_source='scheduled'
		WHERE price_samples.observation_source='manual' AND excluded.observation_source='scheduled'
		  AND price_samples.price IS excluded.price AND price_samples.listings=excluded.listings
		  AND price_samples.api_version=excluded.api_version`,
		r.SeriesKey("buy"), sample.At.UnixMilli(), buy.Order.Platinum, buy.Count, sample.Version, sample.SampleSource(),
		r.SeriesKey("sell"), sample.At.UnixMilli(), sell.Order.Platinum, sell.Count, sample.Version, sample.SampleSource())
	return err
}

// PriceEventPoints returns confirmed crossings for the chart, sampled at the
// same resolution as the series. It keeps one marker per half-hour.
func (s *Store) PriceEventPoints(ctx context.Context, series string, from, to time.Time) ([]domain.PricePoint, error) {
	if !from.Before(to) || to.Sub(from) > 90*24*time.Hour {
		return nil, fmt.Errorf("price event range must be positive and at most 90 days")
	}
	rows, err := s.reader.QueryContext(ctx, `SELECT e.collected_at,e.price FROM price_events e
		JOIN (SELECT max(id) AS id FROM price_events WHERE series=? AND collected_at>=? AND collected_at<?
		GROUP BY collected_at/?) last ON e.id=last.id ORDER BY e.collected_at`, series, ceilMilli(from), ceilMilli(to), analysisBucket.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var points []domain.PricePoint
	for rows.Next() {
		var at int64
		var price int
		if err := rows.Scan(&at, &price); err != nil {
			return nil, err
		}
		points = append(points, domain.PricePoint{At: time.UnixMilli(at), Price: price})
	}
	return points, rows.Err()
}

// AnalyticalSeries selects exact series and explicit observation sources. It
// returns the latest valid price per bucket without treating empty responses
// as zero. Legacy rows are only reported as present, never used here.
func (s *Store) AnalyticalSeries(ctx context.Context, series string, from, to time.Time, manual bool) ([]domain.PricePoint, domain.DataQuality, error) {
	defer metrics.Time(ctx, metrics.SQLiteQuery)()
	if !from.Before(to) || to.Sub(from) > 120*24*time.Hour {
		return nil, domain.DataQuality{}, fmt.Errorf("analysis range must be positive and at most 120 days")
	}
	const window = `series=?1 AND collected_at>=?2 AND collected_at<?3`
	rows, err := s.reader.QueryContext(ctx, `WITH bins AS (
		SELECT max(collected_at) last,count(*) valid FROM price_samples WHERE `+window+`
		AND price>0 AND (observation_source='scheduled' OR (?5 AND observation_source='manual')) GROUP BY collected_at/?4
	) SELECT bins.last,p.price,bins.valid,0 FROM bins JOIN price_samples p ON p.series=?1 AND p.collected_at=bins.last
	UNION ALL SELECT NULL,NULL,0,EXISTS(SELECT 1 FROM price_samples WHERE `+window+` AND observation_source='legacy')
	ORDER BY 1`, series, ceilMilli(from), ceilMilli(to), domain.PriceBucket.Milliseconds(), manual)
	if err != nil {
		return nil, domain.DataQuality{}, err
	}
	defer func() { _ = rows.Close() }()
	var points []domain.PricePoint
	var count int
	var legacy bool
	for rows.Next() {
		var at, price sql.NullInt64
		var n int
		var old bool
		if err := rows.Scan(&at, &price, &n, &old); err != nil {
			return nil, domain.DataQuality{}, err
		}
		legacy = legacy || old
		if at.Valid {
			points = append(points, domain.PricePoint{At: time.UnixMilli(at.Int64), Price: int(price.Int64)})
			count += n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, domain.DataQuality{}, err
	}
	quality := domain.AssessQuality(points, from, to, count)
	quality.Legacy, quality.Policy = legacy, "scheduled"
	if manual {
		quality.Policy += "+manual"
	}
	return points, quality, nil
}

// ReferenceQuote is the last actual response, including a nil price when that
// response had no qualifying listing. It never substitutes an older price.
type ReferenceQuote struct {
	Price  *int
	At     time.Time
	Source string
}

func (s *Store) ReferenceQuotes(ctx context.Context, keys []string, from, to time.Time) (map[string]ReferenceQuote, error) {
	defer metrics.Time(ctx, metrics.SQLiteQuery)()
	result := make(map[string]ReferenceQuote, len(keys))
	if len(keys) == 0 {
		return result, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	rows, err := s.reader.QueryContext(ctx, `SELECT p.series,p.price,p.collected_at,p.observation_source FROM (SELECT DISTINCT value AS series FROM json_each(?)) j
	JOIN price_samples p ON p.series=j.series AND p.collected_at=(SELECT collected_at FROM price_samples
	WHERE series=j.series AND collected_at>=? AND collected_at<=? ORDER BY collected_at DESC LIMIT 1)`, string(raw), ceilMilli(from), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var q ReferenceQuote
		var series string
		var at int64
		if err = rows.Scan(&series, &q.Price, &at, &q.Source); err != nil {
			return nil, err
		}
		q.At = time.UnixMilli(at)
		result[series] = q
	}
	return result, rows.Err()
}
