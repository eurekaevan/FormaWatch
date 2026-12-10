package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/storage"
)

type RealtimeStats struct {
	Matched, Duplicate, Coalesced, Expired, Dropped, Confirmed, Requests, Failed uint64
	Queued, DeliveryResults                                                      uint64
	QueueDepth                                                                   int
	ScheduleDelay, ConfirmDelay, OutboxDelay, DeliveryDelay                      time.Duration
}

type watchProfile struct {
	rule     domain.Rule
	item     string
	baseline int
}

type watchKey struct{ item, side string }

type seenEvent struct {
	id [32]byte
	at time.Time
}

type pendingRefresh struct {
	market.Confirmation
	rules        map[string]int64
	due, expires time.Time
	priority     int
}

type Opportunity struct {
	Price    int
	Expires  time.Time
	revision int64
}

// Realtime owns the bounded candidate queue and the index derived from SQLite.
// The WebSocket reader never accesses SQLite or performs HTTP requests.
type Realtime struct {
	Socket   *ws.Client
	store    *storage.Store
	settings config.Realtime
	log      *slog.Logger
	pause    func() time.Duration
	wake     chan struct{}

	profileMu     sync.Mutex
	mu            sync.Mutex
	enabled       bool
	index         map[watchKey][]watchProfile
	profiles      map[string]watchProfile
	pending       map[domain.Query]*pendingRefresh
	last          map[domain.Query]time.Time
	seen          map[[32]byte]time.Time
	ring          []seenEvent
	cursor        int
	budget        *rate.Limiter
	generation    uint64
	opportunities map[string]Opportunity
	stats         RealtimeStats
}

func NewRealtime(socket *ws.Client, store *storage.Store, settings config.Realtime, marketRequests float64, pause func() time.Duration, log *slog.Logger) *Realtime {
	return &Realtime{Socket: socket, store: store, settings: settings, log: log, pause: pause,
		wake: make(chan struct{}, 1), pending: make(map[domain.Query]*pendingRefresh), last: make(map[domain.Query]time.Time),
		seen: make(map[[32]byte]time.Time), ring: make([]seenEvent, max(256, 16*settings.QueueCapacity)),
		budget:        rate.NewLimiter(rate.Limit(min(settings.RequestsPerSecond, marketRequests/4)), 1),
		opportunities: make(map[string]Opportunity),
	}
}

func (rt *Realtime) Run(ctx context.Context) {
	rt.Socket.Run(ctx, func(event ws.Event) {
		defer metrics.Time(ctx, metrics.EventMatch)()
		rt.ingest(event)
	}, rt.pause)
}

func (rt *Realtime) Stats() RealtimeStats {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	stats := rt.stats
	stats.QueueDepth = len(rt.pending)
	return stats
}

func (rt *Realtime) Preview(r domain.Rule) (Opportunity, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	o, ok := rt.opportunities[r.ID]
	return o, ok && o.revision == r.Revision && time.Now().Before(o.Expires)
}

func (rt *Realtime) RuleStatus(r domain.Rule) string {
	if rt == nil || r.ExecutionMode() != "hybrid" || !r.SupportsRealtime() || !r.Enabled {
		return "仅周期监控"
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if !rt.enabled {
		return "仅周期监控"
	}
	p := rt.profiles[r.ID]
	if p.item == "" || r.WatchMode() != domain.Threshold && p.baseline == 0 {
		return "等待商品资料或有效价格基准"
	}
	if rt.Socket.Available(subscription(r)) && rt.pause() == 0 {
		return "实时加速正常"
	}
	switch rt.Socket.Status().State {
	case ws.Connecting, ws.Subscribing:
		return "正在建立订阅"
	case ws.Reconnecting:
		return "实时连接重试中"
	default:
		return "已降级至 REST"
	}
}

func subscription(r domain.Rule) ws.Subscription {
	return ws.Subscription{Platform: r.Platform, Crossplay: r.Crossplay && r.Platform != "switch"}
}

func (rt *Realtime) reload(ctx context.Context, rules []domain.Rule) error {
	if rt == nil {
		return nil
	}
	rt.profileMu.Lock()
	enabled, err := rt.store.RealtimeEnabled(ctx)
	if err != nil {
		rt.profileMu.Unlock()
		return err
	}
	profiles := make(map[string]watchProfile)
	var scopes []ws.Subscription
	if enabled {
		for _, rule := range rules {
			if !rule.Enabled || rule.ExecutionMode() != "hybrid" || !rule.SupportsRealtime() {
				continue
			}
			item, baseline, err := rt.store.RealtimeProfile(ctx, rule)
			if err != nil {
				rt.profileMu.Unlock()
				return err
			}
			profiles[rule.ID] = watchProfile{rule, item, baseline}
			scopes = append(scopes, subscription(rule))
		}
	}
	rt.mu.Lock()
	rt.enabled, rt.profiles = enabled, profiles
	rt.reindex()
	for query, batch := range rt.pending {
		priority := 0
		for id, revision := range batch.rules {
			if p, ok := profiles[id]; !ok || p.rule.Revision != revision {
				delete(batch.rules, id)
			} else {
				priority = max(priority, p.rule.Priority)
			}
		}
		if len(batch.rules) == 0 {
			delete(rt.pending, query)
		} else {
			batch.priority = priority
		}
	}
	for id, preview := range rt.opportunities {
		if p, ok := profiles[id]; !ok || p.rule.Revision != preview.revision {
			delete(rt.opportunities, id)
		}
	}
	for query := range rt.last {
		if !slices.ContainsFunc(rules, func(r domain.Rule) bool { return r.Enabled && r.Query() == query && r.ExecutionMode() == "hybrid" }) {
			delete(rt.last, query)
		}
	}
	rt.mu.Unlock()
	rt.profileMu.Unlock()
	rt.Socket.SetSubscriptions(scopes)
	return nil
}

func (rt *Realtime) updateProfiles(ctx context.Context, rules []domain.Rule) {
	if rt == nil {
		return
	}
	rt.profileMu.Lock()
	defer rt.profileMu.Unlock()
	for _, rule := range rules {
		if rule.ExecutionMode() != "hybrid" || !rule.SupportsRealtime() {
			continue
		}
		item, baseline, err := rt.store.RealtimeProfile(ctx, rule)
		if err != nil {
			if ctx.Err() == nil {
				rt.log.Warn("realtime_profile_failed", "rule", rule.ID, "error", err)
			}
			continue
		}
		rt.mu.Lock()
		if old, ok := rt.profiles[rule.ID]; ok && old.rule.Revision == rule.Revision &&
			(old.item != item || old.baseline != baseline) {
			rt.profiles[rule.ID] = watchProfile{rule, item, baseline}
			rt.reindex()
		}
		rt.mu.Unlock()
	}
}

func (rt *Realtime) reindex() {
	rt.index = make(map[watchKey][]watchProfile)
	for _, p := range rt.profiles {
		if p.item != "" {
			key := watchKey{p.item, p.rule.Side}
			rt.index[key] = append(rt.index[key], p)
		}
	}
}

func (p watchProfile) matches(event ws.Event) bool {
	r := p.rule
	if event.User.Platform != "" {
		same := event.User.Platform == r.Platform
		crossplay := r.Crossplay && r.Platform != "switch"
		if !same && (!crossplay || event.User.Platform == "switch" || event.User.Crossplay != nil && !*event.User.Crossplay) {
			return false
		}
		if event.User.Crossplay != nil && *event.User.Crossplay != crossplay {
			return false
		}
	}
	if event.Quantity < r.MinQuantity || event.User.Status != "" && !r.MatchesStatus(event.User.Status) {
		return false
	}

	exact := r.WatchMode() == domain.NewHigh
	mismatch := func(want, value *int) bool {
		return value != nil && (want != nil && *want != *value || want == nil && exact)
	}
	if mismatch(r.Rank, event.Rank) || mismatch(r.Charges, event.Charges) ||
		mismatch(r.AmberStars, event.AmberStars) || mismatch(r.CyanStars, event.CyanStars) ||
		event.Subtype != "" && event.Subtype != r.Subtype && (r.Subtype != "" || exact) ||
		exact && event.PerTrade != nil && max(*event.PerTrade, 1) != r.TradeUnit() {
		return false
	}
	switch r.WatchMode() {
	case domain.Threshold:
		return r.Side == "sell" && event.Platinum <= r.Target || r.Side == "buy" && event.Platinum >= r.Target
	case domain.NewLow:
		return p.baseline > 0 && event.Platinum < p.baseline
	case domain.NewHigh:
		return p.baseline > 0 && event.Platinum > p.baseline
	}
	return false
}

func (rt *Realtime) ingest(event ws.Event) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	profiles := rt.index[watchKey{event.ItemID, event.Side}]
	if len(profiles) == 0 || rt.pause() > 0 {
		return
	}
	var matched []domain.Rule
	for _, p := range profiles {
		if rt.Socket.Available(subscription(p.rule)) && p.matches(event) {
			matched = append(matched, p.rule)
		}
	}
	if len(matched) == 0 {
		return
	}
	rt.stats.Matched++
	raw, _ := json.Marshal(event) // Event's local timestamps and generation are excluded.
	key := sha256.Sum256(raw)
	if since, ok := rt.seen[key]; ok && event.Received.Sub(since) < 2*rt.settings.CandidateTTL.Duration {
		rt.stats.Duplicate++
		return
	}
	old := rt.ring[rt.cursor]
	if rt.seen[old.id].Equal(old.at) {
		delete(rt.seen, old.id)
	}
	rt.ring[rt.cursor], rt.seen[key] = seenEvent{key, event.Received}, event.Received
	rt.cursor = (rt.cursor + 1) % len(rt.ring)
	queryOutcome := make(map[domain.Query]bool)
	anyQueued := false
	for _, rule := range matched {
		query := rule.Query()
		if queued, seen := queryOutcome[query]; seen && !queued {
			continue
		}
		alreadyHad := rt.pending[query] != nil
		_, seenQuery := queryOutcome[query]
		if alreadyHad && !seenQuery {
			rt.stats.Coalesced++
		}
		queued := rt.enqueueOrder(rule, event.Received, event.ID, !seenQuery)
		queryOutcome[query] = queued
		if queued {
			anyQueued = true
			expires := event.Received.Add(rt.settings.CandidateTTL.Duration)
			prev, ok := rt.opportunities[rule.ID]
			better := !ok || prev.revision != rule.Revision || !event.Received.Before(prev.Expires) ||
				rule.Side == "sell" && event.Platinum <= prev.Price ||
				rule.Side == "buy" && event.Platinum >= prev.Price
			if better {
				rt.opportunities[rule.ID] = Opportunity{event.Platinum, expires, rule.Revision}
			}
		}
	}
	if anyQueued {
		rt.signal()
	}
}

// A reconnect can leave a coverage gap. The same queue and budget meter
// reconciliation, and normal polling still handles any queries that expire.
func (rt *Realtime) Reconnected(generation uint64) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	previous := rt.generation
	rt.generation = generation
	if previous == 0 || previous == generation {
		return
	}
	var rules []domain.Rule
	for _, p := range rt.profiles {
		if p.item != "" && (p.baseline > 0 || p.rule.WatchMode() == domain.Threshold) {
			rules = append(rules, p.rule)
		}
	}
	slices.SortFunc(rules, func(a, b domain.Rule) int { return b.Priority - a.Priority })
	now := time.Now()
	for _, rule := range rules {
		rt.enqueue(rule, now, "")
	}
	rt.signal()
}

func (rt *Realtime) signal() {
	select {
	case rt.wake <- struct{}{}:
	default:
	}
}

func (rt *Realtime) enqueue(rule domain.Rule, received time.Time, id string) {
	rt.enqueueOrder(rule, received, id, true)
}

func (rt *Realtime) enqueueOrder(rule domain.Rule, received time.Time, id string, recordOrderID bool) bool {
	query := rule.Query()
	batch := rt.pending[query]
	if batch == nil {
		if len(rt.pending) >= rt.settings.QueueCapacity {
			for q, candidate := range rt.pending {
				if !received.Before(candidate.expires) {
					rt.stats.Expired += uint64(max(1, len(candidate.OrderIDs)))
					delete(rt.pending, q)
				}
			}
		}
		if len(rt.pending) >= rt.settings.QueueCapacity {
			evicted := false
			if id != "" {
				var victim domain.Query
				var victimBatch *pendingRefresh
				for q, candidate := range rt.pending {
					if candidate.Source != market.Reconciliation {
						continue
					}
					if victimBatch == nil || candidate.priority < victimBatch.priority ||
						candidate.priority == victimBatch.priority && candidate.expires.Before(victimBatch.expires) {
						victim, victimBatch = q, candidate
					}
				}
				if victimBatch != nil {
					delete(rt.pending, victim)
					rt.stats.Dropped++
					evicted = true
				}
			}
			if !evicted {
				rt.stats.Dropped++
				return false
			}
		}
		batch = &pendingRefresh{Confirmation: market.Confirmation{Source: market.Reconciliation, Received: received, OrderIDs: make(map[string]struct{})},
			rules: make(map[string]int64), due: received.Add(rt.settings.Coalesce.Duration), expires: received.Add(rt.settings.CandidateTTL.Duration)}
		rt.pending[query] = batch
	}
	if id != "" {
		batch.Source = market.Realtime
		batch.Received = received
		if extended := received.Add(rt.settings.CandidateTTL.Duration); extended.After(batch.expires) {
			batch.expires = extended
		}
		if recordOrderID {
			if len(batch.OrderIDs) < 16 {
				batch.OrderIDs[id] = struct{}{}
			} else if _, exists := batch.OrderIDs[id]; !exists {
				rt.stats.Dropped++
			}
		}
	}
	batch.rules[rule.ID] = rule.Revision
	batch.priority = max(batch.priority, rule.Priority)
	return true
}

func (rt *Realtime) next(now time.Time, active map[domain.Query]running) (domain.Query, *pendingRefresh, time.Time) {
	return rt.nextFor(now, active, nil)
}

func (rt *Realtime) nextFor(now time.Time, active map[domain.Query]running, jobs map[string]*scheduled) (domain.Query, *pendingRefresh, time.Time) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var selected domain.Query
	var batch *pendingRefresh
	var deadline time.Time
	available := rt.budget.TokensAt(now)
	budgetAt := now
	if available < 1 {
		budgetAt = now.Add(time.Duration((1-available)/float64(rt.budget.Limit())*float64(time.Second)) + time.Microsecond)
	}
	for query, p := range rt.pending {
		if !now.Before(p.expires) {
			rt.stats.Expired += uint64(max(1, len(p.OrderIDs)))
			delete(rt.pending, query)
			continue
		}
		if jobs != nil {
			hasJob := false
			for id, revision := range p.rules {
				if job := jobs[id]; job != nil && job.rule.Revision == revision {
					hasJob = true
					break
				}
			}
			if !hasJob {
				delete(rt.pending, query)
				continue
			}
		}
		due := p.due
		if last := rt.last[query]; !last.IsZero() && last.Add(rt.settings.MinimumInterval.Duration).After(due) {
			due = last.Add(rt.settings.MinimumInterval.Duration)
		}
		if budgetAt.After(due) {
			due = budgetAt
		}
		if pause := rt.pause(); pause > 0 && now.Add(pause).After(due) {
			due = now.Add(pause)
		}
		if p.expires.Before(due) {
			due = p.expires
		}
		if _, busy := active[query]; busy {
			due = p.expires
		}
		if deadline.IsZero() || due.Before(deadline) {
			deadline = due
		}
		if due.After(now) {
			continue
		}
		if batch == nil || p.Source == market.Realtime && batch.Source != market.Realtime ||
			p.Source == batch.Source && (p.priority > batch.priority || p.priority == batch.priority && p.due.Before(batch.due)) {
			selected, batch = query, p
		}
	}
	if batch != nil && rt.budget.AllowN(now, 1) {
		delete(rt.pending, selected)
		rt.last[selected] = now
		rt.stats.Requests++
		rt.stats.ScheduleDelay = now.Sub(batch.Received)
		return selected, batch, deadline
	}
	return domain.Query{}, nil, deadline
}

func (rt *Realtime) checked(trigger market.Confirmation, report market.ConfirmationResult, err error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if err != nil {
		rt.stats.Failed++
	}
	rt.stats.Confirmed += uint64(report.Confirmed)
	rt.stats.Queued += uint64(report.Queued)
	if !report.ConfirmedAt.IsZero() {
		rt.stats.ConfirmDelay = report.ConfirmedAt.Sub(trigger.Received)
		if !report.QueuedAt.IsZero() {
			rt.stats.OutboxDelay = report.QueuedAt.Sub(report.ConfirmedAt)
		}
	}
}

func (rt *Realtime) Delivered(queuedAt time.Time) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.stats.DeliveryResults++
	rt.stats.DeliveryDelay = time.Since(queuedAt)
}
