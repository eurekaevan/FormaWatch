package bot

import (
	"fmt"

	"formawatch/internal/domain"
)

func depthText(r domain.Rule, orders []domain.Order) string {
	depth := domain.VisibleDepth(r, orders)
	result := fmt.Sprintf("可见流动性代理指标\n每笔 %d 件 · 价格以 p/笔计\n卖单 %d · 卖家 %d · 库存 %d 件\n买单 %d · 买家 %d · 需求 %d 件",
		r.TradeUnit(), depth.Sell.Orders, depth.Sell.Parties, depth.Sell.Quantity, depth.Buy.Orders, depth.Buy.Parties, depth.Buy.Quantity)
	if depth.Sell.Orders > 0 {
		result += fmt.Sprintf("\n最低卖价 %d p", depth.Sell.Best.Platinum)
	}
	if depth.Buy.Orders > 0 {
		result += fmt.Sprintf("\n最高买价 %d p", depth.Buy.Best.Platinum)
	}
	if depth.Spread != nil {
		result += fmt.Sprintf(" · 价差 %+d p（%+.1f%%）", *depth.Spread, 100**depth.RelativeSpread)
		if *depth.Spread < 0 {
			result += "\n买卖挂牌可能无法同时成交。"
		}
	}
	for _, book := range []struct {
		name string
		side domain.DepthSide
	}{{"卖盘", depth.Sell}, {"买盘", depth.Buy}} {
		if len(book.side.Levels) == 0 {
			continue
		}
		levels := book.side.Levels[:min(5, len(book.side.Levels))]
		result += fmt.Sprintf("\n%s前 %d 档（价格 / 单数 / 累计件数）", book.name, len(levels))
		total := 0
		for _, level := range levels {
			total += level.Quantity
			result += fmt.Sprintf("\n%d p / %d 单 / %d 件", level.Price, level.Orders, total)
		}
		result += fmt.Sprintf("\n最优价附近 %d 件 · 最大已识别交易方份额 %.0f%%", book.side.NearQuantity, 100*book.side.Concentration)
	}
	return result
}
