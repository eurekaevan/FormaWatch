package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/metrics"
	"formawatch/internal/storage"
)

const poolLimit = 100
const refreshLimit = 10

type screenFilter struct {
	AllowPartial                                   bool
	HasScore, HasAdvantage, HasPercentile          bool `json:",omitempty"`
	Score, Advantage, Percentile, Change           float64
	MinPrice, MaxPrice, Parties, Quantity, Minutes int
	Quality                                        domain.QualityGrade
	Sort                                           string
}

type screenRow struct {
	Rule   domain.Rule
	Score  domain.Opportunity
	Change *float64
}

func poolLabel(pool string) string {
	switch pool {
	case "active":
		return "活跃监控"
	case "favorite":
		return "收藏商品"
	case "visit":
		return "最近访问"
	case "holdings":
		return "已停用的持仓池"
	}
	return strings.TrimPrefix(pool, "custom/")
}

func (i *interaction) screenerMenu(ctx context.Context) error {
	pools, _, err := i.bot.Store.Collection(ctx, i.key, "pools", 0, 12)
	if err != nil {
		return err
	}
	rows := [][]choice{{button("📡 活跃监控", "screen-pool active"), button("⭐ 收藏", "screen-pool favorite"), button("👁 最近访问", "screen-pool visit")}}
	for _, p := range pools {
		rows = append(rows, []choice{button("🗂 "+p.Entry, "screen-pool custom/"+p.Entry)})
	}
	rows = append(rows, []choice{button("➕ 新建商品池", "screen-create"), button("📰 市场简报", "digest"), button("🏠 主菜单", "cmd start")})
	return i.view(i.ui("🔥 <b>市场机会 · 选择商品池</b>\n<i>可查看市场涨跌与活跃度，或筛选当前挂牌机会。</i>"), "screener", rows...)
}

func (i *interaction) screenOptions() error {
	side := "🟢 买入"
	if i.session.ScreenSide == "buy" {
		side = "🔵 出售"
	}
	f := i.session.ScreenFilter
	meta := fmt.Sprintf("方向 %s · 排序 <code>%s</code>\n最低评分 <code>%.0f</code> · 最低有利偏差 <code>%.0f%%</code>", side, esc(screenSortLabel(f.Sort)), f.Score, f.Advantage)
	if f.HasScore || f.Score > 0 {
		if f.AllowPartial {
			meta += "\n<i>允许部分评分。</i>"
		} else {
			meta += "\n<i>最低分条件只筛完整评分。</i>"
		}
	}
	label := fmt.Sprintf("🔥 <b>市场机会</b> · <code>%s</code>\n<blockquote>%s</blockquote>", esc(poolLabel(i.session.ScreenPool)), meta)
	rows := [][]choice{
		{button("🌐 市场涨跌与活跃度", "screen-market volume")},
		{button(markSelected(i.session.ScreenSide != "buy", "🟢 买入方向"), "screen-side sell"),
			button(markSelected(i.session.ScreenSide == "buy", "🔵 出售方向"), "screen-side buy"),
			button("🎛 筛选与排序", "screen-edit")},
		{button("✨ 高评分", "screen-preset score"), button("📉 异常有利报价", "screen-preset deviation"), button("⚡ 最近价格变化", "screen-preset change"), button("📋 显示全部", "screen-preset all")},
		{button("▶ 查看本地结果", "screen-run"), button("🔄 分批刷新过期报价", "screen-refresh")},
	}
	if strings.HasPrefix(i.session.ScreenPool, "custom/") {
		rows = append(rows, []choice{button("🗑 删除此商品池", "screen-delete")})
	}
	return i.view(label, "screen-options", append(rows, []choice{button("⬅ 返回商品池", "screener")})...)
}

func screenSortLabel(sort string) string {
	label := map[string]string{"score": "评分", "advantage": "历史折价/溢价", "change": "价格变化", "fresh": "报价时间", "depth": "独立交易方"}[sort]
	if label == "" {
		return "评分"
	}
	return label
}

func (i *interaction) screenAction(ctx context.Context, kind, arg string) error {
	if kind == "screen-pool" && arg == "holdings" ||
		kind != "screen-pool" && i.session.ScreenPool == "holdings" {
		i.session.ScreenPool = ""
		return i.screenerMenu(ctx)
	}
	switch kind {
	case "screener":
		return i.screenerMenu(ctx)
	case "screen-pool":
		i.session.ScreenPool, i.session.ScreenSide, i.session.ScreenFilter = arg, "sell", screenFilter{Sort: "score"}
		i.session.ScreenMarket = ""
	case "screen-options":
	case "screen-side":
		i.session.ScreenSide = arg
	case "screen-edit":
		return i.view("🎛 <b>自定义筛选与排序</b>\n<i>输入筛选项，未填写的条件将清除。</i>\n<blockquote><code>score</code> 评分 · <code>advantage</code> 有利偏差% · <code>percentile</code> 分位% · <code>change</code> 变化%\n<code>min_price</code> / <code>max_price</code> · <code>parties</code> · <code>quantity</code> · <code>minutes</code> · <code>quality</code>(1–3) · <code>partial=1</code>\n<code>sort</code> 可选 score / advantage / change / fresh / depth</blockquote>\n\n示例：<code>score=70 advantage=15 parties=2 sort=score</code>", "screen-edit", []choice{button("⬅ 返回", "screen-options")})
	case "screen-preset":
		f := screenFilter{Sort: "score"}
		switch arg {
		case "score":
			f.Score = 70
		case "deviation":
			f.Advantage = 15
			f.Sort = "advantage"
		case "change":
			f.Change = 10
			f.Sort = "change"
		}
		i.session.ScreenFilter = f
	case "screen-delete", "screen-delete-confirm":
		name, ok := strings.CutPrefix(i.session.ScreenPool, "custom/")
		if !ok || name == "" {
			return i.say("请选择自定义商品池。")
		}
		if kind == "screen-delete" {
			return i.view("🗑 <b>删除商品池 <code>"+esc(name)+"</code>？</b>", "screen-delete", []choice{button("🗑 确认删除", "screen-delete-confirm"), button("✖ 取消", "screen-options")})
		}
		if i.session.Step != "screen-delete" {
			return i.say("删除确认已失效。")
		}
		notice := "✅ <b>已删除商品池 <code>" + esc(name) + "</code></b>"
		if dp, err := i.bot.Store.DigestPreference(ctx, i.key); err == nil && dp.Pool == i.session.ScreenPool {
			dp.Pool = "favorite"
			dp.Enabled = false
			i.digest = &dp
			notice += "\n<i>原关联的市场简报已暂停并重置为收藏池。</i>"
		}
		i.collections = append(i.collections, storage.CollectionChange{Kind: i.session.ScreenPool, Clear: true}, storage.CollectionChange{Kind: "pools", Entry: name, Remove: true})
		return i.view(notice, "screener", []choice{button("⬅ 返回商品池", "screener")})
	case "screen-create":
		return i.view("➕ <b>新建商品池</b>\n<i>发送商品池名称，1–24 个字（字母、数字、下划线、连字符或汉字）。</i>", "screen-create", []choice{button("✖ 取消", "screener")})
	case "screen-add":
		if arg == "" {
			pools, _, err := i.bot.Store.Collection(ctx, i.key, "pools", 0, 12)
			if err != nil {
				return err
			}
			var rows [][]choice
			for _, p := range pools {
				rows = append(rows, []choice{button("🗂 "+p.Entry, "screen-add "+p.Entry)})
			}
			text := "🗂 <b>加入商品池</b> · <code>" + esc(i.session.Item.Slug) + "</code>"
			if len(rows) == 0 {
				text += "\n<i>请先创建商品池。</i>"
			}
			return i.view(text, "screen-add", append(rows, []choice{button("➕ 新建商品池", "screen-create"), button("⬅ 返回商品", "item")})...)
		}
		r := i.analysisRule()
		key := r.SeriesKey("sell")
		group := "custom/" + arg
		registered, err := i.bot.Store.HasCollection(ctx, i.key, "pools", arg)
		if err != nil {
			return err
		}
		if !registered {
			return i.say("商品池已失效。")
		}
		has, err := i.bot.Store.HasCollection(ctx, i.key, group, key)
		if err != nil {
			return err
		}
		_, full, err := i.bot.Store.Collection(ctx, i.key, group, 0, poolLimit-1)
		if err != nil {
			return err
		}
		if !has && full {
			return i.say("此商品池已达到 100 个交易变体。")
		}
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		i.collections = append(i.collections, storage.CollectionChange{Kind: group, Entry: key, Body: string(raw), Remove: has})
		text := "已加入商品池 "
		if has {
			text = "已从商品池移除 "
		}
		return i.itemPage(ctx, text+arg)
	case "screen-open":
		n, ok := parseInt(arg)
		if !ok || n < 0 || n >= len(i.session.ScreenResults) {
			return i.say("筛选结果已失效。")
		}
		r := i.session.ScreenResults[n]
		r.ID, r.Mode, r.Signal, r.PerTrade, r.Execution, r.Priority = "", domain.Threshold, domain.SignalPolicy{}, 0, "", 0
		i.session.Item = r
		i.session.ItemReturn = "screen-options"
		i.session.Draft, i.session.Revision = domain.Rule{}, 0
		i.session.AnalysisSource, i.session.AnalysisUnit, i.session.AnalysisReturn = "", 0, ""
		i.session.Quote = nil
		i.session.ItemFilters = nil
		i.session.RuleReturn = ""
		return i.quoteItem(ctx, false)
	case "screen-run", "screen-refresh", "screen-market":
		i.session.ScreenMarket = ""
		if kind == "screen-market" {
			switch arg {
			case "volume", "rise", "fall":
				i.session.ScreenMarket = arg
			default:
				return i.say("请选择关单量、上涨或下跌。")
			}
		}
		i.analysisKind = kind
		if i.bot.quotes == nil {
			i.loadAnalysis(ctx)
			return i.renderScreener("")
		}
		notice := "正在筛选本地行情…"
		if kind == "screen-refresh" {
			notice = "正在尝试刷新最多 10 个过期查询；正常监控优先。"
		}
		if kind == "screen-market" {
			notice = "正在汇总 Warframe Market Statistics…"
		}
		return i.renderScreener(notice)
	case "screen-page":
		n, _ := parseInt(arg)
		i.session.ScreenPage = max(0, n)
		return i.renderScreener("")
	case "screen-cancel":
		return i.view("✖ <b>已取消筛选或刷新。</b>", "screen-options", []choice{button("⬅ 返回筛选", "screen-options")})
	}
	return i.screenOptions()
}

func (i *interaction) screenCreate(ctx context.Context, name string) error {
	if len([]rune(name)) == 0 || len([]rune(name)) > 24 || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' }) {
		return i.say("请输入有效的商品池名称。")
	}
	has, err := i.bot.Store.HasCollection(ctx, i.key, "pools", name)
	if err != nil {
		return err
	}
	if has {
		return i.say("已存在同名商品池。")
	}
	_, full, err := i.bot.Store.Collection(ctx, i.key, "pools", 0, 11)
	if err != nil {
		return err
	}
	if full {
		return i.say("最多可建立 12 个商品池。")
	}
	i.collections = append(i.collections, storage.CollectionChange{Kind: "pools", Entry: name, Body: name})
	i.session.ScreenPool, i.session.ScreenSide = "custom/"+name, "sell"
	i.session.ScreenFilter = screenFilter{Sort: "score"}
	return i.view("✅ <b>已创建商品池 <code>"+esc(name)+"</code></b>\n<i>从商品页点击「商品池」即可加入或移除该变体。</i>", "screen-options", []choice{button("⬅ 返回商品池", "screener"), button("🔍 搜索商品", "cmd search")})
}

func (i *interaction) screenEdit(input string) error {
	f := screenFilter{Sort: "score"}
	seen := map[string]bool{}
	for _, field := range strings.Fields(input) {
		key, value, ok := strings.Cut(field, "=")
		if !ok || seen[key] {
			return i.say("请使用互不重复的 字段=值。")
		}
		seen[key] = true
		if key == "sort" {
			if !slices.Contains([]string{"score", "advantage", "change", "fresh", "depth"}, value) {
				return i.say("排序字段无效。")
			}
			f.Sort = value
			continue
		}
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(n) || n < 0 || n > 1e9 {
			return i.say("筛选数值无效。")
		}
		switch key {
		case "score", "advantage", "percentile", "change":
			if key != "change" && key != "advantage" && n > 100 {
				return i.say("评分与分位范围为 0–100。")
			}
			switch key {
			case "score":
				f.Score, f.HasScore = n, true
			case "advantage":
				f.Advantage, f.HasAdvantage = n, true
			case "percentile":
				f.Percentile, f.HasPercentile = n, true
			case "change":
				f.Change = n
			}
		case "min_price", "max_price", "parties", "quantity", "minutes", "quality", "partial":
			if n != math.Trunc(n) {
				return i.say("此筛选值须为整数。")
			}
			v := int(n)
			switch key {
			case "min_price":
				f.MinPrice = v
			case "max_price":
				f.MaxPrice = v
			case "parties":
				f.Parties = v
			case "quantity":
				f.Quantity = v
			case "minutes":
				f.Minutes = v
			case "partial":
				if v > 1 {
					return i.say("partial 只能为 0 或 1。")
				}
				f.AllowPartial = v == 1
			case "quality":
				if v > 3 {
					return i.say("质量范围为 0–3。")
				}
				f.Quality = domain.QualityGrade(v)
			}
		default:
			return i.say("无法识别的筛选字段。")
		}
	}
	if f.MaxPrice > 0 && f.MaxPrice < f.MinPrice {
		return i.say("最高价格须不小于最低价格。")
	}
	i.session.ScreenFilter = f
	return i.screenOptions()
}

func (i *interaction) poolRules(ctx context.Context, pool string) ([]domain.Rule, bool, error) {
	var rules []domain.Rule
	var truncated bool
	switch pool {
	case "active":
		all, err := i.bot.Store.Rules(ctx)
		if err != nil {
			return nil, false, err
		}
		for _, r := range all {
			if r.Enabled {
				rules = append(rules, r)
			}
		}
	default:
		entries, more, err := i.bot.Store.Collection(ctx, i.key, pool, 0, poolLimit)
		if err != nil {
			return nil, false, err
		}
		truncated = more
		for _, entry := range entries {
			var r domain.Rule
			if err = json.Unmarshal([]byte(entry.Body), &r); err != nil {
				i.bot.Log.Warn("telegram_corrupt_pool_entry", "pool", pool, "entry", entry.Entry, "error", err)
				continue
			}
			rules = append(rules, r)
		}
	}
	seen := map[string]bool{}
	out := rules[:0]
	for _, r := range rules {
		key := r.SeriesKey("sell")
		if seen[key] {
			continue
		}
		seen[key] = true
		if len(out) == poolLimit {
			truncated = true
			break
		}
		out = append(out, r)
	}
	return out, truncated, nil
}

func screenMatches(f screenFilter, row screenRow, now time.Time) bool {
	o := row.Score
	book := o.Depth.Sell
	if o.Side == "buy" {
		book = o.Depth.Buy
	}
	scoreActive := f.HasScore || f.Score > 0
	advantageActive := f.HasAdvantage || f.Advantage > 0
	percentileActive := f.HasPercentile || f.Percentile > 0
	return (!scoreActive || o.Score != nil && *o.Score >= f.Score && (f.AllowPartial || o.EffectiveWeight == 100)) &&
		(!advantageActive || o.Advantage != nil && 100**o.Advantage >= f.Advantage) &&
		(f.MinPrice == 0 || o.Price >= f.MinPrice) && (f.MaxPrice == 0 || o.Price > 0 && o.Price <= f.MaxPrice) && o.Quality.Grade >= f.Quality &&
		book.Parties >= f.Parties && book.NearQuantity >= f.Quantity && (f.Minutes == 0 || !o.QuoteAt.IsZero() && now.Sub(o.QuoteAt).Minutes() <= float64(f.Minutes)) &&
		(f.Change == 0 || row.Change != nil && 100*math.Abs(*row.Change) >= f.Change) &&
		(!percentileActive || o.Percentile != nil && (o.Side == "sell" && 100**o.Percentile <= f.Percentile || o.Side == "buy" && 100**o.Percentile >= f.Percentile))
}

func screenCompare(a, b screenRow, order string) int {
	x, y := a.Score, b.Score
	optional := func(a, b *float64) int {
		if a == nil && b == nil {
			return 0
		}
		if a == nil {
			return 1
		}
		if b == nil {
			return -1
		}
		return cmp.Compare(*b, *a)
	}
	var n int
	switch order {
	case "advantage":
		n = optional(x.Advantage, y.Advantage)
	case "change":
		abs := func(p *float64) *float64 {
			if p == nil {
				return nil
			}
			v := math.Abs(*p)
			return &v
		}
		n = optional(abs(a.Change), abs(b.Change))
	case "fresh":
		n = y.QuoteAt.Compare(x.QuoteAt)
	case "depth":
		xb, yb := x.Depth.Sell, y.Depth.Sell
		if x.Side == "buy" {
			xb, yb = x.Depth.Buy, y.Depth.Buy
		}
		n = cmp.Compare(yb.Parties, xb.Parties)
	default:
		if x.Score == nil && y.Score != nil {
			return 1
		}
		if x.Score != nil && y.Score == nil {
			return -1
		}
		if n == 0 {
			n = cmp.Compare(y.EffectiveWeight, x.EffectiveWeight)
		}
		if n == 0 {
			n = optional(x.Score, y.Score)
		}
	}
	if n != 0 {
		return n
	}
	return cmp.Compare(x.Series, y.Series)
}

func (i *interaction) localScreen(ctx context.Context, rules []domain.Rule, side string, filter screenFilter, now time.Time) ([]screenRow, error) {
	defer metrics.Time(ctx, metrics.Screener)()
	rows := make([]screenRow, 0, len(rules))
	keys := make([]string, 0, len(rules))
	for _, r := range rules {
		keys = append(keys, r.SeriesKey(side))
	}
	quotes, err := i.bot.Store.ReferenceQuotes(ctx, keys, now.AddDate(0, 0, -i.bot.Config.Database.RetentionDays), now)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sample, ok := i.bot.Market.LastSnapshot(r.Query())
		if !ok {
			sample = market.Snapshot{}
		}
		quote := quotes[r.SeriesKey(side)]
		o, points, err := i.opportunity(ctx, r, side, sample, quote, now)
		if err != nil {
			return nil, err
		}
		row := screenRow{Rule: r, Score: o}
		if o.Price > 0 && !o.QuoteAt.IsZero() {
			// The score window contains the complete trailing day and uses
			// the same open upper bound, source policy and half-hour buckets.
			start := o.QuoteAt.Truncate(domain.PriceBucket).Add(-24 * time.Hour)
			first := sort.Search(len(points), func(n int) bool { return !points[n].At.Before(start) })
			if first+1 < len(points) && points[first].At.Sub(start) <= 2*time.Hour {
				price := points[first].Price
				if price > 0 {
					change := float64(o.Price-price) / float64(price)
					row.Change = &change
				}
			}
		}
		if screenMatches(filter, row, now) {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b screenRow) int { return screenCompare(a, b, filter.Sort) })
	return rows, nil
}

func (i *interaction) loadScreener(ctx context.Context) {
	i.session.ScreenResults = nil
	i.session.ScreenLines = nil
	i.session.ScreenPage = 0
	rules, truncated, err := i.poolRules(ctx, i.session.ScreenPool)
	if err != nil {
		i.bot.Log.Warn("screen_pool_failed", "error", err)
		i.session.ScreenSummary = "读取商品池失败。"
		return
	}
	if i.analysisKind == "screen-market" {
		i.refreshMarketPool(ctx, rules)
		now := time.Now()
		window := statisticsPeriod("7d")
		rows := i.marketSummaries(rules, window, now)
		ranked := marketRank(rows, window, now, i.session.ScreenMarket)
		label := map[string]string{"volume": "站内关单量", "rise": "参考价上涨", "fall": "参考价下跌"}[i.session.ScreenMarket]
		i.session.ScreenSummary = fmt.Sprintf("近 7 天 · %s · 匹配 %d\n%s", label, len(ranked), marketCoverage(rows, window, now))
		if truncated {
			i.session.ScreenSummary += " · 商品池读取上限 100。"
		}
		zone := i.location(ctx)
		for _, row := range ranked {
			i.session.ScreenResults = append(i.session.ScreenResults, row.rule)
			i.session.ScreenLines = append(i.session.ScreenLines, row.line(window, zone))
		}
		return
	}
	var refreshed, skipped, failed int
	refreshSummary := ""
	if i.analysisKind == "screen-refresh" {
		refreshCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		seen := map[domain.Query]bool{}
		for _, r := range rules {
			q := r.Query()
			if seen[q] {
				continue
			}
			seen[q] = true
			if sample, ok := i.bot.Market.LastSnapshot(q); ok && time.Since(sample.At) <= domain.QuoteFreshness {
				if !sample.Confirmation.IsEarly() && (sample.SampleSource() == market.Scheduled || sample.SampleSource() == market.Manual) {
					sample.Cached = false
					for _, candidate := range rules {
						if candidate.Query() == q {
							i.recordPriceSample(ctx, candidate, sample)
						}
					}
				}
				continue
			}
			if refreshed+skipped+failed >= refreshLimit || refreshCtx.Err() != nil {
				break
			}
			sample, err := i.bot.Market.IdleSnapshot(refreshCtx, q)
			if err != nil {
				if errors.Is(err, market.ErrIdleBudget) {
					skipped++
				} else {
					failed++
					i.bot.marketError(ctx, err)
				}
				continue
			}
			for _, candidate := range rules {
				if candidate.Query() == q {
					i.recordPriceSample(ctx, candidate, sample)
				}
			}
			refreshed++
			if refreshed+skipped+failed < refreshLimit {
				// Leave time for budget replenishment and waiting monitor work.
				pause := 3 * time.Second
				if rps := i.bot.Config.Market.RequestsPerSecond; rps > 0 {
					pause = min(pause, time.Duration(float64(time.Second)/rps))
				}
				select {
				case <-refreshCtx.Done():
				case <-time.After(pause):
				}
			}
		}
		refreshSummary = fmt.Sprintf("\n刷新 %d · 预算忙 %d · 失败 %d", refreshed, skipped, failed)
		if errors.Is(refreshCtx.Err(), context.DeadlineExceeded) {
			refreshSummary += " · 刷新时间上限已到，显示本地结果。"
		}
		cancel()
	}

	now := time.Now()
	rows, err := i.localScreen(ctx, rules, i.session.ScreenSide, i.session.ScreenFilter, now)
	if err != nil {
		i.bot.Log.Warn("screen_failed", "error", err)
		i.session.ScreenSummary = "筛选失败或超时。" + refreshSummary
		return
	}
	i.session.ScreenSummary = fmt.Sprintf("检查 %d 个交易变体 · 匹配 %d 个。", len(rules), len(rows))
	if truncated {
		i.session.ScreenSummary += " · 商品池读取上限 100。"
	}
	i.session.ScreenSummary += refreshSummary
	for _, row := range rows {
		o := row.Score
		score := "评分未知"
		if o.Score != nil {
			score = fmt.Sprintf("%.1f/100", *o.Score)
			if o.EffectiveWeight < 100 {
				score += fmt.Sprintf("（权重 %d）", o.EffectiveWeight)
			}
		}
		price := "无报价"
		if o.Price > 0 {
			price = fmt.Sprintf("%d p/笔", o.Price)
		}
		if !o.Fresh && !o.QuoteAt.IsZero() {
			price += " · 过期"
		}
		line := fmt.Sprintf("<b>%s</b> · <code>%s</code> · %s\n<i>质量 %s · %.0f%% 覆盖 · %s</i>",
			esc(row.Rule.Slug), esc(price), esc(score), esc(o.Quality.Grade.String()), 100*o.Quality.Coverage, esc(i.time(ctx, o.QuoteAt)))
		i.session.ScreenResults = append(i.session.ScreenResults, row.Rule)
		i.session.ScreenLines = append(i.session.ScreenLines, line)
	}
}

func (i *interaction) renderScreener(notice string) error {
	text := "🔥 <b>市场机会</b> · <code>" + esc(poolLabel(i.session.ScreenPool)) + "</code>"
	if i.session.ScreenMarket != "" {
		text += "\n<i>Warframe Market Statistics</i>"
	}
	if notice != "" {
		return i.view(text+"\n\n⏳ <i>"+esc(notice)+"</i>", "screen-results", []choice{button("✖ 取消", "screen-cancel"), button("⬅ 返回筛选", "screen-options")})
	}
	text += "\n<i>" + esc(i.session.ScreenSummary) + "</i>"
	start, end, last := pageBounds(len(i.session.ScreenResults), i.session.ScreenPage, 6)
	i.session.ScreenPage = min(max(i.session.ScreenPage, 0), last)
	var rows [][]choice
	if end > start {
		text += "\n\n<blockquote>" + strings.Join(i.session.ScreenLines[start:end], "\n\n") + "</blockquote>"
	}
	for n := start; n < end; n++ {
		rows = append(rows, []choice{button(i.session.ScreenResults[n].Slug, "screen-open "+strconv.Itoa(n))})
	}
	if mode := i.session.ScreenMarket; mode != "" {
		rows = append(rows, []choice{button(markSelected(mode == "volume", "关单量"), "screen-market volume"),
			button(markSelected(mode == "rise", "上涨"), "screen-market rise"), button(markSelected(mode == "fall", "下跌"), "screen-market fall")})
	}
	rows = append(rows, pager(i.session.ScreenPage, last, "screen-page "), []choice{button("🎛 返回筛选", "screen-options"), button("⬅ 返回商品池", "screener")})
	return i.view(text, "screen-results", rows...)
}
