package domain

import (
	"fmt"
	"time"
)

type WatchMode string

const (
	Threshold  WatchMode = "threshold"
	NewLow     WatchMode = "new_low"
	NewHigh    WatchMode = "new_high"
	RollingLow WatchMode = "rolling_low"
	SmartLow   WatchMode = "smart_low"
)

func (m WatchMode) Intelligent() bool { return m == NewHigh || m == RollingLow || m == SmartLow }

func (r Rule) WatchMode() WatchMode {
	if r.Mode == "" {
		return Threshold
	}
	return r.Mode
}

// Changes to sampling or delivery policy can preserve the same price series.
func (r Rule) ResetsLowComparedTo(previous Rule) bool {
	if r.WatchMode() != NewLow && previous.WatchMode() != NewLow {
		return false
	}
	return r.WatchMode() != previous.WatchMode() || r.Slug != previous.Slug ||
		r.Side != previous.Side || r.Platform != previous.Platform || r.Crossplay != previous.Crossplay ||
		r.Status != previous.Status || r.MinQuantity != previous.MinQuantity || r.Subtype != previous.Subtype ||
		!sameAttribute(r.Rank, previous.Rank) || !sameAttribute(r.Charges, previous.Charges) ||
		!sameAttribute(r.AmberStars, previous.AmberStars) || !sameAttribute(r.CyanStars, previous.CyanStars)
}

func sameAttribute(a, b *int) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func (r Rule) LowestSell(orders []Order) (Order, bool) {
	var best Order
	found := false
	for _, o := range orders {
		if o.Side != "sell" || !r.Eligible(o) {
			continue
		}
		if !found || o.Platinum < best.Platinum || o.Platinum == best.Platinum && o.ID < best.ID {
			best, found = o, true
		}
	}
	return best, found
}

func PriceDrop(from, to int) string {
	if from <= 0 {
		return "—"
	}
	return fmt.Sprintf("%d p（%.1f%%）", from-to, 100*float64(from-to)/float64(from))
}

func NewLowNotification(item Item, o Order, initial, previous int, collected time.Time) string {
	en, zh := singleLine(item.EnglishName, 160), singleLine(item.ChineseName, 160)
	if en == "" {
		en = singleLine(item.Name, 160)
	}
	if zh == "" {
		zh = "简体中文名称暂无"
	}
	status := escapeHTML(playerStatusLabel(o.User.Status))
	player := escapeHTML(singleLine(o.User.Name, 100))
	perTrade := ""
	if quantity := max(o.PerTrade, 1); quantity > 1 {
		perTrade = fmt.Sprintf("（每笔 %d 件）", quantity)
	}
	meta := fmt.Sprintf("📌 <b>价格基准</b>：此前观测最低 <code>%d p</code> · 初始监控 <code>%d p</code>\n👤 <b>卖家</b>：%s（%s）\n📦 <b>库存</b>：%d%s",
		previous, initial, player, status, o.Quantity, perTrade)
	if o.Rank != nil {
		meta += fmt.Sprintf("\n⭐ <b>Rank</b>：%d", *o.Rank)
	}
	meta += "\n🕒 <b>采集时间</b>：" + collected.UTC().Format(time.RFC3339)
	whisper := TradeCommand(en, o)
	if whisper != "" {
		whisper = "\n<code>" + escapeHTML(whisper) + "</code>"
	}
	link := "https://warframe.market/items/" + escapeHTML(item.Slug)
	return fmt.Sprintf("📉 <b>新低价 · %s / %s</b>\n💰 <b>本轮最低挂牌价：%d p</b> / 笔\n📊 <b>本次跌幅</b>：<code>%s</code> · <b>累计跌幅</b>：<code>%s</code>\n\n<blockquote>%s</blockquote>\n\n🔗 <a href=\"%s\">Warframe Market</a>%s",
		escapeHTML(zh), escapeHTML(en), o.Platinum, PriceDrop(previous, o.Platinum), PriceDrop(initial, o.Platinum),
		meta, link, whisper)
}
