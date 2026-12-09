package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

// PositionItem describes the owned variant. Listing filters and package size
// belong to quotations, so quantity here is always the number of items.
type PositionItem struct {
	ItemID, Slug                         string
	Rank, Charges, AmberStars, CyanStars *int
	Subtype                              string
}

func (p PositionItem) Key() string {
	p.Slug = "" // The stable catalog ID survives slug changes.
	encoded, _ := json.Marshal(p)
	return string(encoded)
}

func (p PositionItem) Label() string {
	label := p.Slug
	for _, attr := range []struct {
		name  string
		value *int
	}{{"Rank", p.Rank}, {"Charges", p.Charges}, {"Amber", p.AmberStars}, {"Cyan", p.CyanStars}} {
		if attr.value != nil {
			label += fmt.Sprintf(" · %s %d", attr.name, *attr.value)
		}
	}
	if p.Subtype != "" {
		label += " · " + p.Subtype
	}
	return label
}

type TradeKind string

const (
	TradeBuy     TradeKind = "buy"
	TradeSell    TradeKind = "sell"
	TradeOpening TradeKind = "opening"
	TradeRemove  TradeKind = "remove"
)

type Trade struct {
	ID             string
	Item           PositionItem
	Kind           TradeKind
	Quantity       int64
	Platinum       *int64
	At, RecordedAt time.Time
	RuleID         string
	EventKind      string
	EventID        *int64
	Notes          string
	Revision       int64
	Voided         bool
}

var (
	ErrTradeInvalid = errors.New("invalid trade")
	ErrTradeStock   = errors.New("insufficient inventory at the recorded trade time")
	ErrTradeChanged = errors.New("trade revision changed")
)

func (t Trade) Validate(now time.Time) error {
	if t.ID == "" || len(t.ID) > 128 || t.Item.ItemID == "" || t.Item.Slug == "" ||
		t.Quantity < 1 || t.Quantity > 1_000_000_000 || t.At.IsZero() || t.At.After(now) || utf8.RuneCountInString(t.Notes) > 360 {
		return ErrTradeInvalid
	}
	for _, v := range []*int{t.Item.Rank, t.Item.Charges, t.Item.AmberStars, t.Item.CyanStars} {
		if v != nil && *v < 0 {
			return ErrTradeInvalid
		}
	}
	if t.Platinum != nil && (*t.Platinum < 0 || *t.Platinum > 1_000_000_000) {
		return ErrTradeInvalid
	}
	switch t.Kind {
	case TradeBuy, TradeSell:
		if t.Platinum == nil {
			return ErrTradeInvalid
		}
	case TradeOpening:
	case TradeRemove:
		if t.Platinum != nil {
			return ErrTradeInvalid
		}
	default:
		return ErrTradeInvalid
	}
	return nil
}

type Allocation struct {
	PurchaseID, DisposalID string
	Quantity               int64
	Cost                   *int64
	Held                   time.Duration
}

type Realization struct {
	Trade           Trade
	Cost, PnL       *int64
	UnknownQuantity int64
}

type Position struct {
	Item                                 PositionItem
	Quantity, KnownCost, UnknownQuantity int64
	Bought, Sold, Realized               int64 // Realized sums only sales with fully known cost.
	UnknownSales                         int
	LastTrade                            time.Time
}

type Ledger struct {
	Positions   []Position
	Allocations []Allocation
	Sales       []Realization
}

// RebuildLedger consumes active transactions sorted by (trade time, durable
// insertion sequence). Partially consumed lots allocate the difference of
// cumulative floor(total platinum * consumed / lot size) at each disposal.
func RebuildLedger(trades []Trade, details bool) (Ledger, error) {
	type lot struct {
		trade    Trade
		consumed int64
	}
	type book struct {
		lots     []lot
		head     int
		position Position
	}
	books := map[string]*book{}
	var result Ledger
	var ordered []*book
	var lastAt time.Time
	for _, t := range trades {
		if t.Voided {
			continue
		}
		if t.Quantity < 1 || t.Quantity > 1_000_000_000 || t.At.IsZero() || (!lastAt.IsZero() && t.At.Before(lastAt)) {
			return Ledger{}, ErrTradeInvalid
		}
		if t.Platinum != nil && (*t.Platinum < 0 || *t.Platinum > 1_000_000_000) {
			return Ledger{}, ErrTradeInvalid
		}
		switch t.Kind {
		case TradeBuy, TradeSell:
			if t.Platinum == nil {
				return Ledger{}, ErrTradeInvalid
			}
		case TradeOpening:
		case TradeRemove:
			if t.Platinum != nil {
				return Ledger{}, ErrTradeInvalid
			}
		default:
			return Ledger{}, ErrTradeInvalid
		}
		lastAt = t.At
		key := t.Item.Key()
		b := books[key]
		if b == nil {
			b = &book{}
			books[key] = b
			ordered = append(ordered, b)
		}
		p := &b.position
		p.Item, p.LastTrade = t.Item, t.At
		if t.Kind == TradeBuy || t.Kind == TradeOpening {
			b.lots = append(b.lots, lot{trade: t})
			p.Quantity += t.Quantity
			if t.Platinum == nil {
				p.UnknownQuantity += t.Quantity
			} else {
				p.KnownCost += *t.Platinum
			}
			if t.Kind == TradeBuy {
				p.Bought += *t.Platinum
			}
			continue
		}
		if t.Quantity > p.Quantity {
			return Ledger{}, fmt.Errorf("%w: %s at %s", ErrTradeStock, t.Item.Slug, t.At.UTC().Format(time.RFC3339))
		}
		p.Quantity -= t.Quantity
		sale := Realization{Trade: t}
		var cost int64
		for remaining := t.Quantity; remaining > 0; {
			l := &b.lots[b.head]
			quantity := min(remaining, l.trade.Quantity-l.consumed)
			allocation := Allocation{PurchaseID: l.trade.ID, DisposalID: t.ID, Quantity: quantity, Held: t.At.Sub(l.trade.At)}
			if l.trade.Platinum == nil {
				p.UnknownQuantity -= quantity
				sale.UnknownQuantity += quantity
			} else {
				total := *l.trade.Platinum
				costPart := total*(l.consumed+quantity)/l.trade.Quantity - total*l.consumed/l.trade.Quantity
				cost += costPart
				p.KnownCost -= costPart
				allocation.Cost = &costPart
			}
			if details {
				result.Allocations = append(result.Allocations, allocation)
			}
			l.consumed += quantity
			remaining -= quantity
			if l.consumed == l.trade.Quantity {
				b.head++
			}
		}
		if t.Kind == TradeSell {
			p.Sold += *t.Platinum
			if sale.UnknownQuantity == 0 {
				pnl := *t.Platinum - cost
				p.Realized += pnl
				sale.Cost, sale.PnL = &cost, &pnl
			} else {
				p.UnknownSales++
			}
			if details {
				result.Sales = append(result.Sales, sale)
			}
		}
	}
	for _, b := range ordered {
		result.Positions = append(result.Positions, b.position)
	}
	return result, nil
}
