package bot

import (
	"fmt"
	"slices"
	"strings"

	"formawatch/internal/domain"
)

func depthText(r domain.Rule, orders []domain.Order) string {
	type level struct{ count, stock int }
	type sideDepth struct {
		count, stock, best int
		players            map[string]bool
		levels             map[int]level
	}
	buy := sideDepth{players: map[string]bool{}, levels: map[int]level{}}
	sell := sideDepth{players: map[string]bool{}, levels: map[int]level{}}
	for _, o := range orders {
		if !r.SeriesOrder(o) {
			continue
		}
		side := &buy
		if o.Side == "sell" {
			side = &sell
			if sell.best == 0 || o.Platinum < sell.best {
				sell.best = o.Platinum
			}
		} else {
			buy.best = max(buy.best, o.Platinum)
		}
		side.count++
		side.stock += o.Quantity
		player := "id:" + o.User.ID
		if o.User.ID == "" {
			player = "name:" + strings.ToLower(o.User.Name)
		}
		side.players[player] = true
		at := side.levels[o.Platinum]
		at.count++
		at.stock += o.Quantity
		side.levels[o.Platinum] = at
	}
	result := fmt.Sprintf("每笔 %d 件 · 价格以 p/笔计\n卖单 %d · 卖家 %d · 库存 %d 件\n买单 %d · 买家 %d · 需求 %d 件",
		r.TradeUnit(), sell.count, len(sell.players), sell.stock, buy.count, len(buy.players), buy.stock)
	if sell.count > 0 {
		result += fmt.Sprintf("\n最低卖价 %d p", sell.best)
	}
	if buy.count > 0 {
		result += fmt.Sprintf("\n最高买价 %d p", buy.best)
	}
	if sell.count > 0 && buy.count > 0 {
		spread := sell.best - buy.best
		result += fmt.Sprintf(" · 价差 %+d p", spread)
		if spread < 0 {
			result += "\n买卖挂牌可能无法同时成交。"
		}
	}
	for _, book := range []struct {
		name string
		side sideDepth
		bid  bool
	}{{"卖盘", sell, false}, {"买盘", buy, true}} {
		prices := make([]int, 0, len(book.side.levels))
		for price := range book.side.levels {
			prices = append(prices, price)
		}
		slices.Sort(prices)
		if book.bid {
			slices.Reverse(prices)
		}
		if len(prices) == 0 {
			continue
		}
		result += fmt.Sprintf("\n%s前 %d 档（价格 / 单数 / 累计件数）", book.name, min(5, len(prices)))
		total := 0
		for _, price := range prices[:min(5, len(prices))] {
			level := book.side.levels[price]
			total += level.stock
			result += fmt.Sprintf("\n%d p / %d 单 / %d 件", price, level.count, total)
		}
	}
	if sell.count > 0 {
		limit := sell.best + max(1, sell.best/20)
		near := 0
		for price, level := range sell.levels {
			if price <= limit {
				near += level.stock
			}
		}
		result += fmt.Sprintf("\n最低卖价至 %d p 的可见库存：%d 件", limit, near)
	}
	return result
}
