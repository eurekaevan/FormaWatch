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
		notice := "已收藏此交易变体。"
		if has {
			notice = "已取消收藏。"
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
			return i.say("记录已经失效。")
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
			return err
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
		i.session.ItemFilters, i.session.RuleReturn = nil, ""
		return i.nextAttribute(ctx, item)
	case "clear-search":
		return i.view("清除最近搜索和访问记录？", "clear-search", []choice{button("确认清除", "clear-search-confirm"), button("返回", "collection search 0")})
	case "clear-search-confirm":
		for _, group := range []string{"search", "visit"} {
			i.collections = append(i.collections, storage.CollectionChange{Kind: group, Clear: true})
		}
		return i.view("已清除最近搜索和访问记录。", "collection", []choice{button("搜索商品", "cmd search"), button("主菜单", "cmd start")})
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
	i.session.Page, i.session.Collection = page, entries
	title := map[string]string{"favorite": "收藏商品", "search": "最近搜索", "visit": "最近访问"}[group]
	var rows [][]choice
	for n, entry := range entries {
		label := entry.Body
		if group != "search" {
			var r domain.Rule
			if err := json.Unmarshal([]byte(entry.Body), &r); err != nil {
				return err
			}
			item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
			if err != nil {
				return err
			}
			label = r.Slug
			if item.ID != "" {
				label = displayName(item, i.locale(ctx))
			}
			if a := attributes(r); a != "" {
				label += " · " + a
			}
		}
		row := []choice{button(label, "collection-open "+group+" "+strconv.Itoa(n))}
		if group == "favorite" {
			row = append(row, button("取消收藏", "collection-remove favorite "+strconv.Itoa(n)))
		}
		rows = append(rows, row)
	}
	if group == "favorite" && len(entries) > 0 {
		rules, err := i.bot.Store.CollectionWatchCounts(ctx, entries)
		if err != nil {
			return err
		}
		for n, entry := range entries {
			if count := rules[entry.Entry]; count > 0 {
				rows[n][0].label = fmt.Sprintf("%d 条监控 · %s", count, rows[n][0].label)
			}
		}
	}
	if len(entries) == 0 {
		title += "\n暂无记录。"
	}
	last := page
	if more {
		last++
	}
	rows = append(rows, pager(page, last, "collection "+group+" "))
	if group != "favorite" {
		rows = append(rows, []choice{button("最近搜索", "collection search 0"), button("最近访问", "collection visit 0"), button("清除历史", "clear-search")})
	}
	rows = append(rows, []choice{button("搜索商品", "cmd search"), button("主菜单", "cmd start")})
	return i.view(title, "collection", rows...)
}
