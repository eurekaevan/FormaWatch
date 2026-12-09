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
	status := map[string]string{"ingame": "游戏内在线", "online": "网站在线", "offline": "离线"}[o.User.Status]
	if status == "" {
		status = singleLine(o.User.Status, 32)
	}
	player := singleLine(o.User.Name, 100)
	perTrade := ""
	if quantity := max(o.PerTrade, 1); quantity > 1 {
		perTrade = fmt.Sprintf("（每笔 %d 件）", quantity)
	}
	rank := ""
	if o.Rank != nil {
		rank = fmt.Sprintf("\nRank：%d", *o.Rank)
	}
	whisper := TradeCommand(en, o)
	if whisper != "" {
		whisper = "\n" + whisper
	}
	return fmt.Sprintf("新低价 · %s / %s\n本轮最低挂牌价：%d p / 笔\n此前观测最低价：%d p\n初始监控价：%d p\n本次跌幅：%s\n累计跌幅：%s\n卖家：%s（%s）\n库存：%d%s%s\n采集时间：%s\nhttps://warframe.market/items/%s%s",
		zh, en, o.Platinum, previous, initial, PriceDrop(previous, o.Platinum), PriceDrop(initial, o.Platinum),
		player, status, o.Quantity, perTrade, rank, collected.UTC().Format(time.RFC3339), item.Slug, whisper)
}
