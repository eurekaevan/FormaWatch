package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

type itemPrices struct {
	domain.Quote
	SellUnit, BuyUnit int
}

type itemQuote struct {
	Examples       []domain.Order
	Prices         itemPrices
	ByStatus       map[string]itemPrices
	At             time.Time
	Cached, Failed bool
}

func sourceLabel(source string) string {
	if source == "top" {
		return "/top 有限订单样本"
	}
	return "完整可见订单"
}

func filterDescription(r domain.Rule) string {
	crossplay := "关闭跨平台"
	if r.Crossplay {
		crossplay = "开启跨平台"
	}
	return fmt.Sprintf("%s · %s · %s · 库存 ≥%d · %s",
		strings.ToUpper(r.Platform), crossplay, filterStatus(r.Status), r.MinQuantity, sourceLabel(r.Query().Source))
}

func attributes(r domain.Rule) string {
	var text []string
	for _, a := range variants(market.CatalogItem{}, r) {
		if a.value != nil {
			text = append(text, fmt.Sprintf("%s %d", attributeLabel(a.key), *a.value))
		}
	}
	if r.Subtype != "" {
		text = append(text, "变体 "+trim(r.Subtype, 40))
	}
	return strings.Join(text, " · ")
}

func attributeLabel(key string) string {
	return map[string]string{"rank": "Rank", "charges": "充能次数", "amber_stars": "琥珀星", "cyan_stars": "青蓝星", "subtype": "变体"}[key]
}

func (i *interaction) openItem(ctx context.Context, item market.CatalogItem, back string) error {
	i.session.AnalysisSource, i.session.AnalysisUnit, i.session.AnalysisReturn = "", 0, ""
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	r, err := i.defaults(p, true)
	if err != nil {
		return err
	}
	r.Slug, r.ID = item.Slug, ""
	i.session.Item, i.session.ItemReturn, i.session.Quote = r, back, nil
	i.session.Draft, i.session.Revision = domain.Rule{}, 0
	i.session.ItemFilters = nil
	i.session.RuleReturn = ""
	return i.nextAttribute(ctx, item)
}

func (i *interaction) nextAttribute(ctx context.Context, item market.CatalogItem) error {
	r := &i.session.Item
	for _, a := range []struct {
		key   string
		max   *int
		value **int
	}{
		{"rank", item.MaxRank, &r.Rank}, {"charges", item.MaxCharges, &r.Charges},
		{"amber_stars", item.MaxAmberStars, &r.AmberStars}, {"cyan_stars", item.MaxCyanStars, &r.CyanStars},
	} {
		if a.max == nil {
			if *a.value != nil {
				*a.value = nil
				i.session.Quote = nil
			}
		} else if *a.value == nil || **a.value < 0 || **a.value > *a.max {
			*a.value = nil
			i.session.Quote = nil
			return i.attributePage(ctx, item, a.key)
		}
	}
	if len(item.Subtypes) == 0 {
		r.Subtype = ""
	} else if !slices.Contains(item.Subtypes, r.Subtype) {
		r.Subtype = ""
		i.session.Quote = nil
		return i.attributePage(ctx, item, "subtype")
	}
	if r.HasExtraVariant() {
		r.Source = "all"
	}
	i.recordVisit()
	return i.quoteItem(ctx, false)
}

func (i *interaction) attributePage(ctx context.Context, item market.CatalogItem, field string) error {
	title := "⚙️ <b>" + esc(displayName(item, i.locale(ctx))) + "</b>\n选择" + esc(attributeLabel(field))
	if i.english {
		title = "⚙️ <b>" + esc(displayName(item, "en")) + "</b>\nSelect " + i.ui(attributeLabel(field))
	}
	var rows [][]choice
	if field == "subtype" {
		for _, v := range item.Subtypes {
			rows = append(rows, []choice{button(v, "item-attr-value subtype "+v)})
		}
	} else {
		for _, a := range variants(item, i.session.Item) {
			if a.key != field || a.max == nil {
				continue
			}
			first := []choice{button("0", "item-attr-value "+field+" 0")}
			if *a.max > 0 {
				first = append(first, button(fmt.Sprint(*a.max), "item-attr-value "+field+" "+strconv.Itoa(*a.max)))
			}
			if *a.max > 1 {
				first = append(first, button("✏️ 其他等级", "item-attr-input "+field))
			}
			rows = append(rows, first)
			if i.english {
				title += fmt.Sprintf(" <i>(0–%d, or enter a number)</i>", *a.max)
			} else {
				title += fmt.Sprintf("<i>（0–%d，可直接输入数字）</i>", *a.max)
			}
			i.session.FilterDraft = field
		}
	}
	rows = append(rows, []choice{button("⬅ 返回", "item-back"), button("🏠 主菜单", "cmd start")})
	step := "item-attr"
	if field != "subtype" {
		step = "item-attr-input"
	}
	return i.view(title, step, rows...)
}

func (i *interaction) setAttribute(ctx context.Context, field, value string) error {
	r := i.session.Item
	item, err := i.item(ctx, r.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	if field == "subtype" {
		if !slices.Contains(item.Subtypes, value) {
			return i.say("请选择商品支持的变体。")
		}
		r.Subtype = value
	} else {
		n, ok := parseInt(value)
		valid := false
		for _, a := range variants(item, r) {
			if a.key == field && a.max != nil && ok && n >= 0 && n <= *a.max {
				valid = true
			}
		}
		if !valid {
			return i.say("请输入页面范围内的整数。")
		}
		if err := applyFields(&r, []string{field + "=" + value}); err != nil {
			return i.say(err.Error())
		}
	}
	i.session.Item, i.session.Quote = r, nil
	return i.nextAttribute(ctx, item)
}

func variantKey(r domain.Rule) string {
	value := func(p *int) string {
		if p == nil {
			return "-"
		}
		return strconv.Itoa(*p)
	}
	return strings.Join([]string{r.Slug, value(r.Rank), value(r.Charges), value(r.AmberStars), value(r.CyanStars), r.Subtype}, ":")
}

func (i *interaction) recordVisit() {
	r := i.session.Item
	if raw, err := json.Marshal(r); err == nil {
		i.collections = append(i.collections, storage.CollectionChange{Kind: "visit", Entry: variantKey(r), Body: string(raw)})
	}
}

func (i *interaction) loadItemQuote(ctx context.Context, fresh bool) {
	r := i.session.Item
	queryCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	sample, err := i.bot.Market.QuoteSnapshot(queryCtx, r.Query(), fresh)
	if err != nil {
		i.bot.marketError(ctx, err)
		if i.session.Quote == nil {
			if prior, ok := i.bot.Market.LastSnapshot(r.Query()); ok {
				i.session.Quote = summarizeItemQuote(r, prior)
			} else {
				i.session.Quote = &itemQuote{}
			}
		}
		i.session.Quote.Failed = true
		return
	}
	i.session.Quote = summarizeItemQuote(r, sample)
	i.recordPriceSample(ctx, r, sample)
}

func (i *interaction) recordPriceSample(ctx context.Context, r domain.Rule, sample market.Snapshot) {
	if err := i.bot.Store.RecordPriceSample(ctx, r, sample); err != nil && ctx.Err() == nil {
		i.bot.Log.Warn("save_quote_sample", "slug", r.Slug, "error", err)
	}
}

func summarizeItemQuote(r domain.Rule, sample market.Snapshot) *itemQuote {
	q := &itemQuote{At: sample.At, Cached: sample.Cached, ByStatus: make(map[string]itemPrices, 3)}
	all := r
	all.Status = "any"
	orders := slices.DeleteFunc(slices.Clone(sample.Orders), func(o domain.Order) bool {
		return !quoteEligible(all, o)
	})
	sortOrders(orders)
	for _, o := range orders {
		status := o.User.Status
		switch status {
		case "ingame", "online", "offline":
			group := q.ByStatus[status]
			group.add(o)
			q.ByStatus[status] = group
		}
		if !r.MatchesStatus(status) {
			continue
		}
		if q.Prices.add(o) <= 2 {
			q.Examples = append(q.Examples, o)
		}
	}
	return q
}

func quoteEligible(r domain.Rule, o domain.Order) bool {
	if r.WatchMode().Intelligent() {
		return r.SeriesOrder(o)
	}
	return r.Eligible(o)
}

// Orders are sorted best first, so the price and unit describe the same listing.
func (p *itemPrices) add(o domain.Order) int {
	if o.Side == "sell" {
		if p.Sell.Count == 0 {
			price := o.Platinum
			p.Sell.Min, p.SellUnit = &price, max(1, o.PerTrade)
		}
		p.Sell.Count++
		return p.Sell.Count
	}
	if p.Buy.Count == 0 {
		price := o.Platinum
		p.Buy.Max, p.BuyUnit = &price, max(1, o.PerTrade)
	}
	p.Buy.Count++
	return p.Buy.Count
}

func listingPrice(price *int, unit int, locale string) string {
	value := priceValue(price)
	if unit <= 1 {
		return value
	}
	if locale == "en" {
		return fmt.Sprintf("%s / %d items", value, unit)
	}
	return fmt.Sprintf("%s / %d 件", value, unit)
}

func sortOrders(orders []domain.Order) {
	slices.SortStableFunc(orders, func(a, b domain.Order) int {
		if a.Side != b.Side {
			return strings.Compare(b.Side, a.Side)
		}
		if a.Side == "buy" {
			return b.Platinum - a.Platinum
		}
		return a.Platinum - b.Platinum
	})
}

func (i *interaction) quoteItem(ctx context.Context, fresh bool) error {
	if i.bot.quotes != nil {
		i.quoteRequested, i.quoteFresh = true, fresh
		return i.itemPage(ctx, "正在获取挂牌价…")
	}
	i.loadItemQuote(ctx, fresh)
	return i.itemPage(ctx, "")
}

func (i *interaction) itemPage(ctx context.Context, notice string) error {
	r := i.session.Item
	item, err := i.item(ctx, r.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	attributesReady := validateItem(item, r) == nil
	if !attributesReady && i.session.RuleReturn == "" {
		return i.nextAttribute(ctx, item)
	}
	watches, err := i.bot.Store.ItemRules(ctx, r.Slug)
	if err != nil {
		return err
	}
	fav, err := i.bot.Store.HasCollection(ctx, i.key, "favorite", variantKey(r))
	if err != nil {
		return err
	}
	for _, update := range i.collections {
		if update.Kind == "favorite" && update.Entry == variantKey(r) {
			fav = !update.Remove
		}
	}
	locale := i.locale(ctx)
	text := "💎 <b>" + esc(displayName(item, locale)) + "</b>"
	if attr := attributes(r); attr != "" {
		text += " · <code>" + esc(attr) + "</code>"
	}
	var contact []choice
	q := i.session.Quote
	if q != nil {
		var quoteLines []string
		if !q.At.IsZero() {
			format := "💰 <b>最低卖价 %s</b> · <b>最高买价 %s</b>\n📊 有效卖单 <code>%d</code> · 买单 <code>%d</code>\n🕒 采集 <code>%s</code>"
			if locale == "en" {
				format = "💰 <b>Lowest ask %s</b> · <b>Highest bid %s</b>\n📊 Eligible sells <code>%d</code> · buys <code>%d</code>\n🕒 Collected <code>%s</code>"
			}
			heading := "当前筛选 · " + filterStatus(r.Status)
			if locale == "en" {
				heading = "Current filter · " + i.ui(filterStatus(r.Status))
			}
			quoteLines = append(quoteLines, "<b>"+esc(heading)+"</b>")
			line := fmt.Sprintf(format,
				listingPrice(q.Prices.Sell.Min, q.Prices.SellUnit, locale),
				listingPrice(q.Prices.Buy.Max, q.Prices.BuyUnit, locale),
				q.Prices.Sell.Count, q.Prices.Buy.Count, esc(i.time(ctx, q.At)))
			if q.Cached {
				line += " · <i>" + i.ui("缓存") + "</i>"
			}
			quoteLines = append(quoteLines, line)
			if !q.Failed && q.Prices.Sell.Count+q.Prices.Buy.Count == 0 {
				empty := "当前筛选条件下暂无订单。"
				if locale == "en" {
					empty = "No orders match the current filter."
				}
				quoteLines = append(quoteLines, "<i>"+empty+"</i>")
			}
			if q.ByStatus != nil {
				heading := "<b>平台状态挂牌价</b> · 全部状态"
				row := "%s · 最低卖价 %s（%d 单） · 最高买价 %s（%d 单）"
				labels := [3]string{"游戏内在线", "网站在线", "离线"}
				if locale == "en" {
					heading = "<b>Listings by market status · All statuses</b>"
					row = "%s · Lowest ask %s (%d) · Highest bid %s (%d)"
					labels = [3]string{"In game", "Online", "Offline"}
				}
				if r.Query().Source == "top" {
					if locale == "en" {
						heading += " · /top sample only"
					} else {
						heading += " · /top 有限样本"
					}
				}
				quoteLines = append(quoteLines, heading)
				for n, status := range []string{"ingame", "online", "offline"} {
					p := q.ByStatus[status]
					quoteLines = append(quoteLines, fmt.Sprintf(row, labels[n],
						listingPrice(p.Sell.Min, p.SellUnit, locale), p.Sell.Count,
						listingPrice(p.Buy.Max, p.BuyUnit, locale), p.Buy.Count))
				}
			}
		}
		if q.Failed {
			if q.At.IsZero() {
				quoteLines = append(quoteLines, i.ui("⚠️ 市场暂不可用，暂无有效报价。"))
			} else {
				quoteLines = append(quoteLines, i.ui("⚠️ 刷新失败，以上为上次报价。"))
			}
		}
		if len(quoteLines) > 0 {
			text += "\n\n<blockquote>" + strings.Join(quoteLines, "\n") + "</blockquote>"
		}
	}
	text += "\n<i>" + esc(i.filterLabel(r)) + "</i>"
	if notice != "" {
		text += "\n💬 <i>" + esc(i.ui(notice)) + "</i>"
	}
	if q != nil && !q.At.IsZero() && len(q.Examples) > 0 {
		var exampleLines []string
		for _, o := range q.Examples {
			badge := "🔴"
			if o.Side == "buy" {
				badge = "🟢"
			}
			exampleLines = append(exampleLines, fmt.Sprintf("%s %s <b>%s</b> · %s · %s · "+i.ui("库存")+" <code>%d</code>",
				badge, i.ui(sideLabel(o.Side)), listingPrice(&o.Platinum, o.PerTrade, locale), esc(trim(o.User.Name, 64)), esc(i.ui(statusLabel(o.User.Status))), o.Quantity))
		}
		text += "\n\n" + telegram.ExpandableQuote(fmt.Sprintf(i.ui("<b>📌 精选挂牌 · %d 条</b>\n"), len(exampleLines))+strings.Join(exampleLines, "\n"))
		now := time.Now()
		if !q.Failed && !q.At.After(now) && now.Sub(q.At) <= domain.QuoteFreshness {
			seen := make(map[string]bool, 2)
			for _, o := range q.Examples {
				if seen[o.Side] {
					continue
				}
				seen[o.Side] = true
				label := "📋 复制最低卖单"
				if o.Side == "buy" {
					label = "📋 复制最高买单"
				}
				if btn, ok := copyContact(label, domain.TradeCommand(item.Name("en"), o)); ok {
					contact = append(contact, btn)
				}
			}
		}
	}
	low := button("📉 盯新低价", "quick-low")
	candidate, err := i.quickRule(ctx, "sell", 0)
	if err != nil {
		return err
	}
	var count int
	var statusNotes []string
	for _, w := range watches {
		if variantKey(w) != variantKey(r) {
			continue
		}
		count++
		if w.EquivalentTo(candidate) && low.action == "quick-low" {
			low = ruleChoice(w, "📋 查看监控", "detail")
			statusNotes = append(statusNotes, "📉 新低价监控 · "+esc(lifecycleLabel(w)))
		}
	}
	favorite := "⭐ 收藏商品"
	if fav {
		favorite = "★ 取消收藏"
	}
	if count > 0 {
		statusNotes = append(statusNotes, fmt.Sprintf("📌 此交易变体有 %d 条监控。", count))
	}
	if !attributesReady {
		statusNotes = append(statusNotes, "<i>沿用原监控的属性范围。选择具体交易属性后可新建监控或收藏。</i>")
	}
	if len(statusNotes) > 0 {
		text += "\n\n" + strings.Join(statusNotes, "\n")
	}
	var rows [][]choice
	if len(contact) > 0 {
		rows = append(rows, contact)
	}
	if attributesReady {
		rows = append(rows,
			[]choice{low, button("🎯 设置目标价", "quick-target")},
			[]choice{button("🧠 智能监控", "intelligence-menu"), button("📊 市场分析", "analysis-menu")},
		)
	}
	rows = append(rows, []choice{button("📋 查看订单", "item-orders "+r.Query().Source+" 0"), button("📈 历史行情", "item-history"), button("🔄 刷新价格", "item-refresh")})
	filterRow := []choice{button("🎛 报价过滤", "item-filters")}
	if attributesReady {
		filterRow = append(filterRow, button(favorite, "favorite"), button("🗂 商品池", "screen-add"))
	}
	rows = append(rows, filterRow)
	extraRow := []choice{link("🌐 打开市场", itemURL(r.Slug))}
	if item.MaxRank != nil || item.MaxCharges != nil || item.MaxAmberStars != nil || item.MaxCyanStars != nil || len(item.Subtypes) > 0 {
		extraRow = append([]choice{button("⚙️ 切换属性", "item-attrs")}, extraRow...)
	}
	if count > 0 {
		extraRow = append([]choice{button("👁 查看已有监控", "item-watches")}, extraRow...)
	}
	rows = append(rows, extraRow, []choice{button("⬅ 返回", "item-back"), button("🏠 主菜单", "cmd start")})
	return i.view(text, "item", rows...)
}

func (i *interaction) quickRule(ctx context.Context, side string, target int) (domain.Rule, error) {
	p, err := i.preferences(ctx)
	if err != nil {
		return domain.Rule{}, err
	}
	r, err := i.defaults(p, false)
	if err != nil {
		return r, err
	}
	item := i.session.Item
	r.Slug, r.Side, r.Target, r.Enabled = item.Slug, side, target, true
	r.Rank, r.Charges, r.AmberStars, r.CyanStars, r.Subtype = item.Rank, item.Charges, item.AmberStars, item.CyanStars, item.Subtype
	if i.session.RuleReturn != "" {
		r.Platform, r.Crossplay, r.Status, r.MinQuantity, r.Source = item.Platform, item.Crossplay, item.Status, item.MinQuantity, item.Source
	}
	if len(i.session.ItemFilters) > 0 {
		if err := applyFields(&r, i.session.ItemFilters); err != nil {
			return r, err
		}
		if r.Platform == "switch" && r.Crossplay {
			if item.Platform != "" && item.Platform != "switch" {
				r.Platform = item.Platform
			} else {
				r.Crossplay = false
			}
		}
	}
	r.Mode = domain.Threshold
	if target == 0 {
		r.Mode, r.Source = domain.NewLow, "all"
	} else if r.HasExtraVariant() || r.Status == "offline" {
		r.Source = "all"
	}
	return r, nil
}

func (i *interaction) quickWatch(ctx context.Context, side string, target int) error {
	item, err := i.item(ctx, i.session.Item.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	r, err := i.quickRule(ctx, side, target)
	r.ID = "w-" + strings.ToLower(token())
	if err == nil {
		err = i.bot.Config.ValidateRule(r)
	}
	if err == nil {
		err = validateItem(item, r)
	}
	if err != nil {
		return i.say("未创建监控。" + err.Error())
	}
	r = i.withDefaultExecution(ctx, r)
	i.change = &storage.RuleChange{Rule: r, Unique: true, Limit: i.bot.Config.Telegram.MaxRules}
	i.session.Draft = domain.Rule{}
	fresh := r
	fresh.Revision = 1
	label := modeLabel(r)
	text := fmt.Sprintf("✅ <b>%s</b> · <code>%s</code>\n<blockquote>%s · 周期 <code>%s</code>", esc(displayName(item, i.locale(ctx))), esc(label), esc(i.filterLabel(r)), esc(r.Interval.String()))
	if target == 0 {
		text += "\n监控已创建，等待首次有效价格采样。</blockquote>"
	} else {
		text += fmt.Sprintf("\n监控已创建 · <b>目标 %d p</b></blockquote>", target)
	}
	locale := i.locale(ctx)
	i.resolveRule = func(existing domain.Rule) {
		// This renderer only uses the transaction's rule snapshot.
		_ = i.ruleConfirmation(existing, "📌 <b>"+esc(displayName(item, locale))+"</b>\n<blockquote>已有等价监控 · "+esc(lifecycleLabel(existing))+"</blockquote>", false)
	}
	return i.ruleConfirmation(fresh, text, true)
}

func (i *interaction) ruleConfirmation(r domain.Rule, text string, undo bool) error {
	rows := [][]choice{{ruleChoice(r, "📋 查看监控", "detail"), ruleChoice(r, "⚙️ 调整设置", "edit")}}
	if r.Lifecycle() == "paused" {
		rows = append(rows, []choice{ruleChoice(r, "▶ 恢复监控", "resume")})
	}
	if r.Lifecycle() == "completed" {
		rows = append(rows, []choice{ruleChoice(r, "🔄 重新激活", "reactivate")})
	}
	back := []choice{button("⬅ 返回商品", "item")}
	if undo {
		back = append(back, button("↩ 撤销创建", "quick-undo "+r.ID+" "+strconv.FormatInt(r.Revision, 10)+" unwatch"))
	}
	rows = append(rows, back, []choice{button("🏠 主菜单", "cmd start")})
	return i.view(text, "quick-done", rows...)
}

func (i *interaction) orderRule() domain.Rule {
	if i.orderExact {
		return i.analysisRule()
	}
	r := i.session.Item
	if r.WatchMode() == domain.NewLow || i.orderSource == "all" || r.HasExtraVariant() || r.Status == "offline" {
		r.Source = "all"
	} else if i.orderSource == "top" {
		r.Source = "top"
	}
	return r
}

func (i *interaction) loadOrders(ctx context.Context) {
	r := i.orderRule()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	sample, err := i.bot.Market.QuoteSnapshot(ctx, r.Query(), false)
	if err != nil {
		i.bot.marketError(ctx, err)
		i.orderFailed = true
		return
	}
	i.orderSample = sample
	i.recordPriceSample(ctx, r, sample)
}

func (i *interaction) ordersPage(ctx context.Context, source string, page int) error {
	i.orderSource, i.orderPage = source, page
	if i.bot.quotes != nil {
		i.orderRequested = true
		return i.view("⏳ <b>正在获取订单…</b>", "orders-loading", []choice{button("⬅ 返回商品", "item"), button("🏠 主菜单", "cmd start")})
	}
	i.loadOrders(ctx)
	return i.renderOrders(ctx, "")
}

func (i *interaction) renderOrders(ctx context.Context, notice string) error {
	r, page, source, sample := i.orderRule(), i.orderPage, i.orderSource, i.orderSample
	command := "item-orders"
	if i.orderExact {
		command = "analysis-orders"
	}
	if i.orderFailed || notice != "" {
		if notice == "" {
			notice = "暂时无法获取订单。"
		}
		return i.view("⚠️ <b>"+esc(notice)+"</b>", "item-orders", []choice{button("🔄 重试", command+" "+source+" "+strconv.Itoa(page)), button("⬅ 返回商品", "item")})
	}
	orders := slices.DeleteFunc(slices.Clone(sample.Orders), func(o domain.Order) bool {
		if i.orderExact {
			return !r.SeriesOrder(o) || o.Quantity < r.TradeUnit()
		}
		return !quoteEligible(r, o)
	})
	sortOrders(orders)
	start, end, last := pageBounds(len(orders), page, 6)
	page = min(max(page, 0), last)
	item, err := i.item(ctx, r.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	locale := i.locale(ctx)
	text := fmt.Sprintf("📋 <b>%s</b> · <code>%d</code> 条 · %d/%d 页\n<i>%s · 采集 %s",
		esc(displayName(item, locale)), len(orders), page+1, last+1, esc(sourceLabel(r.Query().Source)), esc(i.time(ctx, sample.At)))
	if sample.Cached {
		text += " · 缓存"
	}
	text += "</i>"
	var rows [][]choice
	var copies []choice
	var lines []string
	for n, o := range orders[start:end] {
		badge := "🔴"
		if o.Side == "buy" {
			badge = "🟢"
		}
		lines = append(lines, fmt.Sprintf("%d. %s %s <b>%s</b> · %s · %s · 库存 <code>%d</code>",
			start+n+1, badge, i.ui(sideLabel(o.Side)), listingPrice(&o.Platinum, o.PerTrade, locale), esc(trim(o.User.Name, 64)), esc(i.ui(statusLabel(o.User.Status))), o.Quantity))
		trade := domain.TradeCommand(item.Name("en"), o)
		if btn, ok := copyContact(fmt.Sprintf("复制 #%d · %s %d p", start+n+1, sideLabel(o.Side), o.Platinum), trade); ok {
			copies = append(copies, btn)
			if len(copies) == 2 {
				rows = append(rows, copies)
				copies = nil
			}
		}
	}
	if len(copies) > 0 {
		rows = append(rows, copies)
	}
	if len(orders) == 0 {
		text += "\n\n<i>没有符合筛选条件的订单。</i>"
	} else {
		text += "\n\n<blockquote>" + strings.Join(lines, "\n") + "</blockquote>"
	}
	navRow := []choice{button("⬅ 返回商品", "item")}
	if i.orderExact {
		navRow = append([]choice{button("📊 市场分析", "analysis-menu")}, navRow...)
	} else if r.Source != "all" {
		navRow = append([]choice{button("📋 完整可见订单", "item-orders all 0")}, navRow...)
	} else if r.WatchMode() != domain.NewLow && !r.HasExtraVariant() && r.Status != "offline" {
		navRow = append([]choice{button("⚡ 有限样本", "item-orders top 0")}, navRow...)
	}
	rows = append(rows, pager(page, last, command+" "+source+" "), navRow)
	return i.view(text, "item-orders", rows...)
}

func (i *interaction) applyQuoteFilter(ctx context.Context, fields []string) error {
	r := i.session.Item
	if !r.WatchMode().Intelligent() {
		r.ID, r.Mode, r.Side, r.Target = "quote", domain.Threshold, "sell", 1
		r.PerTrade, r.Signal = 0, domain.SignalPolicy{}
	}
	r.Execution, r.Priority = "", 0
	for _, field := range fields {
		key, _, _ := strings.Cut(field, "=")
		if !slices.Contains([]string{"platform", "crossplay", "status", "min_quantity", "source"}, key) {
			return i.say("请选择报价过滤条件。")
		}
	}
	err := applyFields(&r, fields)
	if err == nil {
		err = i.bot.Config.ValidateRule(r)
	}
	item, itemErr := i.item(ctx, r.Slug)
	if itemErr != nil {
		return i.say(itemErr.Error())
	}
	if err == nil && i.session.RuleReturn == "" {
		err = validateItem(item, r)
	} else if err == nil && r.Source == "top" && r.HasExtraVariant() {
		err = fmt.Errorf("该属性组合需使用 source=all。")
	}
	if err != nil {
		return i.say(err.Error())
	}
	for _, field := range fields {
		key, _, _ := strings.Cut(field, "=")
		i.session.ItemFilters = slices.DeleteFunc(i.session.ItemFilters, func(v string) bool { return strings.HasPrefix(v, key+"=") })
		i.session.ItemFilters = append(i.session.ItemFilters, field)
	}
	i.session.AnalysisSource = ""
	i.session.Item, i.session.Quote = r, nil
	return i.quoteItem(ctx, false)
}

func (i *interaction) itemAction(ctx context.Context, kind, arg string) error {
	r := i.session.Item
	switch kind {
	case "item":
		return i.itemPage(ctx, "")
	case "item-refresh":
		return i.quoteItem(ctx, true)
	case "item-back":
		if i.session.Step == "item-attr-input" || i.session.Step == "item-attr" {
			item, err := i.item(ctx, r.Slug)
			if err == nil && validateItem(item, r) == nil {
				return i.itemPage(ctx, "")
			}
		}
		if i.session.ItemReturn == "" {
			return i.command(ctx, "start", nil)
		}
		return i.action(ctx, i.session.ItemReturn)
	case "item-open":
		item, err := i.item(ctx, arg)
		if err != nil {
			return i.say(err.Error())
		}
		return i.openItem(ctx, item, "cmd list")
	case "item-attrs", "item-attr":
		item, err := i.item(ctx, r.Slug)
		if err != nil {
			return i.say(err.Error())
		}
		if arg != "" {
			return i.attributePage(ctx, item, arg)
		}
		var rows [][]choice
		for _, v := range variants(item, r) {
			if v.max != nil {
				rows = append(rows, []choice{button(attributeLabel(v.key), "item-attr "+v.key)})
			}
		}
		if len(item.Subtypes) > 0 {
			rows = append(rows, []choice{button("变体", "item-attr subtype")})
		}
		return i.view("⚙️ <b>选择要调整的交易属性</b>", "item-attrs", append(rows, []choice{button("⬅ 返回商品", "item")})...)
	case "item-attr-value":
		key, value, _ := strings.Cut(arg, " ")
		return i.setAttribute(ctx, key, value)
	case "item-attr-input":
		i.session.FilterDraft = arg
		return i.view("✏️ <b>输入属性数值</b>\n<i>请输入所选属性的数值。</i>", "item-attr-input", []choice{button("⬅ 返回", "item-attr "+arg)})
	case "item-orders":
		source, num, _ := strings.Cut(arg, " ")
		page, _ := parseInt(num)
		return i.ordersPage(ctx, source, page)
	case "item-filters":
		return i.view("🎛 <b>报价过滤</b>\n<blockquote>"+esc(i.filterLabel(r))+"</blockquote>",
			"item-filters",
			[]choice{button(markSelected(r.Platform == "pc", "PC"), "item-filter platform=pc"),
				button(markSelected(r.Platform == "ps4", "PlayStation"), "item-filter platform=ps4"),
				button(markSelected(r.Platform == "xbox", "Xbox"), "item-filter platform=xbox"),
				button(markSelected(r.Platform == "switch", "Switch"), "item-filter platform=switch crossplay=false"),
				button(markSelected(r.Platform == "mobile", "移动端"), "item-filter platform=mobile")},
			[]choice{button(markSelected(r.Crossplay, "开启跨平台"), "item-filter crossplay=true"),
				button(markSelected(!r.Crossplay, "关闭跨平台"), "item-filter crossplay=false"),
				button("📦 最低库存", "item-filter-input")},
			[]choice{button(markSelected(r.Status == "ingame", "游戏内"), "item-filter status=ingame"),
				button(markSelected(r.Status == "online", "在线"), "item-filter status=online"),
				button(markSelected(r.Status == "any", "不限"), "item-filter status=any"),
				button(markSelected(r.Status == "offline", "离线"), "item-filter status=offline source=all")},
			[]choice{button(markSelected(r.Source == "all", "完整可见订单"), "item-filter source=all"),
				button(markSelected(r.Source == "top", "有限样本"), "item-filter source=top"),
				button("⬅ 返回商品", "item")})
	case "item-filter-input":
		i.session.FilterDraft = "min_quantity"
		return i.view("📦 <b>最低库存件数</b>\n<i>请输入最低库存件数（1–9999）。</i>", "item-filter-input", backCancel("item-filters"))
	case "item-filter":
		return i.applyQuoteFilter(ctx, strings.Fields(arg))
	case "quick-low":
		return i.quickWatch(ctx, "sell", 0)
	case "advanced-watch":
		draft, err := i.quickRule(ctx, "sell", 1)
		if err != nil {
			return err
		}
		draft.ID = "w-" + strings.ToLower(token())
		i.session.Mode, i.session.Draft, i.session.ThresholdSource = "watch", draft, draft.Source
		return i.watchMode()
	case "quick-target":
		return i.view("🎯 <b>设置目标价</b>\n<i>请选择你的交易方向：</i>", "quick-target",
			[]choice{button("🟢 我要买入 · 卖价 ≤ 目标价", "quick-side sell"), button("🔵 我要卖出 · 买价 ≥ 目标价", "quick-side buy")},
			[]choice{button("⚙️ 高级创建", "advanced-watch"), button("⬅ 返回商品", "item")})
	case "quick-side":
		i.session.Draft = domain.Rule{Side: arg}
		return i.view("🎯 <b>输入目标价格</b>\n<i>请输入目标白金价格（1–900000 p）。</i>", "quick-price", backCancel("quick-target"))
	case "quick-undo":
		id, rev, _ := ruleButton(arg)
		r, err := i.rule(ctx, id)
		if err != nil {
			return err
		}
		if r.ID == "" || r.Revision != rev {
			return i.say("创建后规则已变更，无法撤销。")
		}
		i.change = &storage.RuleChange{Rule: r, Delete: true}
		return i.view("↩ <b>已撤销本次创建。</b>", "quick-done", []choice{button("⬅ 返回商品", "item"), button("🏠 主菜单", "cmd start")})
	case "item-watches":
		return i.rules(ctx, 0, "item-watches")
	default:
		return i.collectionAction(ctx, kind, arg)
	}
}
