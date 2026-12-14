package bot

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"formawatch/internal/domain"
	"formawatch/internal/storage"
)

func (i *interaction) batchSelection(ctx context.Context, page int, selectAll bool) error {
	s := &i.session
	rules, err := i.bot.Store.Rules(ctx)
	if err != nil {
		return err
	}
	size := max(1, i.bot.Config.Telegram.WatchPageSize)
	needle := normalized(s.BatchSearch)
	locale := i.locale(ctx)
	var matches []domain.Rule
	names := map[string]string{}
	for _, r := range rules {
		if !r.CompletedAt.IsZero() || (s.BatchMode != "" && s.BatchMode != r.Lifecycle() && s.BatchMode != r.Side && s.BatchMode != string(r.WatchMode())) {
			continue
		}
		if needle != "" || len(matches)/size == page {
			if _, ok := names[r.Slug]; !ok {
				item, err := i.bot.Store.CatalogItem(ctx, r.Slug)
				if err != nil {
					return err
				}
				names[r.Slug] = r.Slug
				if item.Slug != "" {
					names[r.Slug] = displayName(item, locale)
				}
			}
			if needle != "" && !strings.Contains(normalized(r.ID), needle) && !strings.Contains(normalized(r.Slug), needle) && !strings.Contains(normalized(names[r.Slug]), needle) {
				continue
			}
		}
		matches = append(matches, r)
		if selectAll && s.Selection[r.ID] == 0 {
			s.Selection[r.ID] = r.Revision
		}
	}
	last := max(len(matches)-1, 0) / size
	if page > last {
		return i.batchSelection(ctx, last, false)
	}
	s.BatchPage = page
	var rows [][]choice
	for _, options := range [][][2]string{
		{{"", "全部"}, {"active", "运行中"}, {"paused", "已暂停"}},
		{{"sell", "卖单"}, {"buy", "买单"}, {"threshold", "固定目标价"}},
		{{"new_low", "新低价"}, {"new_high", "历史新高"}, {"rolling_low", "滚动低价"}, {"smart_low", "智能低价"}},
	} {
		var row []choice
		for _, option := range options {
			row = append(row, button(markSelected(s.BatchMode == option[0], option[1]), "batch-filter "+option[0]))
		}
		rows = append(rows, row)
	}
	text := fmt.Sprintf(i.tr(
		"🧰 <b>批量管理</b> · 共选 %d 条\n当前筛选 %d 条 · 第 %d/%d 页\n<i>切换筛选保留已选规则，已完成的监控除外。</i>",
		"🧰 <b>Batch actions</b> · %d selected\n%d matched · Page %d/%d\n<i>Changing filters keeps selected watches (completed watches are excluded).</i>",
	), len(s.Selection), len(matches), page+1, last+1)
	if needle != "" {
		text += i.tr("\n搜索：", "\nSearch: ") + esc(s.BatchSearch)
	}
	for _, r := range matches[page*size : min(len(matches), (page+1)*size)] {
		label := trim(names[r.Slug], 20)
		if attr := i.attributes(r); attr != "" {
			label += " · " + attr
		}
		if r.WatchMode() == domain.Threshold {
			dir := "≤"
			if r.Side == "buy" {
				dir = "≥"
			}
			label += fmt.Sprintf(" · %s%dp", dir, r.Target)
		} else {
			label += " · " + i.ui(modeLabel(r))
		}
		label += " · " + i.ui(lifecycleLabel(r)) + " · " + r.ID
		rows = append(rows, []choice{ruleChoice(r, markSelected(s.Selection[r.ID] > 0, label), "batch-select")})
	}
	searchRow := []choice{button("🔍 搜索", "batch-search")}
	if needle != "" {
		searchRow = append(searchRow, button("✖ 清除搜索", "batch-clear-search"))
	}
	searchRow = append(searchRow, button("全选筛选结果", "batch-select-all"), button("清空选择", "batch-clear"))
	rows = append(rows, pager(page, last, "batch-page "), searchRow,
		[]choice{button("⚙️ 批量修改", "batch-actions"), button("⬅ 返回监控", "watch-page "+strconv.Itoa(s.ListPage))})
	if len(s.Selection) == 0 && s.BatchMode == "" && needle == "" {
		rows = append(rows, []choice{button("⏸ 暂停全部运行中规则", "batch-all")})
	}
	return i.view(text, "batch-select", rows...)
}

var batchLabels = map[string]string{
	"pause": "暂停", "resume": "恢复",
	"status": "在线状态", "source": "订单来源", "min_quantity": "最低数量",
	"interval": "监控周期", "cooldown": "通知冷却", "execution": "执行方式", "priority": "实时优先级",
}

func (i *interaction) batchAction(ctx context.Context, kind, arg string) error {
	s := &i.session
	switch kind {
	case "batch-menu":
		s.Draft, s.Revision = domain.Rule{}, 0
		s.Selection = map[string]int64{}
		s.BatchMode, s.BatchSearch = "", ""
		s.BatchReady = nil
		return i.batchSelection(ctx, 0, false)
	case "batch-clear-search":
		s.BatchSearch = ""
		return i.batchSelection(ctx, 0, false)
	case "batch-filter":
		s.BatchMode = arg
		if arg == "" {
			s.BatchSearch = ""
		}
		return i.batchSelection(ctx, 0, false)
	case "batch-search":
		return i.view(i.tr("🔍 输入商品名、slug 或规则 ID。点击「全部」可清除搜索。", "🔍 Send an item name, slug, or watch ID. Tap All to clear the search."), "batch-search", []choice{button("⬅ 返回选择", "batch-page")})
	case "batch-page", "batch-clear", "batch-select-all":
		if kind == "batch-clear" {
			clear(s.Selection)
		}
		if arg != "" {
			s.BatchPage, _ = parseInt(arg)
		}
		return i.batchSelection(ctx, s.BatchPage, kind == "batch-select-all")
	case "batch-all":
		s.Selection = map[string]int64{}
		rules, err := i.bot.Store.Rules(ctx)
		if err != nil {
			return err
		}
		for _, r := range rules {
			if r.Enabled {
				s.Selection[r.ID] = r.Revision
			}
		}
		if len(s.Selection) == 0 {
			return i.say(i.tr("当前没有运行中的监控。", "No active watches right now."))
		}
		s.BatchField, s.BatchValue = "pause", ""
		return i.batchPreview(ctx, 0, false)
	case "batch-actions":
		if len(s.Selection) == 0 {
			return i.say(i.tr("请至少选择一条监控。", "Select at least one watch."))
		}
		var rows [][]choice
		for _, fields := range [][]string{{"pause", "resume"}, {"status", "source", "min_quantity"}, {"interval", "cooldown"}, {"execution", "priority"}} {
			var row []choice
			for _, field := range fields {
				row = append(row, button(batchLabels[field], "batch-field "+field))
			}
			rows = append(rows, row)
		}
		return i.view(fmt.Sprintf(i.tr("⚙️ <b>批量修改</b> · 已选 %d 条\n每次只修改一项。", "⚙️ <b>Edit selected</b> · %d selected\nUpdate one field at a time."), len(s.Selection)), "batch-actions", append(rows, []choice{button("⬅ 返回选择", "batch-page")})...)
	case "batch-field":
		s.BatchField, s.BatchValue = arg, ""
		back := []choice{button("⬅ 返回操作", "batch-actions")}
		title := "⚙️ <b>" + esc(i.ui(batchLabels[arg])) + "</b>"
		switch arg {
		case "pause", "resume":
			return i.batchPreview(ctx, 0, false)
		case "status":
			return i.view(title, "batch-options", []choice{button(filterStatus("online"), "batch-set online"), button(filterStatus("ingame"), "batch-set ingame")}, []choice{button("离线", "batch-set offline"), button("不限", "batch-set any")}, back)
		case "source":
			return i.view(title, "batch-options", []choice{button(sourceLabel("all"), "batch-set all"), button(sourceLabel("top"), "batch-set top")}, back)
		case "execution":
			return i.view(title+i.tr("\n混合加速仍受全局实时开关和订阅容量限制。", "\nHybrid mode still depends on the global real-time switch and subscription limits."), "batch-options", []choice{button("普通轮询", "batch-set polling"), button("混合加速", "batch-set hybrid")}, back)
		case "priority":
			return i.view(title+i.tr("\n只修改优先级，不开启混合加速。", "\nChanges priority only without enabling hybrid mode."), "batch-options", []choice{button("0", "batch-set 0"), button("1", "batch-set 1"), button("2", "batch-set 2")}, back)
		default:
			hint := map[string]string{"interval": "10s–168h，例如 60s", "cooldown": "0s–8760h，例如 5m", "min_quantity": "1–9999 的整数"}[arg]
			if i.english {
				hint = map[string]string{"interval": "10s–168h, e.g. 60s", "cooldown": "0s–8760h, e.g. 5m", "min_quantity": "an integer from 1 to 9999"}[arg]
			}
			presets := map[string][]string{
				"interval":     {"30s", "60s", "2m", "5m"},
				"cooldown":     {"0s", "5m", "30m", "1h"},
				"min_quantity": {"1", "2", "5", "10"},
			}[arg]
			var rows [][]choice
			if len(presets) > 0 {
				var row []choice
				for _, v := range presets {
					row = append(row, button(v, "batch-set "+v))
				}
				rows = append(rows, row)
			}
			rows = append(rows, back)
			return i.view(title+i.tr("\n选择常用值或直接发送 "+hint+"。", "\nChoose a preset or send "+hint+"."), "batch-input", rows...)
		}
	case "batch-set":
		s.BatchValue = arg
		return i.batchPreview(ctx, 0, false)
	case "batch-details":
		page, _ := parseInt(arg)
		return i.batchPreview(ctx, page, false)
	case "batch-apply":
		if s.Step == "batch-confirm" && len(s.BatchReady) > 0 {
			return i.batchPreview(ctx, 0, true)
		}
	}
	return i.say(i.tr("请重新进入批量管理。", "Please reopen Batch actions."))
}

func (i *interaction) batchValue(r domain.Rule, field string) string {
	switch field {
	case "pause", "resume":
		return i.ui(lifecycleLabel(r))
	case "status":
		return i.ui(filterStatus(r.Status))
	case "source":
		return i.ui(sourceLabel(r.Source))
	case "min_quantity":
		return strconv.Itoa(r.MinQuantity)
	case "interval":
		return r.Interval.String()
	case "cooldown":
		return r.Cooldown.String()
	case "execution":
		if r.ExecutionMode() == "hybrid" {
			return i.tr("混合加速", "Hybrid")
		}
		return i.tr("普通轮询", "Polling")
	case "priority":
		return strconv.Itoa(r.Priority)
	}
	return ""
}

// Only the IDs approved on the preview may be written. The storage transaction
// checks their revisions again in case another update wins after this read.
func (i *interaction) batchPreview(ctx context.Context, page int, apply bool) error {
	s := &i.session
	rules, err := i.bot.Store.Rules(ctx)
	if err != nil {
		return err
	}
	current := make(map[string]domain.Rule, len(rules))
	for _, r := range rules {
		current[r.ID] = r
	}
	ids := s.BatchReady
	if !apply {
		ids = slices.Sorted(maps.Keys(s.Selection))
		s.BatchReady = nil
	}
	field := s.BatchField
	if field != "pause" && field != "resume" {
		var probe domain.Rule
		if err := applyFields(&probe, []string{field + "=" + s.BatchValue}); err != nil {
			return i.say(i.formatRuleError(err))
		}
	}
	var details []string
	var unchanged, invalid, conflicts, resets int
	for _, id := range ids {
		r, ok := current[id]
		line := "<code>" + esc(id) + "</code> · "
		if ok {
			line += esc(r.Slug) + " · "
		}
		if !ok || r.Revision != s.Selection[id] || !r.CompletedAt.IsZero() {
			conflicts++
			details = append(details, line+i.tr("已变更或移除", "Changed or removed"))
			continue
		}
		next := r
		switch field {
		case "pause", "resume":
			next.Enabled = field == "resume"
		default:
			if err := applyFields(&next, []string{field + "=" + s.BatchValue}); err != nil {
				return i.say(i.formatRuleError(err))
			}
		}
		if next == r || field == "execution" && next.ExecutionMode() == r.ExecutionMode() {
			unchanged++
			details = append(details, line+esc(i.batchValue(r, field))+i.tr("（无需修改）", " (no change)"))
			continue
		}
		if field != "pause" && field != "resume" {
			err := i.bot.Config.ValidateRule(next)
			if field == "priority" && !r.SupportsRealtime() {
				err = fmt.Errorf("%s", i.tr("此规则不支持实时加速", "This watch does not support real-time acceleration."))
			}
			if err != nil {
				invalid++
				details = append(details, line+i.tr("不兼容 · ", "Incompatible · ")+esc(i.formatRuleError(err)))
				continue
			}
		}
		if apply {
			i.batch = append(i.batch, storage.RuleChange{Rule: next, BatchState: r.Lifecycle()})
			continue
		}
		s.BatchReady = append(s.BatchReady, id)
		line += esc(i.batchValue(r, field)) + " → " + esc(i.batchValue(next, field))
		if next.ResetsLowComparedTo(r) || r.WatchMode().Intelligent() && !next.ComparableTo(r) {
			resets++
			line += i.tr(" ⚠️ 重建基准", " ⚠️ Resets baseline")
		}
		details = append(details, line)
	}
	if apply {
		skipped := len(s.Selection) - len(ids)
		listPage, filter, sort := s.ListPage, s.Filter, s.Sort
		i.clear()
		i.session.ListPage, i.session.Filter, i.session.Sort = listPage, filter, sort
		i.resolveBatch = func(ok, conflict int) {
			_ = i.view(fmt.Sprintf(i.tr(
				"✅ <b>批量操作完成</b> · %s\n<blockquote>预览已跳过 %d 条\n确认后成功 %d 条 · 状态已变更 %d 条 · 新增不兼容 %d 条</blockquote>",
				"✅ <b>Batch update complete</b> · %s\n<blockquote>Skipped in preview: %d\nUpdated: %d · Changed: %d · Newly incompatible: %d</blockquote>",
			), esc(i.ui(batchLabels[field])), skipped, ok, conflict+conflicts, invalid), "batch-done",
				[]choice{button("📋 返回监控", "watch-page "+strconv.Itoa(listPage)), button("🏠 主菜单", "cmd start")})
		}
		i.resolveBatch(0, 0)
		return nil
	}
	verb := "修改"
	if field == "pause" || field == "resume" {
		verb = batchLabels[field]
	}
	text := fmt.Sprintf("📝 <b>批量修改 · %s</b> · 已选 %d 条监控\n需要%s %d 条 · 无需修改 %d 条\n不兼容 %d 条 · 已变更 %d 条", batchLabels[field], len(ids), verb, len(s.BatchReady), unchanged, invalid, conflicts)
	if i.english {
		text = fmt.Sprintf("📝 <b>Batch edit · %s</b> · %d selected\nTo update: %d · Unchanged: %d\nIncompatible: %d · Changed: %d", esc(i.ui(batchLabels[field])), len(ids), len(s.BatchReady), unchanged, invalid, conflicts)
	}
	if s.BatchValue != "" {
		text += i.tr("\n目标值：<code>", "\nTarget value: <code>") + esc(s.BatchValue) + "</code>"
	}
	if resets > 0 {
		text += fmt.Sprintf(i.tr("\n⚠️ %d 条监控将重建价格基准。", "\n⚠️ %d watches will reset their price baseline."), resets)
	}
	const size = 6
	last := max(0, len(details)-1) / size
	text += fmt.Sprintf(i.tr("\n明细 %d/%d\n<blockquote>%s</blockquote>", "\nDetails %d/%d\n<blockquote>%s</blockquote>"), page+1, last+1, strings.Join(details[page*size:min((page+1)*size, len(details))], "\n"))
	rows := [][]choice{pager(page, last, "batch-details ")}
	if len(s.BatchReady) > 0 {
		label := fmt.Sprintf("✅ 确认%s %d 条", verb, len(s.BatchReady))
		if i.english {
			label = fmt.Sprintf("✅ Confirm · %s (%d)", i.ui(batchLabels[field]), len(s.BatchReady))
		}
		rows = append(rows, []choice{button(label, "batch-apply")})
	}
	return i.view(text, "batch-confirm", append(rows, []choice{button("⬅ 返回操作", "batch-actions"), button("取消", "batch-page")})...)
}
