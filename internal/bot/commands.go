package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/market"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

var registry = []telegram.Command{
	{Name: "start", Description: "主菜单 / Main menu"}, {Name: "help", Description: "命令帮助 / Help"},
	{Name: "search", Description: "搜索商品 / Search"}, {Name: "price", Description: "即时价格 / Price"},
	{Name: "watch", Description: "添加监控 / Add watch"}, {Name: "unwatch", Description: "删除监控 / Delete watch"},
	{Name: "list", Description: "监控列表 / Watchlist"}, {Name: "edit", Description: "修改监控 / Edit watch"},
	{Name: "pause", Description: "暂停监控 / Pause"}, {Name: "resume", Description: "恢复监控 / Resume"},
	{Name: "history", Description: "历史挂牌价 / History"}, {Name: "digest", Description: "市场简报 / Market digest"},
	{Name: "status", Description: "运行状态 / Status"}, {Name: "settings", Description: "偏好设置 / Settings"},
	{Name: "cancel", Description: "取消当前操作 / Cancel"},
}

const sessionVersion = 1

func navigatorSession() session { return session{Version: sessionVersion} }

type session struct {
	ScreenPool, ScreenSide, ScreenSummary string
	ScreenMarket, ScreenReturn            string
	ScreenFilter                          screenFilter
	ScreenResults                         []domain.Rule
	ScreenLines                           []string
	ScreenPage                            int
	Replay                                domain.Rule
	ReplayRevision                        int64
	ReplayPeriod                          string
	ReplayManual                          bool
	ReplayCoverage                        float64
	ReplayChoices                         []domain.Rule
	HistoryReturn                         string
	AnalysisReturn                        string
	AnalysisSource                        string
	AnalysisUnit                          int
	DetailReturn                          string
	Alerts                                []storage.Alert
	Collection                            []storage.CollectionEntry
	ItemFilters                           []string
	RuleReturn                            string
	Returning                             bool
	Version                               int
	Item                                  domain.Rule
	ItemReturn                            string
	Quote                                 *itemQuote
	LastText                              string
	LastKeys                              telegram.Keyboard
	Filter, Sort                          string
	ListPage                              int
	BatchMode, BatchSearch                string
	BatchField, BatchValue                string
	BatchPage                             int
	BatchReady                            []string
	Selection                             map[string]int64
	FilterDraft                           string
	Return                                string
	Step, Token, Mode, Search             string
	Actions                               []string
	Page                                  int
	Draft                                 domain.Rule
	Revision                              int64
	ThresholdSource                       string
}
type interaction struct {
	ledgerPageLoaded                              bool
	digest                                        *storage.DigestPreference
	digestPreview                                 *storage.DigestPreference
	opportunityScore                              *domain.Opportunity
	opportunityCopy                               string
	realtimeEnabled                               *bool
	analysisKind, analysisPeriod, analysisText    string
	analysisMedia                                 []byte
	exportFrom, exportTo, exportNext              time.Time
	orderRequested, orderExact                    bool
	orderSource                                   string
	orderPage                                     int
	orderSample                                   market.Snapshot
	orderFailed                                   bool
	quoteRequested, quoteFresh                    bool
	bot                                           *Bot
	key                                           storage.BotKey
	now                                           time.Time
	session                                       session
	result                                        reply
	save, keepPage, preserveJob, loading, english bool
	pref                                          []byte
	change                                        *storage.RuleChange
	nav                                           storage.Navigation
	callbackMessage                               int64
	collections                                   []storage.CollectionChange
	batch                                         []storage.RuleChange
	resolveRule                                   func(domain.Rule)
	resolveBatch                                  func(int, int)
}

func (i *interaction) say(text string) error {
	banner := "💬 " + telegram.Italic(i.ui(text))
	i.result.Text = fitMessageLocalized(banner, i.english)
	if !i.save {
		i.keepPage = true
	}
	if i.result.Callback != "" && i.session.LastText != "" {
		i.result.Text = fitMessageLocalized(banner+"\n\n"+i.session.LastText, i.english)
		i.result.Keys = i.session.LastKeys
	} else {
		row := []telegram.Button{{Text: i.ui("🏠 主菜单"), Data: "nav:new:cmd start"}}
		switch i.session.Step {
		case "digest-time", "digest-zone":
			row = []telegram.Button{{Text: i.ui("⬅ 返回简报"), Data: "nav:new:digest"}, row[0]}
		case "pref-input", "screen-create", "screen-edit", "replay-edit", "signal-input",
			"edit-input", "quick-price", "target", "filters", "rank", "variant",
			"item-attr-input", "item-filters", "item-filter-input", "batch-search", "batch-input":
			row = []telegram.Button{{Text: i.ui("⬅ 返回"), Data: "nav:new:cmd cancel"}, row[0]}
		}
		i.result.Keys = telegram.Keyboard{row}
	}
	return nil
}
func (i *interaction) clear() { i.session = navigatorSession(); i.save = true }

// These destinations are independent of drafts and never mutate a rule.
func navigationAction(action string) bool {
	switch action {
	case "cmd history", "ops perf", "ops storage", "ops jobs", "ops errors",
		"watch-filter active", "watch-filter paused", "watch-filter completed", "watch-filter all",
		"watch-filter new_low", "watch-filter intelligent", "watch-filter threshold",
		"cmd start", "cmd list", "cmd search", "cmd settings", "cmd status", "cmd help", "cmd cancel", "screener", "digest",
		"collection favorite 0", "collection search 0", "collection visit 0", "alerts all 7d 0":
		return true
	}
	return false
}

func (i *interaction) view(text, step string, rows ...[]choice) error {
	oldToken, oldActions := i.session.Token, i.session.Actions
	i.result.Text, i.result.Keys = fitMessageLocalized(text, i.english), nil
	i.session.Version = sessionVersion
	i.session.Step, i.session.Token, i.session.Actions = step, token(), nil
	i.save = true
	for _, row := range rows {
		var buttons []telegram.Button
		for _, c := range row {
			b := telegram.Button{Text: trim(i.ui(c.label), 64), Style: c.style, URL: c.url, Copy: c.copy}
			if navigationAction(c.action) {
				b.Data = "nav:open:" + c.action
			} else if c.url == "" && c.copy == nil {
				b.Data = "s:" + i.session.Token + ":" + strconv.Itoa(len(i.session.Actions))
				i.session.Actions = append(i.session.Actions, c.action)
			}
			buttons = append(buttons, b)
		}
		if len(buttons) > 0 {
			i.result.Keys = append(i.result.Keys, buttons)
		}
	}
	if i.keepPage && oldToken != "" && slices.Equal(oldActions, i.session.Actions) {
		for _, row := range i.result.Keys {
			for n := range row {
				row[n].Data = strings.Replace(row[n].Data, i.session.Token, oldToken, 1)
			}
		}
		i.session.Token = oldToken
	}
	i.session.LastText, i.session.LastKeys = i.result.Text, i.result.Keys
	return nil
}

func (i *interaction) marshal() ([]byte, []byte, error) {
	body, err := json.Marshal(i.session)
	if err != nil {
		return nil, nil, err
	}
	response, err := json.Marshal(i.result)
	return body, response, err
}

type choice struct {
	label, action, url, style string
	copy                      *telegram.CopyText
}

func button(label, action string) choice { return choice{label: label, action: action} }
func link(label, url string) choice      { return choice{label: label, url: url} }
func (c choice) withStyle(style string) choice {
	c.style = style
	return c
}
func copyContact(label, text string) (choice, bool) {
	if text == "" || utf16Len(text) > 256 {
		return choice{}, false
	}
	return choice{label: label, style: telegram.Primary, copy: &telegram.CopyText{Text: text}}, true
}
func backCancel(step string) []choice {
	return []choice{button("⬅ 上一步", step), button("✖ 取消", "cmd cancel")}
}

func (i *interaction) input(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if len([]rune(text)) > 512 {
		return i.say("输入过长。")
	}
	cmd, args, command := splitCommand(text, i.bot.username)
	if command {
		if cmd == "" {
			return nil
		}
		return i.command(ctx, cmd, args)
	}
	switch i.session.Step {
	case "batch-search":
		if normalized(text) == "" {
			return i.say(i.tr("请输入商品名或规则 ID。", "Enter an item name or watch ID."))
		}
		i.session.BatchSearch = text
		return i.batchSelection(ctx, 0, false)
	case "batch-input":
		i.session.BatchValue = strings.TrimPrefix(text, i.session.BatchField+"=")
		return i.batchPreview(ctx, 0, false)
	case "search-input":
		return i.search(ctx, text, 0)
	case "item-attr-input":
		return i.setAttribute(ctx, i.session.FilterDraft, text)
	case "item-filters":
		return i.applyQuoteFilter(ctx, strings.Fields(text))
	case "item-filter-input":
		return i.applyQuoteFilter(ctx, []string{i.session.FilterDraft + "=" + text})
	case "signal-input":
		return i.signalFields(ctx, strings.Fields(text))
	case "quick-price":
		n, ok := parseInt(text)
		if !ok || n < 1 || n > 900000 {
			return i.say(i.tr("请输入 1–900000 之间的整数价格。", "Enter an integer price between 1 and 900000."))
		}
		return i.quickWatch(ctx, i.session.Draft.Side, n)
	case "pref-input":
		return i.preferenceValue(ctx, i.session.FilterDraft, text)
	case "digest-time", "digest-zone":
		return i.digestAction(ctx, i.session.Step, text)
	case "screen-edit":
		return i.screenEdit(text)
	case "screen-create":
		return i.screenCreate(ctx, text)
	case "replay-edit":
		return i.replaySet(ctx, strings.Fields(text))
	case "rank":
		return i.selectRank(ctx, text)
	case "variant":
		return i.variant(ctx, text)
	case "target":
		n, valid := parseInt(text)
		if !valid || n < 1 || n > 900000 {
			return i.say(i.tr("请输入 1–900000 之间的整数价格。", "Enter an integer price between 1 and 900000."))
		}
		i.session.Draft.Target = n
		return i.filters()
	case "filters":
		candidate, err := i.patch(ctx, i.session.Draft, strings.Fields(text))
		if err != nil {
			return i.say(i.formatRuleError(err))
		}
		i.session.Draft = candidate
		return i.filters()
	case "edit-input":
		r := i.session.Draft
		r.Revision = i.session.Revision
		if i.session.Mode == "target" && !strings.Contains(text, "=") {
			n, ok := parseInt(strings.TrimSpace(text))
			if !ok || n < 1 || n > 900000 {
				return i.say(i.tr("请输入 1–900000 之间的整数价格。", "Enter an integer price between 1 and 900000."))
			}
			return i.edit(ctx, r, []string{"target=" + strconv.Itoa(n)})
		}
		return i.edit(ctx, r, strings.Fields(text))
	}
	return i.command(ctx, "search", []string{text})
}

func (i *interaction) command(ctx context.Context, cmd string, args []string) error {
	if cmd == "cancel" {
		switch i.session.Step {
		case "item-attr-input", "item-attr", "item-attrs":
			return i.itemAction(ctx, "item-back", "")
		case "item-filter-input":
			return i.itemAction(ctx, "item-filters", "")
		case "item-filters", "quick-target", "quick-price", "intelligence-menu", "screen-add":
			i.session.Draft, i.session.Revision = domain.Rule{}, 0
			return i.itemPage(ctx, "")
		case "signal-input":
			return i.intelligenceSettings(ctx)
		case "intelligence-settings":
			if i.session.Draft.ID != "" && i.session.Revision > 0 {
				r, err := i.rule(ctx, i.session.Draft.ID)
				if err != nil {
					return err
				}
				if r.ID != "" {
					return i.detail(ctx, r)
				}
			}
			return i.intelligenceMenu()
		case "pref-input":
			if group, field, ok := strings.Cut(i.session.FilterDraft, "/"); ok && (group == "watch" || group == "quote") && field != "interval" && field != "cooldown" {
				return i.preferenceGroup(ctx, group, "已取消当前操作。")
			}
			return i.preferenceView(ctx, "已取消当前操作。")
		case "pref-confirm", "pref-group", "realtime-settings":
			return i.preferenceView(ctx, "已取消当前操作。")
		case "realtime-confirm":
			return i.realtimeSettings(ctx, "已取消当前操作。")
		case "screen-edit", "screen-delete", "screen-results", "screen-items":
			return i.screenOptions()
		case "screen-create":
			if i.session.ScreenReturn == "screen-add" && i.session.Item.Slug != "" {
				return i.screenAction(ctx, "screen-add", "")
			}
			return i.screenerMenu(ctx)
		case "digest-time", "digest-zone", "digest-options", "digest":
			return i.digestAction(ctx, "digest", "")
		case "replay-edit", "replay-apply", "replay-result":
			return i.replayMenu()
		case "batch-search", "batch-actions":
			return i.batchSelection(ctx, i.session.BatchPage, false)
		case "batch-options", "batch-input", "batch-confirm":
			return i.batchAction(ctx, "batch-actions", "")
		case "batch-select":
			return i.dashboard(ctx, i.session.ListPage)
		case "confirm-delete", "confirm-low-edit", "confirm-low-reset", "edit-input":
			if i.session.Draft.ID != "" && i.session.Revision > 0 {
				r, err := i.rule(ctx, i.session.Draft.ID)
				if err != nil {
					return err
				}
				if r.ID != "" {
					return i.detail(ctx, r)
				}
			}
		case "rank", "variant", "watch-mode", "side", "target", "filters":
			if i.session.Item.Slug != "" {
				i.session.Draft, i.session.Revision = domain.Rule{}, 0
				return i.itemPage(ctx, "已取消当前操作。")
			}
		}
		return i.command(ctx, "start", nil)
	}
	switch cmd {
	case "digest":
		if len(args) == 0 {
			return i.digestAction(ctx, "digest", "")
		}
		if len(args) == 1 {
			switch strings.ToLower(args[0]) {
			case "preview", "now":
				return i.digestAction(ctx, "digest-run", "")
			case "on":
				return i.digestAction(ctx, "digest-enable", "")
			case "off":
				return i.digestAction(ctx, "digest-disable", "")
			}
		}
		return i.digestAction(ctx, "digest-config", strings.Join(args, " "))
	case "trade":
		if len(args) != 0 {
			return i.say(i.tr("交易录入已停止。使用 /trade 查阅或导出旧记录。", "Trade recording is retired. Use /trade to view or export archived trades."))
		}
		return i.ledgerArchive()
	case "start":
		i.clear()
		return i.menu(ctx)
	case "help":
		guide := help
		if i.english {
			guide = "📖 <b>FormaWatch commands</b>\n\n<blockquote>/search name · Find an item by name or slug\n/price slug [rank] · Check listings\n/watch slug buy|sell price [rank] · Set a target\n/watch slug new_low [rank] · Track new lows</blockquote>\n\n<blockquote>/list [id] · View watches\n/edit id field=value · Edit a watch\n/pause id · /resume id · /unwatch id\n/history id [24h|7d|30d|90d] · Listing history\n/digest [daily|weekly HH:MM [zone] pool | preview | on | off] · Market digest\n/trade · Read-only trade archive</blockquote>\n\n/status · Diagnostics\n/settings · Preferences\n/cancel · Cancel\n/start · Main menu"
		}
		return i.view(guide, "menu", []choice{button("🏠 主菜单", "cmd start")})
	case "search", "price", "watch":
		if len(args) == 0 {
			i.clear()
			i.session.Mode = cmd
			return i.searchInput()
		}
		if cmd == "search" {
			query := strings.Join(args, " ")
			if len([]rune(query)) > 64 || normalized(query) == "" {
				return i.say("请输入 1–64 个有效字符。")
			}
			i.clear()
			i.session.Mode = cmd
			return i.search(ctx, query, 0)
		}
		if cmd == "watch" && len(args) > 1 && args[1] == "new_low" {
			return i.directLow(ctx, args[0], args[2:])
		}
		if cmd == "price" && len(args) > 2 {
			return i.say(i.tr("用法 /price slug [rank]", "Usage: /price slug [rank]"))
		}
		if cmd == "watch" && len(args) == 1 {
			item, err := i.item(ctx, args[0])
			if err != nil {
				return i.say(err.Error())
			}
			i.clear()
			i.session.Mode = "watch"
			return i.chooseItem(ctx, item)
		}
		if cmd == "watch" && len(args) < 3 {
			return i.say(i.tr("用法 /watch slug [buy|sell 目标价 [rank] | new_low [rank]]", "Usage: /watch slug [buy|sell price [rank] | new_low [rank]]"))
		}
		item, err := i.item(ctx, args[0])
		if err != nil {
			return i.say(err.Error())
		}
		if cmd == "price" {
			if len(args) == 1 {
				i.clear()
				i.session.Mode = cmd
				return i.openItem(ctx, item, "cmd search")
			}
			n, valid := parseInt(args[1])
			if item.MaxRank == nil {
				return i.say(i.tr("该商品没有 Rank，请省略 Rank 参数。", "This item has no Rank; omit the rank parameter."))
			}
			if !valid || n < 0 || n > *item.MaxRank {
				return i.say(fmt.Sprintf(i.tr("请输入 0–%d 的 Rank。", "Enter a Rank from 0 to %d."), *item.MaxRank))
			}
			p, err := i.preferences(ctx)
			if err != nil {
				return err
			}
			r, err := i.defaults(p, true)
			if err != nil {
				return err
			}
			i.clear()
			i.session.Mode = cmd
			r.Slug, r.Rank = item.Slug, &n
			i.session.Item, i.session.ItemReturn = r, "cmd search"
			return i.nextAttribute(ctx, item)
		}
		target, ok := parseInt(args[2])
		if !ok {
			return i.say(i.tr("目标价需要是整数。", "Target price must be an integer."))
		}
		w := config.Watch{ID: "w-" + strings.ToLower(token()), Slug: item.Slug, Side: args[1], Target: target}
		extra := args[3:]
		if len(extra) > 0 && !strings.Contains(extra[0], "=") {
			n, ok := parseInt(extra[0])
			if !ok {
				return i.say(i.tr("Rank 需要是整数。", "Rank must be an integer."))
			}
			w.Rank = &n
			extra = extra[1:]
		}
		p, err := i.preferences(ctx)
		if err != nil {
			return err
		}
		r, err := i.defaults(p, false)
		r.ID, r.Slug, r.Side, r.Target, r.Rank = w.ID, w.Slug, w.Side, w.Target, w.Rank
		if err == nil && len(extra) > 0 {
			r, err = i.patch(ctx, r, extra)
		} else if err == nil {
			if err = i.bot.Config.ValidateRule(r); err == nil {
				err = i.validateItem(item, r)
			}
		}
		if err != nil {
			return i.say(i.formatRuleError(err))
		}
		r = i.withDefaultExecution(ctx, r)
		return i.createRule(r, i.tr("✅ <b>已添加监控</b> <code>", "✅ <b>Watch added</b> <code>")+esc(r.ID)+"</code>")
	case "list":
		if len(args) > 1 {
			return i.say(i.tr("用法 /list [规则 ID]", "Usage: /list [watch_id]"))
		}
		if len(args) == 1 {
			return i.ruleCommand(ctx, "detail", args)
		}
		i.clear()
		return i.dashboard(ctx, 0)
	case "edit", "pause", "resume", "unwatch":
		if len(args) == 0 {
			i.clear()
			return i.rules(ctx, 0, cmd)
		}
		return i.ruleCommand(ctx, cmd, args)
	case "history":
		if len(args) > 0 && len(args) <= 2 {
			r, err := i.findRule(ctx, args[0], true)
			if err != nil {
				return err
			}
			if r.ID == "" && slugPattern.MatchString(args[0]) {
				i.clear()
				i.session.Draft.Slug = args[0]
				if len(args) == 2 {
					i.session.Mode = args[1]
				}
				return i.rules(ctx, 0, "slug-history")
			}
		}
		if len(args) == 0 {
			i.clear()
			return i.rules(ctx, 0, "history")
		}
		return i.ruleCommand(ctx, cmd, args)
	case "status":
		return i.status(ctx)
	case "settings":
		return i.settings(ctx, args)
	default:
		return i.say("未知命令。使用 /help 查看命令。")
	}
}

const help = `📖 <b>FormaWatch 命令指南</b>

<b>🔍 行情与搜索</b>
<blockquote><code>/search 关键词</code> · 中英文与 slug 搜索
<code>/price slug [rank]</code> · 查询即时挂牌价
商品详情 → 智能监控（滚动低价 / 智能低价 / 历史新高）
商品详情 → 市场分析（趋势 / 历史 / 深度 / 图表 / CSV）</blockquote>

<b>🔔 监控管理</b>
<blockquote><code>/watch slug buy|sell 目标价 [rank] [字段=值]</code>
<code>/watch slug new_low [rank] [字段=值]</code> · 盯新低价
<code>/list [规则 ID]</code> · 监控列表或规则详情
<code>/edit 规则ID 字段=值 …</code> · 修改规则
<code>/pause</code> · <code>/resume</code> · <code>/unwatch</code> 规则ID
<code>/history 规则ID [24h|7d|30d|90d]</code> · 挂牌价快照</blockquote>

<b>📒 简报与系统</b>
<blockquote><code>/digest [daily|weekly HH:MM [时区] 商品池 | preview | on | off]</code> · 市场简报
<code>/trade</code> · 查阅与导出旧交易记录（只读）
<code>/status</code> · 运行状态与诊断
<code>/settings [locale zh-hans|en | refresh]</code> · 偏好与目录刷新
<code>/cancel</code> · 取消当前操作 · <code>/start</code> · 返回主菜单</blockquote>`

func (i *interaction) callback(ctx context.Context, data string) error {
	parts := strings.Split(data, ":")
	if len(data) > 64 || len(parts) != 3 {
		i.result.Toast = "按钮无效"
		return nil
	}
	switch parts[0] {
	case "nav":
		if !navigationAction(parts[2]) {
			break
		}
		if parts[1] == "new" {
			i.result.NewMessage = true
		} else if parts[1] != "open" || i.nav.Message > 0 && i.nav.Message != i.callbackMessage {
			break
		}
		return i.action(ctx, parts[2])
	case "n":
		if !slices.Contains([]string{"price", "detail", "target", "edit", "pause", "reset-low", "reset-high", "complete"}, parts[2]) {
			i.result.Toast = "按钮无效"
			return nil
		}
		binding, err := i.bot.Store.Callback(ctx, i.key.Bot, parts[1], i.key.Chat, i.now)
		id, rev := binding.RuleID, binding.Revision
		if err != nil {
			return err
		}
		if id != "" {
			r, err := i.rule(ctx, id)
			if err != nil {
				return err
			}
			if r.ID != "" && (r.Revision == rev || parts[2] == "detail" || parts[2] == "price") {
				// A notification may navigate, but mutations require the exact revision.
				i.session.DetailReturn = ""
				if i.callbackMessage != i.nav.Message {
					i.result.NewMessage = true
				}
				err := i.ruleAction(ctx, r, parts[2], nil)
				if err == nil && i.result.Toast == "" {
					switch parts[2] {
					case "pause":
						if i.change != nil {
							i.result.Toast = "已暂停监控"
						}
					case "complete":
						if i.change != nil {
							i.result.Toast = "已完成监控"
						}
					case "target":
						if i.session.Step == "edit-input" {
							i.result.Toast = "请在下方输入新目标价"
						}
					}
				}
				return err
			}
		}
	case "s":
		if i.nav.Message > 0 && i.nav.Message != i.callbackMessage {
			break
		}
		n, ok := parseInt(parts[2])
		if ok && i.session.Token != "" && i.session.Token == parts[1] && n >= 0 && n < len(i.session.Actions) {
			return i.action(ctx, i.session.Actions[n])
		}
	}
	i.result.Toast = "按钮已失效，请使用 /start 或 /list"
	return nil
}

func (i *interaction) action(ctx context.Context, action string) error {
	kind, arg, _ := strings.Cut(action, " ")
	switch kind {
	case "digest", "digest-toggle", "digest-enable", "digest-run", "digest-edit", "digest-set":
		return i.digestAction(ctx, kind, arg)
	case "screener", "screen-pool", "screen-options", "screen-side", "screen-edit", "screen-preset", "screen-create", "screen-add", "screen-open", "screen-run", "screen-refresh", "screen-market", "screen-page", "screen-cancel", "screen-delete", "screen-delete-confirm", "screen-items", "screen-item-remove":
		return i.screenAction(ctx, kind, arg)
	case "ledger", "ledger-detail", "ledger-journal", "ledger-export":
		return i.tradeAction(ctx, kind, arg)
	case "ops":
		return i.operationalPage(ctx, arg)
	case "cmd":
		return i.command(ctx, arg, nil)
	case "search-input":
		return i.searchInput()
	case "search":
		page, _ := parseInt(arg)
		i.session.Returning = true
		err := i.search(ctx, i.session.Search, page)
		i.session.Returning = false
		return err
	case "choose":
		item, err := i.item(ctx, arg)
		if err != nil {
			return i.say(err.Error())
		}
		if i.session.Mode == "watch" {
			return i.chooseItem(ctx, item)
		}
		return i.openItem(ctx, item, i.searchBack())
	case "rank":
		return i.selectRank(ctx, arg)
	case "rank-view":
		return i.rankView(ctx)
	case "attribute-back":
		return i.attributeBack(ctx)
	case "variant":
		return i.variant(ctx, arg)
	case "watch-mode":
		return i.watchMode()
	case "choose-threshold":
		if i.session.Draft.Mode != domain.Threshold {
			i.session.Draft.Source = i.session.ThresholdSource
		}
		i.session.Draft.Mode = domain.Threshold
		if i.session.Draft.Target == 0 {
			i.session.Draft.Target = 1
		}
		return i.side()
	case "choose-low":
		r := &i.session.Draft
		r.Mode, r.Side, r.Source, r.Target = domain.NewLow, "sell", "all", 0
		return i.filters()
	case "side":
		i.session.Draft.Side = arg
		return i.target()
	case "side-view":
		return i.side()
	case "target-view":
		return i.target()
	case "filters-view":
		return i.filters()
	case "save":
		if i.session.Step == "filters" {
			r := i.session.Draft
			if err := i.bot.Config.ValidateRule(r); err != nil {
				return i.say(i.formatRuleError(err))
			}
			r = i.withDefaultExecution(ctx, r)
			return i.createRule(r, i.tr("✅ <b>已添加监控</b> <code>", "✅ <b>Watch added</b> <code>")+esc(r.ID)+"</code>")
		}
	case "intelligence-menu", "signal-settings", "signal-start", "signal-config", "signal-config-back", "signal-input", "signal-field", "signal-save":
		return i.signalAction(ctx, kind, arg)
	case "replay-menu", "replay-options", "replay-mode", "replay-side", "replay-period", "replay-source", "replay-edit", "replay-run", "replay-apply", "replay-apply-confirm":
		return i.replayAction(ctx, kind, arg)
	case "replay-cancel":
		return i.view(i.tr("✖ <b>已取消分析</b>", "✖ <b>Analysis cancelled</b>"), "replay-menu", []choice{button("🧪 策略回测", "replay-options")}, i.replayBack())
	case "analysis-orders":
		source, n, _ := strings.Cut(arg, " ")
		page, _ := parseInt(n)
		i.orderExact = true
		return i.ordersPage(ctx, source, page)
	case "analysis-menu":
		return i.analysisMenu(ctx)
	case "analysis-unit":
		unit, _ := parseInt(arg)
		i.session.AnalysisUnit = min(6, max(1, unit))
		return i.analysisMenu(ctx)
	case "analysis-source":
		i.session.AnalysisSource = arg
		return i.analysisMenu(ctx)
	case "analysis":
		page, period, _ := strings.Cut(arg, " ")
		return i.analysisPage(ctx, page, period, "")
	case "analysis-export-older":
		fields := strings.Fields(arg)
		if len(fields) != 3 {
			return i.say(i.tr("导出分页已失效。", "Export pagination expired."))
		}
		from, firstErr := strconv.ParseInt(fields[1], 10, 64)
		before, lastErr := strconv.ParseInt(fields[2], 10, 64)
		if firstErr != nil || lastErr != nil || before <= from {
			return i.say(i.tr("导出分页已失效。", "Export pagination expired."))
		}
		i.exportFrom, i.exportTo = time.UnixMilli(from), time.UnixMilli(before)
		return i.analysisPage(ctx, "export", fields[0], "")
	case "item-history":
		return i.rules(ctx, 0, "item-history")
	case "rules":
		mode, n, _ := strings.Cut(arg, " ")
		page, _ := parseInt(n)
		return i.rules(ctx, page, mode)
	case "pick-rule":
		id, rev, operation := ruleButton(arg)
		r, err := i.findRule(ctx, id, operation == "history" || strings.HasPrefix(operation, "history-") || operation == "price")
		if err != nil {
			return err
		}
		if r.ID == "" || r.Revision != rev {
			i.result.Toast = i.tr("规则已更新，请重新选择", "Watch was updated. Please select again.")
			return nil
		}
		if operation == "batch-select" {
			if i.session.Selection[r.ID] > 0 {
				delete(i.session.Selection, r.ID)
			} else {
				i.session.Selection[r.ID] = r.Revision
			}
			return i.batchSelection(ctx, i.session.BatchPage, false)
		}
		if i.session.Step == "item" || i.session.Step == "quick-done" {
			i.session.DetailReturn = "item"
		}
		if i.session.Step == "item-watches" {
			i.session.DetailReturn = "item-watches"
		}
		if i.session.Step == "alert-detail" {
			i.session.DetailReturn = i.session.Return
		}
		return i.ruleAction(ctx, r, operation, nil)
	case "confirm-low-edit", "confirm-low-reset":
		r := i.session.Draft
		r.Revision = i.session.Revision
		if i.session.Step == kind && r.Revision > 0 {
			reset := kind == "confirm-low-reset"
			text := i.tr("✅ <b>已更新监控</b>", "✅ <b>Watch updated</b>")
			if r.WatchMode() == domain.NewLow || r.WatchMode().Intelligent() {
				text += i.tr("\n<i>下一次有效采样将重新建立价格基准。</i>", "\n<i>The next valid sample will establish a new price baseline.</i>")
			}
			if reset {
				text = i.tr("🔄 <b>已重置最低纪录</b>\n<i>下一次有效采样将建立新基准。</i>", "🔄 <b>Record low reset</b>\n<i>The next valid sample will establish a new baseline.</i>")
				if r.WatchMode() == domain.NewHigh {
					text = i.tr("🔄 <b>已重置最高纪录</b>\n<i>下一次有效买价将建立新基准。</i>", "🔄 <b>Record high reset</b>\n<i>The next valid bid will establish a new baseline.</i>")
				}
			}
			i.change = &storage.RuleChange{Rule: r, ResetLow: reset}
			i.session.Draft, i.session.Revision = domain.Rule{}, 0
			updated := r
			updated.Revision++
			return i.detailWithNotice(ctx, updated, text)
		}
	case "delete":
		r := i.session.Draft
		r.Revision = i.session.Revision
		if i.session.Step == "confirm-delete" && r.Revision > 0 {
			return i.commit(r, true, i.tr("🗑 <b>已删除监控</b> <code>", "🗑 <b>Watch deleted</b> <code>")+esc(r.ID)+"</code>")
		}
	case "period":
		r := i.session.Draft
		r.Revision = i.session.Revision
		current, err := i.findRule(ctx, r.ID, true)
		if err != nil {
			return err
		}
		if current.Revision == r.Revision && current.ID != "" {
			return i.history(ctx, current, arg)
		}
	case "item", "item-refresh", "item-open", "item-back", "item-attrs", "item-attr", "item-attr-value", "item-attr-input", "item-orders", "item-filters", "item-filter", "item-filter-input", "advanced-watch", "quick-low", "quick-target", "quick-side", "quick-undo", "favorite", "collection", "collection-open", "collection-remove", "clear-search", "clear-search-confirm", "item-watches":
		return i.itemAction(ctx, kind, arg)
	case "watch-page":
		page, _ := parseInt(arg)
		return i.dashboard(ctx, page)
	case "watch-filter":
		i.session.Filter = arg
		return i.dashboard(ctx, 0)
	case "watch-sort-menu":
		s := i.session.Sort
		return i.view(i.tr("↕️ <b>选择监控排序方式</b>", "↕️ <b>Choose watch sort order</b>"), "watch-sort",
			[]choice{button(markSelected(s == "" || s == "warning", "最近预警"), "watch-sort warning"),
				button(markSelected(s == "created", "最近创建"), "watch-sort created"),
				button(markSelected(s == "price", "当前价格"), "watch-sort price")},
			[]choice{button(markSelected(s == "drop", "纪录跌幅"), "watch-sort drop"),
				button(markSelected(s == "state", "运行状态"), "watch-sort state"),
				button("⬅ 返回", "watch-page "+strconv.Itoa(i.session.ListPage))})
	case "watch-sort":
		i.session.Sort = arg
		return i.dashboard(ctx, 0)
	case "alerts":
		return i.alertPage(ctx, arg)
	case "alert-detail":
		n, _ := parseInt(arg)
		return i.alertDetail(ctx, n)
	case "batch-menu", "batch-filter", "batch-search", "batch-clear-search", "batch-page", "batch-all", "batch-clear", "batch-select-all", "batch-actions", "batch-field", "batch-set", "batch-details", "batch-apply":
		return i.batchAction(ctx, kind, arg)
	case "realtime-settings":
		return i.realtimeSettings(ctx, "")
	case "realtime-confirm":
		if i.bot.Realtime == nil || arg != "on" && arg != "off" {
			return i.say(i.tr("请先在 TOML 中允许实时连接。", "Enable [realtime].enabled = true in TOML first."))
		}
		msg := "⚠️ <b>确认启用全局实时连接？</b>\n<i>这将影响本实例所有支持实时加速的监控规则。</i>"
		if arg == "off" {
			msg = "⚠️ <b>确认关闭全局实时连接？</b>\n<i>关闭后本实例所有监控规则将仅使用周期轮询。</i>"
		}
		if i.english {
			msg = "⚠️ <b>Enable global real-time connection?</b>\n<i>This affects all eligible watches on this instance.</i>"
			if arg == "off" {
				msg = "⚠️ <b>Disable global real-time connection?</b>\n<i>All watches on this instance will fall back to polling.</i>"
			}
		}
		return i.view(msg, "realtime-confirm", []choice{button("✅ 确认", "realtime-toggle "+arg), button("⬅ 返回", "realtime-settings")})
	case "realtime-toggle":
		if i.bot.Realtime == nil || arg != "on" && arg != "off" {
			return i.say(i.tr("请先在 TOML 中允许实时连接。", "Enable [realtime].enabled = true in TOML first."))
		}
		if i.session.Step != "realtime-confirm" {
			return i.realtimeSettings(ctx, "")
		}
		enabled := arg == "on"
		i.realtimeEnabled = &enabled
		return i.realtimeSettings(ctx, "已更新实时连接状态。")
	case "pref-set":
		field, value, _ := strings.Cut(arg, " ")
		return i.preferenceValue(ctx, field, value)
	case "pref-input":
		return i.preferenceInputView(ctx, arg)
	case "pref-group":
		return i.preferenceGroup(ctx, arg, "")
	case "pref-confirm":
		msg := "⚠️ <b>恢复系统默认偏好？</b>\n<i>现有监控规则的设置将保留不受影响。</i>"
		if i.english {
			msg = "⚠️ <b>Restore default preferences?</b>\n<i>Existing watch rules are not modified.</i>"
		}
		return i.view(msg, "pref-confirm",
			[]choice{button("✅ 确认恢复", "pref-restore"), button("⬅ 返回", "cmd settings")})
	case "pref-restore":
		return i.preferenceValue(ctx, "restore", "")
	case "locale":
		return i.settings(ctx, []string{"locale", arg})
	case "refresh":
		return i.settings(ctx, []string{"refresh"})
	}
	i.result.Toast = "按钮已失效"
	return nil
}

func (i *interaction) rule(ctx context.Context, id string) (domain.Rule, error) {
	return i.findRule(ctx, id, false)
}
func (i *interaction) findRule(ctx context.Context, id string, historical bool) (domain.Rule, error) {
	return i.bot.Store.Rule(ctx, id, historical)
}

func (i *interaction) ruleCommand(ctx context.Context, op string, args []string) error {
	i.session.DetailReturn, i.session.HistoryReturn = "", ""
	r, err := i.findRule(ctx, args[0], op == "history")
	if err != nil {
		return err
	}
	if r.ID == "" {
		return i.say(i.tr("找不到该监控规则。", "Watch not found."))
	}
	return i.ruleAction(ctx, r, op, args[1:])
}

func (i *interaction) ruleAction(ctx context.Context, r domain.Rule, op string, args []string) error {
	if len(args) > 0 && op != "edit" && op != "history" {
		return i.say(i.tr("参数过多。使用 /help 查看用法。", "Too many arguments. Use /help for usage."))
	}
	if period, ok := strings.CutPrefix(op, "history-"); ok {
		if r.WatchMode().Intelligent() {
			i.session.Item, i.session.AnalysisUnit = r, r.TradeUnit()
			i.session.AnalysisSource = ""
			back := ruleChoice(r, "", "detail").action
			if r.Removed {
				back = "cmd history"
			}
			i.session.AnalysisReturn = back
			i.session.ItemReturn = back
			return i.analysisPage(ctx, "history", period, "")
		}
		return i.history(ctx, r, period)
	}
	switch op {
	case "backtest":
		i.session.Item, i.session.Replay, i.session.ReplayRevision = r, r, r.Revision
		i.session.AnalysisUnit, i.session.AnalysisSource, i.session.AnalysisReturn = r.TradeUnit(), "", ruleChoice(r, "", "detail").action
		i.session.ReplayPeriod, i.session.ReplayManual, i.session.ReplayCoverage = i.defaultReplayPeriod(), false, 0
		return i.replayMenu()
	case "detail", "list":
		return i.detail(ctx, r)
	case "execution-hybrid", "execution-polling":
		if !r.SupportsRealtime() {
			return i.say(i.tr("此监控使用周期采样。", "This watch uses polling only."))
		}
		r.Execution = strings.TrimPrefix(op, "execution-")
		i.change = &storage.RuleChange{Rule: r}
		updated := r
		updated.Revision++
		return i.detailWithNotice(ctx, updated, i.tr("⚡ <b>已切换执行方式</b> · <code>", "⚡ <b>Execution mode updated</b> · <code>")+esc(r.ExecutionMode())+"</code>")
	case "priority":
		r.Priority = (r.Priority + 1) % 3
		i.change = &storage.RuleChange{Rule: r}
		updated := r
		updated.Revision++
		return i.detailWithNotice(ctx, updated, fmt.Sprintf(i.tr("⚡ <b>已更新实时任务优先级</b> · <code>%d</code>", "⚡ <b>Real-time priority updated</b> · <code>%d</code>"), r.Priority))
	case "signal-edit":
		if !r.WatchMode().Intelligent() {
			return i.say(i.tr("此操作适用于智能监控。", "This action applies to smart watches only."))
		}
		i.session.Draft, i.session.Revision = r, r.Revision
		return i.intelligenceSettings(ctx)
	case "edit", "target":
		if len(args) > 0 {
			return i.edit(ctx, r, args)
		}
		i.session.Mode, i.session.Draft, i.session.Revision = op, r, r.Revision
		text := i.tr("✏️ <b>修改监控规则</b>\n<blockquote>", "✏️ <b>Edit watch</b>\n<blockquote>") + esc(modeEditHelpLocalized(r, i.english)) + "</blockquote>"
		if r.WatchMode().Intelligent() && r.WatchMode() != domain.NewHigh {
			text += "\n<blockquote>" + esc(signalModeHelpLocalized(r.WatchMode(), i.english)) + "</blockquote>"
		}
		if op == "target" {
			if r.WatchMode() == domain.NewLow {
				return i.say(i.tr("新低价监控会自动建立价格基准。", "New low watches automatically track the baseline price."))
			}
			if r.WatchMode().Intelligent() {
				return i.say(i.tr("该智能监控模式自动跟踪市场基准，不支持固定目标价。", "This smart watch tracks market baselines automatically and does not use a fixed target."))
			}
			text = fmt.Sprintf(i.tr("🎯 <b>修改目标价格</b>\n<i>当前目标 <code>%d p</code>，请输入新的目标价格（白金，1–900000）。</i>", "🎯 <b>Edit target price</b>\n<i>Current target is <code>%d p</code>. Send a new target price (1–900000 p).</i>"), r.Target)
		}
		return i.view(text, "edit-input", backCancel("pick-rule "+r.ID+" "+strconv.FormatInt(r.Revision, 10)+" detail"))
	case "reset-high":
		if r.WatchMode() != domain.NewHigh {
			return i.say(i.tr("此操作适用于历史新高监控。", "This action applies to new high watches only."))
		}
		return i.lowConfirmation(r, "confirm-low-reset", i.tr("🔄 <b>确定重置最高纪录？</b>\n<i>下一次有效买价将作为新基准，已有价格事件保留。</i>", "🔄 <b>Reset record high?</b>\n<i>The next valid bid will become the new baseline. Existing price events are kept.</i>"))
	case "reset-low":
		if r.WatchMode() != domain.NewLow {
			return i.say(i.tr("此操作适用于新低价监控。", "This action applies to new low watches only."))
		}
		return i.lowConfirmation(r, "confirm-low-reset", i.tr("🔄 <b>确定重置最低纪录？</b>\n<i>下一次有效采样将作为新基准，已有挂牌快照保留。</i>", "🔄 <b>Reset record low?</b>\n<i>The next valid sample will become the new baseline. Existing snapshots are kept.</i>"))
	case "pause", "resume", "reactivate":
		return i.changeLifecycle(ctx, r, op)
	case "complete", "complete-only":
		return i.complete(ctx, r)
	case "technical":
		return i.view(fmt.Sprintf(i.tr("🛠 <b>高级详情</b>\n<blockquote>规则 <code>%s</code> · 修订 <code>%d</code>\n%s</blockquote>", "🛠 <b>Technical details</b>\n<blockquote>Watch <code>%s</code> · Revision <code>%d</code>\n%s</blockquote>"),
			esc(r.ID), r.Revision, i.ruleSummary(r)), "technical", []choice{ruleChoice(r, "⬅ 返回", "detail")})
	case "unwatch":
		i.session.Draft, i.session.Revision = r, r.Revision
		return i.view(fmt.Sprintf(i.tr("🗑 <b>确定删除监控 <code>%s</code>？</b>\n<i>已有挂牌快照会继续按保留周期存储。</i>", "🗑 <b>Delete watch <code>%s</code>?</b>\n<i>Existing listing snapshots remain stored until retention expires.</i>"), esc(r.ID)), "confirm-delete",
			[]choice{button("🗑 确认删除", "delete").withStyle(telegram.Danger), button("✖ 取消", "pick-rule "+r.ID+" "+strconv.FormatInt(r.Revision, 10)+" detail")})
	case "price":
		if i.session.Step == "alert-detail" {
			i.session.ItemReturn = i.session.Return
		} else if i.session.Step != "item" && i.session.DetailReturn != "item" {
			if r.Removed {
				i.session.ItemReturn = "cmd list"
			} else {
				i.session.ItemReturn = ruleChoice(r, "", "detail").action
			}
		}
		i.session.Item = r
		i.session.Draft, i.session.Revision = domain.Rule{}, 0
		i.session.AnalysisSource, i.session.AnalysisUnit, i.session.AnalysisReturn = "", 0, ""
		i.session.Quote = nil
		i.session.ItemFilters = nil
		i.session.RuleReturn = r.ID
		return i.quoteItem(ctx, true)
	case "history":
		if i.session.Step == "item-history" {
			i.session.HistoryReturn = "item-history"
		} else {
			i.session.HistoryReturn = ""
		}
		if len(args) > 1 {
			return i.say(i.tr("用法 /history ID [24h|7d|30d|90d]", "Usage: /history ID [24h|7d|30d|90d]"))
		}
		period := "7d"
		if len(args) == 1 {
			period = args[0]
		}
		if r.WatchMode().Intelligent() {
			i.session.Item, i.session.AnalysisUnit = r, r.TradeUnit()
			i.session.AnalysisSource = ""
			back := ruleChoice(r, "", "detail").action
			if r.Removed {
				back = "cmd history"
			}
			i.session.AnalysisReturn = back
			i.session.ItemReturn = back
			return i.analysisPage(ctx, "history", period, "")
		}
		return i.history(ctx, r, period)
	default:
		i.result.Toast = "按钮无效"
		return nil
	}
}

func ruleButton(a string) (string, int64, string) {
	fields := strings.Fields(a)
	if len(fields) != 3 {
		return "", 0, ""
	}
	rev, _ := strconv.ParseInt(fields[1], 10, 64)
	return fields[0], rev, fields[2]
}

func (i *interaction) createRule(r domain.Rule, text string) error {
	i.clear()
	i.change = &storage.RuleChange{Rule: r, Unique: true, Limit: i.bot.Config.Telegram.MaxRules}
	fresh := r
	fresh.Revision = 1
	i.resolveRule = func(existing domain.Rule) {
		_ = i.view(fmt.Sprintf(i.tr("📌 <b>已有等价监控</b> · <code>%s</code>（%s）", "📌 <b>Matching watch already exists</b> · <code>%s</code> (%s)"), esc(existing.ID), esc(i.ui(lifecycleLabel(existing)))), "menu",
			[]choice{ruleChoice(existing, "📋 查看监控", "detail"), button("📋 监控列表", "cmd list"), button("🏠 主菜单", "cmd start")})
	}
	return i.view(text, "menu",
		[]choice{ruleChoice(fresh, "📋 查看监控", "detail"), button("↩ 撤销创建", "quick-undo "+fresh.ID+" 1 unwatch")},
		[]choice{button("📋 监控列表", "cmd list"), button("🏠 主菜单", "cmd start")})
}

func (i *interaction) commit(r domain.Rule, deleteRule bool, text string) error {
	i.clear()
	i.change = &storage.RuleChange{Rule: r, Delete: deleteRule, Limit: i.bot.Config.Telegram.MaxRules}
	return i.view(text, "menu", []choice{button("📋 监控列表", "cmd list"), button("🏠 主菜单", "cmd start")})
}

const editHelp = "请输入以空格分隔的 字段=值。可用字段：slug、target、interval、side、rank、platform、crossplay、status、min_quantity、cooldown、source、charges、subtype、amber_stars、cyan_stars、execution、priority（可选属性可用 =none 清除）。"
const editHelpEnglish = "Send space-separated key=value pairs. Fields: slug, target, interval, side, rank, platform, crossplay, status, min_quantity, cooldown, source, charges, subtype, amber_stars, cyan_stars, execution, priority (use =none to clear optional attributes)."

func modeEditHelpLocalized(r domain.Rule, english bool) string {
	if english {
		switch r.WatchMode() {
		case domain.NewLow:
			return "Send space-separated key=value pairs. Fields: slug, interval, rank, platform, crossplay, status, min_quantity, cooldown, charges, subtype, amber_stars, cyan_stars, execution, priority (use =none to clear optional attributes)."
		case domain.NewHigh:
			return "Send space-separated key=value pairs. Fields: slug, interval, rank, platform, crossplay, status, min_quantity, cooldown, per_trade, charges, subtype, amber_stars, cyan_stars, execution, priority (use =none to clear optional attributes)."
		case domain.RollingLow, domain.SmartLow:
			return "Send space-separated key=value pairs. Fields: slug, interval, rank, platform, crossplay, status, min_quantity, cooldown, per_trade, charges, subtype, amber_stars, cyan_stars (use =none to clear optional attributes)."
		default:
			return editHelpEnglish
		}
	}
	switch r.WatchMode() {
	case domain.NewLow:
		return "请输入以空格分隔的 字段=值。可用字段：slug、interval、rank、platform、crossplay、status、min_quantity、cooldown、charges、subtype、amber_stars、cyan_stars、execution、priority（可选属性可用 =none 清除）。"
	case domain.NewHigh:
		return "请输入以空格分隔的 字段=值。可用字段：slug、interval、rank、platform、crossplay、status、min_quantity、cooldown、per_trade、charges、subtype、amber_stars、cyan_stars、execution、priority（可选属性可用 =none 清除）。"
	case domain.RollingLow, domain.SmartLow:
		return "请输入以空格分隔的 字段=值。可用字段：slug、interval、rank、platform、crossplay、status、min_quantity、cooldown、per_trade、charges、subtype、amber_stars、cyan_stars（可选属性可用 =none 清除）。"
	default:
		return editHelp
	}
}

func (i *interaction) edit(ctx context.Context, r domain.Rule, args []string) error {
	candidate, err := i.patch(ctx, r, args)
	if err != nil {
		return i.say(i.formatRuleError(err))
	}
	return i.applyRuleEdit(ctx, r, candidate)
}

func (i *interaction) applyRuleEdit(ctx context.Context, r, candidate domain.Rule) error {
	resetsStrategy := (candidate.WatchMode().Intelligent() || r.WatchMode().Intelligent()) && candidate.SignalSettings() != r.SignalSettings()
	if !candidate.ComparableTo(r) || resetsStrategy {
		notice := i.tr("⚠️ <b>确认应用新交易条件？</b>\n<i>更改会影响价格的可比性。</i>", "⚠️ <b>Apply new trading filters?</b>\n<i>This change affects price comparability.</i>")
		if resetsStrategy && candidate.ComparableTo(r) {
			notice = i.tr("⚠️ <b>确认应用新策略参数？</b>\n<i>修改窗口或统计参数后，下一次有效采样将重新建立策略状态。</i>", "⚠️ <b>Apply new strategy parameters?</b>\n<i>The next valid sample will rebuild strategy state after changing window or statistical parameters.</i>")
		} else if candidate.ResetsLowComparedTo(r) || candidate.WatchMode().Intelligent() || r.WatchMode().Intelligent() {
			notice = i.tr("⚠️ <b>确认应用新交易条件？</b>\n<i>更改会影响价格的可比性。确认后，下一次有效采样将重新建立价格基准。</i>", "⚠️ <b>Apply new trading filters?</b>\n<i>This change affects price comparability. The next valid sample will rebuild the price baseline.</i>")
		}
		return i.lowConfirmation(candidate, "confirm-low-edit", notice)
	}
	i.change = &storage.RuleChange{Rule: candidate}
	i.session.Draft, i.session.Revision = domain.Rule{}, 0
	updated := candidate
	updated.Revision++
	return i.detailWithNotice(ctx, updated, i.tr("✅ <b>已更新监控</b> <code>", "✅ <b>Watch updated</b> <code>")+esc(r.ID)+"</code>")
}

var ruleErrorReplacer = strings.NewReplacer(
	"target_platinum", "target",
	"order_source", "source",
	"seller_status", "status",
)

var ruleErrorChinese = map[string]string{
	"new_low requires sell, source=all and no target":                              "新低价监控仅支持卖单（side=sell）与完整订单（source=all），不能设置 target。",
	"rolling_low requires side=sell, source=all and no target":                     "滚动低价仅支持卖单（side=sell）与完整订单（source=all），不能设置 target。",
	"smart_low requires side=sell, source=all and no target":                       "智能低价仅支持卖单（side=sell）与完整订单（source=all），不能设置 target。",
	"new_high requires side=buy, source=all and no target":                         "历史新高仅支持买单（side=buy）与完整订单（source=all），不能设置 target。",
	"switch requires crossplay=false for platinum orders":                          "Switch 平台须关闭跨平台（crossplay=false）。",
	"status=offline requires source=all":                                           "离线状态须使用完整可见订单（source=all）。",
	"charges, stars and subtype require source=all":                                "充能、星数或变体筛选须使用完整可见订单（source=all）。",
	"hybrid requires threshold, new_low or new_high and a non-offline status filter": "混合加速仅支持固定阈值、新低价或历史新高，且不能为离线状态。",
	"platform must be pc, ps4, xbox, switch or mobile":                             "平台须为 pc、ps4、xbox、switch 或 mobile。",
	"source must be all or top":                                                    "订单来源（source）须为 all 或 top。",
	"status must be any, offline, online or ingame":                                "在线状态（status）须为 any、offline、online 或 ingame。",
	"target must be 1–900000":                                                      "目标价（target）须为 1–900000 的整数。",
	"min_quantity must be 1–9999":                                                  "最低库存（min_quantity）须为 1–9999 的整数。",
	"interval must be 10s–168h":                                                    "监控周期（interval）须在 10s–168h 之间。",
	"cooldown must be 0s–8760h":                                                    "通知冷却（cooldown）须在 0s–8760h 之间。",
	"priority must be 0–2":                                                         "实时优先级（priority）须为 0–2。",
	"execution must be polling or hybrid":                                          "执行方式（execution）须为 polling 或 hybrid。",
	"per_trade must be 1–6 and applies to intelligent monitoring":                  "每笔件数（per_trade）须为 1–6，且仅适用于智能监控。",
	"side must be buy or sell":                                                     "方向（side）须为 buy 或 sell。",
	"rank must be 0–255 and at most the item's maxRank":                            "Rank 须为 0–255 且不超过商品最高等级。",
	"statistical policy applies to rolling_low and smart_low only":                 "窗口与统计参数仅适用于滚动低价或智能低价。",
	"specify 1–16 fields":                                                          "请输入 1–16 个字段。",
	"use unique key=value pairs":                                                   "请使用互不重复的 字段=值。",
	"unknown field: " + editHelpEnglish:                                            "无法识别的字段。" + editHelp,
}

func (i *interaction) formatRuleError(err error) string {
	if err == nil {
		return ""
	}
	msg := ruleErrorReplacer.Replace(err.Error())
	if !i.english {
		if zh, ok := ruleErrorChinese[msg]; ok {
			return zh
		}
		if key, ok := strings.CutPrefix(msg, "invalid value for "); ok {
			return fmt.Sprintf("字段 %s 的值无效。", key)
		}
	}
	return msg
}

func (i *interaction) validateRule(ctx context.Context, r domain.Rule) error {
	if err := i.bot.Config.ValidateRule(r); err != nil {
		return err
	}
	item, err := i.item(ctx, r.Slug)
	if err != nil {
		return err
	}
	return i.validateItem(item, r)
}

func (i *interaction) patch(ctx context.Context, r domain.Rule, args []string) (domain.Rule, error) {
	if err := applyFields(&r, args); err != nil {
		return r, err
	}
	return r, i.validateRule(ctx, r)
}
func applyFields(r *domain.Rule, args []string) error {
	if len(args) == 0 || len(args) > 16 {
		return fmt.Errorf("specify 1–16 fields")
	}
	seen := make(map[string]bool)
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok || value == "" || seen[key] {
			return fmt.Errorf("use unique key=value pairs")
		}
		seen[key] = true
		var err error
		switch key {
		case "slug":
			r.Slug = value
		case "target":
			r.Target, err = strconv.Atoi(value)
		case "min_quantity":
			r.MinQuantity, err = strconv.Atoi(value)
		case "execution":
			r.Execution = value
		case "priority":
			r.Priority, err = strconv.Atoi(value)
		case "per_trade", "window_days", "min_samples", "coverage_percent", "coverage_hours", "discount_percent", "min_change", "percentile":
			var n int
			n, err = strconv.Atoi(value)
			if err == nil && n <= 0 {
				err = fmt.Errorf("positive")
			}
			if err == nil {
				switch key {
				case "per_trade":
					r.PerTrade = n
				case "window_days":
					r.Signal.Days = n
				case "min_samples":
					r.Signal.MinSamples = n
				case "coverage_percent":
					r.Signal.CoveragePercent = n
				case "coverage_hours":
					r.Signal.CoverageHours = n
				case "discount_percent":
					r.Signal.Discount = n
				case "min_change":
					r.Signal.MinChange = n
				case "percentile":
					r.Signal.Percentile = n
				}
			}
		case "interval":
			r.Interval, err = time.ParseDuration(value)
		case "cooldown":
			r.Cooldown, err = time.ParseDuration(value)
		case "side":
			r.Side = value
		case "platform":
			r.Platform = value
		case "crossplay":
			if !slices.Contains([]string{"true", "false"}, value) {
				err = fmt.Errorf("boolean")
			} else {
				r.Crossplay = value == "true"
			}
		case "status":
			r.Status = value
		case "source":
			r.Source = value
		case "subtype":
			if value == "none" {
				r.Subtype = ""
			} else {
				r.Subtype = value
			}
		case "rank", "charges", "amber_stars", "cyan_stars":
			var n int
			n, err = strconv.Atoi(value)
			var p *int
			if value == "none" {
				err = nil
			} else if err == nil && n >= 0 && n <= 255 {
				p = &n
			} else {
				err = fmt.Errorf("range")
			}
			switch key {
			case "rank":
				r.Rank = p
			case "charges":
				r.Charges = p
			case "amber_stars":
				r.AmberStars = p
			case "cyan_stars":
				r.CyanStars = p
			}
		default:
			return fmt.Errorf("unknown field: %s", editHelpEnglish)
		}
		if err != nil {
			return fmt.Errorf("invalid value for %s", key)
		}
	}
	return nil
}

func (i *interaction) lowConfirmation(r domain.Rule, step, text string) error {
	i.session.Draft, i.session.Revision = r, r.Revision
	return i.view(text, step, []choice{button("✅ 确认", step), ruleChoice(r, "✖ 取消", "detail")})
}

func (i *interaction) directLow(ctx context.Context, slug string, args []string) error {
	w := config.Watch{ID: "w-" + strings.ToLower(token()), Slug: slug, Mode: domain.NewLow}
	if len(args) > 0 && !strings.Contains(args[0], "=") {
		rank, ok := parseInt(args[0])
		if !ok {
			return i.say(i.tr("Rank 需要是整数。", "Rank must be an integer."))
		}
		w.Rank = &rank
		args = args[1:]
	}
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	r, err := i.defaults(p, false)
	r.ID, r.Slug, r.Mode, r.Rank, r.Side, r.Source, r.Target = w.ID, w.Slug, w.Mode, w.Rank, "sell", "all", 0
	if err == nil && len(args) > 0 {
		r, err = i.patch(ctx, r, args)
	} else if err == nil {
		item, itemErr := i.item(ctx, slug)
		if itemErr != nil {
			err = itemErr
		} else if err = i.bot.Config.ValidateRule(r); err == nil {
			err = i.validateItem(item, r)
		}
	}
	if err != nil {
		return i.say(i.formatRuleError(err))
	}
	r = i.withDefaultExecution(ctx, r)
	return i.createRule(r, fmt.Sprintf(i.tr("✅ <b>已添加新低价监控</b> <code>%s</code>\n<i>首个有效价格将建立基准。</i>", "✅ <b>New low watch added</b> <code>%s</code>\n<i>The first valid price will establish the baseline.</i>"), esc(r.ID)))
}
