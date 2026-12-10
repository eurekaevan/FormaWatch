package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"time"

	"formawatch/internal/domain"
)

type WatchSummary struct {
	Rule                  domain.Rule
	Name                  string
	Price                 *int
	Sample, Warning, Task time.Time
	Outcome               string
	Low                   LowState
}

func (s *Store) WatchDashboard(ctx context.Context, filter, sort, id string, offset, limit int) ([]WatchSummary, int, error) {
	// Look up the latest comparable snapshot using the per-rule time index.
	// Configuration changes that affect only scheduling do not invalidate it.
	const snapshot = `SELECT s.id FROM listing_snapshots s WHERE s.rule_id=r.id AND
	  json_extract(s.rule_config,'$.Slug','$.Platform','$.Crossplay','$.Rank','$.Charges','$.AmberStars','$.CyanStars','$.Status','$.MinQuantity','$.Side','$.Source')
	  =json_extract(r.config,'$.Slug','$.Platform','$.Crossplay','$.Rank','$.Charges','$.AmberStars','$.CyanStars','$.Status','$.MinQuantity','$.Side','$.Source')
	  AND COALESCE(json_extract(s.rule_config,'$.Subtype'),'')=COALESCE(json_extract(r.config,'$.Subtype'),'')
	  AND COALESCE(json_extract(s.rule_config,'$.Mode'),'threshold')=COALESCE(json_extract(r.config,'$.Mode'),'threshold')
	  ORDER BY s.collected_at DESC,s.id DESC LIMIT 1`
	const condition = `r.removed=0 AND (?='' OR r.id=?) AND CASE ?
	  WHEN 'active' THEN r.active=1
	  WHEN 'paused' THEN r.active=0 AND r.completed_at IS NULL
	  WHEN 'completed' THEN r.completed_at IS NOT NULL
	  WHEN 'new_low' THEN json_extract(r.config,'$.Mode')='new_low'
	  WHEN 'intelligent' THEN json_extract(r.config,'$.Mode') IN ('rolling_low','smart_low','new_high')
	  WHEN 'threshold' THEN COALESCE(json_extract(r.config,'$.Mode'),'threshold')='threshold'
	  ELSE 1 END`
	limit, offset = max(0, limit), max(0, offset)
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var total int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM rules r WHERE "+condition, id, id, filter).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `WITH dashboard AS (
	  SELECT r.id,r.config,r.revision,r.active,r.removed,r.completed_at,r.created_at,r.trade_price,c.item,
	    COALESCE(l.initial_price,0) initial,COALESCE(l.current_price,0) current_price,COALESCE(l.lowest_price,0) lowest,
	    COALESCE(l.break_count,0) breaks,l.broken_at,l.checked_at,
	    CASE WHEN json_extract(r.config,'$.Mode') IN ('rolling_low','smart_low','new_high') THEN i.current_price
	      WHEN json_extract(r.config,'$.Mode')='new_low' AND l.checked_at IS NOT NULL AND (s.collected_at IS NULL OR l.checked_at/1000000>=s.collected_at) THEN l.current_price
	      ELSE CASE WHEN json_extract(r.config,'$.Side')='buy' THEN json_extract(s.quote_json,'$.buy.max') ELSE json_extract(s.quote_json,'$.sell.min') END END price,
	    CASE WHEN json_extract(r.config,'$.Mode') IN ('rolling_low','smart_low','new_high') THEN CASE WHEN i.current_price IS NOT NULL AND i.valid_at>0 THEN i.valid_at ELSE i.collected_at END
	      WHEN json_extract(r.config,'$.Mode')='new_low' AND l.checked_at IS NOT NULL AND (s.collected_at IS NULL OR l.checked_at/1000000>=s.collected_at) THEN l.checked_at/1000000
	      ELSE s.collected_at END AS sample,
	    COALESCE(t.finished_at,t.started_at) task,COALESCE(t.outcome,'') outcome,
	    NULLIF(max(COALESCE(l.broken_at/1000000,0),
	      COALESCE((SELECT n.created_at FROM notifications n WHERE n.rule_id=r.id ORDER BY n.created_at DESC,n.id DESC LIMIT 1),0),
	      COALESCE((SELECT e.collected_at/1000000 FROM low_price_events e WHERE e.rule_id=r.id ORDER BY e.id DESC LIMIT 1),0),
	      COALESCE((SELECT e.collected_at FROM price_events e WHERE e.rule_id=r.id ORDER BY e.collected_at DESC LIMIT 1),0)),0) warning
	  FROM rules r LEFT JOIN catalog_items c ON c.slug=json_extract(r.config,'$.Slug')
	  LEFT JOIN low_watch_state l ON l.rule_id=r.id LEFT JOIN strategy_state i ON i.rule_id=r.id LEFT JOIN task_state t ON t.rule_id=r.id
	  LEFT JOIN listing_snapshots s ON s.id=(`+snapshot+`) WHERE `+condition+`)
	  SELECT config,revision,active,completed_at,created_at,trade_price,removed,item,initial,current_price,lowest,breaks,broken_at,checked_at,price,sample,task,outcome,warning
	  FROM dashboard ORDER BY
	  CASE ? WHEN 'created' THEN created_at WHEN 'state' THEN CASE WHEN active THEN 3 WHEN completed_at IS NULL THEN 2 ELSE 1 END END DESC NULLS LAST,
	  CASE WHEN ?='price' THEN price END ASC NULLS LAST,
	  CASE WHEN ?='drop' AND initial>0 THEN (initial-lowest)*1.0/initial END DESC NULLS LAST,
	  warning DESC NULLS LAST,created_at DESC NULLS LAST,id LIMIT ? OFFSET ?`, id, id, filter, sort, sort, sort, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var list []WatchSummary
	for rows.Next() {
		var w WatchSummary
		var config []byte
		var completed, created, broken, checked, sample, task, warning sql.NullInt64
		var revision int64
		var active, removed bool
		var trade *int
		var name sql.NullString
		if err := rows.Scan(&config, &revision, &active, &completed, &created, &trade, &removed, &name, &w.Low.Initial,
			&w.Low.Current, &w.Low.Lowest, &w.Low.Breaks, &broken, &checked, &w.Price, &sample, &task, &w.Outcome, &warning); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal(config, &w.Rule); err != nil {
			return nil, 0, err
		}
		w.Rule.Revision, w.Rule.Enabled, w.Rule.Removed, w.Rule.TradePrice = revision, active, removed, trade
		w.Rule.CompletedAt, w.Rule.CreatedAt = nullableTime(completed), nullableTime(created)
		w.Sample, w.Task, w.Warning = nullableTime(sample), nullableTime(task), nullableTime(warning)
		if broken.Valid {
			w.Low.Broken = time.Unix(0, broken.Int64)
		}
		if checked.Valid {
			w.Low.Checked = time.Unix(0, checked.Int64)
		}
		w.Name = name.String
		list = append(list, w)
	}
	return list, total, rows.Err()
}

type Alert struct {
	ID                              int64
	Kind, RuleID, Slug, Text, State string
	Price                           *int
	At                              time.Time
	Attempts                        int
}

func (s *Store) Alerts(ctx context.Context, filter string, since time.Time, offset, limit int) ([]Alert, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	offset = max(0, offset)
	rows, err := s.reader.QueryContext(ctx, `SELECT * FROM (
	  SELECT e.id,'new_low' kind,e.rule_id,e.slug,COALESCE(n.text,''),COALESCE(n.state,'none'),e.new_low,e.collected_at/1000000 AS at,COALESCE(n.attempts,0)
	  FROM low_price_events e LEFT JOIN notifications n ON n.low_event_id=e.id
	  WHERE e.collected_at>=? AND ? IN ('all','new_low')
	  UNION ALL
	  SELECT n.id,'threshold',n.rule_id,COALESCE(n.item_slug,json_extract(r.config,'$.Slug'),''),n.text,n.state,n.price,n.created_at,n.attempts
	  FROM notifications n JOIN rules r ON r.id=n.rule_id
	  WHERE n.low_event_id IS NULL AND n.price_event_id IS NULL AND n.created_at>=? AND ? IN ('all','threshold')
	  UNION ALL
	  SELECT e.id,e.strategy,e.rule_id,e.slug,COALESCE(n.text,e.summary),e.delivery_status,e.price,e.collected_at,COALESCE(n.attempts,0)
	  FROM price_events e LEFT JOIN notifications n ON n.price_event_id=e.id
	  WHERE e.collected_at>=? AND ? IN ('all','intelligent')
	) ORDER BY at DESC,kind,id DESC LIMIT ? OFFSET ?`, clampedNano(since), filter, since.UnixMilli(), filter, since.UnixMilli(), filter, limit+1, offset)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var result []Alert
	for rows.Next() {
		var a Alert
		var at int64
		if err := rows.Scan(&a.ID, &a.Kind, &a.RuleID, &a.Slug, &a.Text, &a.State, &a.Price, &at, &a.Attempts); err != nil {
			return nil, false, err
		}
		a.At = time.UnixMilli(at)
		result = append(result, a)
	}
	return result[:min(limit, len(result))], len(result) > limit, rows.Err()
}

func (s *Store) PriceAlertCount(ctx context.Context, since time.Time) (int, error) {
	var count int
	err := s.reader.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM low_price_events WHERE collected_at>=?)+
	 (SELECT count(*) FROM notifications WHERE rule_id IS NOT NULL AND low_event_id IS NULL AND price_event_id IS NULL AND created_at>=?)+
	 (SELECT count(*) FROM price_events WHERE collected_at>=?)`, clampedNano(since), since.UnixMilli(), since.UnixMilli()).Scan(&count)
	return count, err
}

var (
	minUnixNanoTime = time.Unix(0, math.MinInt64)
	maxUnixNanoTime = time.Unix(0, math.MaxInt64)
)

func clampedNano(t time.Time) int64 {
	if t.Before(minUnixNanoTime) {
		return math.MinInt64
	}
	if t.After(maxUnixNanoTime) {
		return math.MaxInt64
	}
	return t.UnixNano()
}
