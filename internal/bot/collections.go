package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"formawatch/internal/domain"
	"formawatch/internal/storage"
)

func (i *interaction) collectionAction(ctx context.Context, kind, arg string) error {
	switch kind {
	case "favorite":
		r := i.session.Item
		key := variantKey(r)
		has, err := i.bot.Store.HasCollection(ctx, i.key, "favorite", key)
		if err != nil {
			return err
		}
		body, err := json.Marshal(r)
		if err != nil {
			return err
		}
		i.collections = append(i.collections, storage.CollectionChange{Kind: "favorite", Entry: key, Body: string(body), Remove: has})
		notice := i.tr("已收藏此交易变体。", "Variant added to favorites.")
		if has {
			notice = i.tr("已取消收藏。", "Removed from favorites.")
		}
		i.keepPage = true
		if i.loading {
			i.result.Toast = notice
			notice = i.tr("正在获取挂牌价…", "Fetching prices…")
		}
		return i.itemPage(ctx, notice)
	case "collection":
		group, n, _ := strings.Cut(arg, " ")
		page, _ := parseInt(n)
		return i.collectionPage(ctx, group, page)
	case "collection-open", "collection-remove":
		group, n, _ := strings.Cut(arg, " ")
		index, ok := parseInt(n)
		if !ok || index < 0 || index >= len(i.session.Collection) {
			return i.say(i.tr("记录已经失效。", "Entry expired."))
		}
		entry := i.session.Collection[index]
		if kind == "collection-remove" {
			i.collections = append(i.collections, storage.CollectionChange{Kind: group, Entry: entry.Entry, Remove: true})
			return i.collectionPage(ctx, group, i.session.Page)
		}
		if group == "search" {
			i.session.Mode = "search"
			return i.search(ctx, entry.Body, 0)
		}
		var saved domain.Rule
		if err := json.Unmarshal([]byte(entry.Body), &saved); err != nil {
			i.bot.Log.Warn("telegram_corrupt_collection_entry", "group", group, "entry", entry.Entry, "error", err)
			return i.say(i.tr("记录已损坏，无法打开。", "Entry is corrupted and cannot be opened."))
		}
		item, err := i.item(ctx, saved.Slug)
		if err != nil {
			return i.say(err.Error())
		}
		p, err := i.preferences(ctx)
		if err != nil {
			return err
		}
		r, err := i.defaults(p, true)
		if err != nil {
			return err
		}
		r.Slug, r.Rank, r.Charges, r.AmberStars, r.CyanStars, r.Subtype = saved.Slug, saved.Rank, saved.Charges, saved.AmberStars, saved.CyanStars, saved.Subtype
		i.session.Item, i.session.ItemReturn, i.session.Quote = r, "collection "+group+" "+strconv.Itoa(i.session.Page), nil
		i.session.Draft, i.session.Revision = domain.Rule{}, 0
		i.session.AnalysisSource, i.session.AnalysisUnit, i.session.AnalysisReturn = "", 0, ""
		i.session.ItemFilters, i.session.RuleReturn = nil, ""
		return i.nextAttribute(ctx, item)
	case "clear-search":
		return i.view(i.tr("🗑 <b>清除最近搜索和访问记录？</b>", "🗑 <b>Clear recent searches and viewed items?</b>"), "clear-search", []choice{button("✅ 确认清除", "clear-search-confirm"), button("⬅ 返回", "collection search 0")})
	case "clear-search-confirm":
		for _, group := range []string{"search", "visit"} {
			i.collections = append(i.collections, storage.CollectionChange{Kind: group, Clear: true})
		}
		return i.view(i.tr("✅ <b>已清除最近搜索和访问记录。</b>", "✅ <b>Cleared recent searches and viewed items.</b>"), "collection", []choice{button("🔍 搜索商品", "cmd search"), button("🏠 主菜单", "cmd start")})
	}
	return nil
}

func (i *interaction) collectionPage(ctx context.Context, group string, page int) error {
	size := max(i.bot.Config.Telegram.SearchPageSize, 1)
	page = max(page, 0)
	removed := map[string]bool{}
	for _, change := range i.collections {
		if change.Remove && change.Kind == group {
			removed[change.Entry] = true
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
		return i.collectionPage(ctx, group, page-1)
	}
	title := map[string]string{"favorite": "⭐ <b>收藏商品</b>", "search": "🕘 <b>最近搜索</b>", "visit": "👁 <b>最近访问</b>"}[group]
	if i.english {
		title = map[string]string{"favorite": "⭐ <b>Favorites</b>", "search": "🕘 <b>Recent searches</b>", "visit": "👁 <b>Recently viewed</b>"}[group]
	}
	var rows [][]choice
	validEntries := make([]storage.CollectionEntry, 0, len(entries))
	for _, entry := range entries {
		label := entry.Body
		if group != "search" {
			var r domain.Rule
			if err := json.Unmarshal([]byte(entry.Body), &r); err != nil {
				i.bot.Log.Warn("telegram_corrupt_collection_entry", "group", group, "entry", entry.Entry, "error", err)
				continue
			}
			item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
			if err != nil {
				return err
			}
			label = r.Slug
			if item.ID != "" {
				label = displayName(item, i.locale(ctx))
			}
			if a := i.attributes(r); a != "" {
				label += " · " + a
			}
		}
		idx := len(validEntries)
		validEntries = append(validEntries, entry)
		row := []choice{button(label, "collection-open "+group+" "+strconv.Itoa(idx))}
		if group == "favorite" {
			row = append(row, button("✖ 取消收藏", "collection-remove favorite "+strconv.Itoa(idx)))
		}
		rows = append(rows, row)
	}
	i.session.Page, i.session.Collection = page, validEntries
	if group == "favorite" && len(validEntries) > 0 {
		rules, err := i.bot.Store.CollectionWatchCounts(ctx, validEntries)
		if err != nil {
			return err
		}
		for n, entry := range validEntries {
			if count := rules[entry.Entry]; count > 0 {
				if i.english {
					unit := "watches"
					if count == 1 {
						unit = "watch"
					}
					rows[n][0].label = fmt.Sprintf("%d %s · %s", count, unit, rows[n][0].label)
				} else {
					rows[n][0].label = fmt.Sprintf("%d 条监控 · %s", count, rows[n][0].label)
				}
			}
		}
	}
	if len(validEntries) == 0 {
		if i.english {
			title += "\n\n<i>No entries yet.</i>"
		} else {
			title += "\n\n<i>暂无记录。</i>"
		}
	} else {
		if i.english {
			title += fmt.Sprintf("\n<i>Page %d · Choose an item below.</i>", page+1)
		} else {
			title += fmt.Sprintf("\n<i>第 %d 页 · 点击下方条目快速打开：</i>", page+1)
		}
	}
	last := page
	if more {
		last++
	}
	rows = append(rows, pager(page, last, "collection "+group+" "))
	if group != "favorite" {
		rows = append(rows, []choice{button(markSelected(group == "search", "最近搜索"), "collection search 0"),
			button(markSelected(group == "visit", "最近访问"), "collection visit 0"),
			button("🗑 清除历史", "clear-search")})
	}
	rows = append(rows, []choice{button("🔍 搜索商品", "cmd search"), button("🏠 主菜单", "cmd start")})
	return i.view(title, "collection", rows...)
}
