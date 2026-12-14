package bot

import (
	"fmt"
	"strings"

	"formawatch/internal/domain"
)

func depthText(r domain.Rule, orders []domain.Order) string {
	return depthTextLocalized(r, orders, false)
}

func depthTextLocalized(r domain.Rule, orders []domain.Order, english bool) string {
	depth := domain.VisibleDepth(r, orders)
	summary := fmt.Sprintf("<b>可见流动性代理指标</b>（每笔 <code>%d</code> 件 · p/笔）\n🔴 卖单 %d · 卖家 %d · 库存 %d 件\n🟢 买单 %d · 买家 %d · 需求 %d 件",
		r.TradeUnit(), depth.Sell.Orders, depth.Sell.Parties, depth.Sell.Quantity, depth.Buy.Orders, depth.Buy.Parties, depth.Buy.Quantity)
	if english {
		summary = fmt.Sprintf("<b>Visible liquidity proxy</b> (<code>%d</code> items/trade · p/trade)\n🔴 Asks %d · Sellers %d · Stock %d\n🟢 Bids %d · Buyers %d · Demand %d",
			r.TradeUnit(), depth.Sell.Orders, depth.Sell.Parties, depth.Sell.Quantity, depth.Buy.Orders, depth.Buy.Parties, depth.Buy.Quantity)
	}
	var priceParts []string
	if depth.Sell.Orders > 0 {
		if english {
			priceParts = append(priceParts, fmt.Sprintf("Lowest ask <b>%d p</b>", depth.Sell.Best.Platinum))
		} else {
			priceParts = append(priceParts, fmt.Sprintf("最低卖价 <b>%d p</b>", depth.Sell.Best.Platinum))
		}
	}
	if depth.Buy.Orders > 0 {
		if english {
			priceParts = append(priceParts, fmt.Sprintf("Highest bid <b>%d p</b>", depth.Buy.Best.Platinum))
		} else {
			priceParts = append(priceParts, fmt.Sprintf("最高买价 <b>%d p</b>", depth.Buy.Best.Platinum))
		}
	}
	if depth.Spread != nil {
		if english {
			priceParts = append(priceParts, fmt.Sprintf("Spread <code>%+d p</code> (%+.1f%%)", *depth.Spread, 100**depth.RelativeSpread))
		} else {
			priceParts = append(priceParts, fmt.Sprintf("价差 <code>%+d p</code>（%+.1f%%）", *depth.Spread, 100**depth.RelativeSpread))
		}
	}
	if len(priceParts) > 0 {
		summary += "\n💰 " + strings.Join(priceParts, " · ")
	}
	if depth.Spread != nil && *depth.Spread < 0 {
		if english {
			summary += "\n⚠️ <i>Crossing quotes may not fill simultaneously.</i>"
		} else {
			summary += "\n⚠️ <i>买卖挂牌可能无法同时成交。</i>"
		}
	}
	result := "<blockquote>" + summary + "</blockquote>"
	books := []struct {
		icon string
		name string
		side domain.DepthSide
	}{{"🔴", "卖盘", depth.Sell}, {"🟢", "买盘", depth.Buy}}
	if english {
		books[0].name, books[1].name = "Asks", "Bids"
	}
	for _, book := range books {
		if len(book.side.Levels) == 0 {
			continue
		}
		levels := book.side.Levels[:min(5, len(book.side.Levels))]
		var ladder strings.Builder
		total := 0
		for idx, level := range levels {
			total += level.Quantity
			if idx > 0 {
				ladder.WriteByte('\n')
			}
			if english {
				fmt.Fprintf(&ladder, "%5d p │ %2d ord │ cum %4d", level.Price, level.Orders, total)
			} else {
				fmt.Fprintf(&ladder, "%5d p │ %2d 单 │ 累计 %4d 件", level.Price, level.Orders, total)
			}
		}
		if english {
			result += fmt.Sprintf("\n\n%s <b>%s top %d levels</b> (price / orders / cumulative)\n<code>%s</code>\n<i>Near-best qty %d · Top party share %.0f%%</i>",
				book.icon, book.name, len(levels), ladder.String(), book.side.NearQuantity, 100*book.side.Concentration)
		} else {
			result += fmt.Sprintf("\n\n%s <b>%s前 %d 档</b>（价格 / 单数 / 累计件数）\n<code>%s</code>\n<i>最优价附近 %d 件 · 最大已识别交易方份额 %.0f%%</i>",
				book.icon, book.name, len(levels), ladder.String(), book.side.NearQuantity, 100*book.side.Concentration)
		}
	}
	return result
}
