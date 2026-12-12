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
			return i.say("请选择简体中文或 English。")
		}
		p.Locale = value
	case "execution":
		if value != "polling" && value != "hybrid" {
			return i.say("请选择周期或混合。")
		}
		p.Execution = value
	case "realtime-preview":
		p.RealtimePreview = value == "on"
	case "smart-discount":
		n, _ := parseInt(value)
		if n != 10 && n != 15 && n != 25 {
			return i.say("请选择 10%、15% 或 25%。")
		}
		p.SmartDiscount = n
	case "zone":
		if _, err := time.LoadLocation(value); err != nil || value == "" || value == "Local" || len(value) > 64 {
			return i.say("请输入有效的 IANA 时区，例如 Asia/Taipei。")
		}
		p.Zone = value
	default:
		group, field, _ := strings.Cut(kind, "/")
		if group != "watch" && group != "quote" {
			return i.say("偏好分组无效。")
		}
		allowedFields := []string{"platform", "crossplay", "status", "min_quantity", "interval", "cooldown", "source"}
		if group == "quote" {
			allowedFields = []string{"platform", "crossplay", "status", "min_quantity", "source"}
		}
		if !slices.Contains(allowedFields, field) {
			return i.say("偏好字段无效。")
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
			return i.say("偏好未保存。" + err.Error())
		}
	}
	i.pref, err = json.Marshal(p)
	if err != nil {
		return err
	}
	if kind == "execution" || kind == "realtime-preview" {
		return i.realtimeSettings(ctx)
	}
	return i.preferenceView(ctx, "偏好已保存。")
}

func preferenceRow(group, field, label, current string, values ...string) []choice {
	var row []choice
	for _, v := range values {
		row = append(row, button(markSelected(current == v, v), "pref-set "+group+"/"+field+" "+v))
	}
	return append(row, button(label, "pref-input "+group+"/"+field))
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

func (i *interaction) preferenceGroup(ctx context.Context, group string) error {
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	r, err := i.defaults(p, group == "quote")
	if err != nil {
		return err
	}
	title := "🎛 <b>监控默认过滤</b>"
	if group == "quote" {
		title = "💰 <b>报价默认过滤</b>"
	}
	return i.view(title+"\n<blockquote>"+esc(filterDescription(r))+"</blockquote>", "settings",
		preferenceRow(group, "platform", "平台", r.Platform, "pc", "xbox", "ps4", "switch", "mobile"),
		[]choice{button(markSelected(r.Crossplay, "开启跨平台"), "pref-set "+group+"/crossplay true"),
			button(markSelected(!r.Crossplay, "关闭跨平台"), "pref-set "+group+"/crossplay false")},
		[]choice{button(markSelected(r.Status == "ingame", "游戏内"), "pref-set "+group+"/status ingame"),
			button(markSelected(r.Status == "online", "网站或游戏内在线"), "pref-set "+group+"/status online"),
			button(markSelected(r.Status == "any", "不限状态"), "pref-set "+group+"/status any"),
			button(markSelected(r.Status == "offline", "离线"), "pref-set "+group+"/status offline")},
		[]choice{button("📦 最低库存", "pref-input "+group+"/min_quantity"),
			button(markSelected(r.Source == "all", "完整可见订单"), "pref-set "+group+"/source all"),
			button(markSelected(r.Source == "top", "有限样本"), "pref-set "+group+"/source top")},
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

func (i *interaction) realtimeSettings(ctx context.Context) error {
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
			rows = append(rows, []choice{button("⏹ 关闭实时连接", "realtime-toggle off")})
		} else {
			rows = append(rows, []choice{button("▶ 启用实时连接", "realtime-toggle on")})
		}
	}
	preview := "关闭"
	if p.RealtimePreview {
		preview = "开启"
		rows = append(rows, []choice{button("👁 关闭机会预览", "pref-set realtime-preview off")})
	} else {
		rows = append(rows, []choice{button("👁 开启机会预览", "pref-set realtime-preview on")})
	}
	rows = append(rows, []choice{button("⬅ 返回偏好设置", "cmd settings")})
	text := fmt.Sprintf("⚡ <b>实时监控</b> · <code>%s</code>\n\n<blockquote>新规则默认 %s · 机会预览 %s</blockquote>\n\n<i>混合模式加速阈值、新低和新高；滚动低价、智能低价与离线订单采用周期检查。总开关影响本服务所有规则，需要 TOML 允许连接。</i>",
		esc(state), esc(execution), preview)
	return i.view(text, "settings", rows...)
}
