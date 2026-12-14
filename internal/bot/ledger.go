package bot

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"formawatch/internal/domain"
	"formawatch/internal/metrics"
)

func tradeLabel(kind domain.TradeKind, english bool) string {
	if english {
		return map[domain.TradeKind]string{domain.TradeBuy: "Buy", domain.TradeSell: "Sell", domain.TradeOpening: "Opening / add", domain.TradeRemove: "Remove stock"}[kind]
	}
	return map[domain.TradeKind]string{domain.TradeBuy: "购入", domain.TradeSell: "出售", domain.TradeOpening: "期初或增加库存", domain.TradeRemove: "减少库存"}[kind]
}

func platinum(v *int64, english bool) string {
	if v == nil {
		if english {
			return "Unknown"
		}
		return "未知"
	}
	return strconv.FormatInt(*v, 10) + " p"
}

func (i *interaction) tradeDescription(ctx context.Context, t domain.Trade) string {
	body := fmt.Sprintf(i.tr("数量 <code>%d</code> 件 · <b>总白金 %s</b>", "Qty <code>%d</code> · <b>Total %s</b>"), t.Quantity, esc(platinum(t.Platinum, i.english)))
	if t.Platinum != nil && t.Quantity > 0 {
		body += fmt.Sprintf(i.tr(" · 单价 <code>%.2f p/件</code>", " · Unit <code>%.2f p/unit</code>"), float64(*t.Platinum)/float64(t.Quantity))
	}
	body += i.tr("\n交易时间 ", "\nTraded ") + esc(i.time(ctx, t.At))
	if t.Notes != "" {
		body += i.tr("\n备注 ", "\nNotes ") + esc(t.Notes)
	}
	return fmt.Sprintf("📒 <b>%s</b> · <code>%s</code>\n<blockquote>%s</blockquote>", esc(tradeLabel(t.Kind, i.english)), esc(t.Item.Label()), body)
}

func (i *interaction) ledgerArchive() error {
	return i.view(i.tr("📒 <b>旧交易记录</b> · 只读", "📒 <b>Trade archive</b> · Read-only"), "ledger",
		[]choice{button("📜 交易历史", "ledger-journal all 0"), button("📥 交易 CSV", "ledger-export trades")},
		[]choice{button("📥 持仓 CSV", "ledger-export positions"), button("📥 成本 CSV", "ledger-export allocations"), button("📥 收益 CSV", "ledger-export pnl")},
		[]choice{button("🏠 主菜单", "cmd start")})
}

func (i *interaction) tradeAction(ctx context.Context, kind, arg string) error {
	switch kind {
	case "ledger":
		return i.ledgerArchive()
	case "ledger-detail":
		t, err := i.bot.Store.Trade(ctx, i.key, arg)
		if errors.Is(err, sql.ErrNoRows) {
			return i.say(i.tr("找不到该交易。", "Trade not found."))
		}
		if err != nil {
			return err
		}
		text := i.tradeDescription(ctx, t) + fmt.Sprintf(i.tr("\n<i>修订 %d · 入账 %s</i>", "\n<i>Revision %d · Recorded %s</i>"), t.Revision, esc(i.time(ctx, t.RecordedAt)))
		if t.Voided {
			text += i.tr("\n🗑 <b>已撤销</b>", "\n🗑 <b>Voided</b>")
		}
		return i.view(text, "ledger-detail", []choice{button("📜 交易历史", "ledger-journal all 0"), button("📒 旧交易记录", "ledger")})
	case "ledger-journal":
		return i.requestLedgerPage(ctx, arg)
	case "ledger-export":
		i.analysisKind, i.analysisPeriod = "ledger-export", arg
		if i.bot.quotes == nil {
			i.loadLedgerExport(ctx)
			i.sendAnalysisMedia(ctx)
			return i.renderLedgerExport("")
		}
		return i.renderLedgerExport(i.tr("正在生成交易附件…", "Generating trade export…"))
	}
	return nil
}

func (i *interaction) tradeJournal(ctx context.Context, mode string, page int) error {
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
	trades, count, page, err := i.bot.Store.TradePage(ctx, i.key, cutoff, "", page, size)
	if err != nil {
		return err
	}
	last := max(0, (count-1)/size)
	var rows [][]choice
	for _, t := range trades {
		label := fmt.Sprintf(i.tr("%s · %s · %d 件 · %s", "%s · %s · %d · %s"), tradeLabel(t.Kind, i.english), t.Item.Slug, t.Quantity, platinum(t.Platinum, i.english))
		if t.Voided {
			label = i.tr("已撤销 · ", "Voided · ") + label
		}
		rows = append(rows, []choice{button(label, "ledger-detail "+t.ID)})
	}
	rows = append(rows, pager(page, last, "ledger-journal "+mode+" "))
	rows = append(rows, []choice{button(markSelected(mode == "7", "7 天"), "ledger-journal 7 0"),
		button(markSelected(mode == "30", "30 天"), "ledger-journal 30 0"),
		button(markSelected(mode == "90", "90 天"), "ledger-journal 90 0"),
		button(markSelected(mode == "all" || mode == "", "全部"), "ledger-journal all 0")})
	return i.view(fmt.Sprintf(i.tr("📜 <b>旧交易历史</b> · <code>%d</code> 笔 · 第 <code>%d/%d</code> 页", "📜 <b>Trade history</b> · <code>%d</code> trades · Page <code>%d/%d</code>"), count, page+1, last+1), "ledger-journal", append(rows, []choice{button("📒 旧交易记录", "ledger")})...)
}

func (i *interaction) renderLedgerExport(notice string) error {
	header := i.tr("📥 <b>交易导出</b>\n", "📥 <b>Trade export</b>\n")
	if notice == "" {
		notice = header + esc(i.analysisText)
	} else {
		notice = header + "⏳ <i>" + esc(notice) + "</i>"
	}
	return i.view(notice, "ledger-export", []choice{button("📒 旧交易记录", "ledger"), button("🏠 主菜单", "cmd start")})
}

func (i *interaction) loadLedgerExport(ctx context.Context) {
	i.analysisText = i.tr("交易导出失败。", "Trade export failed.")
	trades, err := i.bot.Store.ExportTrades(ctx, i.key, 10001)
	if err != nil {
		i.bot.Log.Warn("ledger_export_read_failed", "error", err)
		return
	}
	if len(trades) > 10000 {
		i.analysisText = i.tr("导出上限为 10000 笔交易。", "Export limit is 10,000 trades.")
		return
	}
	var book domain.Ledger
	if i.analysisPeriod != "trades" {
		rebuilt := metrics.Time(ctx, metrics.Ledger)
		book, err = domain.RebuildLedger(trades, true)
		rebuilt()
		if err != nil {
			i.bot.Log.Warn("ledger_export_rebuild_failed", "error", err)
			return
		}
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
		i.analysisText = i.tr("导出文件超过 2 MiB 上限。", "Export exceeds the 2 MiB limit.")
		return
	}
	i.analysisText = i.tr("交易导出 · UTC · 空金额表示未知。", "Trade export · UTC · Blank amounts mean unknown.")
	i.analysisMedia = buf.Bytes()
}

func csvSafe(text string) string {
	trimmed := strings.TrimLeftFunc(text, func(r rune) bool { return r == '\uFEFF' || unicode.IsSpace(r) && r != '\t' && r != '\r' && r != '\n' })
	if trimmed != "" && strings.ContainsRune("=+-@\t\r\n", rune(trimmed[0])) {
		return "'" + text
	}
	return text
}

func (i *interaction) requestLedgerPage(ctx context.Context, arg string) error {
	i.analysisKind, i.analysisPeriod = "ledger-view", arg
	if i.bot.quotes == nil {
		i.loadLedgerPage(ctx)
		return i.renderLedgerPage("")
	}
	return i.renderLedgerPage(i.tr("正在读取交易账本…", "Loading trade archive…"))
}

func (i *interaction) loadLedgerPage(ctx context.Context) {
	mode, n, _ := strings.Cut(i.analysisPeriod, " ")
	page, _ := parseInt(n)
	switch mode {
	case "7", "30", "90":
	default:
		mode = "all"
	}
	err := i.tradeJournal(ctx, mode, page)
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
		notice = i.tr("读取交易账本失败。", "Failed to load trade archive.")
	}
	return i.view(i.tr("📒 <b>旧交易记录</b>\n⏳ <i>", "📒 <b>Trade archive</b>\n⏳ <i>")+esc(notice)+"</i>", "ledger-loading", []choice{button("🏠 主菜单", "cmd start")})
}
