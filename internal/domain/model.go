package domain

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
)

type Item struct {
	ID                       string
	Slug                     string
	Name                     string
	MaxRank                  *int
	EnglishName, ChineseName string
}

type User struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"ingameName"`
	Status string `json:"status"`
}

type Order struct {
	ID         string    `json:"id"`
	Side       string    `json:"type"`
	Platinum   int       `json:"platinum"`
	Quantity   int       `json:"quantity"`
	PerTrade   int       `json:"perTrade"`
	Rank       *int      `json:"rank"`
	Charges    *int      `json:"charges"`
	AmberStars *int      `json:"amberStars"`
	CyanStars  *int      `json:"cyanStars"`
	Subtype    string    `json:"subtype"`
	UpdatedAt  time.Time `json:"updatedAt"`
	User       User      `json:"user"`
}

type Rule struct {
	Execution                                          string    `json:"Execution,omitempty"`
	Priority                                           int       `json:"Priority,omitempty"`
	Mode                                               WatchMode `json:"Mode,omitempty"`
	Revision                                           int64     `json:"-"`
	CompletedAt, CreatedAt                             time.Time `json:"-"`
	TradePrice                                         *int      `json:"-"`
	Removed                                            bool      `json:"-"`
	ID, Slug, Side, Source, Platform, Language, Status string
	Crossplay, Enabled                                 bool
	Rank                                               *int
	Charges                                            *int         `json:"Charges,omitempty"`
	AmberStars                                         *int         `json:"AmberStars,omitempty"`
	CyanStars                                          *int         `json:"CyanStars,omitempty"`
	Subtype                                            string       `json:"Subtype,omitempty"`
	PerTrade                                           int          `json:"PerTrade,omitempty"`
	Signal                                             SignalPolicy `json:"Signal,omitzero"`
	Target, MinQuantity                                int
	Interval, Cooldown                                 time.Duration
}

func (r Rule) ExecutionMode() string {
	if r.Execution == "hybrid" {
		return "hybrid"
	}
	return "polling"
}

func (r Rule) SupportsRealtime() bool {
	return r.Status != "offline" && (r.WatchMode() == Threshold || r.WatchMode() == NewLow || r.WatchMode() == NewHigh)
}

func (r Rule) Lifecycle() string {
	switch {
	case r.Removed:
		return "deleted"
	case !r.CompletedAt.IsZero():
		return "completed"
	case r.Enabled:
		return "active"
	default:
		return "paused"
	}
}

func (r Rule) ComparableTo(other Rule) bool {
	return r.Slug == other.Slug && r.Side == other.Side && r.Query().Source == other.Query().Source &&
		r.Platform == other.Platform && r.Crossplay == other.Crossplay && r.Status == other.Status &&
		r.MinQuantity == other.MinQuantity && r.Subtype == other.Subtype && r.TradeUnit() == other.TradeUnit() &&
		sameAttribute(r.Rank, other.Rank) && sameAttribute(r.Charges, other.Charges) &&
		sameAttribute(r.AmberStars, other.AmberStars) && sameAttribute(r.CyanStars, other.CyanStars)
}

func (r Rule) EquivalentTo(other Rule) bool {
	return r.ComparableTo(other) && r.WatchMode() == other.WatchMode() &&
		(r.WatchMode() != Threshold || r.Target == other.Target) &&
		(!r.WatchMode().Intelligent() || r.TradeUnit() == other.TradeUnit() && r.SignalSettings() == other.SignalSettings())
}

type Query struct {
	Slug, Source, Platform, Language string
	Crossplay                        bool
	Rank                             int // -1 means fetch all ranks.
}

func (r Rule) Query() Query {
	q := Query{r.Slug, r.Source, r.Platform, r.Language, r.Crossplay, -1}
	if r.WatchMode() == NewLow || r.WatchMode().Intelligent() {
		q.Source = "all"
	}
	if q.Source == "top" && r.Rank != nil {
		q.Rank = *r.Rank
	}
	return q
}

func (r Rule) HasExtraVariant() bool {
	return r.Charges != nil || r.AmberStars != nil || r.CyanStars != nil || r.Subtype != ""
}

func (r Rule) Eligible(o Order) bool {
	if o.Platinum < 1 || o.Platinum > 900000 || o.Quantity < 1 || o.Quantity > 9999 {
		return false
	}
	if r.WatchMode() == NewLow && (o.ID == "" || o.User.Name == "" || o.User.Status == "" || (o.Side != "sell" && o.Side != "buy")) {
		return false
	}
	matches := func(want, actual *int) bool { return want == nil || actual != nil && *want == *actual }
	if !matches(r.Charges, o.Charges) || !matches(r.AmberStars, o.AmberStars) || !matches(r.CyanStars, o.CyanStars) ||
		(r.Subtype != "" && r.Subtype != o.Subtype) {
		return false
	}
	if r.Rank != nil && (o.Rank == nil || *o.Rank != *r.Rank) {
		return false
	}
	return o.Quantity >= r.MinQuantity && r.MatchesStatus(o.User.Status)
}

func (r Rule) MatchesStatus(status string) bool {
	return r.Status == "any" || status == r.Status || (r.Status == "online" && status == "ingame")
}

func (r Rule) Matches(o Order) bool {
	if o.Side != r.Side || !r.Eligible(o) {
		return false
	}
	if r.Side == "buy" {
		return o.Platinum >= r.Target
	}
	return o.Platinum <= r.Target
}

type Stats struct {
	Count  int      `json:"count"`
	Min    *int     `json:"min,omitempty"`
	Max    *int     `json:"max,omitempty"`
	Mean   *float64 `json:"mean,omitempty"`
	Median *float64 `json:"median,omitempty"`
}

type Quote struct {
	Buy  Stats `json:"buy"`
	Sell Stats `json:"sell"`
}

func Summarize(r Rule, orders []Order) Quote {
	var buy, sell []int
	for _, o := range orders {
		if !r.Eligible(o) {
			continue
		}
		switch o.Side {
		case "buy":
			buy = append(buy, o.Platinum)
		case "sell":
			sell = append(sell, o.Platinum)
		}
	}
	return Quote{Buy: priceStats(buy), Sell: priceStats(sell)}
}

func priceStats(prices []int) Stats {
	n := len(prices)
	if n == 0 {
		return Stats{}
	}
	slices.Sort(prices)
	var sum float64
	for _, price := range prices {
		sum += float64(price)
	}
	minimum, maximum := prices[0], prices[n-1]
	mean := sum / float64(n)
	median := (float64(prices[(n-1)/2]) + float64(prices[n/2])) / 2
	return Stats{n, &minimum, &maximum, &mean, &median}
}

// TradeCommand formats a single game whisper for a validated listing.
func TradeCommand(name string, o Order) string {
	if o.User.Name == "" || len(o.User.Name) > 100 || strings.HasPrefix(o.User.Name, "/") ||
		o.Platinum <= 0 || (o.Side != "buy" && o.Side != "sell") {
		return ""
	}
	for _, r := range o.User.Name {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return ""
		}
	}
	verb := "buy"
	if o.Side == "buy" {
		verb = "sell"
	}
	rank := ""
	if o.Rank != nil {
		rank = fmt.Sprintf(" (rank %d)", *o.Rank)
	}
	return fmt.Sprintf("/w %s Hi! I'd like to %s %dx %s%s for %d platinum. (warframe.market)",
		o.User.Name, verb, max(o.PerTrade, 1), singleLine(name, 120), rank, o.Platinum)
}

var htmlReplacer = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func escapeHTML(s string) string { return htmlReplacer.Replace(s) }

func playerStatusLabel(status string) string {
	switch status {
	case "ingame":
		return "游戏内在线"
	case "online":
		return "网站在线"
	case "offline":
		return "离线"
	default:
		return singleLine(status, 32)
	}
}

func Notification(item Item, r Rule, o Order, collected time.Time) string {
	name := escapeHTML(singleLine(item.Name, 160))
	player := escapeHTML(singleLine(o.User.Name, 100))
	status := escapeHTML(playerStatusLabel(o.User.Status))
	side := "卖单"
	if o.Side == "buy" {
		side = "买单"
	}
	perTrade := ""
	if quantity := max(o.PerTrade, 1); quantity > 1 {
		perTrade = fmt.Sprintf("（每笔 %d 件）", quantity)
	}
	listing := fmt.Sprintf("👤 <b>玩家</b>：%s（%s） · 📦 <b>库存</b>：%d%s", player, status, o.Quantity, perTrade)
	meta := "挂牌详情"
	if o.Rank != nil {
		meta += fmt.Sprintf("\n⭐ <b>Mod Rank</b>：%d", *o.Rank)
	}
	meta += "\n🕒 <b>采集时间</b>：" + collected.UTC().Format(time.RFC3339)
	delta := o.Platinum - r.Target
	percent := 100 * float64(delta) / math.Max(1, float64(r.Target))
	return fmt.Sprintf("🔔 <b>%s · %s达标</b>\n💰 <b>挂牌价：%d p</b> / 笔（目标 <code>%d p</code> · <b>%+d p / %+.1f%%</b>）\n%s",
		name, side, o.Platinum, r.Target, delta, percent, listing) + notificationFooter(meta, item, item.Slug, o)
}

func notificationFooter(details string, item Item, slug string, order Order) string {
	result := "\n\n<blockquote expandable>" + details + "</blockquote>\n\n🔗 <a href=\"https://warframe.market/items/" +
		escapeHTML(slug) + "\">Warframe Market</a>"
	name := item.EnglishName
	if name == "" {
		name = item.Name
	}
	if command := TradeCommand(name, order); command != "" {
		result += "\n<code>" + escapeHTML(command) + "</code>"
	}
	return result
}

func singleLine(s string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(s), " "))
	return string(runes[:min(len(runes), limit)])
}
