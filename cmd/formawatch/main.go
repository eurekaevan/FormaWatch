package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"

	"formawatch/internal/app"
	"formawatch/internal/config"
	"formawatch/internal/storage"
)

var (
	version = "0.8.5"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	os.Exit(execute(os.Args[1:]))
}

func execute(args []string) int {
	usage := func(w io.Writer) {
		fmt.Fprintln(w, "Usage: formawatch {run|check|validate|doctor|diagnostics|preflight|db-check|db-backup|version} [options]")
	}
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}
	command := args[0]
	switch command {
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0
	case "version":
		if len(args) != 1 {
			usage(os.Stderr)
			return 2
		}
		printVersion()
		return 0
	case "db-check", "db-backup":
		return databaseCommand(command, args[1:])
	case "run", "check", "validate", "doctor", "diagnostics", "preflight":
	default:
		usage(os.Stderr)
		return 2
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() { usage(os.Stderr); flags.PrintDefaults() }
	path := flags.String("config", "formawatch.toml", "TOML configuration file")
	var dry, sendTest, telegramOnly, asJSON, databasePath bool
	var marker string
	if command == "run" || command == "check" || command == "doctor" {
		flags.BoolVar(&dry, "dry-run", false, "preview results without sending Telegram messages")
	}
	if command == "run" {
		flags.StringVar(&marker, "maintenance-marker", "", "wait for removal of this file before scheduling or contacting external services")
	}
	if command == "diagnostics" {
		flags.BoolVar(&asJSON, "json", false, "emit machine-readable diagnostics")
	}
	if command == "doctor" {
		flags.BoolVar(&telegramOnly, "telegram-only", false, "verify Telegram without touching the database or market")
		flags.BoolVar(&sendTest, "telegram-test", false, "send one Telegram smoke-test message")
	}
	if command == "validate" {
		flags.BoolVar(&databasePath, "database-path", false, "print the configured database path without opening it")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	cfg, rules, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "configuration:", err)
		return 2
	}
	if telegramOnly && (sendTest || dry || !cfg.Telegram.Enabled) {
		fmt.Fprintln(os.Stderr, "--telegram-only requires Telegram enabled and cannot send messages or run dry")
		return 2
	}
	if sendTest && (dry || !cfg.Telegram.Enabled) {
		fmt.Fprintln(os.Stderr, "--telegram-test requires Telegram enabled and dry-run off")
		return 2
	}
	if command == "validate" {
		if databasePath {
			if strings.ContainsAny(cfg.Database.Path, "\r\n") {
				fmt.Fprintln(os.Stderr, "database path contains a line break")
				return 2
			}
			fmt.Println(cfg.Database.Path)
			return 0
		}
		fmt.Printf("valid configuration: %d rules\n", len(rules))
		return 0
	}
	if command == "preflight" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := preflight(ctx, cfg); err != nil {
			fmt.Fprintln(os.Stderr, "preflight:", err)
			return 1
		}
		return 0
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.Log.Level)); err != nil {
		fmt.Fprintln(os.Stderr, "invalid log level")
		return 2
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	service := app.Service{Config: cfg, Rules: rules, Log: log, Version: version, DryRun: dry, MaintenanceMarker: marker}
	switch command {
	case "doctor":
		if telegramOnly {
			err = service.CheckTelegram(ctx, false)
		} else {
			err = service.Doctor(ctx, sendTest)
		}
	case "diagnostics":
		build := fmt.Sprintf("%s %s %s", commit, date, runtime.Version())
		err = service.Diagnostics(ctx, os.Stdout, asJSON, build, runtime.GOOS+"/"+runtime.GOARCH)
	default:
		err = service.Run(ctx, command == "check")
	}
	if err != nil {
		if ctx.Err() != nil && command == "run" {
			return 0
		}
		log.Error("command_failed", "command", command, "error", err)
		return 1
	}
	return 0
}

func preflight(ctx context.Context, cfg config.Config) error {
	if cfg.Telegram.Enabled {
		if _, _, err := config.Credentials(); err != nil {
			return err
		}
	}
	path := cfg.Database.Path
	if strings.ContainsAny(path, "\r\n") {
		return errors.New("database path contains a line break")
	}
	current, err := storage.CheckDatabase(ctx, path)
	if err != nil {
		return err
	}
	target, err := storage.TargetSchema()
	if err != nil {
		return err
	}
	if current < 1 || current > target {
		return fmt.Errorf("unsupported schema %d (target %d)", current, target)
	}
	rules, _, err := storage.PreviewRules(ctx, path)
	if err != nil {
		return err
	}
	for _, rule := range rules {
		if err := cfg.ValidateRule(rule); err != nil {
			return fmt.Errorf("existing rule %s: %w", rule.ID, err)
		}
	}
	fmt.Printf("database_path=%s\nschema=%d\ntarget_schema=%d\ntelegram_enabled=%t\n", path, current, target, cfg.Telegram.Enabled)
	return nil
}

func databaseCommand(command string, args []string) int {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: formawatch %s [options]\n", command)
		flags.PrintDefaults()
	}
	path := flags.String("database", "", "absolute database path")
	var output string
	if command == "db-backup" {
		flags.StringVar(&output, "output", "", "absolute path to a new backup file")
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || flags.NArg() != 0 {
		if err == nil {
			flags.Usage()
		}
		return 2
	}
	if *path == "" || (command == "db-backup" && output == "") {
		flags.Usage()
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var schema int
	var err error
	if command == "db-backup" {
		schema, err = storage.BackupDatabase(ctx, *path, output)
	} else {
		schema, err = storage.CheckDatabase(ctx, *path)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, command+":", err)
		return 1
	}
	fmt.Printf("schema=%d\n", schema)
	return 0
}

func printVersion() {
	revision := commit
	buildDate := date
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			switch {
			case setting.Key == "vcs.revision" && commit == "unknown":
				revision = setting.Value
			case setting.Key == "vcs.time" && date == "unknown":
				buildDate = setting.Value
			}
		}
	}
	fmt.Printf("FormaWatch %s commit=%s date=%s go=%s target=%s/%s\n", version, revision, buildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
