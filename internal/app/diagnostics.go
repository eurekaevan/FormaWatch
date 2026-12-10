package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"formawatch/internal/market"
	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/scheduler"
	"formawatch/internal/storage"
)

type runtimeReport struct {
	Observed                           time.Time
	Version, Local, Telegram, Database string
	Runtime                            metrics.Runtime
	Metrics                            metrics.Snapshot
	Market                             market.Health
	MarketPause                        time.Duration
	Socket                             ws.Status
	Realtime                           scheduler.RealtimeStats
	SQLite                             storage.Diagnostics
	Outbox                             storage.Health
}

func writeRuntimeReport(path string, report runtimeReport) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".formawatch-diagnostics-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	err = json.NewEncoder(file).Encode(report)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func readRuntimeReport(path string) (*runtimeReport, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	const maxReport = 64 << 10
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > maxReport {
		return nil, errors.New("invalid diagnostics file type, permissions or size")
	}
	var report runtimeReport
	d := json.NewDecoder(io.LimitReader(file, maxReport))
	if err := d.Decode(&report); err != nil {
		return nil, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return nil, errors.New("unexpected content after diagnostics snapshot")
	}
	return &report, nil
}

type upgradeStatus struct {
	InProgress string
	Backup     string
}

func inspectUpgrade() upgradeStatus {
	const dir = "/var/backups/formawatch"
	r := upgradeStatus{InProgress: "none", Backup: "none"}
	if _, err := os.Lstat(dir + "/active"); err == nil {
		r.InProgress = "pending"
	} else if !errors.Is(err, os.ErrNotExist) {
		r.InProgress = "unavailable"
	}
	raw, err := os.ReadFile(dir + "/latest")
	if errors.Is(err, os.ErrNotExist) {
		return r
	}
	r.Backup = "unavailable"
	if err != nil {
		return r
	}
	name := strings.TrimSpace(string(raw))
	if name == "." || name == ".." || name == "" || name != filepath.Base(name) {
		return r
	}
	info, err := os.Lstat(filepath.Join(dir, name, "database"))
	if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		r.Backup = "present"
	}
	return r
}

// Diagnostics reads the configured database and the daemon's latest local
// snapshot. It never acquires the application writer lock or contacts a provider.
func (s Service) Diagnostics(ctx context.Context, out io.Writer, asJSON bool, build, arch string) error {
	r := struct {
		Version, Build, Platform              string
		Configuration, Database, RuntimeState string
		Schema                                int
		Upgrade                               upgradeStatus
		Runtime                               *runtimeReport
	}{Version: s.Version, Build: build, Platform: arch, Configuration: "valid", Database: "ok", RuntimeState: "unavailable", Upgrade: inspectUpgrade()}
	path, err := filepath.Abs(s.Config.Database.Path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r.Schema, err = storage.CheckDatabase(ctx, path)
	if err != nil {
		r.Database = "integrity check unavailable or failed"
	}
	report, readErr := readRuntimeReport(path + ".runtime.json")
	if readErr == nil {
		r.Runtime = report
		r.RuntimeState = "recent"
		if time.Since(report.Observed) > time.Minute || report.Observed.After(time.Now()) || report.Version != s.Version {
			r.RuntimeState = "stale"
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		r.RuntimeState = "unreadable"
	}
	if asJSON {
		e := json.NewEncoder(out)
		e.SetIndent("", "  ")
		return errors.Join(e.Encode(r), err)
	}
	_, writeErr := fmt.Fprintf(out, "FormaWatch %s (%s) %s\nConfiguration %s · SQLite %s · schema %d\nUpgrade %s · backup %s\nRuntime snapshot %s\n",
		r.Version, r.Build, r.Platform, r.Configuration, r.Database, r.Schema, r.Upgrade.InProgress, r.Upgrade.Backup, r.RuntimeState)
	if writeErr == nil && report != nil {
		h := report.Outbox
		m := report.Metrics
		_, writeErr = fmt.Fprintf(out, "Observed %s · %s · market last response %s · Telegram %s · WebSocket %s (%d subscriptions)\n"+
			"RSS %d B · Heap %d B · Goroutines %d · Open FDs %d · CPU %s\n"+
			"Scheduler %d rules, %d groups, %d due, %d running · polling %.3f–%.3f RPS, budget %.3f RPS · market mean %.3f RPS\n"+
			"SQLite %d B + %d B WAL · writer waited %s · reader waited %s\n"+
			"Pending notifications %d · oldest %s · replies %d · analytics %d running, %d queued\n",
			report.Observed.UTC().Format(time.RFC3339), report.Local, report.Market.LastRequest.UTC().Format(time.RFC3339), report.Telegram, report.Socket.State, report.Socket.Subscriptions,
			report.Runtime.RSS, report.Runtime.HeapAllocated, report.Runtime.Goroutines, report.Runtime.OpenFDs, report.Runtime.CPU,
			m.ActiveRules, m.QueryGroups, m.PendingRules, m.RunningChecks, m.PollingRPS, m.UnsharedRPS, m.BudgetRPS, m.MarketMeanRPS,
			report.SQLite.DatabaseBytes, report.SQLite.WALBytes, report.SQLite.Writer.WaitDuration, report.SQLite.Reader.WaitDuration,
			h.Pending, h.OldestPending.UTC().Format(time.RFC3339), h.PendingReplies, m.Gauge["analytics_running"], m.Gauge["analytics_queued"])
	}
	return errors.Join(writeErr, err)
}
