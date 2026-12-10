package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formawatch/internal/market/ws"
	"formawatch/internal/metrics"
	"formawatch/internal/storage"
)

func TestRuntimeDiagnosticsFileIsPrivateAndRejectsLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watch.db.runtime.json")
	now := time.Now()
	if err := writeRuntimeReport(path, runtimeReport{Observed: now, Local: "ready"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected diagnostic file permissions: %v %v", info, err)
	}
	out, err := readRuntimeReport(path)
	if err != nil || out.Local != "ready" || !out.Observed.Equal(now) {
		t.Fatalf("report = %+v %v", out, err)
	}
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readRuntimeReport(link); err == nil {
		t.Fatal("read diagnostics through a symbolic link")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readRuntimeReport(path); err == nil {
		t.Fatal("read a shared diagnostics file")
	}
}

func TestDiagnosticsUsesReadOnlyDatabaseWhileWriterIsLocked(t *testing.T) {
	ctx := t.Context()
	var svc Service
	svc.Config.Database.Path = filepath.Join(t.TempDir(), "custom.db")
	unlock, err := storage.LockWriter(svc.Config.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	s, err := storage.Open(ctx, svc.Config.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var out strings.Builder
	if err := svc.Diagnostics(ctx, &out, true, "fixture", "linux/test"); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Schema                 int
		RuntimeState, Database string
	}
	if err := json.Unmarshal([]byte(out.String()), &result); err != nil || result.Schema != 7 ||
		result.RuntimeState != "unavailable" || result.Database != "ok" {
		t.Fatalf("diagnostics result = %+v %v", result, err)
	}
}

func TestDiagnosticsLabelsSnapshotAgeAndFormat(t *testing.T) {
	ctx := t.Context()
	const version = "0.7.0"
	svc := Service{Version: version}
	svc.Config.Database.Path = filepath.Join(t.TempDir(), "existing.db")
	store, err := storage.Open(ctx, svc.Config.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	path := svc.Config.Database.Path + ".runtime.json"
	for _, tc := range []struct {
		name, want, version string
		age                 time.Duration
		malformed           bool
	}{
		{"current", "recent", version, 10 * time.Second, false},
		{"older than one minute", "stale", version, 2 * time.Minute, false},
		{"future clock", "stale", version, -time.Minute, false},
		{"previous binary", "stale", "0.6.0", 10 * time.Second, false},
		{"second JSON value", "unreadable", version, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := runtimeReport{Observed: now.Add(-tc.age), Version: tc.version, Local: "ready", Telegram: "degraded",
				Socket: ws.Status{State: ws.Disabled}, Runtime: metrics.Runtime{RSS: 4096}, Outbox: storage.Health{Pending: 3}}
			if err := writeRuntimeReport(path, report); err != nil {
				t.Fatal(err)
			}
			if tc.malformed {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteString("{}\n")
				closeErr := f.Close()
				if err != nil || closeErr != nil {
					t.Fatalf("append=%v close=%v", err, closeErr)
				}
			}
			var output strings.Builder
			if err := svc.Diagnostics(ctx, &output, true, "fixture", "linux/test"); err != nil {
				t.Fatal(err)
			}
			var data struct {
				Version, Build, Platform, Configuration, Database, RuntimeState string
				Schema                                                          int
				Runtime                                                         *runtimeReport
			}
			if err := json.Unmarshal([]byte(output.String()), &data); err != nil || data.Version != version || data.Build != "fixture" ||
				data.Platform != "linux/test" || data.Configuration != "valid" || data.Database != "ok" || data.Schema != 7 ||
				data.RuntimeState != tc.want || (data.Runtime == nil) != tc.malformed {
				t.Fatalf("JSON diagnostics=%s: %v", output.String(), err)
			}
			if data.Runtime != nil && (!data.Runtime.Observed.Equal(report.Observed) || data.Runtime.Outbox.Pending != 3 || data.Runtime.Runtime.RSS != 4096) {
				t.Fatalf("changed snapshot payload: %+v", data.Runtime)
			}
			output.Reset()
			if err := svc.Diagnostics(ctx, &output, false, "fixture", "linux/test"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "Runtime snapshot "+tc.want) ||
				strings.Contains(output.String(), "Pending notifications 3") == tc.malformed || !strings.Contains(output.String(), "schema 7") {
				t.Fatalf("text diagnostics=%s", output.String())
			}
		})
	}
}
