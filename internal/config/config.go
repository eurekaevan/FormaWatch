package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pelletier/go-toml/v2"

	"formawatch/internal/domain"
)

const (
	MarketURL   = "https://api.warframe.market"
	TelegramURL = "https://api.telegram.org"
)

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(text []byte) error {
	value, err := time.ParseDuration(string(text))
	d.Duration = value
	return err
}

type HTTP struct {
	ConnectTimeout Duration `toml:"connect_timeout"`
	RequestTimeout Duration `toml:"request_timeout"`
	MaxRetries     int      `toml:"max_retries"`
	RetryBase      Duration `toml:"retry_base"`
	RetryMax       Duration `toml:"retry_max"`
}

type Market struct {
	Platform               string   `toml:"platform"`
	Crossplay              bool     `toml:"crossplay"`
	Language               string   `toml:"language"`
	RequestsPerSecond      float64  `toml:"requests_per_second"`
	Source                 string   `toml:"order_source"`
	ForbiddenProbeInterval Duration `toml:"forbidden_probe_interval"`
	MetadataTTL            Duration `toml:"metadata_ttl"`
}

type Realtime struct {
	Enabled              bool     `toml:"enabled"`
	DefaultExecution     string   `toml:"default_execution"`
	ConnectTimeout       Duration `toml:"connect_timeout"`
	SubscriptionDebounce Duration `toml:"subscription_debounce"`
	QueueCapacity        int      `toml:"queue_capacity"`
	CandidateTTL         Duration `toml:"candidate_ttl"`
	Coalesce             Duration `toml:"coalesce_window"`
	MinimumInterval      Duration `toml:"minimum_refresh_interval"`
	RequestsPerSecond    float64  `toml:"requests_per_second"`
}

type Watch struct {
	Execution       string           `toml:"execution"`
	Priority        int              `toml:"priority"`
	Mode            domain.WatchMode `toml:"mode"`
	ID              string           `toml:"id"`
	Slug            string           `toml:"slug"`
	Side            string           `toml:"side"`
	Target          int              `toml:"target_platinum"`
	Enabled         *bool            `toml:"enabled"`
	Rank            *int             `toml:"rank"`
	Charges         *int             `toml:"charges"`
	AmberStars      *int             `toml:"amber_stars"`
	CyanStars       *int             `toml:"cyan_stars"`
	Subtype         string           `toml:"subtype"`
	MinQuantity     *int             `toml:"min_quantity"`
	Status          string           `toml:"seller_status"`
	Platform        string           `toml:"platform"`
	Language        string           `toml:"language"`
	Crossplay       *bool            `toml:"crossplay"`
	Source          string           `toml:"order_source"`
	Interval        *Duration        `toml:"interval"`
	Cooldown        *Duration        `toml:"cooldown"`
	PerTrade        *int             `toml:"per_trade"`
	WindowDays      *int             `toml:"window_days"`
	MinSamples      *int             `toml:"min_samples"`
	CoveragePercent *int             `toml:"coverage_percent"`
	CoverageHours   *int             `toml:"coverage_hours"`
	DiscountPercent *int             `toml:"discount_percent"`
	MinChange       *int             `toml:"min_change"`
	Percentile      *int             `toml:"percentile"`
}

type Config struct {
	Realtime   Realtime `toml:"realtime"`
	HTTP       HTTP     `toml:"http"`
	Market     Market   `toml:"market"`
	Monitoring struct {
		Status   string   `toml:"seller_status"`
		Interval Duration `toml:"interval"`
		Cooldown Duration `toml:"cooldown"`
		Workers  int      `toml:"workers"`
	} `toml:"monitoring"`
	Database struct {
		Path          string `toml:"path"`
		RetentionDays int    `toml:"retention_days"`
	} `toml:"database"`
	Telegram Telegram `toml:"telegram"`
	Log      struct {
		Level string `toml:"level"`
	} `toml:"log"`
	Watches []Watch `toml:"watch"`
}

var identifier = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)

func Load(path string) (Config, []domain.Rule, error) {
	var c Config
	c.HTTP = HTTP{Duration{10 * time.Second}, Duration{30 * time.Second}, 3, Duration{time.Second}, Duration{20 * time.Second}}
	c.Market = Market{"pc", true, "en", 1, "all", Duration{30 * time.Minute}, Duration{24 * time.Hour}}
	c.Monitoring.Status = "online"
	c.Monitoring.Interval = Duration{time.Minute}
	c.Monitoring.Cooldown = Duration{time.Hour}
	c.Monitoring.Workers = 4
	c.Database.Path = "formawatch.db"
	c.Database.RetentionDays = 90
	c.Log.Level = "info"
	c.Telegram = telegramDefaults()
	c.Realtime = Realtime{DefaultExecution: "polling", ConnectTimeout: Duration{10 * time.Second},
		SubscriptionDebounce: Duration{500 * time.Millisecond}, QueueCapacity: 128, CandidateTTL: Duration{30 * time.Second},
		Coalesce: Duration{500 * time.Millisecond}, MinimumInterval: Duration{5 * time.Second}, RequestsPerSecond: 0.25}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return c, nil, fmt.Errorf("open config: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return c, nil, fmt.Errorf("stat config: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return c, nil, errors.New("config must be a regular TOML file up to 1 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(file, 1<<20+1))
	if err != nil {
		return c, nil, fmt.Errorf("read config: %w", err)
	}
	if len(data) > 1<<20 {
		return c, nil, errors.New("config must be a regular TOML file up to 1 MiB")
	}
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&c); err != nil {
		// TOML parser diagnostics can include literal values, including mistyped credentials.
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			keys := make([]string, 0, len(strict.Errors))
			for _, e := range strict.Errors {
				line, col := e.Position()
				keys = append(keys, fmt.Sprintf("line %d column %d", line, col))
			}
			return c, nil, fmt.Errorf("unknown TOML fields at %s", strings.Join(keys, ", "))
		}
		var syntax *toml.DecodeError
		if errors.As(err, &syntax) {
			line, col := syntax.Position()
			return c, nil, fmt.Errorf("invalid TOML syntax or field value at line %d column %d (durations use strings like 60s)", line, col)
		}
		return c, nil, errors.New("cannot decode TOML configuration")
	}
	if err := c.validate(); err != nil {
		return c, nil, err
	}
	if !filepath.IsAbs(c.Database.Path) {
		c.Database.Path = filepath.Join(filepath.Dir(path), c.Database.Path)
	}
	c.Database.Path, err = filepath.Abs(c.Database.Path)
	if err != nil {
		return c, nil, fmt.Errorf("resolve database.path: %w", err)
	}
	rules := make([]domain.Rule, 0, len(c.Watches))
	seen := make(map[string]bool)
	for i, watch := range c.Watches {
		rule, err := c.rule(watch)
		if err != nil {
			return c, nil, fmt.Errorf("watch #%d: %w", i+1, err)
		}
		if rule.Execution == "" && c.Realtime.DefaultExecution == "hybrid" && rule.SupportsRealtime() {
			rule.Execution = "hybrid"
		}
		if seen[rule.ID] {
			return c, nil, fmt.Errorf("watch #%d: duplicate id %q", i+1, rule.ID)
		}
		seen[rule.ID] = true
		rules = append(rules, rule)
	}
	return c, rules, nil
}

func (c Config) validate() error {
	switch {
	case c.HTTP.ConnectTimeout.Duration < time.Millisecond || c.HTTP.RequestTimeout.Duration < c.HTTP.ConnectTimeout.Duration || c.HTTP.RequestTimeout.Duration > 5*time.Minute:
		return errors.New("http: require 1ms <= connect_timeout <= request_timeout <= 5m")
	case c.HTTP.MaxRetries < 0 || c.HTTP.MaxRetries > 10:
		return errors.New("http.max_retries must be 0–10")
	case c.HTTP.RetryBase.Duration < time.Millisecond || c.HTTP.RetryMax.Duration < c.HTTP.RetryBase.Duration || c.HTTP.RetryMax.Duration > 5*time.Minute:
		return errors.New("http: require 1ms <= retry_base <= retry_max <= 5m")
	case math.IsNaN(c.Market.RequestsPerSecond) || c.Market.RequestsPerSecond < 0.01 || c.Market.RequestsPerSecond > 3:
		return errors.New("market.requests_per_second must be 0.01–3")
	case c.Market.ForbiddenProbeInterval.Duration < 5*time.Minute || c.Market.ForbiddenProbeInterval.Duration > 7*24*time.Hour:
		return errors.New("market.forbidden_probe_interval must be 5m–168h")
	case c.Market.MetadataTTL.Duration < time.Hour || c.Market.MetadataTTL.Duration > 30*24*time.Hour:
		return errors.New("market.metadata_ttl must be 1h–720h")
	case !slices.Contains([]string{"any", "offline", "online", "ingame"}, c.Monitoring.Status):
		return errors.New("invalid monitoring.seller_status")
	case c.Monitoring.Status == "offline" && c.Market.Source == "top":
		return errors.New("offline monitoring requires order_source=all")
	case !validInterval(c.Monitoring.Interval.Duration):
		return errors.New("monitoring.interval must be 10s–168h")
	case !validCooldown(c.Monitoring.Cooldown.Duration):
		return errors.New("monitoring.cooldown must be 0s–8760h")
	case c.Monitoring.Workers < 1 || c.Monitoring.Workers > 32:
		return errors.New("monitoring.workers must be 1–32")
	case strings.TrimSpace(c.Database.Path) == "" || c.Database.Path == ":memory:" || strings.HasPrefix(c.Database.Path, "file:") || strings.ContainsAny(c.Database.Path, "\x00\r\n") || strings.HasSuffix(c.Database.Path, "/"):
		return errors.New("database.path must be a filesystem filename")
	case c.Database.RetentionDays < 1 || c.Database.RetentionDays > 3650:
		return errors.New("database.retention_days must be 1–3650")
	case !slices.Contains([]string{"debug", "info", "warn", "error"}, c.Log.Level):
		return errors.New("log.level must be debug, info, warn or error")
	case len(c.Watches) > 256:
		return errors.New("configure at most 256 [[watch]] rules")
	}
	r := c.Realtime
	if (r.DefaultExecution != "polling" && r.DefaultExecution != "hybrid") ||
		r.ConnectTimeout.Duration < time.Millisecond || r.ConnectTimeout.Duration > time.Minute ||
		r.SubscriptionDebounce.Duration < 0 || r.SubscriptionDebounce.Duration > 10*time.Second ||
		r.QueueCapacity < 1 || r.QueueCapacity > 1024 ||
		r.Coalesce.Duration < time.Millisecond || r.Coalesce.Duration >= r.CandidateTTL.Duration ||
		r.CandidateTTL.Duration > 2*time.Minute ||
		r.MinimumInterval.Duration < time.Second || r.MinimumInterval.Duration > time.Minute ||
		math.IsNaN(r.RequestsPerSecond) || r.RequestsPerSecond < 0.01 || r.RequestsPerSecond > 1 {
		return errors.New("invalid realtime settings: check execution mode, timeouts, queue capacity and 0.01–1 request/s budget")
	}
	if err := c.Telegram.validate(); err != nil {
		return err
	}
	return marketOptions(c.Market.Platform, c.Market.Language, c.Market.Source, c.Market.Crossplay)
}

func (c Config) rule(w Watch) (domain.Rule, error) {
	r := domain.Rule{
		ID: w.ID, Slug: w.Slug, Side: w.Side, Rank: w.Rank, Target: w.Target, Mode: w.Mode,
		Charges: w.Charges, AmberStars: w.AmberStars, CyanStars: w.CyanStars, Subtype: w.Subtype,
		Platform: inherit(w.Platform, c.Market.Platform), Language: inherit(w.Language, c.Market.Language),
		Source: inherit(w.Source, c.Market.Source), Status: inherit(w.Status, inherit(c.Monitoring.Status, "online")),
		Crossplay: value(w.Crossplay, c.Market.Crossplay), Enabled: value(w.Enabled, true),
		MinQuantity: value(w.MinQuantity, 1), Interval: value(w.Interval, c.Monitoring.Interval).Duration,
		Cooldown: value(w.Cooldown, c.Monitoring.Cooldown).Duration,
		PerTrade: value(w.PerTrade, 0), Execution: w.Execution, Priority: w.Priority,
		Signal: domain.SignalPolicy{Days: value(w.WindowDays, 0), MinSamples: value(w.MinSamples, 0),
			CoveragePercent: value(w.CoveragePercent, 0), CoverageHours: value(w.CoverageHours, 0),
			Discount: value(w.DiscountPercent, 0), MinChange: value(w.MinChange, 0), Percentile: value(w.Percentile, 0)},
	}
	if w.PerTrade != nil && (*w.PerTrade < 1 || *w.PerTrade > 6 || !r.WatchMode().Intelligent()) {
		return r, errors.New("per_trade must be 1–6 and applies to intelligent monitoring")
	}
	for _, field := range []struct {
		ptr  *int
		name string
	}{
		{w.WindowDays, "window_days"}, {w.MinSamples, "min_samples"},
		{w.CoveragePercent, "coverage_percent"}, {w.CoverageHours, "coverage_hours"},
		{w.DiscountPercent, "discount_percent"}, {w.MinChange, "min_change"},
		{w.Percentile, "percentile"},
	} {
		if field.ptr != nil && *field.ptr <= 0 {
			return r, fmt.Errorf("%s must be positive", field.name)
		}
	}
	if r.WatchMode() == domain.NewLow {
		r.Side = inherit(w.Side, "sell")
		r.Source = inherit(w.Source, "all")
	}
	if r.WatchMode().Intelligent() {
		side := "sell"
		if r.WatchMode() == domain.NewHigh {
			side = "buy"
		}
		r.Side, r.Source = inherit(w.Side, side), inherit(w.Source, "all")
		if r.Side != side || r.Source != "all" || r.Target != 0 {
			return r, fmt.Errorf("%s requires side=%s, order_source=all and no target_platinum", r.WatchMode(), side)
		}
	}
	if err := r.SignalSettings().Validate(r.WatchMode(), c.Database.RetentionDays); err != nil {
		return r, err
	}
	for _, attribute := range []*int{r.Charges, r.AmberStars, r.CyanStars} {
		if attribute != nil && (*attribute < 0 || *attribute > 255) {
			return r, errors.New("charges and star counts must be 0–255")
		}
	}
	switch {
	case r.Execution != "" && r.Execution != "polling" && r.Execution != "hybrid":
		return r, errors.New("execution must be polling or hybrid")
	case r.Priority < 0 || r.Priority > 2:
		return r, errors.New("priority must be 0–2")
	case r.Execution == "hybrid" && !r.SupportsRealtime():
		return r, errors.New("hybrid requires threshold, new_low or new_high and a non-offline status filter")
	case len(r.Subtype) > 64:
		return r, errors.New("subtype must be at most 64 bytes")
	case r.Source == "top" && r.HasExtraVariant():
		return r, errors.New("charges, stars and subtype require order_source=all")
	case !identifier.MatchString(r.Slug), !identifier.MatchString(r.ID):
		return r, errors.New("id and slug must use 1–128 lowercase letters, digits, underscores or hyphens")
	case r.Side != "buy" && r.Side != "sell":
		return r, errors.New("side must be buy or sell")
	case r.WatchMode() != domain.Threshold && r.WatchMode() != domain.NewLow && !r.WatchMode().Intelligent():
		return r, errors.New("mode must be threshold, new_low, new_high, rolling_low or smart_low")
	case r.PerTrade < 0 || r.PerTrade > 6 || r.PerTrade != 0 && !r.WatchMode().Intelligent():
		return r, errors.New("per_trade must be 1–6 and applies to intelligent monitoring")
	case r.WatchMode() == domain.NewLow && (r.Side != "sell" || r.Source != "all" || r.Target != 0):
		return r, errors.New("new_low requires sell, order_source=all and no target_platinum")
	case r.WatchMode() == domain.Threshold && (r.Target < 1 || r.Target > 900000):
		return r, errors.New("target_platinum must be 1–900000")
	case r.Rank != nil && (*r.Rank < 0 || *r.Rank > 255):
		return r, errors.New("rank must be 0–255 and at most the item's maxRank")
	case r.MinQuantity < 1 || r.MinQuantity > 9999:
		return r, errors.New("min_quantity must be 1–9999")
	case !slices.Contains([]string{"any", "offline", "online", "ingame"}, r.Status):
		return r, errors.New("seller_status must be any, offline, online or ingame")
	case r.Source == "top" && r.Status == "offline":
		return r, errors.New("seller_status=offline requires order_source=all")
	case !validInterval(r.Interval):
		return r, errors.New("interval must be 10s–168h")
	case !validCooldown(r.Cooldown):
		return r, errors.New("cooldown must be 0s–8760h")
	}
	return r, marketOptions(r.Platform, r.Language, r.Source, r.Crossplay)
}

func marketOptions(platform, language, source string, crossplay bool) error {
	switch {
	case !slices.Contains([]string{"pc", "ps4", "xbox", "switch", "mobile"}, platform):
		return errors.New("platform must be pc, ps4, xbox, switch or mobile")
	case platform == "switch" && crossplay:
		return errors.New("switch requires crossplay=false for platinum orders")
	case !slices.Contains([]string{"ko", "ru", "de", "fr", "pt", "zh-hans", "zh-hant", "es", "it", "pl", "uk", "tr", "ja", "en"}, language):
		return errors.New("invalid market language")
	case source != "all" && source != "top":
		return errors.New("order_source must be all or top")
	}
	return nil
}

func validInterval(d time.Duration) bool { return d >= 10*time.Second && d <= 7*24*time.Hour }
func validCooldown(d time.Duration) bool { return d >= 0 && d <= 365*24*time.Hour }

func inherit(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func value[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}
