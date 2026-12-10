package bot

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"formawatch/internal/domain"
	"formawatch/internal/metrics"
	"formawatch/internal/storage"
)

func tradeLabel(kind domain.TradeKind) string {
	return map[domain.TradeKind]string{domain.TradeBuy: "购入", domain.TradeSell: "出售", domain.TradeOpening: "期初或增加库存", domain.TradeRemove: "减少库存"}[kind]
}

func tradeError(err error) string {
	switch {
	case errors.Is(err, domain.ErrTradeStock):
		return "成交日期的库存不足。检查数量、日期与期初库存后重试。"
	case errors.Is(err, storage.ErrRuleChanged):
		return "监控已变更。请打开最新监控后重新确认。"
	case errors.Is(err, domain.ErrTradeChanged):
		return "交易已被更正。请重新打开交易详情。"
	default:
		return "交易字段无效，请重新录入。"
	}
}

func (i *interaction) tradeCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return i.requestLedgerPage(ctx, "ledger", " ")
	}
	if len(args) < 4 {
		return i.say("用法 /trade buy|sell|opening|remove 商品slug 数量 总价 [时间] [属性=值] [-- 备注]\n期初成本未知或减少库存时填 ?。")
	}
	kind := domain.TradeKind(args[0])
	if tradeLabel(kind) == "" {
		return i.say("请选择 buy、sell、opening 或 remove。")
	}
	item, err := i.item(ctx, args[1])
	if err != nil {
		return i.say(err.Error())
	}
	r := domain.Rule{Slug: item.Slug, Source: "all"}
	if item.MaxRank != nil {
		rank := 0
		r.Rank = &rank
	}
	fields := slices.Clone(args[2:4])
	for n := 4; n < len(args); n++ {
		field := args[n]
		name, _, attr := strings.Cut(field, "=")
		if field == "--" {
			fields = append(fields, args[n:]...)
			break
		}
		if attr && slices.Contains([]string{"rank", "charges", "amber_stars", "cyan_stars", "subtype"}, name) {
			if err = applyFields(&r, []string{field}); err != nil {
				return i.say(err.Error())
			}
		} else {
			fields = append(fields, field)
		}
	}
	if err = validateItem(item, r); err != nil {
		return i.say(err.Error())
	}
	i.session.TradeComplete = false
	i.session.Trade = domain.Trade{ID: token(), Item: domain.PositionItem{ItemID: item.ID, Slug: item.Slug, Rank: r.Rank, Charges: r.Charges, AmberStars: r.AmberStars, CyanStars: r.CyanStars, Subtype: r.Subtype}, Kind: kind}
	return i.tradeInput(ctx, fields)
}

func (i *interaction) startTrade(ctx context.Context, r domain.Rule, kind domain.TradeKind, complete bool) error {
	item, err := i.item(ctx, r.Slug)
	if err != nil {
		return i.say(err.Error())
	}
	if err = validateItem(item, r); err != nil {
		return i.say("请从商品页选择确切的交易属性。" + err.Error())
	}
	origin := i.session.Trade
	i.session.Trade = domain.Trade{ID: token(), Item: domain.PositionItem{ItemID: item.ID, Slug: item.Slug, Rank: r.Rank, Charges: r.Charges, AmberStars: r.AmberStars, CyanStars: r.CyanStars, Subtype: r.Subtype}, Kind: kind}
	if i.session.Step == "complete-choice" && origin.RuleID == r.ID {
		i.session.Trade.EventID, i.session.Trade.EventKind = origin.EventID, origin.EventKind
	}
	if complete || i.session.Step == "complete-choice" {
		i.session.Trade.RuleID = r.ID
	}
	i.session.TradeComplete = complete
	if complete {
		i.session.Draft, i.session.Revision = r, r.Revision
		i.session.Trade.RuleID = r.ID
	}
	return i.tradeInputPage("")
}

func (i *interaction) tradeInputPage(notice string) error {
	t := i.session.Trade
	text := fmt.Sprintf("📒 <b>%s</b> · <code>%s</code>\n<blockquote>发送：<code>件数 实际总白金 [交易时间] [-- 备注]</code>\n示例：<code>2 40 2026-12-01T12:00:00+08:00 -- 游戏内确认</code>\n<i>省略时间则使用当前时间。</i></blockquote>", esc(tradeLabel(t.Kind)), esc(t.Item.Label()))
	if t.Kind == domain.TradeOpening || t.Kind == domain.TradeRemove {
		text += "\n<i>未知成本或减少库存时金额填 ?，零白金成本填 0。</i>"
	}
	if notice != "" {
		text += "\n\n💬 <i>" + esc(notice) + "</i>"
	}
	return i.view(text, "ledger-input", []choice{button("✖ 取消", "cmd cancel")})
}

func (i *interaction) tradeInput(ctx context.Context, args []string) error {
	t := i.session.Trade
	if t.ID == "" {
		return i.say("交易录入已失效。")
	}
	var note string
	if index := slices.Index(args, "--"); index >= 0 {
		note = strings.Join(args[index+1:], " ")
		args = args[:index]
	}
	if len(args) < 2 || len(args) > 3 {
		return i.tradeInputPage("请填写数量与实际总白金。")
	}
	quantity, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return i.tradeInputPage("数量须为正整数。")
	}
	t.Quantity, t.Notes = quantity, note
	t.Platinum = nil
	if args[1] != "?" {
		amount, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return i.tradeInputPage("总白金须为整数。")
		}
		t.Platinum = &amount
	}
	if len(args) == 3 {
		t.At, err = time.Parse(time.RFC3339, args[2])
		if err != nil {
			t.At, err = time.ParseInLocation("2006-01-02T15:04", args[2], i.location(ctx))
		}
		if err != nil {
			return i.tradeInputPage("时间格式无效。")
		}
	} else if t.Revision == 0 || t.At.IsZero() {
		t.At = i.now
	}
	if err = t.Validate(i.now); err != nil {
		return i.tradeInputPage(tradeError(err))
	}
	i.session.Trade = t
	return i.confirmTradePage(ctx)
}

func platinum(v *int64) string {
	if v == nil {
		return "未知"
	}
	return strconv.FormatInt(*v, 10) + " p"
}

func (i *interaction) tradeDescription(ctx context.Context, t domain.Trade) string {
	body := fmt.Sprintf("数量 <code>%d</code> 件 · <b>总白金 %s</b>", t.Quantity, esc(platinum(t.Platinum)))
	if t.Platinum != nil && t.Quantity > 0 {
		body += fmt.Sprintf(" · 单价 <code>%.2f p/件</code>", float64(*t.Platinum)/float64(t.Quantity))
	}
	body += "\n交易时间 " + esc(i.time(ctx, t.At))
	if t.Notes != "" {
		body += "\n备注 " + esc(t.Notes)
	}
	return fmt.Sprintf("📒 <b>%s</b> · <code>%s</code>\n<blockquote>%s</blockquote>", esc(tradeLabel(t.Kind)), esc(t.Item.Label()), body)
}

func (i *interaction) confirmTradePage(ctx context.Context) error {
	t := i.session.Trade
	text := i.tradeDescription(ctx, t)
	label := "✅ 确认记录"
	if t.Revision > 0 {
		label = "✅ 确认更正"
	}
	if t.Voided {
		label = "🗑 确认撤销"
		text += "\n\n⚠️ <i>撤销后将重新核算库存及历史成本，原记录保留供核对。</i>"
	}
	if i.session.TradeComplete {
		text += "\n<i>确认后同时完成关联监控。</i>"
	} else if t.RuleID != "" {
		text += "\n<i>所关联的监控将继续运行。</i>"
	}
	rows := [][]choice{{button(label, "ledger-confirm")}}
	if !t.Voided {
		rows = append(rows, []choice{button("✏️ 修改输入", "ledger-edit draft")})
	}
	return i.view(text, "ledger-confirm", append(rows, []choice{button("✖ 取消", "cmd cancel")})...)
}

func (i *interaction) tradeAction(ctx context.Context, kind, arg string) error {
	switch kind {
	case "ledger":
		return i.requestLedgerPage(ctx, "ledger", " ")
	case "ledger-item":
		return i.view("📒 <b>交易操作</b> · <code>"+esc(i.session.Item.Slug)+"</code>", "ledger-item",
			[]choice{button("🟢 记录购入", "ledger-input buy"), button("🔵 记录出售", "ledger-input sell")},
			[]choice{button("📦 录入期初库存", "ledger-input opening"), button("➖ 减少库存", "ledger-input remove")},
			[]choice{button("📊 此商品持仓", "ledger-position item"), button("📜 此商品交易历史", "ledger-journal item 0")},
			[]choice{button("⬅ 返回商品", "item")})
	case "ledger-input":
		return i.startTrade(ctx, i.session.Item, domain.TradeKind(arg), false)
	case "ledger-confirm":
		if i.session.Step != "ledger-confirm" || i.session.Trade.ID == "" {
			return i.say("确认已失效。")
		}
		change := storage.TradeChange{Trade: i.session.Trade}
		if i.session.TradeComplete {
			rule := i.session.Draft
			rule.Revision = i.session.Revision
			change.Complete = &storage.RuleChange{Rule: rule, Complete: true}
		}
		i.tradeChange = &change
		text := "✅ <b>已保存交易</b> · <code>" + esc(change.Trade.Item.Label()) + "</code>"
		if change.Trade.Voided {
			text = "🗑 <b>已撤销该笔交易。</b>"
		}
		if change.Complete != nil {
			text += "\n<i>已完成监控。</i>"
		}
		i.session.Trade = domain.Trade{}
		return i.view(text, "ledger-saved", []choice{button("📒 我的交易", "ledger"), button("📜 交易历史", "ledger-journal all 0")}, []choice{button("🏠 主菜单", "cmd start")})
	case "ledger-detail", "ledger-edit", "ledger-void":
		if arg == "draft" {
			return i.tradeInputPage("")
		}
		t, err := i.bot.Store.Trade(ctx, i.key, arg)
		if errors.Is(err, sql.ErrNoRows) {
			return i.say("找不到该交易。")
		}
		if err != nil {
			return err
		}
		if kind == "ledger-edit" || kind == "ledger-void" {
			if t.Voided {
				return i.say("交易已撤销。")
			}
			i.session.Trade, i.session.TradeComplete = t, false
			if kind == "ledger-void" {
				i.session.Trade.Voided = true
				return i.confirmTradePage(ctx)
			}
			return i.tradeInputPage("输入正确的数量和金额。省略时间会保留原交易时间。")
		}
		text := i.tradeDescription(ctx, t) + fmt.Sprintf("\n<i>修订 %d · 入账 %s</i>", t.Revision, esc(i.time(ctx, t.RecordedAt)))
		var rows [][]choice
		if t.Voided {
			text += "\n🗑 <b>已撤销</b>"
		} else {
			rows = append(rows, []choice{button("✏️ 更正", "ledger-edit "+arg), button("🗑 撤销", "ledger-void "+arg)})
		}
		return i.view(text, "ledger-detail", append(rows, []choice{button("📜 交易历史", "ledger-journal all 0"), button("📒 我的交易", "ledger")})...)
	case "ledger-refresh":
		i.session.ScreenPool, i.session.ScreenSide, i.session.ScreenFilter = "holdings", "buy", screenFilter{Sort: "fresh"}
		return i.screenAction(ctx, "screen-refresh", "")
	case "ledger-position", "ledger-positions", "ledger-journal", "ledger-stats":
		return i.requestLedgerPage(ctx, kind, arg)
	case "ledger-export":
		i.analysisKind, i.analysisPeriod = "ledger-export", arg
		if i.bot.quotes == nil {
			i.loadLedgerExport(ctx)
			i.sendAnalysisMedia(ctx)
			return i.renderLedgerExport("")
		}
		return i.renderLedgerExport("正在生成交易附件…")
	}
	return nil
}

func (i *interaction) tradeJournal(ctx context.Context, mode string, page int) error {
	position := ""
	if mode == "item" {
		itemID, err := i.resolveItemID(ctx, i.session.Item.Slug)
		if err != nil {
			return err
		}
		position = positionKey(i.session.Item, itemID)
	}
	cutoff := time.Time{}
	if days, ok := parseInt(mode); ok {
		cutoff = i.now.AddDate(0, 0, -days)
	}
	const size = 7
	// Persisted trade timestamps are in milliseconds. Round a sub-millisecond
	// lower bound up so rows immediately before it still stay excluded.
	if cutoff.After(cutoff.Truncate(time.Millisecond)) {
		cutoff = cutoff.Truncate(time.Millisecond).Add(time.Millisecond)
	}
	trades, count, page, err := i.bot.Store.TradePage(ctx, i.key, cutoff, position, page, size)
	if err != nil {
		return err
	}
	last := max(0, (count-1)/size)
	var rows [][]choice
	for _, t := range trades {
		label := fmt.Sprintf("%s · %s · %d 件 · %s", tradeLabel(t.Kind), t.Item.Slug, t.Quantity, platinum(t.Platinum))
		if t.Voided {
			label = "已撤销 · " + label
		}
		rows = append(rows, []choice{button(label, "ledger-detail "+t.ID)})
	}
	rows = append(rows, pager(page, last, "ledger-journal "+mode+" "))
	if mode != "item" {
		rows = append(rows, []choice{button(markSelected(mode == "7", "7 天"), "ledger-journal 7 0"),
			button(markSelected(mode == "30", "30 天"), "ledger-journal 30 0"),
			button(markSelected(mode == "90", "90 天"), "ledger-journal 90 0"),
			button(markSelected(mode == "all" || mode == "", "全部"), "ledger-journal all 0")})
	}
	return i.view(fmt.Sprintf("📜 <b>真实交易历史</b> · <code>%d</code> 笔 · 第 <code>%d/%d</code> 页", count, page+1, last+1), "ledger-journal", append(rows, []choice{button("📒 我的交易", "ledger")})...)
}

func (i *interaction) resolveItemID(ctx context.Context, slug string) (string, error) {
	item, err := i.bot.Store.CatalogItem(ctx, slug)
	if err != nil {
		return "", err
	}
	if item.ID != "" {
		return item.ID, nil
	}
	cached, exists, err := i.bot.Store.ItemAnyLanguage(ctx, slug)
	if err != nil || !exists {
		return "", err
	}
	return cached.ID, nil
}

func positionKey(r domain.Rule, itemID string) string {
	return (domain.PositionItem{ItemID: itemID, Rank: r.Rank, Charges: r.Charges, AmberStars: r.AmberStars, CyanStars: r.CyanStars, Subtype: r.Subtype}).Key()
}

func (i *interaction) positionPage(ctx context.Context, target string) error {
	if target == "item" {
		itemID, err := i.resolveItemID(ctx, i.session.Item.Slug)
		if err != nil {
			return err
		}
		target = positionKey(i.session.Item, itemID)
	}
	trades, err := i.bot.Store.PositionTrades(ctx, i.key, target)
	if err != nil {
		return err
	}
	rebuilt := metrics.Time(ctx, metrics.Ledger)
	book, err := domain.RebuildLedger(trades, false)
	rebuilt()
	if err != nil {
		return err
	}
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	r, err := i.defaults(p, true)
	if err != nil {
		return err
	}
	for _, pos := range book.Positions {
		value, err := i.positionValues(ctx, r, []domain.Position{pos})
		if err != nil {
			return err
		}
		val := value[0]
		summary := fmt.Sprintf("库存 <b>%d 件</b> · 剩余已知成本 <code>%d p</code> · 未知成本 <code>%d</code> 件\n已实现收益（已知成本出售）<b>%+d p</b> · 成本未知出售 <code>%d</code> 笔",
			pos.Quantity, pos.KnownCost, pos.UnknownQuantity, pos.Realized, pos.UnknownSales)
		if pos.Quantity > pos.UnknownQuantity {
			summary += fmt.Sprintf("\n已知成本件均价 <code>%.2f p</code>", float64(pos.KnownCost)/float64(pos.Quantity-pos.UnknownQuantity))
		}
		text := "📊 <b>持仓详情</b> · <code>" + esc(pos.Item.Label()) + "</code>\n\n<blockquote>" + summary + "</blockquote>"
		if pos.Quantity > 0 {
			var quoteLines []string
			for _, quote := range []struct {
				label string
				ref   storage.ReferenceQuote
			}{{"卖方报价", val.ask}, {"买方报价", val.bid}} {
				if quote.ref.Price == nil {
					quoteLines = append(quoteLines, quote.label+"：<i>未知</i>")
					continue
				}
				amount := int64(*quote.ref.Price) * pos.Quantity
				line := fmt.Sprintf("%s <code>%d p/件</code> · 参考值 <b>%d p</b> · %s", quote.label, *quote.ref.Price, amount, esc(i.time(ctx, quote.ref.At)))
				if i.now.Sub(quote.ref.At) > domain.QuoteFreshness {
					line += " · ⚠️ 已过期"
				} else if pos.UnknownQuantity == 0 {
					line += fmt.Sprintf(" · 未实现变化 <b>%+d p</b>", amount-pos.KnownCost)
				}
				quoteLines = append(quoteLines, line)
			}
			text += "\n\n<b>💰 市场参考估值</b>\n<blockquote>" + strings.Join(quoteLines, "\n") + "</blockquote>\n<i>按单件挂牌价乘持仓件数估算，可见报价仅覆盖样本。</i>"
		}
		return i.view(text, "ledger-position", []choice{button("📜 交易历史", "ledger-journal all 0"), button("📊 查看持仓", "ledger-positions cost 0")}, []choice{button("📒 我的交易", "ledger")})
	}
	return i.view("📒 <b>当前交易变体没有账本记录。</b>", "ledger-position", []choice{button("📒 我的交易", "ledger"), button("⬅ 返回商品", "item")})
}

type positionValue struct {
	position domain.Position
	ask, bid storage.ReferenceQuote
}

func (i *interaction) positionValues(ctx context.Context, r domain.Rule, positions []domain.Position) ([]positionValue, error) {
	values := make([]positionValue, len(positions))
	keys := make([]string, 0, 2*len(positions))
	for n, pos := range positions {
		variant := positionRule(r, pos.Item)
		if pos.Quantity > 0 {
			keys = append(keys, variant.SeriesKey("sell"), variant.SeriesKey("buy"))
		}
		values[n].position = pos
	}
	quotes, err := i.bot.Store.ReferenceQuotes(ctx, keys, i.now.AddDate(0, 0, -i.bot.Config.Database.RetentionDays), i.now)
	if err != nil {
		return nil, err
	}
	for n, v := range values {
		variant := positionRule(r, v.position.Item)
		ask, bid := quotes[variant.SeriesKey("sell")], quotes[variant.SeriesKey("buy")]
		if v.position.Quantity > 0 && i.bot.Market != nil {
			if sample, ok := i.bot.Market.LastSnapshot(variant.Query()); ok && !sample.At.IsZero() {
				buy, sell := variant.BestListings(sample.Orders)
				if sample.At.After(ask.At) {
					ask = storage.ReferenceQuote{At: sample.At, Source: sample.SampleSource()}
					if sell.Count > 0 {
						p := sell.Order.Platinum
						ask.Price = &p
					}
				}
				if sample.At.After(bid.At) {
					bid = storage.ReferenceQuote{At: sample.At, Source: sample.SampleSource()}
					if buy.Count > 0 {
						p := buy.Order.Platinum
						bid.Price = &p
					}
				}
			}
		}
		values[n].ask, values[n].bid = ask, bid
	}
	return values, nil
}

func positionRule(r domain.Rule, p domain.PositionItem) domain.Rule {
	r.Slug, r.Rank, r.Charges, r.AmberStars, r.CyanStars, r.Subtype = p.Slug, p.Rank, p.Charges, p.AmberStars, p.CyanStars, p.Subtype
	r.ID, r.Mode, r.PerTrade = "", domain.Threshold, 1
	if r.HasExtraVariant() {
		r.Source = "all"
	}
	return r
}

func (i *interaction) portfolioPage(ctx context.Context, order string, page int) error {
	trades, err := i.bot.Store.Trades(ctx, i.key)
	if err != nil {
		return err
	}
	rebuilt := metrics.Time(ctx, metrics.Ledger)
	book, err := domain.RebuildLedger(trades, false)
	rebuilt()
	if err != nil {
		return err
	}
	p, err := i.preferences(ctx)
	if err != nil {
		return err
	}
	r, err := i.defaults(p, true)
	if err != nil {
		return err
	}
	values, err := i.positionValues(ctx, r, book.Positions)
	if err != nil {
		return err
	}
	var bought, sold, cost, pnl, unknown, missing, askCovered, askValue, bidCovered, bidValue, unrealized, unrealizedCovered int64
	var unknownSales int
	var active []positionValue
	for _, v := range values {
		pos := v.position
		bought += pos.Bought
		sold += pos.Sold
		cost += pos.KnownCost
		pnl += pos.Realized
		unknown += pos.UnknownQuantity
		unknownSales += pos.UnknownSales
		if pos.Quantity == 0 {
			continue
		}
		active = append(active, v)
		if v.ask.Price == nil || i.now.Sub(v.ask.At) > domain.QuoteFreshness {
			missing += pos.Quantity
		} else {
			value := int64(*v.ask.Price) * pos.Quantity
			askValue += value
			askCovered += pos.Quantity
			if pos.UnknownQuantity == 0 {
				unrealized += value - pos.KnownCost
				unrealizedCovered += pos.Quantity
			}
		}
		if v.bid.Price != nil && i.now.Sub(v.bid.At) <= domain.QuoteFreshness {
			bidValue += int64(*v.bid.Price) * pos.Quantity
			bidCovered += pos.Quantity
		}
	}
	valueLabel := func(value, count int64, signed bool) string {
		if count == 0 {
			return "未知 · 覆盖 0 件"
		}
		if signed {
			return fmt.Sprintf("%+d p · 覆盖 %d 件", value, count)
		}
		return fmt.Sprintf("%d p · 覆盖 %d 件", value, count)
	}
	realCard := fmt.Sprintf("实际购入 %d p · 实际出售 %d p\n剩余已知成本 %d p · <b>已实现收益 %+d p</b>（完整已知成本出售）\n未知成本 <code>%d</code> 件 · 成本未知出售 <code>%d</code> 笔",
		bought, sold, cost, pnl, unknown, unknownSales)
	refCard := fmt.Sprintf("新鲜卖价参考 <code>%s</code>\n新鲜买价参考 <code>%s</code>\n缺少新鲜卖价 <code>%d</code> 件 · 参考未实现变化 <b>%s</b>",
		esc(valueLabel(askValue, askCovered, false)), esc(valueLabel(bidValue, bidCovered, false)), missing, esc(valueLabel(unrealized, unrealizedCovered, true)))
	text := fmt.Sprintf("📒 <b>我的交易</b> · <code>%d</code> 个持仓变体\n\n<b>💼 真实成交账本</b>\n<blockquote>%s</blockquote>\n\n<b>💰 市场参考估值</b>\n<blockquote>%s</blockquote>",
		len(active), realCard, refCard)
	var rows [][]choice
	if order != "" {
		value := func(v positionValue) int64 {
			if v.ask.Price == nil || i.now.Sub(v.ask.At) > domain.QuoteFreshness {
				return -1
			}
			return int64(*v.ask.Price) * v.position.Quantity
		}
		slices.SortStableFunc(active, func(a, b positionValue) int {
			switch order {
			case "value":
				return cmp.Compare(value(b), value(a))
			case "pnl":
				return cmp.Compare(b.position.Realized, a.position.Realized)
			case "date":
				return b.position.LastTrade.Compare(a.position.LastTrade)
			case "name":
				return cmp.Compare(a.position.Item.Slug, b.position.Item.Slug)
			default:
				return cmp.Compare(b.position.KnownCost, a.position.KnownCost)
			}
		})
		last := max(0, (len(active)-1)/7)
		page = max(0, min(last, page))
		for _, v := range active[page*7 : min(len(active), (page+1)*7)] {
			pos := v.position
			rows = append(rows, []choice{button(fmt.Sprintf("%s · %d 件", pos.Item.Label(), pos.Quantity), "ledger-position "+pos.Item.Key())})
		}
		rows = append(rows, pager(page, last, "ledger-positions "+order+" "))
		rows = append(rows, []choice{
			button(markSelected(order == "cost", "成本"), "ledger-positions cost 0"),
			button(markSelected(order == "value", "估值"), "ledger-positions value 0"),
			button(markSelected(order == "pnl", "收益"), "ledger-positions pnl 0"),
			button(markSelected(order == "date", "最近交易"), "ledger-positions date 0"),
			button(markSelected(order == "name", "名称"), "ledger-positions name 0"),
		})
	}
	return i.view(text, "ledger", append(rows,
		[]choice{button("📊 查看持仓", "ledger-positions cost 0"), button("📜 交易历史", "ledger-journal all 0"), button("🔍 搜索商品录入", "cmd search")},
		[]choice{button("📈 收益统计", "ledger-stats 30"), button("🔄 刷新估值", "ledger-refresh")},
		[]choice{button("📥 交易 CSV", "ledger-export trades"), button("📥 持仓 CSV", "ledger-export positions"), button("📥 成本 CSV", "ledger-export allocations"), button("📥 收益 CSV", "ledger-export pnl")},
		[]choice{button("🏠 主菜单", "cmd start")})...)
}

func (i *interaction) renderLedgerExport(notice string) error {
	if notice == "" {
		notice = "📥 <b>交易导出</b>\n" + esc(i.analysisText)
	} else {
		notice = "📥 <b>交易导出</b>\n⏳ <i>" + esc(notice) + "</i>"
	}
	return i.view(notice, "ledger-export", []choice{button("📒 我的交易", "ledger"), button("🏠 主菜单", "cmd start")})
}

func (i *interaction) loadLedgerExport(ctx context.Context) {
	i.analysisText = "交易导出失败。"
	trades, err := i.bot.Store.ExportTrades(ctx, i.key, 10001)
	if err != nil {
		i.bot.Log.Warn("ledger_export_read_failed", "error", err)
		return
	}
	if len(trades) > 10000 {
		i.analysisText = "导出上限为 10000 笔交易。"
		return
	}
	rebuilt := metrics.Time(ctx, metrics.Ledger)
	book, err := domain.RebuildLedger(trades, true)
	rebuilt()
	if err != nil {
		i.bot.Log.Warn("ledger_export_rebuild_failed", "error", err)
		return
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	write := func(columns ...string) { _ = w.Write(columns) } // bytes.Buffer cannot report a write failure.
	integer := func(n int64) string { return strconv.FormatInt(n, 10) }
	optional := func(v *int64) string {
		if v == nil {
			return ""
		}
		return integer(*v)
	}
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
	switch i.analysisPeriod {
	case "trades":
		write("trade_id", "item_id", "variant", "kind", "quantity", "total_platinum", "traded_at_utc", "recorded_at_utc", "revision", "voided", "notes", "rule_id", "event_kind", "event_id")
		for _, t := range trades {
			write(t.ID, csvSafe(t.Item.ItemID), csvSafe(t.Item.Label()), string(t.Kind), integer(t.Quantity), optional(t.Platinum), stamp(t.At), stamp(t.RecordedAt), integer(t.Revision), strconv.FormatBool(t.Voided), csvSafe(t.Notes), csvSafe(t.RuleID), csvSafe(t.EventKind), optional(t.EventID))
		}
	case "positions":
		write("item_id", "variant", "quantity", "remaining_known_cost_platinum", "unknown_cost_quantity", "last_trade_utc")
		for _, p := range book.Positions {
			if p.Quantity > 0 {
				write(csvSafe(p.Item.ItemID), csvSafe(p.Item.Label()), integer(p.Quantity), integer(p.KnownCost), integer(p.UnknownQuantity), stamp(p.LastTrade))
			}
		}
	case "allocations":
		write("acquisition_id", "disposal_id", "quantity", "allocated_cost_platinum", "held_seconds")
		for _, a := range book.Allocations {
			write(a.PurchaseID, a.DisposalID, integer(a.Quantity), optional(a.Cost), integer(int64(a.Held/time.Second)))
		}
	case "pnl":
		write("sale_id", "item_id", "variant", "sold_at_utc", "actual_sale_platinum", "allocated_cost_platinum", "realized_pnl_platinum", "unknown_cost_quantity")
		for _, s := range book.Sales {
			write(s.Trade.ID, csvSafe(s.Trade.Item.ItemID), csvSafe(s.Trade.Item.Label()), stamp(s.Trade.At), optional(s.Trade.Platinum), optional(s.Cost), optional(s.PnL), integer(s.UnknownQuantity))
		}
	default:
		return
	}
	w.Flush()
	if buf.Len() > 2<<20 {
		i.analysisText = "导出文件超过 2 MiB 上限。"
		return
	}
	i.analysisText = "交易导出 · UTC · 空金额表示未知。"
	i.analysisMedia = buf.Bytes()
}

func csvSafe(text string) string {
	trimmed := strings.TrimLeftFunc(text, func(r rune) bool { return r == '\uFEFF' || unicode.IsSpace(r) && r != '\t' && r != '\r' && r != '\n' })
	if trimmed != "" && strings.ContainsRune("=+-@\t\r\n", rune(trimmed[0])) {
		return "'" + text
	}
	return text
}

func (i *interaction) ledgerStats(ctx context.Context, period string) error {
	trades, err := i.bot.Store.Trades(ctx, i.key)
	if err != nil {
		return err
	}
	rebuilt := metrics.Time(ctx, metrics.Ledger)
	book, err := domain.RebuildLedger(trades, true)
	rebuilt()
	if err != nil {
		return err
	}
	from := time.Time{}
	if days, ok := parseInt(period); ok {
		from = i.now.AddDate(0, 0, -days)
	}
	label := period + " 天"
	if period == "all" {
		label = "全部"
	}
	var bought, sold, pnl, cost, totalQuantity int64
	var holdingSeconds float64
	var buys, sells, unknown int
	saleIDs := make(map[string]bool)
	for _, t := range trades {
		if !t.Voided && t.Kind == domain.TradeBuy && !t.At.Before(from) {
			bought += *t.Platinum
			buys++
		}
	}
	zone := i.location(ctx)
	byDate := map[string]int64{}
	for _, sale := range book.Sales {
		t := sale.Trade
		if t.At.Before(from) {
			continue
		}
		salesDay := t.At.In(zone).Format(time.DateOnly)
		sold += *t.Platinum
		sells++
		saleIDs[t.ID] = true
		if sale.PnL == nil {
			unknown++
			continue
		}
		cost += *sale.Cost
		pnl += *sale.PnL
		byDate[salesDay] += *sale.PnL
	}
	for _, a := range book.Allocations {
		if saleIDs[a.DisposalID] {
			holdingSeconds += a.Held.Seconds() * float64(a.Quantity)
			totalQuantity += a.Quantity
		}
	}
	body := fmt.Sprintf("🟢 购入 <code>%d</code> 笔 · <code>%d p</code>\n🔵 出售 <code>%d</code> 笔 · <code>%d p</code>\n💰 <b>确定已实现收益 %+d p</b> · 对应成本 <code>%d p</code>\n❓ 成本未知出售 <code>%d</code> 笔", buys, bought, sells, sold, pnl, cost, unknown)
	if cost > 0 {
		body += fmt.Sprintf("\n📊 已知成本出售收益率 <b>%+.1f%%</b>", 100*float64(pnl)/float64(cost))
	} else {
		body += "\n📊 <i>已知成本出售收益率无法计算</i>"
	}
	if totalQuantity > 0 {
		body += fmt.Sprintf("\n⏱ 售出件数加权持有时间 <code>%.1f 小时</code>", holdingSeconds/float64(totalQuantity)/3600)
	}
	text := fmt.Sprintf("📈 <b>账本收益统计</b> · <code>%s</code>\n\n<blockquote>%s</blockquote>", esc(label), body)
	var days []string
	for day := range byDate {
		days = append(days, day)
	}
	slices.Sort(days)
	slices.Reverse(days)
	if len(days) > 0 {
		var dayLines []string
		for _, day := range days[:min(7, len(days))] {
			dayLines = append(dayLines, fmt.Sprintf("<code>%s</code> │ <b>%+d p</b>", day, byDate[day]))
		}
		text += "\n\n<b>📅 近期每日收益</b>\n<blockquote>" + strings.Join(dayLines, "\n") + "</blockquote>"
	}
	return i.view(text, "ledger-stats",
		[]choice{button(markSelected(period == "7", "7 天"), "ledger-stats 7"),
			button(markSelected(period == "30", "30 天"), "ledger-stats 30"),
			button(markSelected(period == "90", "90 天"), "ledger-stats 90"),
			button(markSelected(period == "all", "全部"), "ledger-stats all")},
		[]choice{button("📒 我的交易", "ledger")})
}

func (i *interaction) requestLedgerPage(ctx context.Context, kind, arg string) error {
	i.analysisKind, i.analysisPeriod = "ledger-view", kind+" "+arg
	if i.bot.quotes == nil {
		i.loadLedgerPage(ctx)
		return i.renderLedgerPage("")
	}
	return i.renderLedgerPage("正在读取交易账本…")
}

func (i *interaction) loadLedgerPage(ctx context.Context) {
	kind, arg, _ := strings.Cut(i.analysisPeriod, " ")
	mode, n, _ := strings.Cut(arg, " ")
	page, _ := parseInt(n)
	var err error
	switch kind {
	case "ledger":
		err = i.portfolioPage(ctx, "", 0)
	case "ledger-positions":
		err = i.portfolioPage(ctx, mode, page)
	case "ledger-journal":
		err = i.tradeJournal(ctx, mode, page)
	case "ledger-position":
		err = i.positionPage(ctx, arg)
	case "ledger-stats":
		err = i.ledgerStats(ctx, arg)
	}
	i.ledgerPageLoaded = err == nil
	if err != nil {
		i.bot.Log.Warn("ledger_read_failed", "error", err)
	}
}

func (i *interaction) renderLedgerPage(notice string) error {
	if notice == "" && i.ledgerPageLoaded {
		return nil
	}
	if notice == "" {
		notice = "读取交易账本失败。"
	}
	return i.view("📒 <b>我的交易</b>\n⏳ <i>"+esc(notice)+"</i>", "ledger-loading", []choice{button("🏠 主菜单", "cmd start")})
}
