package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"formawatch/internal/config"
	"formawatch/internal/domain"
	_ "time/tzdata"
)

type preferences struct {
	Version         int
	Locale, Zone    string
	Execution       string `json:"Execution,omitempty"`
	RealtimePreview bool   `json:"RealtimePreview,omitempty"`
	SmartDiscount   int    `json:"SmartDiscount,omitempty"`
	Watch, Quote    []string
}

func (i *interaction) preferences(ctx context.Context) (preferences, error) {
	p := preferences{Version: 1}
	raw, err := i.bot.Store.Preference(ctx, i.key)
	if err != nil {
		return p, err
	}
	if raw == "zh-hans" || raw == "en" {
		p.Locale = raw
	} else if raw != "" {
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			i.bot.Log.Warn("telegram_corrupt_preferences_reset", "user", i.key.User, "error", err)
			p = preferences{Version: 1}
		}
	}
	if len(i.pref) != 0 {
		err = json.Unmarshal(i.pref, &p)
	}
	return p, err
}

func (i *interaction) location(ctx context.Context) *time.Location {
	p, err := i.preferences(ctx)
	if p.Zone == "" {
		p.Zone = i.bot.Config.Telegram.DefaultTimezone
	}
	if err == nil && p.Zone != "" {
		if zone, err := time.LoadLocation(p.Zone); err == nil {
			return zone
		}
	}
	return time.UTC
}

func (i *interaction) time(ctx context.Context, t time.Time) string {
	if t.IsZero() {
		return i.ui("暂无")
	}
	return t.In(i.location(ctx)).Format("01-02 15:04:05 MST")
}

func (i *interaction) defaultsStrict(p preferences, quote bool) (domain.Rule, error) {
	r, err := i.bot.Config.Rule(config.Watch{ID: "defaults", Slug: "defaults", Side: "sell", Target: 1})
	if err != nil {
		return r, err
	}
	fields := p.Watch
	if quote {
		r.Status = "any"
		fields = p.Quote
	}
	if len(fields) > 0 {
		err = applyFields(&r, fields)
		if err == nil {
			err = i.bot.Config.ValidateRule(r)
		}
	}
	return r, err
}

func (i *interaction) defaults(p preferences, quote bool) (domain.Rule, error) {
	r, err := i.defaultsStrict(p, quote)
	if err == nil {
		return r, nil
	}
	base, baseErr := i.bot.Config.Rule(config.Watch{ID: "defaults", Slug: "defaults", Side: "sell", Target: 1})
	if baseErr != nil {
		return base, baseErr
	}
	if quote {
		base.Status = "any"
	}
	i.bot.Log.Warn("telegram_incompatible_preferences_ignored", "user", i.key.User, "quote", quote, "error", err)
	return base, nil
}

func (i *interaction) preferenceValue(ctx context.Context, kind, value string) error {
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	switch kind {
	case "restore":
		p = preferences{Version: 1}
	case "locale":
		if value != "zh-hans" && value != "en" {
			return i.say(i.tr("请选择简体中文或 English。", "Choose zh-hans or en."))
		}
		p.Locale = value
	case "execution":
		if value != "polling" && value != "hybrid" {
			return i.say(i.tr("请选择周期或混合。", "Choose polling or hybrid."))
		}
		p.Execution = value
	case "realtime-preview":
		p.RealtimePreview = value == "on"
	case "smart-discount":
		n, _ := parseInt(value)
		if n != 10 && n != 15 && n != 25 {
			return i.say(i.tr("请选择 10%、15% 或 25%。", "Choose 10%, 15%, or 25%."))
		}
		p.SmartDiscount = n
	case "zone":
		if _, err := time.LoadLocation(value); err != nil || value == "" || value == "Local" || len(value) > 64 {
			return i.say(i.tr("请输入有效的 IANA 时区，例如 Asia/Taipei。", "Enter a valid IANA time zone, e.g. Asia/Taipei."))
		}
		p.Zone = value
	default:
		group, field, _ := strings.Cut(kind, "/")
		if group != "watch" && group != "quote" {
			return i.say(i.tr("偏好分组无效。", "Invalid preference group."))
		}
		allowedFields := []string{"platform", "crossplay", "status", "min_quantity", "interval", "cooldown", "source"}
		if group == "quote" {
			allowedFields = []string{"platform", "crossplay", "status", "min_quantity", "source"}
		}
		if !slices.Contains(allowedFields, field) {
			return i.say(i.tr("偏好字段无效。", "Invalid preference field."))
		}
		list := &p.Watch
		if group == "quote" {
			list = &p.Quote
		}
		updated := slices.DeleteFunc(slices.Clone(*list), func(s string) bool { return strings.HasPrefix(s, field+"=") })
		updated = append(updated, field+"="+value)
		if field == "platform" && value == "switch" {
			updated = slices.DeleteFunc(updated, func(s string) bool { return strings.HasPrefix(s, "crossplay=") })
			updated = append(updated, "crossplay=false")
		}
		if field == "status" && value == "offline" {
			updated = slices.DeleteFunc(updated, func(s string) bool { return strings.HasPrefix(s, "source=") })
			updated = append(updated, "source=all")
		}
		*list = updated
		if _, err := i.defaultsStrict(p, group == "quote"); err != nil {
			return i.say(i.ui("偏好未保存。") + i.formatRuleError(err))
		}
	}
	i.pref, err = json.Marshal(p)
	if err != nil {
		return err
	}
	if kind == "execution" || kind == "realtime-preview" {
		return i.realtimeSettings(ctx, "偏好已保存。")
	}
	if group, field, ok := strings.Cut(kind, "/"); ok && (group == "watch" || group == "quote") && field != "interval" && field != "cooldown" {
		return i.preferenceGroup(ctx, group, "偏好已保存。")
	}
	return i.preferenceView(ctx, "偏好已保存。")
}

func preferenceRow(group, field, current string, values ...string) []choice {
	var row []choice
	for _, v := range values {
		row = append(row, button(markSelected(current == v, v), "pref-set "+group+"/"+field+" "+v))
	}
	return row
}

func (i *interaction) preferenceView(ctx context.Context, notice string) error {
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	watch, err := i.defaults(p, false)
	if err != nil {
		return err
	}
	quote, err := i.defaults(p, true)
	if err != nil {
		return err
	}
	locale := p.Locale
	if locale == "" {
		locale = i.bot.Config.Telegram.DefaultLocale
	}
	i.english = locale == "en"
	title := "⚙️ <b>偏好设置</b>"
	if locale == "en" {
		title = "⚙️ <b>Settings</b>"
	}
	if notice != "" {
		title += " · <i>" + esc(i.ui(notice)) + "</i>"
	}
	discount := p.SmartDiscount
	if discount == 0 {
		discount = 15
	}
	format := "🌐 <b>显示语言</b>：<code>%s</code> · <b>时区</b>：<code>%s</code>\n🔔 <b>监控默认</b>：%s\n⏱ <b>周期</b>：<code>%s</code> · <b>冷却</b>：<code>%s</code>\n💰 <b>报价默认</b>：%s\n🎯 <b>智能低价默认折价</b>：<code>%d%%</code>"
	if i.english {
		format = "🌐 <b>Language</b> <code>%s</code> · <b>Time zone</b> <code>%s</code>\n🔔 <b>Watch defaults</b> %s\n⏱ <b>Interval</b> <code>%s</code> · <b>Cooldown</b> <code>%s</code>\n💰 <b>Quote defaults</b> %s\n🎯 <b>Smart low discount</b> <code>%d%%</code>"
	}
	body := fmt.Sprintf(format,
		esc(locale), esc(i.location(ctx).String()), esc(i.filterLabel(watch)), esc(watch.Interval.String()), esc(watch.Cooldown.String()), esc(i.filterLabel(quote)), discount)
	text := title + "\n\n<blockquote>" + body + "</blockquote>"
	intervalButtons := make([]choice, 0, 4)
	for _, v := range []string{"30s", "60s", "2m"} {
		d, err := time.ParseDuration(v)
		intervalButtons = append(intervalButtons, button(markSelected(err == nil && watch.Interval == d, v), "pref-set watch/interval "+v))
	}
	intervalButtons = append(intervalButtons, button("✏️ 自定义周期", "pref-input watch/interval"))
	return i.view(text, "settings",
		[]choice{button(markSelected(locale == "zh-hans", "简体中文"), "locale zh-hans"),
			button(markSelected(locale == "en", "English"), "locale en"),
			button("🕒 时区", "pref-input zone")},
		intervalButtons,
		[]choice{button("🎛 监控过滤", "pref-group watch"), button("💰 报价过滤", "pref-group quote")},
		[]choice{button("🔕 通知冷却", "pref-input watch/cooldown"), button("🔄 刷新目录", "refresh"), button("⚡ 实时监控", "realtime-settings")},
		[]choice{button(markSelected(discount == 25, "保守 25%"), "pref-set smart-discount 25"),
			button(markSelected(discount == 15, "均衡 15%"), "pref-set smart-discount 15"),
			button(markSelected(discount == 10, "灵敏 10%"), "pref-set smart-discount 10")},
		[]choice{button("↩ 恢复默认值", "pref-confirm"), button("🏠 主菜单", "cmd start")})
}

func (i *interaction) preferenceInputView(ctx context.Context, kind string) error {
	i.session.FilterDraft = kind
	back := "cmd settings"
	var rows [][]choice
	var prompt string
	switch kind {
	case "zone":
		current := i.location(ctx).String()
		for _, zones := range [][]string{{"Asia/Taipei", "Asia/Shanghai"}, {"Asia/Hong_Kong", "Asia/Tokyo"}, {"Asia/Singapore", "UTC"}} {
			var row []choice
			for _, z := range zones {
				row = append(row, button(markSelected(z == current, z), "pref-set zone "+z))
			}
			rows = append(rows, row)
		}
		prompt = "选择常用时区，或直接发送 IANA 时区名（如 Asia/Taipei）。\n<i>已保存的市场简报保留独立时区，需在 /digest 中单独修改。</i>"
		if i.english {
			prompt = "Choose a time zone or send an IANA name (e.g. Asia/Taipei).\n<i>Saved market digests keep their own time zone; update them via /digest.</i>"
		}
	case "watch/interval":
		rows = append(rows, []choice{button("30s", "pref-set watch/interval 30s"), button("60s", "pref-set watch/interval 60s"), button("2m", "pref-set watch/interval 2m"), button("5m", "pref-set watch/interval 5m")})
		prompt = "选择或直接发送监控周期（10s–168h，如 30s、2m、1h）。"
		if i.english {
			prompt = "Choose or send a watch interval (10s–168h, e.g. 30s, 2m, 1h)."
		}
	case "watch/cooldown":
		rows = append(rows, []choice{button("0s", "pref-set watch/cooldown 0s"), button("5m", "pref-set watch/cooldown 5m"), button("30m", "pref-set watch/cooldown 30m"), button("1h", "pref-set watch/cooldown 1h"), button("24h", "pref-set watch/cooldown 24h")})
		prompt = "选择或直接发送通知冷却（0s–8760h，如 0s、5m、1h）。"
		if i.english {
			prompt = "Choose or send an alert cooldown (0s–8760h, e.g. 0s, 5m, 1h)."
		}
	case "watch/min_quantity", "quote/min_quantity":
		group, _, _ := strings.Cut(kind, "/")
		back = "pref-group " + group
		rows = append(rows, []choice{button("1", "pref-set "+kind+" 1"), button("2", "pref-set "+kind+" 2"), button("5", "pref-set "+kind+" 5"), button("10", "pref-set "+kind+" 10")})
		prompt = "选择或直接发送最低库存件数（1–9999 的整数）。"
		if i.english {
			prompt = "Choose or send minimum stock quantity (integer 1–9999)."
		}
	default:
		prompt = "请输入新值。"
		if i.english {
			prompt = "Send a new value."
		}
	}
	title := "✏️ <b>" + i.ui("修改偏好") + "</b>\n" + prompt
	return i.view(title, "pref-input", append(rows, []choice{button("⬅ 返回", back), button("✖ 取消", "cmd cancel")})...)
}

func (i *interaction) preferenceGroup(ctx context.Context, group, notice string) error {
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	r, err := i.defaults(p, group == "quote")
	if err != nil {
		return err
	}
	title := "🎛 <b>" + i.ui("监控默认过滤") + "</b>"
	if group == "quote" {
		title = "💰 <b>" + i.ui("报价默认过滤") + "</b>"
	}
	if notice != "" {
		title += " · <i>" + esc(i.ui(notice)) + "</i>"
	}
	var crossRow []choice
	if r.Platform != "switch" {
		crossRow = append(crossRow, button(markSelected(r.Crossplay, "开启跨平台"), "pref-set "+group+"/crossplay true"))
	}
	crossRow = append(crossRow, button(markSelected(!r.Crossplay, "关闭跨平台"), "pref-set "+group+"/crossplay false"))
	sourceRow := []choice{
		button("📦 最低库存", "pref-input "+group+"/min_quantity"),
		button(markSelected(r.Source == "all", "完整可见订单"), "pref-set "+group+"/source all"),
	}
	if r.Status != "offline" {
		sourceRow = append(sourceRow, button(markSelected(r.Source == "top", "有限样本"), "pref-set "+group+"/source top"))
	}
	return i.view(title+"\n<blockquote>"+esc(i.filterLabel(r))+"</blockquote>", "pref-group",
		preferenceRow(group, "platform", r.Platform, "pc", "xbox", "ps4", "switch", "mobile"),
		crossRow,
		[]choice{button(markSelected(r.Status == "ingame", "游戏内"), "pref-set "+group+"/status ingame"),
			button(markSelected(r.Status == "online", "网站或游戏内在线"), "pref-set "+group+"/status online"),
			button(markSelected(r.Status == "any", "不限状态"), "pref-set "+group+"/status any"),
			button(markSelected(r.Status == "offline", "离线"), "pref-set "+group+"/status offline")},
		sourceRow,
		[]choice{button("⬅ 返回", "cmd settings"), button("🏠 主菜单", "cmd start")})
}

func (i *interaction) withDefaultExecution(ctx context.Context, r domain.Rule) domain.Rule {
	if r.Execution == "" && r.SupportsRealtime() {
		p, err := i.preferences(ctx)
		if err != nil {
			i.bot.Log.Warn("read realtime preference", "error", err)
			return r
		}
		if p.Execution == "hybrid" || p.Execution == "" && i.bot.Config.Realtime.DefaultExecution == "hybrid" {
			r.Execution = "hybrid"
		}
	}
	return r
}

func (i *interaction) realtimeSettings(ctx context.Context, notice string) error {
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	execution := p.Execution
	if execution == "" {
		execution = i.bot.Config.Realtime.DefaultExecution
	}
	if execution == "" {
		execution = "polling"
	}
	state := "Disabled"
	rows := [][]choice{
		{button(markSelected(execution == "polling", "默认周期"), "pref-set execution polling"),
			button(markSelected(execution == "hybrid", "默认混合"), "pref-set execution hybrid")},
	}
	if i.bot.Realtime != nil {
		enabled, err := i.bot.Store.RealtimeEnabled(ctx)
		if err != nil {
			return err
		}
		if i.realtimeEnabled != nil {
			enabled = *i.realtimeEnabled
		}
		if enabled {
			state = string(i.bot.Realtime.Socket.Status().State)
			rows = append(rows, []choice{button("⏹ 关闭实时连接", "realtime-confirm off")})
		} else {
			rows = append(rows, []choice{button("▶ 启用实时连接", "realtime-confirm on")})
		}
	}
	preview := "关闭"
	if p.RealtimePreview {
		preview = "开启"
		rows = append(rows, []choice{button("👁 关闭机会预览", "pref-set realtime-preview off")})
	} else {
		rows = append(rows, []choice{button("👁 开启机会预览", "pref-set realtime-preview on")})
	}
	rows = append(rows, []choice{button("⬅ 返回偏好设置", "cmd settings"), button("🏠 主菜单", "cmd start")})
	header := fmt.Sprintf("⚡ <b>%s</b> · <code>%s</code>", i.ui("实时监控"), esc(state))
	if notice != "" {
		header += " · <i>" + esc(i.ui(notice)) + "</i>"
	}
	body := fmt.Sprintf("新规则默认 %s · 机会预览 %s", esc(execution), preview)
	hint := "混合模式加速阈值、新低和新高；滚动低价、智能低价与离线订单采用周期检查。总开关影响本服务所有规则，需要 TOML 允许连接。"
	if i.bot.Realtime == nil {
		hint = "TOML 未启用 [realtime].enabled = true，当前仅可设置新规则默认执行方式与机会预览。"
	}
	if i.english {
		enPreview := "Off"
		if p.RealtimePreview {
			enPreview = "On"
		}
		body = fmt.Sprintf("Default for new watches: %s · Preview: %s", esc(execution), enPreview)
		hint = "Hybrid accelerates threshold, new_low and new_high rules. The master switch affects all watches on this instance."
		if i.bot.Realtime == nil {
			hint = "[realtime].enabled is false in TOML. Only defaults and preview settings are active."
		}
	}
	text := header + "\n\n<blockquote>" + body + "</blockquote>\n\n<i>" + hint + "</i>"
	return i.view(text, "realtime-settings", rows...)
}
