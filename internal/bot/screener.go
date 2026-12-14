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
		count, _, err := i.digestPoolCount(ctx, "custom/"+p.Entry)
		if err != nil {
			return err
		}
		rows = append(rows, []choice{button("🗂 "+p.Entry+" · "+count, "screen-pool custom/"+p.Entry)})
	}
	rows = append(rows, []choice{button("➕ 新建商品池", "screen-create"), button("📰 市场简报", "digest"), button("🏠 主菜单", "cmd start")})
	return i.view(i.ui("🔥 <b>市场机会 · 选择商品池</b>\n<i>可查看市场涨跌与活跃度，或筛选当前挂牌机会。</i>"), "screener", rows...)
}

func screenFilterSummary(f screenFilter, english bool) string {
	var parts []string
	if f.HasScore || f.Score > 0 {
		if english {
			s := fmt.Sprintf("Score ≥%.0f", f.Score)
			if f.AllowPartial {
				s += " (incl. partial)"
			} else {
				s += " (complete only)"
			}
			parts = append(parts, s)
		} else {
			s := fmt.Sprintf("评分 ≥%.0f", f.Score)
			if f.AllowPartial {
				s += "（含部分评分）"
			} else {
				s += "（仅完整评分）"
			}
			parts = append(parts, s)
		}
	}
	if f.HasAdvantage || f.Advantage > 0 {
		if english {
			parts = append(parts, fmt.Sprintf("Advantage ≥%.0f%%", f.Advantage))
		} else {
			parts = append(parts, fmt.Sprintf("有利偏差 ≥%.0f%%", f.Advantage))
		}
	}
	if f.HasPercentile || f.Percentile > 0 {
		if english {
			parts = append(parts, fmt.Sprintf("Percentile %.0f%%", f.Percentile))
		} else {
			parts = append(parts, fmt.Sprintf("分位 %.0f%%", f.Percentile))
		}
	}
	if f.Change > 0 {
		if english {
			parts = append(parts, fmt.Sprintf("Price change ≥%.0f%%", f.Change))
		} else {
			parts = append(parts, fmt.Sprintf("价格变化 ≥%.0f%%", f.Change))
		}
	}
	if f.MinPrice > 0 || f.MaxPrice > 0 {
		priceLabel := "价格"
		if english {
			priceLabel = "Price"
		}
		switch {
		case f.MinPrice > 0 && f.MaxPrice > 0:
			parts = append(parts, fmt.Sprintf("%s %d–%d p", priceLabel, f.MinPrice, f.MaxPrice))
		case f.MinPrice > 0:
			parts = append(parts, fmt.Sprintf("%s ≥%d p", priceLabel, f.MinPrice))
		default:
			parts = append(parts, fmt.Sprintf("%s ≤%d p", priceLabel, f.MaxPrice))
		}
	}
	if f.Parties > 0 {
		if english {
			parts = append(parts, fmt.Sprintf("Traders ≥%d", f.Parties))
		} else {
			parts = append(parts, fmt.Sprintf("交易方 ≥%d", f.Parties))
		}
	}
	if f.Quantity > 0 {
		if english {
			parts = append(parts, fmt.Sprintf("Near-best stock ≥%d", f.Quantity))
		} else {
			parts = append(parts, fmt.Sprintf("近价库存 ≥%d", f.Quantity))
		}
	}
	if f.Minutes > 0 {
		if english {
			parts = append(parts, fmt.Sprintf("Age ≤%d min", f.Minutes))
		} else {
			parts = append(parts, fmt.Sprintf("报价 ≤%d 分钟", f.Minutes))
		}
	}
	if f.Quality > 0 {
		if english {
			parts = append(parts, fmt.Sprintf("Quality ≥%d", f.Quality))
		} else {
			parts = append(parts, fmt.Sprintf("数据质量 ≥%d", f.Quality))
		}
	}
	if len(parts) == 0 {
		if english {
			return "No extra filters (show all)"
		}
		return "无附加条件（显示全部）"
	}
	return strings.Join(parts, " · ")
}

func (i *interaction) screenOptions() error {
	side := i.tr("🟢 买入", "🟢 Buy")
	if i.session.ScreenSide == "buy" {
		side = i.tr("🔵 出售", "🔵 Sell")
	}
	f := i.session.ScreenFilter
	if f.Sort == "" {
		f.Sort = "score"
	}
	meta := fmt.Sprintf(i.tr("方向 %s · 排序 <code>%s</code>\n条件：%s", "Side %s · Sort <code>%s</code>\nFilters: %s"),
		side, esc(screenSortLabel(f.Sort, i.english)), esc(screenFilterSummary(f, i.english)))
	label := fmt.Sprintf("🔥 <b>%s</b> · <code>%s</code>\n<blockquote>%s</blockquote>", i.ui("市场机会"), esc(i.ui(poolLabel(i.session.ScreenPool))), meta)
	presetScore := f == screenFilter{Score: 70, Sort: "score"}
	presetDev := f == screenFilter{Advantage: 15, Sort: "advantage"}
	presetChange := f == screenFilter{Change: 10, Sort: "change"}
	presetAll := f == screenFilter{Sort: "score"}
	rows := [][]choice{
		{button("🌐 市场涨跌与活跃度", "screen-market volume")},
		{button(markSelected(i.session.ScreenSide != "buy", "🟢 买入方向"), "screen-side sell"),
			button(markSelected(i.session.ScreenSide == "buy", "🔵 出售方向"), "screen-side buy"),
			button("🎛 筛选与排序", "screen-edit")},
		{button(markSelected(presetScore, "✨ 高评分"), "screen-preset score"),
			button(markSelected(presetDev, "📉 异常有利报价"), "screen-preset deviation"),
			button(markSelected(presetChange, "⚡ 最近价格变化"), "screen-preset change"),
			button(markSelected(presetAll, "📋 显示全部"), "screen-preset all")},
		{button("▶ 查看本地结果", "screen-run"), button("🔄 分批刷新过期报价", "screen-refresh")},
	}
	if strings.HasPrefix(i.session.ScreenPool, "custom/") {
		rows = append(rows, []choice{button("📋 管理池内商品", "screen-items 0"), button("🗑 删除此商品池", "screen-delete")})
	}
	return i.view(label, "screen-options", append(rows, []choice{button("⬅ 返回商品池", "screener")})...)
}

func screenSortLabel(sort string, english bool) string {
	if english {
		label := map[string]string{"score": "Score", "advantage": "Historical advantage", "change": "Price change", "fresh": "Freshness", "depth": "Unique traders"}[sort]
		if label == "" {
			return "Score"
		}
		return label
	}
	label := map[string]string{"score": "评分", "advantage": "历史折价/溢价", "change": "价格变化", "fresh": "报价时间", "depth": "独立交易方"}[sort]
	if label == "" {
		return "评分"
	}
	return label
}

func (i *interaction) customPoolStatus(ctx context.Context, group string, target domain.Rule) (matchedKey string, has bool, count int, err error) {
	entries, _, err := i.bot.Store.Collection(ctx, i.key, group, 0, poolLimit)
	if err != nil {
		return "", false, 0, err
	}
	wantKey := variantKey(target)
	legacyKey := target.SeriesKey("sell")
	removed := map[string]bool{}
	added := map[string]domain.Rule{}
	for _, c := range i.collections {
		if c.Kind != group {
			continue
		}
		if c.Remove {
			removed[c.Entry] = true
			delete(added, c.Entry)
		} else {
			var r domain.Rule
			if json.Unmarshal([]byte(c.Body), &r) == nil {
				added[c.Entry] = r
				delete(removed, c.Entry)
			}
		}
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if removed[e.Entry] {
			continue
		}
		var saved domain.Rule
		if json.Unmarshal([]byte(e.Body), &saved) != nil {
			continue
		}
		vk := variantKey(saved)
		if !seen[vk] {
			seen[vk] = true
			count++
		}
		if !has && (e.Entry == wantKey || e.Entry == legacyKey || vk == wantKey) {
			has, matchedKey = true, e.Entry
		}
	}
	for k, saved := range added {
		vk := variantKey(saved)
		if !seen[vk] {
			seen[vk] = true
			count++
		}
		if !has && (k == wantKey || k == legacyKey || vk == wantKey) {
			has, matchedKey = true, k
		}
	}
	return matchedKey, has, count, nil
}

func (i *interaction) screenAddView(ctx context.Context, notice string) error {
	pools, _, err := i.bot.Store.Collection(ctx, i.key, "pools", 0, 12)
	if err != nil {
		return err
	}
	r := i.analysisRule()
	var rows [][]choice
	for _, p := range pools {
		_, has, count, err := i.customPoolStatus(ctx, "custom/"+p.Entry, r)
		if err != nil {
			return err
		}
		rows = append(rows, []choice{button(markSelected(has, fmt.Sprintf("🗂 %s · %d", p.Entry, count)), "screen-add "+p.Entry)})
	}
	text := "🗂 <b>" + i.ui("加入商品池") + "</b> · <code>" + esc(i.session.Item.Slug) + "</code>"
	if attr := i.attributes(i.session.Item); attr != "" {
		text += " · <code>" + esc(attr) + "</code>"
	}
	if notice != "" {
		text += "\n<i>" + esc(notice) + "</i>"
	}
	if len(rows) == 0 {
		text += i.tr("\n<i>请先创建商品池。</i>", "\n<i>Create an item pool first.</i>")
	}
	return i.view(text, "screen-add", append(rows, []choice{button("➕ 新建商品池", "screen-create"), button("⬅ 返回商品", "item")})...)
}

func (i *interaction) screenItemsPage(ctx context.Context, page int) error {
	group := i.session.ScreenPool
	if !strings.HasPrefix(group, "custom/") {
		return i.screenOptions()
	}
	size := max(i.bot.Config.Telegram.SearchPageSize, 1)
	page = max(page, 0)
	removed := map[string]bool{}
	for _, c := range i.collections {
		if c.Remove && c.Kind == group {
			removed[c.Entry] = true
		}
	}
	entries, fetchedMore, err := i.bot.Store.Collection(ctx, i.key, group, page*size, size+len(removed))
	if err != nil {
		return err
	}
	if len(removed) > 0 {
		filtered := entries[:0]
		for _, e := range entries {
			if !removed[e.Entry] {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	more := fetchedMore || len(entries) > size
	if len(entries) > size {
		entries = entries[:size]
	}
	if len(entries) == 0 && page > 0 {
		return i.screenItemsPage(ctx, page-1)
	}
	var rows [][]choice
	valid := make([]storage.CollectionEntry, 0, len(entries))
	for _, e := range entries {
		var r domain.Rule
		if json.Unmarshal([]byte(e.Body), &r) != nil {
			continue
		}
		item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
		if err != nil {
			return err
		}
		label := r.Slug
		if item.ID != "" {
			label = displayName(item, i.locale(ctx))
		}
		if a := i.attributes(r); a != "" {
			label += " · " + a
		}
		idx := len(valid)
		valid = append(valid, e)
		rows = append(rows, []choice{button(label, "screen-item-remove "+strconv.Itoa(idx)+" open"), button("✖ 移出", "screen-item-remove "+strconv.Itoa(idx))})
	}
	i.session.Page, i.session.Collection = page, valid
	title := fmt.Sprintf(i.tr("📋 <b>%s · 商品管理</b>", "📋 <b>%s · Items</b>"), esc(i.ui(poolLabel(group))))
	if len(valid) == 0 {
		title += i.tr("\n\n<i>该商品池暂无商品。</i>", "\n\n<i>No items in this pool yet.</i>")
	} else {
		title += fmt.Sprintf(i.tr("\n<i>第 %d 页 · 点击商品名查看，或点击移出。</i>", "\n<i>Page %d · Tap an item to open, or tap Remove.</i>"), page+1)
	}
	last := page
	if more {
		last++
	}
	rows = append(rows, pager(page, last, "screen-items "), []choice{button("⬅ 返回筛选", "screen-options"), button("🔍 搜索商品", "cmd search")})
	return i.view(title, "screen-items", rows...)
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
		summary := esc(screenFilterSummary(i.session.ScreenFilter, i.english))
		if i.english {
			return i.view("🎛 <b>Custom filters &amp; sorting</b>\n<i>Update fields below, or send <code>reset</code> to clear filters.</i>\n<blockquote>Current: "+summary+"\n<code>score</code> · <code>advantage</code> % · <code>percentile</code> % · <code>change</code> %\n<code>min_price</code> / <code>max_price</code> · <code>parties</code> · <code>quantity</code> · <code>minutes</code> · <code>quality</code>(0–3) · <code>partial=1</code>\n<code>sort</code>: score / advantage / change / fresh / depth (use field=none to clear)</blockquote>\n\nExample: <code>score=70 advantage=15 parties=2 sort=score</code>", "screen-edit", []choice{button("⬅ 返回", "screen-options")})
		}
		return i.view("🎛 <b>自定义筛选与排序</b>\n<i>在当前条件上修改，或发送 <code>reset</code> 清空条件。</i>\n<blockquote>当前："+summary+"\n<code>score</code> 评分 · <code>advantage</code> 有利偏差% · <code>percentile</code> 分位% · <code>change</code> 变化%\n<code>min_price</code> / <code>max_price</code> · <code>parties</code> · <code>quantity</code> · <code>minutes</code> · <code>quality</code>(0–3) · <code>partial=1</code>\n<code>sort</code> 可选 score / advantage / change / fresh / depth（字段=none 可清除该项）</blockquote>\n\n示例：<code>score=70 advantage=15 parties=2 sort=score</code>", "screen-edit", []choice{button("⬅ 返回", "screen-options")})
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
	case "screen-items":
		page, _ := parseInt(arg)
		return i.screenItemsPage(ctx, page)
	case "screen-item-remove":
		idxStr, mode, _ := strings.Cut(arg, " ")
		idx, ok := parseInt(idxStr)
		if !ok || idx < 0 || idx >= len(i.session.Collection) {
			return i.say(i.tr("列表已失效，请重新打开。", "List expired. Please reopen."))
		}
		entry := i.session.Collection[idx]
		if mode == "open" {
			var saved domain.Rule
			if err := json.Unmarshal([]byte(entry.Body), &saved); err != nil {
				return i.say(i.tr("记录已损坏，无法打开。", "Entry is corrupted and cannot be opened."))
			}
			return i.openScreenerRule(ctx, saved, "screen-items "+strconv.Itoa(i.session.Page))
		}
		i.collections = append(i.collections, storage.CollectionChange{Kind: i.session.ScreenPool, Entry: entry.Entry, Remove: true})
		return i.screenItemsPage(ctx, i.session.Page)
	case "screen-delete", "screen-delete-confirm":
		name, ok := strings.CutPrefix(i.session.ScreenPool, "custom/")
		if !ok || name == "" {
			return i.say(i.tr("请选择自定义商品池。", "Choose a custom item pool."))
		}
		if kind == "screen-delete" {
			return i.view(fmt.Sprintf(i.tr("🗑 <b>删除商品池 <code>%s</code>？</b>", "🗑 <b>Delete item pool <code>%s</code>?</b>"), esc(name)), "screen-delete", []choice{button("🗑 确认删除", "screen-delete-confirm"), button("✖ 取消", "screen-options")})
		}
		if i.session.Step != "screen-delete" {
			return i.say(i.tr("删除确认已失效。", "Delete confirmation expired."))
		}
		notice := fmt.Sprintf(i.tr("✅ <b>已删除商品池 <code>%s</code></b>", "✅ <b>Deleted item pool <code>%s</code></b>"), esc(name))
		dp, err := i.bot.Store.DigestPreference(ctx, i.key)
		if err != nil {
			return err
		}
		if dp.Pool == i.session.ScreenPool {
			dp.Pool = "favorite"
			dp.Enabled = false
			i.digest = &dp
			notice += i.tr("\n<i>原关联的市场简报已暂停并重置为收藏池。</i>", "\n<i>The linked market digest was paused and reset to Favorites.</i>")
		}
		i.collections = append(i.collections, storage.CollectionChange{Kind: i.session.ScreenPool, Clear: true}, storage.CollectionChange{Kind: "pools", Entry: name, Remove: true})
		i.session.ScreenPool, i.session.ScreenResults, i.session.ScreenLines = "", nil, nil
		return i.view(notice, "screener", []choice{button("⬅ 返回商品池", "screener")})
	case "screen-create":
		back := "screener"
		if i.session.Step == "screen-add" && i.session.Item.Slug != "" {
			i.session.ScreenReturn = "screen-add"
			back = "screen-add"
		} else {
			i.session.ScreenReturn = "screener"
		}
		return i.view(i.tr(
			"➕ <b>新建商品池</b>\n<i>发送商品池名称，1–24 个字（字母、数字、下划线、连字符或汉字，不能包含空格）。</i>",
			"➕ <b>New item pool</b>\n<i>Send a pool name (1–24 characters: letters, digits, underscores, or hyphens, no spaces).</i>",
		), "screen-create", []choice{button("✖ 取消", back)})
	case "screen-add":
		if arg == "" {
			return i.screenAddView(ctx, "")
		}
		r := i.analysisRule()
		group := "custom/" + arg
		registered, err := i.bot.Store.HasCollection(ctx, i.key, "pools", arg)
		if err != nil {
			return err
		}
		if !registered {
			return i.say(i.tr("商品池已失效。", "Item pool no longer exists."))
		}
		matchedKey, has, count, err := i.customPoolStatus(ctx, group, r)
		if err != nil {
			return err
		}
		if !has && count >= poolLimit {
			return i.say(i.tr("此商品池已达到 100 个交易变体。", "This pool has reached the 100-variant limit."))
		}
		entryKey := variantKey(r)
		if has {
			entryKey = matchedKey
		}
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		i.collections = append(i.collections, storage.CollectionChange{Kind: group, Entry: entryKey, Body: string(raw), Remove: has})
		notice := i.tr("✅ 已加入商品池 ", "✅ Added to pool ") + arg
		if has {
			notice = i.tr("✅ 已从商品池移除 ", "✅ Removed from pool ") + arg
		}
		return i.screenAddView(ctx, notice)
	case "screen-open":
		n, ok := parseInt(arg)
		if !ok || n < 0 || n >= len(i.session.ScreenResults) {
			return i.say(i.tr("筛选结果已失效。", "Screening results expired."))
		}
		return i.openScreenerRule(ctx, i.session.ScreenResults[n], "screen-options")
	case "screen-run", "screen-refresh", "screen-market":
		i.session.ScreenMarket = ""
		if kind == "screen-market" {
			switch arg {
			case "volume", "rise", "fall":
				i.session.ScreenMarket = arg
			default:
				return i.say(i.tr("请选择关单量、上涨或下跌。", "Choose volume, gainers, or losers."))
			}
		}
		i.analysisKind = kind
		if i.bot.quotes == nil {
			i.loadAnalysis(ctx)
			return i.renderScreener("")
		}
		notice := i.tr("正在筛选本地行情…", "Screening local quotes…")
		if kind == "screen-refresh" {
			notice = i.tr("正在尝试刷新最多 10 个过期查询；正常监控优先。", "Refreshing up to 10 stale quotes; monitoring has priority.")
		}
		if kind == "screen-market" {
			notice = i.tr("正在汇总 Warframe Market Statistics…", "Summarizing Warframe Market Statistics…")
		}
		return i.renderScreener(notice)
	case "screen-page":
		n, _ := parseInt(arg)
		i.session.ScreenPage = max(0, n)
		return i.renderScreener("")
	case "screen-cancel":
		return i.view(i.tr("✖ <b>已取消筛选或刷新。</b>", "✖ <b>Cancelled screening or refresh.</b>"), "screen-options", []choice{button("⬅ 返回筛选", "screen-options")})
	}
	return i.screenOptions()
}

func (i *interaction) openScreenerRule(ctx context.Context, saved domain.Rule, back string) error {
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	r, err := i.defaults(p, true)
	if err != nil {
		return err
	}
	r.Slug, r.Rank, r.Charges, r.AmberStars, r.CyanStars, r.Subtype = saved.Slug, saved.Rank, saved.Charges, saved.AmberStars, saved.CyanStars, saved.Subtype
	if r.HasExtraVariant() {
		r.Source = "all"
	}
	i.session.Item = r
	i.session.ItemReturn = back
	i.session.Draft, i.session.Revision = domain.Rule{}, 0
	i.session.AnalysisSource, i.session.AnalysisUnit, i.session.AnalysisReturn = "", 0, ""
	i.session.Quote = nil
	i.session.ItemFilters = nil
	i.session.RuleReturn = ""
	return i.quoteItem(ctx, false)
}

func (i *interaction) screenCreate(ctx context.Context, name string) error {
	if len([]rune(name)) == 0 || len([]rune(name)) > 24 || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' }) {
		return i.say(i.tr("请输入有效的商品池名称（1–24 个字，不含空格）。", "Enter a valid pool name (1–24 characters, no spaces)."))
	}
	has, err := i.bot.Store.HasCollection(ctx, i.key, "pools", name)
	if err != nil {
		return err
	}
	if has {
		return i.say(i.tr("已存在同名商品池。", "A pool with that name already exists."))
	}
	_, full, err := i.bot.Store.Collection(ctx, i.key, "pools", 0, 11)
	if err != nil {
		return err
	}
	if full {
		return i.say(i.tr("最多可建立 12 个商品池。", "You can create up to 12 item pools."))
	}
	i.collections = append(i.collections, storage.CollectionChange{Kind: "pools", Entry: name, Body: name})
	i.session.ScreenPool, i.session.ScreenSide = "custom/"+name, "sell"
	i.session.ScreenFilter = screenFilter{Sort: "score"}
	if i.session.ScreenReturn == "screen-add" && i.session.Item.Slug != "" {
		i.session.ScreenReturn = ""
		return i.view(fmt.Sprintf(i.tr("✅ <b>已创建商品池 <code>%s</code></b>", "✅ <b>Created item pool <code>%s</code></b>"), esc(name)), "screen-add",
			[]choice{button("➕ 加入当前商品", "screen-add "+name), button("⬅ 返回商品", "item")},
			[]choice{button("▶ 打开此商品池", "screen-options"), button("⬅ 返回商品池", "screener")})
	}
	return i.view(fmt.Sprintf(i.tr(
		"✅ <b>已创建商品池 <code>%s</code></b>\n<i>从商品页点击「商品池」即可加入或移除该变体。</i>",
		"✅ <b>Created item pool <code>%s</code></b>\n<i>Open any item and tap Item pools to add or remove variants.</i>",
	), esc(name)), "screen-options",
		[]choice{button("▶ 打开此商品池", "screen-options"), button("🔍 搜索商品", "cmd search")},
		[]choice{button("⬅ 返回商品池", "screener")})
}

func (i *interaction) screenEdit(input string) error {
	trimmed := strings.TrimSpace(strings.ToLower(input))
	if trimmed == "reset" || trimmed == "clear" {
		i.session.ScreenFilter = screenFilter{Sort: "score"}
		return i.screenOptions()
	}
	f := i.session.ScreenFilter
	if f.Sort == "" {
		f.Sort = "score"
	}
	seen := map[string]bool{}
	for _, field := range strings.Fields(input) {
		key, value, ok := strings.Cut(field, "=")
		if !ok || seen[key] {
			return i.say(i.tr("请使用互不重复的 字段=值。", "Use unique key=value pairs."))
		}
		seen[key] = true
		if value == "none" {
			switch key {
			case "score":
				f.Score, f.HasScore = 0, false
			case "advantage":
				f.Advantage, f.HasAdvantage = 0, false
			case "percentile":
				f.Percentile, f.HasPercentile = 0, false
			case "change":
				f.Change = 0
			case "min_price":
				f.MinPrice = 0
			case "max_price":
				f.MaxPrice = 0
			case "parties":
				f.Parties = 0
			case "quantity":
				f.Quantity = 0
			case "minutes":
				f.Minutes = 0
			case "quality":
				f.Quality = 0
			case "partial":
				f.AllowPartial = false
			case "sort":
				f.Sort = "score"
			default:
				return i.say(i.tr("无法识别的筛选字段。", "Unknown filter field."))
			}
			continue
		}
		if key == "sort" {
			if !slices.Contains([]string{"score", "advantage", "change", "fresh", "depth"}, value) {
				return i.say(i.tr("排序字段无效。", "Invalid sort field."))
			}
			f.Sort = value
			continue
		}
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(n) || n < 0 || n > 1e9 {
			return i.say(i.tr("筛选数值无效。", "Invalid filter value."))
		}
		switch key {
		case "score", "advantage", "percentile", "change":
			if key != "change" && key != "advantage" && n > 100 {
				return i.say(i.tr("评分与分位范围为 0–100。", "Score and percentile must be between 0 and 100."))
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
				return i.say(i.tr("此筛选值须为整数。", "This filter value must be an integer."))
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
					return i.say(i.tr("partial 只能为 0 或 1。", "partial must be 0 or 1."))
				}
				f.AllowPartial = v == 1
			case "quality":
				if v > 3 {
					return i.say(i.tr("质量范围为 0–3。", "Quality must be between 0 and 3."))
				}
				f.Quality = domain.QualityGrade(v)
			}
		default:
			return i.say(i.tr("无法识别的筛选字段。", "Unknown filter field."))
		}
	}
	if f.MaxPrice > 0 && f.MaxPrice < f.MinPrice {
		return i.say(i.tr("最高价格须不小于最低价格。", "max_price must be at least min_price."))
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
		if strings.HasPrefix(pool, "custom/") {
			key = variantKey(r)
		}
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
		i.session.ScreenSummary = i.tr("读取商品池失败。", "Failed to load item pool.")
		return
	}
	if i.analysisKind == "screen-market" {
		i.refreshMarketPool(ctx, rules)
		now := time.Now()
		window := statisticsPeriod("7d")
		rows := i.marketSummaries(rules, window, now)
		ranked := marketRank(rows, window, now, i.session.ScreenMarket)
		label := map[string]string{"volume": "站内关单量", "rise": "参考价上涨", "fall": "参考价下跌"}[i.session.ScreenMarket]
		if i.english {
			label = map[string]string{"volume": "Closed volume", "rise": "Reference gainers", "fall": "Reference losers"}[i.session.ScreenMarket]
			i.session.ScreenSummary = fmt.Sprintf("Last 7d · %s · %d matches\n%s", label, len(ranked), marketCoverage(rows, window, now, true))
		} else {
			i.session.ScreenSummary = fmt.Sprintf("近 7 天 · %s · 匹配 %d\n%s", label, len(ranked), marketCoverage(rows, window, now, false))
		}
		if truncated {
			i.session.ScreenSummary += i.tr(" · 商品池读取上限 100。", " · Pool limit: 100.")
		}
		zone := i.location(ctx)
		for _, row := range ranked {
			i.session.ScreenResults = append(i.session.ScreenResults, row.rule)
			i.session.ScreenLines = append(i.session.ScreenLines, row.line(window, zone, i.english))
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
		refreshSummary = fmt.Sprintf(i.tr("\n刷新 %d · 预算忙 %d · 失败 %d", "\nRefreshed %d · Budget busy %d · Failed %d"), refreshed, skipped, failed)
		if errors.Is(refreshCtx.Err(), context.DeadlineExceeded) {
			refreshSummary += i.tr(" · 刷新时间上限已到，显示本地结果。", " · Refresh time limit reached; showing local results.")
		}
		cancel()
	}

	now := time.Now()
	rows, err := i.localScreen(ctx, rules, i.session.ScreenSide, i.session.ScreenFilter, now)
	if err != nil {
		i.bot.Log.Warn("screen_failed", "error", err)
		i.session.ScreenSummary = i.tr("筛选失败或超时。", "Screening failed or timed out.") + refreshSummary
		return
	}
	i.session.ScreenSummary = fmt.Sprintf(i.tr("检查 %d 个交易变体 · 匹配 %d 个。", "Checked %d variants · %d matches."), len(rules), len(rows))
	if truncated {
		i.session.ScreenSummary += i.tr(" · 商品池读取上限 100。", " · Pool limit: 100.")
	}
	i.session.ScreenSummary += refreshSummary
	for _, row := range rows {
		o := row.Score
		score := i.tr("评分未知", "Score N/A")
		if o.Score != nil {
			score = fmt.Sprintf("%.1f/100", *o.Score)
			if o.EffectiveWeight < 100 {
				score += fmt.Sprintf(i.tr("（权重 %d）", " (weight %d)"), o.EffectiveWeight)
			}
		}
		price := i.tr("无报价", "No quote")
		if o.Price > 0 {
			price = fmt.Sprintf(i.tr("%d p/笔", "%d p"), o.Price)
		}
		if !o.Fresh && !o.QuoteAt.IsZero() {
			price += i.tr(" · 过期", " · Stale")
		}
		line := fmt.Sprintf(i.tr("<b>%s</b> · <code>%s</code> · %s\n<i>质量 %s · %.0f%% 覆盖 · %s</i>", "<b>%s</b> · <code>%s</code> · %s\n<i>Quality %s · %.0f%% coverage · %s</i>"),
			esc(row.Rule.Slug), esc(price), esc(score), esc(i.ui(o.Quality.Grade.String())), 100*o.Quality.Coverage, esc(i.time(ctx, o.QuoteAt)))
		i.session.ScreenResults = append(i.session.ScreenResults, row.Rule)
		i.session.ScreenLines = append(i.session.ScreenLines, line)
	}
}

func (i *interaction) renderScreener(notice string) error {
	text := "🔥 <b>" + i.ui("市场机会") + "</b> · <code>" + esc(i.ui(poolLabel(i.session.ScreenPool))) + "</code>"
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
