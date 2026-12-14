package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
)

func TestAnalyticalSeriesIsolatesAttributesEndpointsAndSources(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "series.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rank, alt := 0, 10
	r := domain.Rule{Slug: "item", Side: "sell", Source: "all", Platform: "pc", Crossplay: true, Status: "any", Rank: &rank, PerTrade: 2}
	raw := func(r domain.Rule, side, source string, offset time.Duration, p *int) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO price_samples VALUES(?,?,?,?,?,?)`, r.SeriesKey(side), start.Add(offset).UnixMilli(), p, 1, "test", source); err != nil {
			t.Fatal(err)
		}
	}
	a, b, c, wrong := 100, 92, 80, 1
	raw(r, "sell", "legacy", time.Minute, &wrong)
	raw(r, "sell", "realtime", 2*time.Minute, &wrong)
	raw(r, "sell", "reconciliation", 3*time.Minute, &wrong)
	raw(r, "sell", "scheduled", 4*time.Minute, &a)
	raw(r, "sell", "scheduled", 10*time.Minute, &b)
	raw(r, "sell", "manual", 15*time.Minute, &c)
	raw(r, "sell", "scheduled", 35*time.Minute, nil)
	raw(r, "sell", "scheduled", time.Hour, &a)
	raw(r, "buy", "scheduled", 12*time.Minute, &wrong)
	for _, variant := range []func(*domain.Rule){func(r *domain.Rule) { r.Rank = &alt }, func(r *domain.Rule) { r.PerTrade = 1 }, func(r *domain.Rule) { r.Charges = &alt }, func(r *domain.Rule) { r.AmberStars = &alt }, func(r *domain.Rule) { r.CyanStars = &alt }, func(r *domain.Rule) { r.Subtype = "other" }, func(r *domain.Rule) { r.Source = "top" }, func(r *domain.Rule) { r.MinQuantity = 5 }, func(r *domain.Rule) { r.Crossplay = false }, func(r *domain.Rule) { r.Platform = "xbox" }, func(r *domain.Rule) { r.Status = "ingame" }} {
		v := r
		variant(&v)
		raw(v, "sell", "scheduled", 20*time.Minute, &wrong)
	}
	// Existing collection entry point ignores cache hits and early confirmations.
	order := domain.Order{Side: "sell", Rank: &rank, PerTrade: 2, Quantity: 2, Platinum: 1}
	for _, snap := range []market.Snapshot{{At: start.Add(25 * time.Minute), Cached: true, Orders: []domain.Order{order}}, {At: start.Add(26 * time.Minute), Confirmation: market.Confirmation{Source: market.Realtime}, Orders: []domain.Order{order}}} {
		if err := s.RecordPriceSample(ctx, r, snap); err != nil {
			t.Fatal(err)
		}
	}
	points, q, err := s.AnalyticalSeries(ctx, r.SeriesKey("sell"), start, start.Add(time.Hour), false)
	if err != nil || len(points) != 1 || points[0].Price != 92 || q.Samples != 2 || q.Buckets != 1 || q.Coverage != .5 || !q.Legacy || q.Policy != "scheduled" {
		t.Fatal(points, q, err)
	}
	manual, q, err := s.AnalyticalSeries(ctx, r.SeriesKey("sell"), start, start.Add(time.Hour), true)
	if err != nil || len(manual) != 1 || manual[0].Price != 80 || q.Samples != 3 || q.Policy != "scheduled+manual" {
		t.Fatal(manual, q, err)
	}
	quotes, err := s.ReferenceQuotes(ctx, []string{r.SeriesKey("sell")}, start, start.Add(50*time.Minute))
	if err != nil || quotes[r.SeriesKey("sell")].Price != nil || !quotes[r.SeriesKey("sell")].At.Equal(start.Add(35*time.Minute)) {
		t.Fatal(quotes, err)
	}
	before, _, err := s.AnalyticalSeries(ctx, r.SeriesKey("sell"), start, start.Add(domain.PriceBucket), false)
	if err != nil || len(before) != 1 || before[0] != points[0] {
		t.Fatal(before, err)
	}
}

func TestLedgerFIFOTransactionsCorrectionsAndRecovery(t *testing.T) {
	ctx := t.Context()
	db := filepath.Join(t.TempDir(), "ledger.db")
	s, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)
	start := now.Add(-7 * 24 * time.Hour)
	owner := BotKey{Bot: "test", User: 8, Chat: 8}
	other := BotKey{Bot: "test", User: 9, Chat: 9}
	item := domain.PositionItem{ItemID: "set", Slug: "saryn_prime_set"}
	trade := func(id string, kind domain.TradeKind, quantity, value int64, day int) domain.Trade {
		return domain.Trade{ID: id, Item: item, Kind: kind, Quantity: quantity, Platinum: &value, At: start.AddDate(0, 0, day)}
	}
	add := func(key BotKey, tx domain.Trade) {
		t.Helper()
		if err := s.SaveTrade(ctx, key, TradeChange{Trade: tx}, now); err != nil {
			t.Fatal(err)
		}
	}
	read := func(key BotKey) domain.Ledger {
		t.Helper()
		trades, err := s.Trades(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		book, err := domain.RebuildLedger(trades, true)
		if err != nil {
			t.Fatal(err)
		}
		return book
	}
	for _, t := range []domain.Trade{trade("first", domain.TradeBuy, 2, 20, 0), trade("second", domain.TradeBuy, 1, 15, 1), trade("sale", domain.TradeSell, 2, 32, 2)} {
		add(owner, t)
	}
	position := read(owner).Positions[0]
	if position.Realized != 12 || position.Quantity != 1 || position.KnownCost != 15 {
		t.Fatal(position)
	}
	add(owner, trade("final", domain.TradeSell, 1, 18, 3))
	position = read(owner).Positions[0]
	if position.Realized != 15 || position.Quantity != 0 || position.KnownCost != 0 || position.Sold != 50 || position.Bought != 35 {
		t.Fatal(position)
	}
	if err = s.SaveTrade(ctx, other, TradeChange{Trade: trade("sale", domain.TradeSell, 1, 5, 3)}, now); !errors.Is(err, domain.ErrTradeStock) {
		t.Fatal(err)
	}
	add(other, trade("first", domain.TradeBuy, 2, 3, 0))
	if _, err = s.Trade(ctx, other, "sale"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	modified, err := s.Trade(ctx, owner, "first")
	if err != nil {
		t.Fatal(err)
	}
	modified.Platinum = new(int64(21))
	add(owner, modified)
	if pnl := read(owner).Positions[0].Realized; pnl != 14 {
		t.Fatal(pnl)
	}
	if err = s.SaveTrade(ctx, owner, TradeChange{Trade: modified}, now); !errors.Is(err, domain.ErrTradeChanged) {
		t.Fatal(err)
	}
	modified, err = s.Trade(ctx, owner, "first")
	if err != nil {
		t.Fatal(err)
	}
	modified.Voided = true
	if err = s.SaveTrade(ctx, owner, TradeChange{Trade: modified}, now); !errors.Is(err, domain.ErrTradeStock) {
		t.Fatal(err)
	}
	var audit int
	if err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM trade_corrections`).Scan(&audit); err != nil || audit != 1 {
		t.Fatal(audit, err)
	}
	oldBuy := trade("earlier", domain.TradeOpening, 1, 7, 0)
	oldBuy.At = start.Add(-time.Hour)
	add(owner, oldBuy)
	if p := read(owner).Positions[0]; p.Quantity != 1 || p.KnownCost != 15 || p.Realized != 22 {
		t.Fatal(p)
	}
	last, err := s.Trade(ctx, owner, "final")
	if err != nil {
		t.Fatal(err)
	}
	last.Voided = true
	add(owner, last)
	if p := read(owner).Positions[0]; p.Quantity != 2 || p.Realized != 15 {
		t.Fatal(p)
	}
	if err = s.Prune(ctx, now.AddDate(0, 0, 1), now); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if p := read(owner).Positions[0]; p.Realized != 15 || p.Quantity != 2 {
		t.Fatal(p)
	}
	if p := read(other).Positions[0]; p.Realized != 0 || p.KnownCost != 3 {
		t.Fatal(p)
	}
}

func TestTradeCompletionConflictAndConcurrentDraft(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "atomic.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().Truncate(time.Millisecond)
	key := BotKey{Bot: "bot", User: 42, Chat: 42}
	r := domain.Rule{ID: "sell", Slug: "item", Mode: domain.Threshold, Side: "buy", Target: 20, Source: "all", Enabled: true}
	if err = s.BootstrapRules(ctx, []domain.Rule{r}, "dest", now); err != nil {
		t.Fatal(err)
	}
	r, err = s.Rule(ctx, r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	item := domain.PositionItem{Slug: r.Slug, ItemID: "stable"}
	tx := domain.Trade{ID: "sale", RuleID: r.ID, Item: item, Kind: domain.TradeSell, Quantity: 1, Platinum: new(int64(20)), At: now}
	change := TradeChange{Trade: tx, Complete: &RuleChange{Rule: r, Complete: true}}
	if err = s.SaveTrade(ctx, key, change, now); !errors.Is(err, domain.ErrTradeStock) {
		t.Fatal(err)
	}
	stock := domain.Trade{ID: "opening", Item: item, Kind: domain.TradeOpening, Quantity: 1, At: now.Add(-time.Hour)}
	if err = s.SaveTrade(ctx, key, TradeChange{Trade: stock}, now); err != nil {
		t.Fatal(err)
	}
	wrong := change
	wrong.Complete = &RuleChange{Rule: r, Complete: true}
	wrong.Complete.Rule.Revision++
	if err = s.SaveTrade(ctx, key, wrong, now); !errors.Is(err, ErrRuleChanged) {
		t.Fatal(err)
	}
	if _, err = s.Trade(ctx, key, "sale"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if err := s.SaveTrade(ctx, key, change, now); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	all, err := s.Trades(ctx, key)
	if err != nil || len(all) != 2 {
		t.Fatal(all, err)
	}
	book, err := domain.RebuildLedger(all, true)
	if err != nil || book.Sales[0].PnL != nil || book.Sales[0].UnknownQuantity != 1 {
		t.Fatal(book, err)
	}
	r, err = s.Rule(ctx, r.ID, false)
	if err != nil || r.Lifecycle() != "completed" || r.TradePrice != nil {
		t.Fatal(r, err)
	}
}

func TestDigestPersistencePriorityAndUncertainDelivery(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "digest.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().Truncate(time.Millisecond)
	key := BotKey{Bot: "bot", User: 42, Chat: 42}
	p, err := s.DigestPreference(ctx, key)
	if err != nil || p.Enabled {
		t.Fatal(p, err)
	}
	insert := func(period string) {
		t.Helper()
		if err := s.QueueDigest(ctx, key, p, period, "digest", now); err != nil {
			t.Fatal(err)
		}
	}
	insert("daily/1")
	if n, err := s.ClaimDigest(ctx, key.Bot, "dest", now); err != nil || n.ID != 0 {
		t.Fatal(n, err)
	}
	p.Enabled = true
	if _, err = s.CommitUpdate(ctx, key.Bot, 1, BotAction{Key: key, Digest: &p}, now); err != nil {
		t.Fatal(err)
	}
	p, err = s.DigestPreference(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	insert("daily/1")
	insert("daily/1")
	if err = s.QueueMarketAlert(ctx, "dest", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ClaimDigest(ctx, key.Bot, "dest", now); err != nil || n.ID != 0 {
		t.Fatal(n, err)
	}
	health, _, err := s.Claim(ctx, "dest", now)
	if err != nil || health.ID == 0 {
		t.Fatal(health, err)
	}
	if err = s.Complete(ctx, health, "dest", "sent", 7, "", time.Time{}, time.Time{}, now); err != nil {
		t.Fatal(err)
	}
	n, err := s.ClaimDigest(ctx, key.Bot, "dest", now)
	if err != nil || !n.Digest || n.Recipient != key.User || n.Attempts != 1 {
		t.Fatal(n, err)
	}
	if err = s.Complete(ctx, n, "dest", "queued", 0, "network", now.Add(time.Minute), now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if early, err := s.ClaimDigest(ctx, key.Bot, "dest", now); err != nil || early.ID != 0 {
		t.Fatal(early, err)
	}
	n, err = s.ClaimDigest(ctx, key.Bot, "dest", now.Add(time.Minute))
	if err != nil || n.Attempts != 2 {
		t.Fatal(n, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecoverDigests(ctx, key.Bot, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	insert("daily/1")
	if after, err := s.ClaimDigest(ctx, key.Bot, "dest", now.Add(time.Hour)); err != nil || after.ID != 0 {
		t.Fatal(after, err)
	}
	var state string
	if err = s.db.QueryRowContext(ctx, `SELECT state FROM digest_deliveries WHERE id=?`, n.ID).Scan(&state); err != nil || state != "uncertain" {
		t.Fatal(state, err)
	}
}

func TestLegacyHoldingsDigestWaitsForNewPool(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "digest.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().Truncate(time.Millisecond)
	key := BotKey{Bot: "bot", User: 42, Chat: 42}
	p := DigestPreference{Enabled: true, Pool: "holdings", Zone: "UTC", Cadence: "daily"}
	setPool := func(update int64) {
		t.Helper()
		if _, err := s.CommitUpdate(ctx, key.Bot, update, BotAction{Key: key, Digest: &p}, now); err != nil {
			t.Fatal(err)
		}
		var err error
		p, err = s.DigestPreference(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
	}
	setPool(1)
	if err := s.QueueDigest(ctx, key, p, "daily/1", "old holdings", now); err != nil {
		t.Fatal(err)
	}
	if scheduled, err := s.EnabledDigests(ctx, key.Bot); err != nil || len(scheduled) != 0 {
		t.Fatal(scheduled, err)
	}
	if delivery, err := s.ClaimDigest(ctx, key.Bot, "dest", now); err != nil || delivery.ID != 0 {
		t.Fatal(delivery, err)
	}
	p.Pool = "favorite"
	setPool(2)
	if scheduled, err := s.EnabledDigests(ctx, key.Bot); err != nil || len(scheduled) != 1 || scheduled[0].Pool != "favorite" {
		t.Fatal(scheduled, err)
	}
	if err := s.QueueDigest(ctx, key, p, "daily/1", "favorites", now); err != nil {
		t.Fatal(err)
	}
	if delivery, err := s.ClaimDigest(ctx, key.Bot, "dest", now); err != nil || delivery.Text != "favorites" {
		t.Fatal(delivery, err)
	}
}

func BenchmarkLedgerReadAndRebuild(b *testing.B) {
	for _, count := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("%d-trades", count), func(b *testing.B) {
			s, err := Open(b.Context(), filepath.Join(b.TempDir(), "bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = s.Close() })
			ctx := b.Context()
			now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
			key := BotKey{Bot: "test", User: 1}
			items := min(count/2, 100)
			if err = s.transaction(ctx, func(tx *sql.Tx) error {
				for n := range count {
					id := n % items
					slug := fmt.Sprintf("item_%03d", id)
					kind := "buy"
					if n/items%2 == 1 {
						kind = "sell"
					}
					item := fmt.Sprintf(`{"ItemID":"%s","Slug":"%s"}`, slug, slug)
					if _, err := tx.ExecContext(ctx, `INSERT INTO trades(id,bot,user_id,position_key,item,kind,quantity,platinum,traded_at,recorded_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, fmt.Sprint(n), key.Bot, key.User, slug, item, kind, 1, 10, now.UnixMilli()+int64(n), now.UnixMilli()); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				trades, err := s.Trades(ctx, key)
				if err != nil {
					b.Fatal(err)
				}
				if _, err = domain.RebuildLedger(trades, true); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkLedgerHistoricalChanges(b *testing.B) {
	for _, count := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("%d-trades", count), func(b *testing.B) {
			ctx := b.Context()
			s, err := Open(ctx, filepath.Join(b.TempDir(), "changes.db"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = s.Close() })
			key := BotKey{Bot: "bench", User: 1}
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			now := start.Add(time.Hour)
			target := domain.PositionItem{ItemID: "item-0", Slug: "item_0"}
			kinds := []domain.TradeKind{domain.TradeBuy, domain.TradeBuy, domain.TradeSell, domain.TradeSell}
			quantities := []int{3, 2, 4, 1}
			values := []int{30, 24, 68, 19}
			if err := s.transaction(ctx, func(tx *sql.Tx) error {
				for n := range count {
					id := n / 4 % min(100, count/4)
					item := domain.PositionItem{ItemID: fmt.Sprintf("item-%d", id), Slug: fmt.Sprintf("item_%d", id)}
					raw, err := json.Marshal(item)
					if err != nil {
						return err
					}
					part := n % 4
					if _, err := tx.ExecContext(ctx, `INSERT INTO trades(id,bot,user_id,position_key,item,kind,quantity,platinum,traded_at,recorded_at)
						VALUES(?,?,?,?,?,?,?,?,?,?)`, fmt.Sprint(n), key.Bot, key.User, item.Key(), string(raw), kinds[part],
						quantities[part], values[part], start.UnixMilli()+int64(n), now.UnixMilli()); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				b.Fatal(err)
			}
			backfill := domain.Trade{ID: "backfill", Item: target, Kind: domain.TradeBuy, Quantity: 1, Platinum: new(int64(7)), At: start.Add(-time.Second)}
			correction, err := s.Trade(ctx, key, "0")
			if err != nil {
				b.Fatal(err)
			}
			correction.Platinum = new(int64(33))
			for _, workload := range []struct {
				name  string
				trade domain.Trade
			}{{"backfill", backfill}, {"correction", correction}} {
				b.Run(workload.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						if err := s.SaveTrade(ctx, key, TradeChange{Trade: workload.trade}, now); err != nil {
							b.Fatal(err)
						}
						b.StopTimer()
						// Restore the fixture and audit table outside the timed durable write.
						saved, err := s.Trade(ctx, key, workload.trade.ID)
						if err != nil || saved.Revision != workload.trade.Revision+1 {
							b.Fatalf("revision=%d: %v", saved.Revision, err)
						}
						err = s.transaction(ctx, func(tx *sql.Tx) error {
							if workload.trade.Revision == 0 {
								_, err := tx.ExecContext(ctx, `DELETE FROM trades WHERE id=? AND bot=? AND user_id=?`, workload.trade.ID, key.Bot, key.User)
								return err
							}
							if _, err := tx.ExecContext(ctx, `DELETE FROM trade_corrections WHERE trade_seq=(SELECT seq FROM trades WHERE id=? AND bot=? AND user_id=?)`,
								workload.trade.ID, key.Bot, key.User); err != nil {
								return err
							}
							_, err := tx.ExecContext(ctx, `UPDATE trades SET platinum=?, revision=1 WHERE id=? AND bot=? AND user_id=?`,
								values[0], workload.trade.ID, key.Bot, key.User)
							return err
						})
						if err != nil {
							b.Fatal(err)
						}
						b.StartTimer()
					}
				})
			}
		})
	}
}

func TestDigestScheduleRevisionReplacesOnlyUnattemptedDelivery(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "revision.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	key := BotKey{Bot: "bot", User: 42, Chat: 42}
	now := time.Now().UTC().Truncate(time.Millisecond)
	p, err := s.DigestPreference(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	update := func(id int64) {
		t.Helper()
		if _, err := s.CommitUpdate(ctx, key.Bot, id, BotAction{Key: key, Digest: &p}, now); err != nil {
			t.Fatal(err)
		}
		p, err = s.DigestPreference(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
	}
	const period = "daily/2026-12-09"
	p.Enabled = true
	update(1)
	stale := p
	if err = s.QueueDigest(ctx, key, p, period, "first", now); err != nil {
		t.Fatal(err)
	}
	p.Pool = "active"
	update(2)
	if p.Revision != stale.Revision+1 {
		t.Fatal(p, stale)
	}
	if has, err := s.DigestExists(ctx, key, period); err != nil || has {
		t.Fatal(has, err)
	}
	if err = s.QueueDigest(ctx, key, stale, period, "stale", now); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ClaimDigest(ctx, key.Bot, "dest", now); err != nil || n.ID != 0 {
		t.Fatal(n, err)
	}
	if err = s.QueueDigest(ctx, key, p, period, "replacement", now); err != nil {
		t.Fatal(err)
	}
	n, err := s.ClaimDigest(ctx, key.Bot, "dest", now)
	if err != nil || n.Text != "replacement" || n.Attempts != 1 {
		t.Fatal(n, err)
	}
	p.Zone = "Asia/Taipei"
	update(3)
	if valid, err := s.CurrentNotification(ctx, n); err != nil || valid {
		t.Fatal(valid, err)
	}
	if err = s.Complete(ctx, n, "dest", "queued", 0, "network", now, time.Time{}, now); err != nil {
		t.Fatal(err)
	}
	if has, err := s.DigestExists(ctx, key, period); err != nil || !has {
		t.Fatal(has, err)
	}
	if err = s.QueueDigest(ctx, key, p, period, "would duplicate", now); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ClaimDigest(ctx, key.Bot, "dest", now); err != nil || n.ID != 0 {
		t.Fatal(n, err)
	}
}

func TestLastDigestDeliveryFiltersSupersededAndQueued(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "last-digest.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	key := BotKey{Bot: "bot", User: 42, Chat: 42}
	now := time.Date(2026, 12, 10, 19, 0, 0, 0, time.UTC)
	if d, ok, err := s.LastDigestDelivery(ctx, key, false); err != nil || ok {
		t.Fatalf("empty = (%+v, %v, %v)", d, ok, err)
	}
	p := DigestPreference{Cadence: "daily", Zone: "UTC", Minute: 19 * 60, Pool: "favorite", Enabled: true}
	if _, err := s.CommitUpdate(ctx, key.Bot, 1, BotAction{Key: key, Digest: &p}, now); err != nil {
		t.Fatal(err)
	}
	p, err = s.DigestPreference(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	// Period 1: sent.
	if err := s.QueueDigest(ctx, key, p, "daily/2026-12-10", "day1", now); err != nil {
		t.Fatal(err)
	}
	n, err := s.ClaimDigest(ctx, key.Bot, "dest", now)
	if err != nil || n.ID == 0 {
		t.Fatal(n, err)
	}
	sentAt := now.Add(time.Minute)
	if err := s.Complete(ctx, n, "dest", "sent", 101, "", time.Time{}, time.Time{}, sentAt); err != nil {
		t.Fatal(err)
	}
	// Period 2: queued.
	day2 := now.Add(24 * time.Hour)
	if err := s.QueueDigest(ctx, key, p, "daily/2026-12-11", "day2", day2); err != nil {
		t.Fatal(err)
	}
	if d, ok, err := s.LastDigestDelivery(ctx, key, false); err != nil || !ok || d.State != "queued" || d.Period != "daily/2026-12-11" {
		t.Fatalf("queued = (%+v, %v, %v)", d, ok, err)
	}
	// When excluding queued (during reschedule), fall back to the previous sent delivery.
	if d, ok, err := s.LastDigestDelivery(ctx, key, true); err != nil || !ok || d.State != "sent" || d.Period != "daily/2026-12-10" {
		t.Fatalf("excludeQueued = (%+v, %v, %v)", d, ok, err)
	}
	// Changing schedule cancels queued period 2; LastDigestDelivery ignores the superseded cancellation.
	p.Minute = 20 * 60
	if _, err := s.CommitUpdate(ctx, key.Bot, 2, BotAction{Key: key, Digest: &p}, day2.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d, ok, err := s.LastDigestDelivery(ctx, key, false); err != nil || !ok || d.State != "sent" || d.Period != "daily/2026-12-10" {
		t.Fatalf("after schedule change = (%+v, %v, %v)", d, ok, err)
	}
	// Period 3: expires while queued; expired cancellation IS reported.
	p, err = s.DigestPreference(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	day3 := day2.Add(24 * time.Hour)
	if err := s.QueueDigest(ctx, key, p, "daily/2026-12-12", "day3", day3); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ClaimDigest(ctx, key.Bot, "dest", day3.Add(3*time.Hour)); err != nil || n.ID != 0 {
		t.Fatal(n, err)
	}
	if d, ok, err := s.LastDigestDelivery(ctx, key, false); err != nil || !ok || d.State != "cancelled" || d.Error != "expired" || d.Period != "daily/2026-12-12" {
		t.Fatalf("expired = (%+v, %v, %v)", d, ok, err)
	}
}

func TestTradePageAndPositionRespectUserTimeAndCorrections(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := BotKey{Bot: "bot", User: 42}
	a, b := domain.PositionItem{ItemID: "a", Slug: "a"}, domain.PositionItem{ItemID: "b", Slug: "b"}
	for n := range 9 {
		item := a
		if n%2 == 0 {
			item = b
		}
		owner := key
		if n == 8 {
			owner.User++
		}
		draft := domain.Trade{ID: fmt.Sprintf("trade-%d", n), Item: item, Kind: domain.TradeOpening, Quantity: 1, At: now.Add(time.Duration(n/3-3) * time.Hour)}
		if err := s.SaveTrade(ctx, owner, TradeChange{Trade: draft}, now); err != nil {
			t.Fatal(err)
		}
	}
	trades, count, page, err := s.TradePage(ctx, key, now.Add(-2*time.Hour), "", 0, 3)
	if err != nil || count != 5 || page != 0 || len(trades) != 3 || trades[0].ID != "trade-7" || trades[2].ID != "trade-5" {
		t.Fatalf("page: %d/%d %#v %v", page, count, trades, err)
	}
	correction, err := s.Trade(ctx, key, "trade-7")
	if err != nil {
		t.Fatal(err)
	}
	correction.At, correction.Item = now.Add(-4*time.Hour), b
	if err := s.SaveTrade(ctx, key, TradeChange{Trade: correction}, now); err != nil {
		t.Fatal(err)
	}
	trades, count, page, err = s.TradePage(ctx, key, time.Time{}, b.Key(), 400, 3)
	if err != nil || count != 5 || page != 1 || len(trades) != 2 || trades[0].ID != "trade-0" || trades[1].ID != "trade-7" {
		t.Fatalf("corrected page: %d/%d %#v %v", page, count, trades, err)
	}
	all, err := s.Trades(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	want, err := domain.RebuildLedger(all, false)
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := s.PositionTrades(ctx, key, b.Key())
	if err != nil {
		t.Fatal(err)
	}
	got, err := domain.RebuildLedger(scoped, false)
	if err != nil || len(got.Positions) != 1 || !reflect.DeepEqual(got.Positions[0], want.Positions[0]) {
		t.Fatalf("scoped ledger=%+v, full=%+v, %v", got, want, err)
	}
	// size <= 0 must not panic or return unbounded rows.
	for _, badSize := range []int{0, -5} {
		if rows, cnt, pg, err := s.TradePage(ctx, key, time.Time{}, "", 0, badSize); err != nil || rows != nil || cnt != 0 || pg != 0 {
			t.Fatalf("TradePage(size=%d) = %v %d %d %v", badSize, rows, cnt, pg, err)
		}
	}
	// SaveTrade forwards Complete.TradePrice to the completed rule.
	rule := domain.Rule{ID: "sell-rule", Slug: "a", Mode: domain.Threshold, Side: "buy", Target: 10, Source: "all", Platform: "pc", Language: "en", Status: "any", MinQuantity: 1, Enabled: true, Interval: time.Minute, Revision: 1}
	if err := s.BootstrapRules(ctx, []domain.Rule{rule}, "", now); err != nil {
		t.Fatal(err)
	}
	tradePrice := 25
	sale := domain.Trade{ID: "sale-price", RuleID: rule.ID, Item: a, Kind: domain.TradeSell, Quantity: 1, Platinum: new(int64(25)), At: now}
	if err := s.SaveTrade(ctx, key, TradeChange{Trade: sale, Complete: &RuleChange{Rule: rule, Complete: true, TradePrice: &tradePrice}}, now); err != nil {
		t.Fatal(err)
	}
	completed, err := s.Rule(ctx, rule.ID, false)
	if err != nil || completed.TradePrice == nil || *completed.TradePrice != 25 {
		t.Fatalf("SaveTrade dropped Complete.TradePrice: %+v %v", completed, err)
	}
	// Extreme timestamps outside int64 UnixNano range must clamp without wrap-around.
	if _, _, err := s.Alerts(ctx, "all", time.Time{}, 0, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PriceAlertCount(ctx, time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
}
