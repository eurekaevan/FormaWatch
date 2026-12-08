package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"formawatch/internal/market"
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

func (s Service) reportHealth(ctx context.Context, local string, store *storage.Store, m *market.Client, sender *telegram.Client, interactive bool) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	last, telegramStatus := "", "disabled"
	var nextProbe time.Time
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
		status := fmt.Sprintf("%s database=%s market=%s telegram=%s runtime=%s", local, databaseStatus, marketStatus, telegramStatus, runtimeStatus)
		if status != last && ctx.Err() == nil {
			s.Log.Info("service_health", "database", databaseStatus, "market", marketStatus, "telegram", telegramStatus, "runtime", runtimeStatus)
			if err := notifySystemd("STATUS=" + status); err != nil {
				s.Log.Warn("systemd_status_failed", "error", err)
			}
			last = status
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}
