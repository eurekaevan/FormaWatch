package bot

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/storage"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)

func itemURL(slug string) string { return "https://warframe.market/items/" + url.PathEscape(slug) }
func trim(value string, limit int) string {
	r := []rune(strings.Join(strings.Fields(value), " "))
	return string(r[:min(len(r), limit)])
}
func (b *Bot) query(slug string, rank *int, source string) domain.Query {
	return domain.Rule{Slug: slug, Rank: rank, Source: source, Platform: b.Config.Market.Platform,
		Crossplay: b.Config.Market.Crossplay, Language: b.Config.Market.Language}.Query()
}

func (i *interaction) locale(ctx context.Context) string {
	p, err := i.preferences(ctx)
	if err == nil && p.Locale != "" {
		return p.Locale
	}
	return i.bot.Config.Telegram.DefaultLocale
}
func displayName(item market.CatalogItem, locale string) string {
	name, en := trim(item.Name("zh-hans"), 120), trim(item.Name("en"), 120)
	if item.Languages["zh-hans"].Name == "" || name == en {
		return en
	}
	if locale == "en" {
		return en + " / " + name
	}
	return name + " / " + en
}

func (i *interaction) item(ctx context.Context, slug string) (market.CatalogItem, error) {
	if !slugPattern.MatchString(slug) {
		return market.CatalogItem{}, fmt.Errorf("%s", i.tr("请输入有效的商品 slug，或使用 /search。", "Enter a valid item slug, or use /search."))
	}
	item, err := i.bot.Store.CatalogItem(ctx, slug)
	if err != nil {
		return item, fmt.Errorf("%s", i.tr("本地商品目录读取失败。", "Failed to read local item catalog."))
	}
	if item.ID != "" {
		return item, nil
	}
	lookup, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	item, err = i.bot.Market.CatalogItem(lookup, i.bot.query(slug, nil, "all"))
	if err != nil {
		i.bot.marketError(ctx, err)
		return item, fmt.Errorf("%s", i.tr("商品不存在或市场暂时不可用。可使用 /search 查询本地目录。", "Item not found or market unavailable. Use /search to browse the local catalog."))
	}
	if err = i.bot.Store.RememberCatalogItem(ctx, item); err != nil {
		return item, fmt.Errorf("%s", i.tr("本地商品目录写入失败。", "Failed to save item to local catalog."))
	}
	return item, nil
}

func normalized(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}
func relevance(needle, name string) int {
	switch {
	case name == needle:
		return 0
	case strings.HasPrefix(name, needle):
		return 1
	case strings.Contains(name, needle):
		return 2
	case len([]rune(needle)) >= 4 && fuzzy(needle, name):
		return 3
	}
	return 4
}

// A small edit-distance window against prefixes and shorter names.
func fuzzy(needle, name string) bool {
	a, b := []rune(needle), []rune(name)
	if len(a) > 48 || len(b) < len(a)-1 {
		return false
	}
	b = b[:min(len(b), len(a)+1)]
	var prev, cur [50]int
	for j := range len(b) + 1 {
		prev[j] = j
	}
	for n, r := range a {
		cur[0] = n + 1
		for j, c := range b {
			cost := 1
			if r == c {
				cost = 0
			}
			cur[j+1] = min(prev[j]+cost, prev[j+1]+1, cur[j]+1)
		}
		prev, cur = cur, prev
	}
	for n := len(a) - 1; n <= len(b); n++ {
		if prev[n] <= 1 {
			return true
		}
	}
	return false
}

func matchItems(items []market.CatalogItem, query string) []market.CatalogItem {
	needle := normalized(query)
	if needle == "" {
		return nil
	}
	type match struct {
		item  market.CatalogItem
		score int
	}
	var found []match
	for _, item := range items {
		score := relevance(needle, normalized(item.Slug))
		for _, lang := range []string{"en", "zh-hans"} {
			score = min(score, relevance(needle, normalized(item.Languages[lang].Name)))
		}
		if score < 4 {
			found = append(found, match{item, score})
		}
	}
	slices.SortFunc(found, func(a, b match) int {
		if a.score != b.score {
			return a.score - b.score
		}
		return strings.Compare(a.item.Slug, b.item.Slug)
	})
	result := make([]market.CatalogItem, 0, len(found))
	for _, f := range found {
		result = append(result, f.item)
	}
	return result
}

func (i *interaction) searchInput() error {
	title := "🔍 <b>搜索商品</b>\n<i>请输入商品中英文名称或 slug。</i>"
	if i.session.Mode == "watch" {
		title = "🔔 <b>添加监控 · 搜索商品</b>\n<i>请输入商品中英文名称或 slug。</i>"
	}
	if i.english {
		title = "🔍 <b>Search items</b>"
		if i.session.Mode == "watch" {
			title = "🔔 <b>Add watch · Search items</b>"
		}
		title += "\n<i>Enter a Chinese or English item name or slug.</i>"
	}
	return i.view(title, "search-input", []choice{button("🕘 最近搜索", "collection search 0"), button("🏠 主菜单", "cmd start"), button("✖ 取消", "cmd cancel")})
}
func (i *interaction) search(ctx context.Context, query string, page int) error {
	i.session.Search, i.session.Page = query, page
	if len([]rune(query)) > 64 || normalized(query) == "" {
		return i.say("请输入 1–64 个有效字符。")
	}
	items, err := i.bot.Store.Catalog(ctx)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return i.view(i.tr(
			"📦 <b>本地商品目录尚未同步</b>\n<i>已知 slug 可直接使用</i> <code>/price slug</code> <i>查询。</i>",
			"📦 <b>Local item catalog not synced yet</b>\n<i>If you know the slug, run</i> <code>/price slug</code>.",
		), "search-input",
			[]choice{button("🔄 刷新目录", "refresh"), button("🏠 主菜单", "cmd start")})
	}
	found := matchItems(items, query)
	if len(found) == 0 {
		if i.english {
			return i.view("🔍 <b>No matches</b>\n<i>Try another name for </i><code>"+esc(query)+"</code>", "search-input", []choice{button("🔄 刷新目录", "refresh"), button("🕘 最近搜索", "collection search 0"), button("🏠 主菜单", "cmd start")})
		}
		return i.view("🔍 <b>未找到匹配商品</b>\n<i>没有匹配</i> <code>"+esc(query)+"</code> <i>的商品，请更换关键词重试。</i>", "search-input",
			[]choice{button("🔄 刷新目录", "refresh"), button("🕘 最近搜索", "collection search 0"), button("🏠 主菜单", "cmd start")})
	}
	if page == 0 && !i.session.Returning {
		i.collections = append(i.collections, storage.CollectionChange{Kind: "search", Entry: normalized(query), Body: query})
	}
	if i.session.Mode != "watch" && page == 0 && !i.session.Returning {
		needle := normalized(query)
		var exact []market.CatalogItem
		for _, item := range found {
			if normalized(item.Slug) == needle || normalized(item.Name("en")) == needle || normalized(item.Name("zh-hans")) == needle {
				exact = append(exact, item)
			}
		}
		if len(exact) == 1 {
			return i.openItem(ctx, exact[0], "search-input")
		}
	}
	start, end, last := pageBounds(len(found), page, i.bot.Config.Telegram.SearchPageSize)
	page = min(max(page, 0), last)
	i.session.Page = page
	rows := make([][]choice, 0, 12)
	locale := i.locale(ctx)
	for _, item := range found[start:end] {
		rows = append(rows, []choice{button(displayName(item, locale), "choose "+item.Slug)})
	}
	rows = append(rows, pager(page, last, "search "), []choice{button("🔍 重新搜索", "search-input"), button("✖ 取消", "cmd cancel")})
	title := fmt.Sprintf("🔍 <b>搜索结果</b> · <code>%s</code>\n<i>共 %d 项 · 第 %d/%d 页，点击下方商品查看详情：</i>", esc(query), len(found), page+1, last+1)
	if locale == "en" {
		title = fmt.Sprintf("🔍 <b>Search</b> · <code>%s</code>\n<i>%d items · Page %d/%d</i>", esc(query), len(found), page+1, last+1)
	}
	return i.view(title, "search-results", rows...)
}

func pageBounds(n, page, size int) (int, int, int) {
	size = max(size, 1)
	last := max(n-1, 0) / size
	start := min(max(page, 0), last) * size
	return start, min(start+size, n), last
}
func pager(page, last int, command string) []choice {
	var row []choice
	if page > 0 {
		row = append(row, button("◀ 上一页", command+strconv.Itoa(page-1)))
	}
	if page < last {
		row = append(row, button("下一页 ▶", command+strconv.Itoa(page+1)))
	}
	return row
}

func (i *interaction) chooseItem(ctx context.Context, item market.CatalogItem) error {
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	r, err := i.defaults(p, false)
	if err != nil {
		return err
	}
	r.ID, r.Slug = "w-"+strings.ToLower(token()), item.Slug
	i.session.Draft, i.session.ThresholdSource = r, r.Source
	return i.rankView(ctx)
}

func (i *interaction) rankView(ctx context.Context) error {
	item, err := i.item(ctx, i.session.Draft.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	if item.MaxRank == nil {
		return i.nextVariant(ctx, item)
	}
	var rows [][]choice
	if *item.MaxRank <= 20 {
		for n := 0; n <= *item.MaxRank; n++ {
			if n%5 == 0 {
				rows = append(rows, nil)
			}
			rows[len(rows)-1] = append(rows[len(rows)-1], button(strconv.Itoa(n), "rank "+strconv.Itoa(n)))
		}
	}
	rows = append(rows, backCancel(i.searchBack()))
	return i.view(fmt.Sprintf(i.tr("⭐ <b>%s</b>\n<i>请选择 Rank <code>0–%d</code>，也可直接输入数字。</i>", "⭐ <b>%s</b>\n<i>Choose Rank <code>0–%d</code> or send a number.</i>"), esc(displayName(item, i.locale(ctx))), *item.MaxRank), "rank", rows...)
}
func (i *interaction) selectRank(ctx context.Context, input string) error {
	r := i.session.Draft
	item, err := i.item(ctx, r.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	n, ok := parseInt(input)
	if item.MaxRank == nil {
		return i.say(i.tr("该商品没有 Rank，请省略 Rank 参数。", "This item has no Rank; omit the rank parameter."))
	}
	if !ok || n < 0 || n > *item.MaxRank {
		return i.say(fmt.Sprintf(i.tr("请输入 0–%d 的 Rank。", "Enter a Rank from 0 to %d."), *item.MaxRank))
	}
	i.session.Draft.Rank = &n
	return i.nextVariant(ctx, item)
}

type variantField struct {
	key   string
	max   *int
	value *int
}

func variants(item market.CatalogItem, r domain.Rule) []variantField {
	return []variantField{{"rank", item.MaxRank, r.Rank}, {"charges", item.MaxCharges, r.Charges},
		{"amber_stars", item.MaxAmberStars, r.AmberStars}, {"cyan_stars", item.MaxCyanStars, r.CyanStars}}
}
func validateItem(item market.CatalogItem, r domain.Rule) error {
	return validateItemLocalized(item, r, false)
}
func validateItemLocalized(item market.CatalogItem, r domain.Rule, english bool) error {
	if r.PerTrade > 1 && (item.BulkTradable == nil || !*item.BulkTradable) {
		if english {
			return fmt.Errorf("this item does not support per_trade greater than 1")
		}
		return fmt.Errorf("此商品不支持 per_trade 大于 1。")
	}
	for _, field := range variants(item, r) {
		switch {
		case field.max == nil && field.value != nil:
			if english {
				return fmt.Errorf("item does not support %s", field.key)
			}
			return fmt.Errorf("商品不支持 %s。", field.key)
		case field.max != nil && (field.value == nil || *field.value < 0 || *field.value > *field.max):
			if english {
				return fmt.Errorf("specify %s (0–%d)", field.key, *field.max)
			}
			return fmt.Errorf("请指定 %s（0–%d）。", field.key, *field.max)
		}
	}
	if (len(item.Subtypes) > 0 && !slices.Contains(item.Subtypes, r.Subtype)) || (len(item.Subtypes) == 0 && r.Subtype != "") {
		if english {
			return fmt.Errorf("choose a supported subtype for this item")
		}
		return fmt.Errorf("请选择商品支持的 subtype。")
	}
	if r.Source == "top" && r.HasExtraVariant() {
		if english {
			return fmt.Errorf("this variant combination requires source=all")
		}
		return fmt.Errorf("该属性组合需使用 source=all。")
	}
	return nil
}
func (i *interaction) validateItem(item market.CatalogItem, r domain.Rule) error {
	return validateItemLocalized(item, r, i.english)
}
func (i *interaction) nextVariant(ctx context.Context, item market.CatalogItem) error {
	r := &i.session.Draft
	var instructions []string
	var rows [][]choice
	for _, v := range variants(item, *r) {
		if v.key != "rank" && v.max != nil && v.value == nil {
			instructions = append(instructions, fmt.Sprintf(i.tr("%s=0（范围 0–%d）", "%s=0 (range 0–%d)"), v.key, *v.max))
			label := i.ui(attributeLabel(v.key))
			row := []choice{button(label+" 0", "variant "+v.key+"=0")}
			if *v.max > 0 {
				row = append(row, button(fmt.Sprintf("%s %d", label, *v.max), fmt.Sprintf("variant %s=%d", v.key, *v.max)))
			}
			rows = append(rows, row)
		}
	}
	if len(item.Subtypes) > 0 && r.Subtype == "" {
		instructions = append(instructions, "subtype="+strings.Join(item.Subtypes, " / "))
		for _, sub := range item.Subtypes {
			rows = append(rows, []choice{button(sub, "variant subtype="+sub)})
		}
	}
	if len(instructions) > 0 {
		back := "rank-view"
		if item.MaxRank == nil {
			back = i.searchBack()
		}
		rows = append(rows, backCancel(back))
		return i.view(i.tr(
			"⚙️ <b>选择或输入商品属性</b>\n<i>可点击下方快捷选项，或发送以空格分隔的 字段=值：</i>\n<blockquote>",
			"⚙️ <b>Choose or enter item attributes</b>\n<i>Tap a quick option below or send space-separated key=value pairs:</i>\n<blockquote>",
		)+esc(strings.Join(instructions, "\n"))+"</blockquote>", "variant", rows...)
	}
	if r.HasExtraVariant() {
		r.Source = "all"
		i.session.ThresholdSource = "all"
	}
	if err := i.validateItem(item, *r); err != nil {
		return i.say(err.Error())
	}
	return i.watchMode()
}
func (i *interaction) variant(ctx context.Context, input string) error {
	r := i.session.Draft
	item, err := i.item(ctx, r.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	if sub, ok := strings.CutPrefix(strings.TrimSpace(input), "subtype="); ok && !strings.Contains(sub, "=") {
		r.Subtype = sub
	} else {
		fields := strings.Fields(input)
		for _, field := range fields {
			key, _, _ := strings.Cut(field, "=")
			if !slices.Contains([]string{"charges", "subtype", "amber_stars", "cyan_stars"}, key) {
				return i.say(i.tr("请输入所列的交易属性。", "Enter one of the listed variant attributes."))
			}
		}
		if err := applyFields(&r, fields); err != nil {
			return i.say(i.formatRuleError(err))
		}
	}
	r.Source = "all"
	if len(item.Subtypes) > 0 && r.Subtype != "" && !slices.Contains(item.Subtypes, r.Subtype) {
		return i.say(i.tr("请选择商品支持的 subtype。", "Choose a supported subtype for this item."))
	}
	for _, field := range variants(item, r) {
		if field.max == nil && field.value != nil {
			return i.say(fmt.Sprintf(i.tr("商品不支持 %s。", "Item does not support %s."), field.key))
		}
		if field.max != nil && field.value != nil && (*field.value < 0 || *field.value > *field.max) {
			return i.say(fmt.Sprintf(i.tr("请指定 %s（0–%d）。", "Specify %s (0–%d)."), field.key, *field.max))
		}
	}
	i.session.Draft = r
	return i.nextVariant(ctx, item)
}

func (i *interaction) searchBack() string {
	if i.session.Search != "" {
		return "search " + strconv.Itoa(i.session.Page)
	}
	return "search-input"
}

func (i *interaction) attributeBack(ctx context.Context) error {
	r := &i.session.Draft
	if i.session.Item.Slug != "" && i.session.Item.Slug == r.Slug {
		i.session.Mode = ""
		i.session.Draft = domain.Rule{}
		return i.itemPage(ctx, "")
	}
	if r.HasExtraVariant() {
		r.Charges, r.AmberStars, r.CyanStars, r.Subtype = nil, nil, nil, ""
		item, err := i.item(ctx, r.Slug)
		if err != nil {
			return i.say(err.Error())
		}
		return i.nextVariant(ctx, item)
	}
	if r.Rank != nil {
		return i.rankView(ctx)
	}
	if i.session.Search != "" {
		return i.search(ctx, i.session.Search, i.session.Page)
	}
	if i.session.Item.Slug != "" {
		return i.itemPage(ctx, "")
	}
	return i.searchInput()
}
