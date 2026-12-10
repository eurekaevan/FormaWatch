package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"formawatch/internal/market"
	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
	"formawatch/internal/telegram"
)

func notifySystemd(message string) error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	conn, err := net.DialTimeout("unixgram", path, time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	_, err = conn.Write([]byte(message))
	return err
}

func waitForUpgrade(ctx context.Context, marker string) error {
	if marker == "" {
		return nil
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		_, err := os.Lstat(marker)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect upgrade maintenance marker: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (s Service) reportHealth(ctx context.Context, local string, store *storage.Store, m *market.Client, sender *telegram.Client, interactive bool, realtime *scheduler.Realtime) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	last, telegramStatus := "", "disabled"
	var nextProbe, nextReport time.Time
	var reportFailed bool
	for ctx.Err() == nil {
		dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := store.Schema(dbCtx)
		cancel()
		databaseStatus := "ok"
		if err != nil {
			databaseStatus = "unavailable"
		}
		health := m.Health()
		marketStatus := "pending"
		if health.Error != "" {
			marketStatus = "unavailable"
		} else if !health.LastSuccess.IsZero() {
			marketStatus = "ok"
		}
		if sender != nil {
			if !interactive && time.Now().After(nextProbe) {
				probe, cancel := context.WithTimeout(ctx, 4*time.Second)
				err := sender.GetMe(probe)
				cancel()
				telegramStatus = "ok"
				if err != nil {
					telegramStatus = "unavailable"
				}
				nextProbe = time.Now().Add(5 * time.Minute)
			} else if interactive {
				telegramStatus = sender.Availability()
			}
		}
		runtimeStatus := "healthy"
		if databaseStatus == "unavailable" || marketStatus == "unavailable" || telegramStatus == "unavailable" {
			runtimeStatus = "degraded"
		} else if marketStatus == "pending" || telegramStatus == "pending" {
			runtimeStatus = "pending"
		}
		wsStatus := ws.Status{State: ws.Disabled}
		if realtime != nil {
			wsStatus = realtime.Socket.Status()
		}
		status := fmt.Sprintf("%s database=%s market=%s telegram=%s runtime=%s websocket=%s subscriptions=%d", local, databaseStatus, marketStatus, telegramStatus, runtimeStatus, wsStatus.State, wsStatus.Subscriptions)
		if status != last && ctx.Err() == nil {
			s.Log.Info("service_health", "database", databaseStatus, "market", marketStatus, "telegram", telegramStatus, "runtime", runtimeStatus, "websocket", wsStatus.State, "ws_subscriptions", wsStatus.Subscriptions, "ws_error", wsStatus.Error)
			if err := notifySystemd("STATUS=" + status); err != nil {
				s.Log.Warn("systemd_status_failed", "error", err)
			}
			last = status
		}
		if ctx.Err() == nil && !s.DryRun && time.Now().After(nextReport) {
			nextReport = time.Now().Add(15 * time.Second)
			readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			database, dbErr := store.Diagnostics(readCtx)
			outbox, outboxErr := store.Health(readCtx)
			cancel()
			report := runtimeReport{Observed: time.Now(), Version: s.Version, Local: local, Telegram: telegramStatus, Database: databaseStatus,
				Runtime: metrics.ReadRuntime(), Metrics: metrics.Read(ctx), Market: health, MarketPause: m.PauseRemaining(),
				Socket: wsStatus, SQLite: database, Outbox: outbox}
			if dbErr != nil || outboxErr != nil {
				report.Database = "diagnostics query failed"
			}
			if realtime != nil {
				report.Realtime = realtime.Stats()
			}
			err := writeRuntimeReport(s.Config.Database.Path+".runtime.json", report)
			if err != nil && !reportFailed {
				s.Log.Warn("runtime_diagnostics_write_failed", "error", err)
			}
			reportFailed = err != nil
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}
