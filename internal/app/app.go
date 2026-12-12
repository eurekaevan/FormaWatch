package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"formawatch/internal/bot"
	"formawatch/internal/config"
	"formawatch/internal/domain"
	"formawatch/internal/httpx"
	"formawatch/internal/market"
	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/monitor"
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

type Service struct {
	Config            config.Config
	Rules             []domain.Rule
	Log               *slog.Logger
	Version           string
	DryRun            bool
	MaintenanceMarker string
}

func (s Service) Run(ctx context.Context, once bool) error {
	origPath := s.Config.Database.Path
	path := origPath
	var pausedUntil time.Time
	started := time.Now()
	ctx = metrics.Start(ctx, started)
	metrics.SetBudget(ctx, s.Config.Market.RequestsPerSecond)
	if s.DryRun {
		rules, exists, err := storage.PreviewRules(ctx, origPath)
		if err != nil {
			return err
		}
		if exists {
			s.Rules = rules
		}
		until, _, err := storage.ReadOnlyPausedUntil(ctx, origPath)
		if err != nil {
			return fmt.Errorf("read market pause: %w", err)
		}
		pausedUntil = until
		dir, err := os.MkdirTemp("", "formawatch-preview-")
		if err != nil {
			return fmt.Errorf("create dry-run directory: %w", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		path = filepath.Join(dir, "preview.db")
	}
	var sender *telegram.Client
	var destination string
	client := httpx.NewClient(s.Config.HTTP)
	defer client.CloseIdleConnections()
	if s.Config.Telegram.Enabled && !s.DryRun {
		var err error
		telegramHTTP := httpx.NewClient(s.Config.HTTP)
		defer telegramHTTP.CloseIdleConnections()
		sender, destination, err = s.telegram(telegramHTTP)
		if err != nil {
			return err
		}
	}
	unlock, err := storage.LockWriter(path)
	if err != nil {
		return err
	}
	defer unlock()
	store, err := storage.Open(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if err := store.BootstrapRules(ctx, s.Rules, destination, time.Now()); err != nil {
		return fmt.Errorf("synchronize monitoring rules: %w", err)
	}
	rules, err := store.Rules(ctx)
	if err != nil {
		return fmt.Errorf("read monitoring rules: %w", err)
	}
	for _, rule := range rules {
		if rule.WatchMode().Intelligent() {
			if err := s.Config.ValidateRule(rule); err != nil {
				return fmt.Errorf("existing rule %s: %w", rule.ID, err)
			}
		}
	}
	marketClient := market.New(config.MarketURL, s.Version, s.Config.HTTP, s.Config.Market, client)
	marketClient.EnableCache(s.Config.Telegram.QueryTTL.Duration)
	until, err := store.PausedUntil(ctx)
	if err != nil {
		return fmt.Errorf("read market pause: %w", err)
	}
	if pausedUntil.After(until) {
		until = pausedUntil
	}
	marketClient.RestorePause(until)
	engine := monitor.Engine{
		Store: store, Market: marketClient, Log: s.Log, MetadataTTL: s.Config.Market.MetadataTTL.Duration,
		Destination: destination, DryRun: s.DryRun,
	}
	changed := make(chan struct{}, 1)
	var realtime *scheduler.Realtime
	if s.Config.Realtime.Enabled && !s.DryRun && !once {
		socket := ws.New("FormaWatch/"+s.Version, client, s.Config.Realtime.ConnectTimeout.Duration, s.Config.Realtime.SubscriptionDebounce.Duration)
		realtime = scheduler.NewRealtime(socket, store, s.Config.Realtime, s.Config.Market.RequestsPerSecond, marketClient.PauseRemaining, s.Log)
		socket.OnConnected = realtime.Reconnected
	}
	var controller *bot.Bot
	if sender != nil && s.Config.Telegram.Interactive {
		controller = &bot.Bot{Config: s.Config, Store: store, Market: marketClient, Out: sender,
			Log: s.Log, Version: s.Version, Destination: destination, Started: started, Changed: changed, Refresh: make(chan struct{}, 1), Realtime: realtime}
		if s.MaintenanceMarker != "" {
			controller.BackupStatusPath = filepath.Join(filepath.Dir(s.MaintenanceMarker), ".backup-status")
		}
	}
	if once {
		if err := s.prune(ctx, store); err != nil {
			return err
		}
		err := scheduler.Run(ctx, rules, s.Config.Monitoring.Workers, true, engine.CheckManual)
		if sender != nil && ctx.Err() == nil {
			err = errors.Join(err, s.dispatchWithBot(ctx, store, sender, destination, true, controller, nil))
		}
		return err
	}
	schema, err := store.Schema(ctx)
	if err != nil {
		return fmt.Errorf("read database schema: %w", err)
	}
	// Verify the application's outbox and local bot offset are usable before READY.
	if _, err := store.Health(ctx); err != nil {
		return fmt.Errorf("initialize notification outbox: %w", err)
	}
	if controller != nil {
		unlockBot, err := bot.LockConsumer(sender.LockKey())
		if err != nil {
			return errors.New("telegram consumer lock unavailable")
		}
		defer unlockBot()
		if err := store.RecoverDigests(ctx, sender.BotID(), time.Now()); err != nil {
			return fmt.Errorf("recover digest delivery state: %w", err)
		}
		if _, _, err := store.Offset(ctx, sender.BotID()); err != nil {
			return fmt.Errorf("initialize Telegram offset: %w", err)
		}
		pollSettings := s.Config.HTTP
		pollSettings.RequestTimeout = config.Duration{Duration: max(s.Config.HTTP.ConnectTimeout.Duration, s.Config.Telegram.PollTimeout.Duration) + 10*time.Second}
		pollingHTTP := httpx.NewClient(pollSettings)
		defer pollingHTTP.CloseIdleConnections()
		controller.Poll = sender.WithHTTP(pollingHTTP)
	}
	var wg sync.WaitGroup
	bg, cancel := context.WithCancel(ctx)
	defer cancel()
	err = scheduler.RunHybrid(bg, rules, s.Config.Monitoring.Workers, changed, store.Rules, engine.Check, func() error {
		status := fmt.Sprintf("local=ready version=%s schema=%d", s.Version, schema)
		if err := notifySystemd("READY=1\nSTATUS=" + status + " external=pending"); err != nil {
			return fmt.Errorf("signal systemd readiness: %w", err)
		}
		s.Log.Info("local_ready", "version", s.Version, "schema", schema)
		if err := waitForUpgrade(bg, s.MaintenanceMarker); err != nil {
			return err
		}
		s.Log.Info("service_started", "version", s.Version, "dry_run", s.DryRun, "rules", len(rules), "telegram_enabled", sender != nil)
		wg.Go(func() { s.retentionLoop(bg, store) })
		wg.Go(func() { s.reportHealth(bg, status, store, marketClient, sender, controller != nil, realtime) })
		if realtime != nil {
			wg.Go(func() { realtime.Run(bg) })
		}
		if controller != nil {
			wg.Go(func() { controller.Run(bg) })
			wg.Go(func() { controller.CatalogLoop(bg) })
			wg.Go(func() { controller.DigestLoop(bg) })
		}
		if sender != nil {
			wg.Go(func() {
				if err := s.dispatchWithBot(bg, store, sender, destination, false, controller, realtime); err != nil && bg.Err() == nil {
					s.Log.Error("dispatcher stopped", "error", err)
					cancel()
				}
			})
		}
		return nil
	}, realtime, engine.CheckEarly)
	cancel()
	wg.Wait()
	s.Log.Info("service_stopped")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("service stopped unexpectedly: %w", err)
	}
	return nil
}

func (s Service) telegram(client *http.Client) (*telegram.Client, string, error) {
	token, chat, err := config.Credentials()
	if err != nil {
		return nil, "", err
	}
	// The bot ID remains stable across token rotations. Neither chat nor token is logged.
	id, _, _ := strings.Cut(token, ":")
	destination := fmt.Sprintf("%x", sha256.Sum256([]byte(id+":"+chat)))
	return telegram.New(config.TelegramURL, token, chat, client), destination, nil
}

func (s Service) prune(ctx context.Context, store *storage.Store) error {
	defer metrics.Time(ctx, metrics.Retention)()
	now := time.Now()
	before := now.AddDate(0, 0, -s.Config.Database.RetentionDays)
	orderBefore := before
	rules, err := store.Rules(ctx)
	if err != nil {
		return err
	}
	for _, rule := range rules {
		if keepSince := now.Add(-rule.Cooldown); keepSince.Before(orderBefore) {
			orderBefore = keepSince
		}
	}
	if err := store.Prune(ctx, before, orderBefore); err != nil {
		return fmt.Errorf("prune old state: %w", err)
	}
	return store.PruneBot(ctx, now)
}

func (s Service) retentionLoop(ctx context.Context, store *storage.Store) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.prune(ctx, store); err != nil {
			if ctx.Err() == nil {
				s.Log.Warn("retention_failed", "error", err)
			}
		} else if err := store.MaintenanceDone(ctx); err != nil && ctx.Err() == nil {
			s.Log.Warn("passive_checkpoint_failed", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (s Service) Doctor(ctx context.Context, sendTest bool) error {
	s.Log.Info("runtime", "go", runtime.Version(), "os", runtime.GOOS, "arch", runtime.GOARCH)
	client := httpx.NewClient(s.Config.HTTP)
	defer client.CloseIdleConnections()
	marketClient := market.New(config.MarketURL, s.Version, s.Config.HTTP, s.Config.Market, client)
	var dbErr error
	until, exists, err := storage.ReadOnlyPausedUntil(ctx, s.Config.Database.Path)
	if err != nil {
		dbErr = err
	} else if exists {
		if _, checkErr := storage.CheckDatabase(ctx, s.Config.Database.Path); checkErr != nil {
			dbErr = checkErr
		} else {
			marketClient.RestorePause(until)
			s.Log.Info("sqlite_ok", "mode", "read_only")
		}
	} else if s.DryRun {
		s.Log.Info("sqlite_skipped", "reason", "not_initialized")
	} else {
		unlock, lockErr := storage.LockWriter(s.Config.Database.Path)
		if lockErr != nil {
			dbErr = lockErr
		} else {
			store, openErr := storage.Open(ctx, s.Config.Database.Path)
			if openErr != nil {
				dbErr = openErr
			} else {
				s.Log.Info("sqlite_ok", "journal_mode", "wal")
				if closeErr := store.Close(); closeErr != nil {
					dbErr = closeErr
				}
			}
			unlock()
		}
	}
	stored, hasStored, err := storage.PreviewRules(ctx, s.Config.Database.Path)
	if err != nil {
		return errors.Join(dbErr, fmt.Errorf("read stored rules: %w", err))
	}
	if hasStored {
		for _, rule := range stored {
			if err := s.Config.ValidateRule(rule); err != nil {
				return errors.Join(dbErr, fmt.Errorf("existing rule %s: %w", rule.ID, err))
			}
		}
		s.Rules = stored
	}
	marketErr := s.doctorMarket(ctx, marketClient)
	if !s.DryRun {
		var failure *httpx.Error
		if errors.As(marketErr, &failure) && failure.Kind == httpx.Forbidden {
			if unlock, lockErr := storage.LockWriter(s.Config.Database.Path); lockErr == nil {
				if store, openErr := storage.Open(ctx, s.Config.Database.Path); openErr == nil {
					dbErr = errors.Join(dbErr, store.PauseMarket(ctx, time.Now().Add(failure.RetryAfter)))
					_ = store.Close()
				} else {
					dbErr = errors.Join(dbErr, openErr)
				}
				unlock()
			}
		}
	}
	telegramErr := s.CheckTelegram(ctx, sendTest)
	return errors.Join(label("database", dbErr), label("market", marketErr), label("telegram", telegramErr))
}

// CheckTelegram verifies delivery settings without opening SQLite or polling the market.
func (s Service) CheckTelegram(ctx context.Context, sendTest bool) error {
	client := httpx.NewClient(s.Config.HTTP)
	defer client.CloseIdleConnections()
	var telegramErr error
	switch {
	case !s.Config.Telegram.Enabled:
		s.Log.Info("telegram_skipped", "reason", "disabled")
	case s.DryRun:
		s.Log.Info("telegram_skipped", "reason", "dry_run")
	default:
		var sender *telegram.Client
		sender, _, telegramErr = s.telegram(client)
		if telegramErr == nil {
			telegramErr = sender.GetMe(ctx)
		}
		if telegramErr == nil {
			telegramErr = sender.GetChat(ctx)
		}
		if telegramErr == nil {
			s.Log.Info("telegram_ok", "checks", "getMe,getChat")
		}
		if telegramErr == nil && s.Config.Telegram.Interactive {
			var conflict bool
			conflict, telegramErr = sender.GetWebhookInfo(ctx)
			if telegramErr == nil && conflict {
				telegramErr = errors.New("webhook is already configured")
			}
		}
		if telegramErr == nil && sendTest {
			_, telegramErr = sender.Send(ctx, "✅ <b>FormaWatch</b> <code>v"+s.Version+"</code>\n<blockquote>Telegram 连通性测试成功，推送与富文本排版正常。</blockquote>")
			if telegramErr == nil {
				s.Log.Info("telegram_test_sent")
			}
		}
	}
	return telegramErr
}

func (s Service) doctorMarket(ctx context.Context, marketClient *market.Client) error {
	for _, rule := range s.Rules {
		if !rule.Enabled {
			continue
		}
		q := rule.Query()
		item, err := marketClient.Item(ctx, q)
		if err != nil {
			return err
		}
		if err := monitor.ValidateRank(item, rule.Rank); err != nil {
			return err
		}
		orders, version, err := marketClient.Orders(ctx, q)
		if err != nil {
			return err
		}
		s.Log.Info("market_ok", "slug", q.Slug, "source", q.Source, "api_version", version, "orders", len(orders))
		return nil
	}
	s.Log.Info("market_skipped", "reason", "no enabled rules")
	return nil
}

func label(prefix string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", prefix, err)
}
