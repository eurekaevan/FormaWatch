package config

import (
	"errors"
	"slices"
	"time"

	"formawatch/internal/domain"
)

type Telegram struct {
	Enabled         bool     `toml:"enabled"`
	Interactive     bool     `toml:"interactive"`
	AllowedUserIDs  []int64  `toml:"allowed_user_ids"`
	AllowedChatIDs  []int64  `toml:"allowed_chat_ids"`
	PollTimeout     Duration `toml:"poll_timeout"`
	ConversationTTL Duration `toml:"conversation_ttl"`
	DefaultTimezone string   `toml:"default_timezone"`
	DefaultLocale   string   `toml:"default_locale"`
	CatalogInterval Duration `toml:"catalog_refresh_interval"`
	QueryTTL        Duration `toml:"query_cache_ttl"`
	SearchPageSize  int      `toml:"search_page_size"`
	WatchPageSize   int      `toml:"watchlist_page_size"`
	MaxRules        int      `toml:"max_watch_rules"`
	CommandRate     float64  `toml:"commands_per_second"`
}

func telegramDefaults() Telegram {
	return Telegram{PollTimeout: Duration{30 * time.Second}, ConversationTTL: Duration{10 * time.Minute},
		DefaultTimezone: "UTC", DefaultLocale: "zh-hans", CatalogInterval: Duration{24 * time.Hour}, QueryTTL: Duration{15 * time.Second},
		SearchPageSize: 6, WatchPageSize: 6, MaxRules: 256, CommandRate: 1}
}

func (t Telegram) validate() error {
	if _, err := time.LoadLocation(t.DefaultTimezone); err != nil || t.DefaultTimezone == "Local" || len(t.DefaultTimezone) > 64 {
		return errors.New("invalid telegram.default_timezone, use an IANA zone such as Asia/Taipei")
	}
	switch {
	case t.Interactive && (!t.Enabled || len(t.AllowedUserIDs) == 0):
		return errors.New("telegram.interactive requires enabled=true and allowed_user_ids")
	case len(t.AllowedUserIDs) > 32 || len(t.AllowedChatIDs) > 32:
		return errors.New("Telegram allowlists support up to 32 IDs each")
	case t.PollTimeout.Duration < time.Second || t.PollTimeout.Duration > 50*time.Second || t.PollTimeout.Duration%time.Second != 0:
		return errors.New("telegram.poll_timeout must be 1–50 whole seconds")
	case t.ConversationTTL.Duration < time.Minute || t.ConversationTTL.Duration > time.Hour:
		return errors.New("telegram.conversation_ttl must be 1m–1h")
	case t.DefaultLocale != "zh-hans" && t.DefaultLocale != "en":
		return errors.New("telegram.default_locale must be zh-hans or en")
	case t.CatalogInterval.Duration < time.Hour || t.CatalogInterval.Duration > 7*24*time.Hour:
		return errors.New("telegram.catalog_refresh_interval must be 1h–168h")
	case t.QueryTTL.Duration < 0 || t.QueryTTL.Duration > time.Minute:
		return errors.New("telegram.query_cache_ttl must be 0s–1m")
	case t.SearchPageSize < 1 || t.SearchPageSize > 10 || t.WatchPageSize < 1 || t.WatchPageSize > 10:
		return errors.New("Telegram page sizes must be 1–10")
	case t.MaxRules < 1 || t.MaxRules > 256:
		return errors.New("telegram.max_watch_rules must be 1–256")
	case !(t.CommandRate >= 0.1 && t.CommandRate <= 5):
		return errors.New("telegram.commands_per_second must be 0.1–5")
	}
	for _, id := range append(slices.Clone(t.AllowedUserIDs), t.AllowedChatIDs...) {
		if id <= 0 || id >= 1<<52 {
			return errors.New("Telegram allowlists require positive private numeric IDs with at most 52 bits")
		}
	}
	if t.Interactive && len(t.AllowedChatIDs) > 0 && !slices.ContainsFunc(t.AllowedUserIDs, func(id int64) bool {
		return slices.Contains(t.AllowedChatIDs, id)
	}) {
		return errors.New("telegram.allowed_chat_ids must share at least one private ID with telegram.allowed_user_ids")
	}
	return nil
}

func (c Config) Rule(w Watch) (domain.Rule, error) { return c.rule(w) }

func optInt(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

func (c Config) ValidateRule(r domain.Rule) error {
	if r.Platform == "" || r.Language == "" || r.Source == "" || r.Status == "" || r.Side == "" {
		return errors.New("rule requires explicit platform, language, order_source, seller_status and side")
	}
	_, err := c.rule(Watch{Mode: r.Mode, ID: r.ID, Slug: r.Slug, Side: r.Side, Target: r.Target, Enabled: &r.Enabled, Rank: r.Rank,
		Charges: r.Charges, AmberStars: r.AmberStars, CyanStars: r.CyanStars, Subtype: r.Subtype, MinQuantity: &r.MinQuantity, Status: r.Status, Platform: r.Platform, Language: r.Language, Crossplay: &r.Crossplay,
		Source: r.Source, Interval: &Duration{r.Interval}, Cooldown: &Duration{r.Cooldown},
		PerTrade: optInt(r.PerTrade), Execution: r.Execution, Priority: r.Priority, WindowDays: optInt(r.Signal.Days), MinSamples: optInt(r.Signal.MinSamples),
		CoveragePercent: optInt(r.Signal.CoveragePercent), CoverageHours: optInt(r.Signal.CoverageHours),
		DiscountPercent: optInt(r.Signal.Discount), MinChange: optInt(r.Signal.MinChange), Percentile: optInt(r.Signal.Percentile)})
	return err
}
