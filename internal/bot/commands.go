package bot

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

var registry = []telegram.Command{
	{Name: "start", Description: "主菜单 / Main menu"}, {Name: "help", Description: "命令帮助 / Help"},
	{Name: "search", Description: "搜索商品 / Search"}, {Name: "price", Description: "即时价格 / Price"},
	{Name: "watch", Description: "添加监控 / Add watch"}, {Name: "unwatch", Description: "删除监控 / Delete watch"},
	{Name: "list", Description: "监控列表 / Watchlist"}, {Name: "edit", Description: "修改监控 / Edit watch"},
	{Name: "pause", Description: "暂停监控 / Pause"}, {Name: "resume", Description: "恢复监控 / Resume"},
	{Name: "history", Description: "历史挂牌价 / History"}, {Name: "status", Description: "运行状态 / Status"},
	{Name: "settings", Description: "偏好设置 / Settings"}, {Name: "cancel", Description: "取消当前操作 / Cancel"},
}

type session struct {
	Step, Token, Mode, Search string
	Actions                   []string
	Page                      int
	Draft                     domain.Rule
	Revision                  int64
	ThresholdSource           string
}
type interaction struct {
	bot     *Bot
	key     storage.BotKey
	now     time.Time
	session session
	result  reply
	save    bool
	pref    []byte
	change  *storage.RuleChange
}

func (i *interaction) say(text string) error {
	i.result.Text = text
	return nil
}
func (i *interaction) clear() { i.session = session{}; i.save = true }
func (i *interaction) view(text, step string, rows ...[]choice) error {
	i.result.Text, i.result.Keys = text, nil
	i.session.Step, i.session.Token, i.session.Actions = step, token(), nil
	i.save = true
	for _, row := range rows {
		var buttons []telegram.Button
		for _, c := range row {
			b := telegram.Button{Text: trim(c.label, 64), URL: c.url}
			if c.url == "" {
				b.Data = "s:" + i.session.Token + ":" + strconv.Itoa(len(i.session.Actions))
				i.session.Actions = append(i.session.Actions, c.action)
			}
			buttons = append(buttons, b)
		}
		if len(buttons) > 0 {
			i.result.Keys = append(i.result.Keys, buttons)
		}
	}
	return nil
}

type choice struct{ label, action, url string }

func button(label, action string) choice { return choice{label: label, action: action} }
func link(label, url string) choice      { return choice{label: label, url: url} }
func backCancel(step string) []choice {
	return []choice{button("上一步", step), button("取消", "cmd cancel")}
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
	case "search-input":
		return i.search(ctx, text, 0)
	case "rank":
		return i.selectRank(ctx, text)
	case "variant":
		return i.variant(ctx, text)
	case "target":
		n, valid := parseInt(text)
		if !valid || n < 1 || n > 900000 {
			return i.say("请输入 1–900000 之间的整数价格。")
		}
		i.session.Draft.Target = n
		return i.filters()
	case "filters":
		candidate, err := i.patch(ctx, i.session.Draft, strings.Fields(text))
		if err != nil {
			return i.say(err.Error())
		}
		i.session.Draft = candidate
		return i.confirmCreate()
	case "edit-input":
		r := i.session.Draft
		r.Revision = i.session.Revision
		if i.session.Mode == "target" && !strings.Contains(text, "=") {
			text = "target=" + text
		}
		return i.edit(ctx, r, strings.Fields(text))
	}
	return nil
}

func (i *interaction) command(ctx context.Context, cmd string, args []string) error {
	if cmd == "cancel" {
		i.clear()
		return i.say("已取消当前操作。使用 /start 返回主菜单。")
	}
	switch cmd {
	case "start":
		i.clear()
		overview := "FormaWatch v" + i.bot.Version
		if h, err := i.bot.Store.Health(ctx); err == nil {
			overview += fmt.Sprintf("\n监控：%d 启用 · %d 暂停", h.Active, h.Paused)
		}
		return i.view(overview, "menu",
			[]choice{button("搜索商品", "cmd search"), button("即时价格", "cmd price")},
			[]choice{button("添加监控", "cmd watch"), button("监控列表", "cmd list")},
			[]choice{button("历史行情", "cmd history"), button("服务状态", "cmd status")},
			[]choice{button("偏好设置", "cmd settings"), button("帮助", "cmd help")})
	case "help":
		return i.view(help, "menu", []choice{button("主菜单", "cmd start")})
	case "search", "price", "watch":
		i.clear()
		i.session.Mode = cmd
		if len(args) == 0 {
			return i.searchInput()
		}
		if cmd == "search" {
			return i.search(ctx, strings.Join(args, " "), 0)
		}
		if cmd == "watch" && len(args) > 1 && args[1] == "new_low" {
			return i.directLow(ctx, args[0], args[2:])
		}
		item, err := i.item(ctx, args[0])
		if err != nil {
			return i.say(err.Error())
		}
		if cmd == "price" {
			if len(args) > 2 {
				return i.say("用法 /price slug [rank]")
			}
			i.session.Draft = i.priceRule(item.Slug)
			if len(args) == 2 {
				return i.selectRank(ctx, args[1])
			}
			return i.chooseItem(ctx, item)
		}
		if len(args) < 3 {
			return i.say("用法 /watch slug buy|sell 目标价 [rank] 或 /watch slug new_low [rank]")
		}
		target, ok := parseInt(args[2])
		if !ok {
			return i.say("目标价需要是整数。")
		}
		w := config.Watch{ID: "w-" + strings.ToLower(token()), Slug: item.Slug, Side: args[1], Target: target}
		if len(args) > 3 && !strings.Contains(args[3], "=") {
			n, ok := parseInt(args[3])
			if !ok {
				return i.say("Rank 需要是整数。")
			}
			w.Rank = &n
			args = append(args[:3], args[4:]...)
		}
		r, err := i.bot.Config.Rule(w)
		if err == nil && len(args) > 3 {
			r, err = i.patch(ctx, r, args[3:])
		}
		if err == nil {
			err = validateItem(item, r)
		}
		if err != nil {
			return i.say(err.Error())
		}
		return i.commit(r, false, "已添加监控 "+r.ID)
	case "list":
		if len(args) > 1 {
			return i.say("用法 /list [规则 ID]")
		}
		if len(args) == 1 {
			return i.ruleCommand(ctx, "detail", args)
		}
		i.clear()
		return i.rules(ctx, 0, "list")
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

const help = `/search 关键词 · 支持中英文与 slug
/price slug [rank] · 查询即时挂牌价
/watch slug buy|sell 目标价 [rank] [字段=值 …]
/watch slug new_low [rank] [字段=值 …] · 盯新低价
/list [规则 ID] · 监控列表或规则详情
/edit 规则ID 字段=值 …
/pause 规则ID · /resume 规则ID · /unwatch 规则ID
/history 规则ID [24h|7d|30d|90d] · 挂牌价快照
/status · 运行状态
/settings [locale zh-hans|en | refresh] · 设置与目录刷新
/cancel · 取消当前操作
可输入 /start 使用菜单。`

func (i *interaction) callback(ctx context.Context, data string) error {
	parts := strings.Split(data, ":")
	if len(data) > 64 || len(parts) != 3 {
		i.result.Toast = "按钮无效"
		return nil
	}
	switch parts[0] {
	case "n":
		if !slices.Contains([]string{"price", "detail", "target", "pause", "reset-low"}, parts[2]) {
			i.result.Toast = "按钮无效"
			return nil
		}
		id, rev, err := i.bot.Store.Callback(ctx, i.key.Bot, parts[1], i.key.Chat, i.now)
		if err != nil {
			return err
		}
		if id != "" {
			r, err := i.rule(ctx, id)
			if err != nil {
				return err
			}
			if r.ID != "" && r.Revision == rev {
				// Keep the original alert text and controls in the chat.
				i.result.Message = 0
				return i.ruleAction(ctx, r, parts[2], nil)
			}
		}
	case "s":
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
	case "cmd":
		return i.command(ctx, arg, nil)
	case "search-input":
		return i.searchInput()
	case "search":
		page, _ := parseInt(arg)
		return i.search(ctx, i.session.Search, page)
	case "choose":
		item, err := i.item(ctx, arg)
		if err != nil {
			return i.say(err.Error())
		}
		return i.chooseItem(ctx, item)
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
		i.session.Draft.Mode = domain.Threshold
		i.session.Draft.Target = 1
		i.session.Draft.Source = i.session.ThresholdSource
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
	case "confirm-create":
		return i.confirmCreate()
	case "save":
		if i.session.Step == "confirm-create" {
			r := i.session.Draft
			if err := i.bot.Config.ValidateRule(r); err != nil {
				return i.say(err.Error())
			}
			return i.commit(r, false, "已添加监控 "+r.ID)
		}
	case "quote":
		return i.price(ctx, i.session.Draft)
	case "from-price":
		i.session.Mode = "watch"
		r := i.session.Draft
		r.ID = "w-" + strings.ToLower(token())
		if r.Status == "any" {
			r.Status = "ingame"
		}
		r.Source = "all"
		r.Enabled = true
		r.Interval = i.bot.Config.Monitoring.Interval.Duration
		r.Cooldown = i.bot.Config.Monitoring.Cooldown.Duration
		i.session.Draft = r
		return i.watchMode()
	case "item-history":
		return i.itemHistory(ctx)
	case "rules":
		mode, n, _ := strings.Cut(arg, " ")
		page, _ := parseInt(n)
		return i.rules(ctx, page, mode)
	case "pick-rule":
		id, rev, operation := ruleButton(arg)
		r, err := i.findRule(ctx, id, operation == "history" || strings.HasPrefix(operation, "history-"))
		if err != nil {
			return err
		}
		if r.ID == "" || r.Revision != rev {
			i.result.Toast = "规则已更新，请重新选择"
			return nil
		}
		return i.ruleAction(ctx, r, operation, nil)
	case "confirm-low-edit", "confirm-low-reset":
		r := i.session.Draft
		r.Revision = i.session.Revision
		if i.session.Step == kind && r.Revision > 0 {
			reset := kind == "confirm-low-reset"
			text := "已更新监控。下一次有效采样将建立新基准。"
			if reset {
				text = "已重置最低纪录。下一次有效采样将建立新基准。"
			}
			err := i.commit(r, false, text)
			i.change.ResetLow = reset
			return err
		}
	case "delete":
		r := i.session.Draft
		r.Revision = i.session.Revision
		if i.session.Step == "confirm-delete" && r.Revision > 0 {
			return i.commit(r, true, "已删除监控 "+r.ID)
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
	var rules []domain.Rule
	var err error
	if historical {
		rules, err = i.bot.Store.HistoryRules(ctx)
	} else {
		rules, err = i.bot.Store.Rules(ctx)
	}
	if err != nil {
		return domain.Rule{}, err
	}
	for _, r := range rules {
		if r.ID == id {
			return r, nil
		}
	}
	return domain.Rule{}, nil
}

func (i *interaction) ruleCommand(ctx context.Context, op string, args []string) error {
	r, err := i.findRule(ctx, args[0], op == "history")
	if err != nil {
		return err
	}
	if r.ID == "" {
		return i.say("找不到该监控规则。")
	}
	return i.ruleAction(ctx, r, op, args[1:])
}

func (i *interaction) ruleAction(ctx context.Context, r domain.Rule, op string, args []string) error {
	if len(args) > 0 && op != "edit" && op != "history" {
		return i.say("参数过多。使用 /help 查看用法。")
	}
	if period, ok := strings.CutPrefix(op, "history-"); ok {
		return i.history(ctx, r, period)
	}
	switch op {
	case "detail", "list":
		return i.detail(ctx, r)
	case "edit", "target":
		if len(args) > 0 {
			return i.edit(ctx, r, args)
		}
		i.session = session{Mode: op, Draft: r, Revision: r.Revision}
		text := editHelp
		if op == "target" {
			if r.WatchMode() == domain.NewLow {
				return i.say("新低价监控会自动建立价格基准。")
			}
			text = "请输入新的目标价格（白金）。"
		}
		return i.view(text, "edit-input", backCancel("pick-rule "+r.ID+" "+strconv.FormatInt(r.Revision, 10)+" detail"))
	case "reset-low":
		if r.WatchMode() != domain.NewLow {
			return i.say("此操作适用于新低价监控。")
		}
		return i.lowConfirmation(r, "confirm-low-reset", "确定重置最低纪录？下一次有效采样将作为新基准，已有挂牌快照保留。")
	case "pause", "resume":
		if r.Enabled == (op == "resume") {
			return i.say("该规则已处于所选状态。")
		}
		r.Enabled = op == "resume"
		verb := "已暂停"
		if r.Enabled {
			verb = "已恢复"
		}
		return i.commit(r, false, verb+" "+r.ID)
	case "unwatch":
		i.session = session{Draft: r, Revision: r.Revision}
		return i.view("确定删除监控 "+r.ID+"？已有挂牌快照会继续按保留周期存储。", "confirm-delete",
			[]choice{button("确认删除", "delete"), button("取消", "pick-rule "+r.ID+" "+strconv.FormatInt(r.Revision, 10)+" detail")})
	case "price":
		i.session = session{Draft: r}
		return i.price(ctx, r)
	case "history":
		if len(args) > 1 {
			return i.say("用法 /history ID [24h|7d|30d|90d]")
		}
		period := "7d"
		if len(args) == 1 {
			period = args[0]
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

func (i *interaction) commit(r domain.Rule, deleteRule bool, text string) error {
	i.clear()
	i.change = &storage.RuleChange{Rule: r, Delete: deleteRule, Limit: i.bot.Config.Telegram.MaxRules}
	return i.view(text, "menu", []choice{button("监控列表", "cmd list"), button("主菜单", "cmd start")})
}

const editHelp = "请输入以空格分隔的 字段=值。可用字段：slug、target、interval、side、rank、platform、crossplay、status、min_quantity、cooldown、source、charges、subtype、amber_stars、cyan_stars。"

func (i *interaction) edit(ctx context.Context, r domain.Rule, args []string) error {
	candidate, err := i.patch(ctx, r, args)
	if err != nil {
		return i.say(err.Error())
	}
	if candidate.ResetsLowComparedTo(r) {
		return i.lowConfirmation(candidate, "confirm-low-edit", "更改会影响价格的可比性。确认后，下一次有效采样将重新建立价格基准。")
	}
	return i.commit(candidate, false, "已更新 "+r.ID)
}

func (i *interaction) patch(ctx context.Context, r domain.Rule, args []string) (domain.Rule, error) {
	err := applyFields(&r, args)
	if err == nil {
		err = i.bot.Config.ValidateRule(r)
	}
	if err == nil {
		var itemErr error
		item, itemErr := i.item(ctx, r.Slug)
		if itemErr != nil {
			return r, itemErr
		}
		err = validateItem(item, r)
	}
	return r, err
}
func applyFields(r *domain.Rule, args []string) error {
	if len(args) == 0 || len(args) > 16 {
		return fmt.Errorf("请输入 1–16 个字段。")
	}
	seen := make(map[string]bool)
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok || value == "" || seen[key] {
			return fmt.Errorf("请使用互不重复的 字段=值。")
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
			r.Subtype = value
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
			return fmt.Errorf("无法识别的字段。%s", editHelp)
		}
		if err != nil {
			return fmt.Errorf("字段 %s 的值无效。", key)
		}
	}
	return nil
}

func (i *interaction) lowConfirmation(r domain.Rule, step, text string) error {
	i.session = session{Draft: r, Revision: r.Revision}
	return i.view(text, step, []choice{button("确认", step), ruleChoice(r, "取消", "detail")})
}

func (i *interaction) directLow(ctx context.Context, slug string, args []string) error {
	w := config.Watch{ID: "w-" + strings.ToLower(token()), Slug: slug, Mode: domain.NewLow}
	if len(args) > 0 && !strings.Contains(args[0], "=") {
		rank, ok := parseInt(args[0])
		if !ok {
			return i.say("Rank 需要是整数。")
		}
		w.Rank = &rank
		args = args[1:]
	}
	r, err := i.bot.Config.Rule(w)
	if err == nil && len(args) > 0 {
		r, err = i.patch(ctx, r, args)
	} else if err == nil {
		item, itemErr := i.item(ctx, slug)
		if itemErr != nil {
			err = itemErr
		} else {
			err = validateItem(item, r)
		}
	}
	if err != nil {
		return i.say(err.Error())
	}
	return i.commit(r, false, "已添加新低价监控 "+r.ID+"。首个有效价格将建立基准。")
}
