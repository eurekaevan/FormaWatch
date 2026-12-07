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
	"syscall"

	"formawatch/internal/app"
	"formawatch/internal/config"
)

var (
	version = "0.2.0"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	os.Exit(execute(os.Args[1:]))
}

func execute(args []string) int {
	usage := func(w io.Writer) {
		fmt.Fprintln(w, "Usage: formawatch {run|check|validate|doctor|version} [--config PATH] [--dry-run]")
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
	case "run", "check", "validate", "doctor":
	default:
		usage(os.Stderr)
		return 2
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() { usage(os.Stderr); flags.PrintDefaults() }
	path := flags.String("config", "formawatch.toml", "TOML configuration file")
	dry := flags.Bool("dry-run", false, "preview results without sending Telegram messages")
	var sendTest bool
	if command == "doctor" {
		flags.BoolVar(&sendTest, "telegram-test", false, "send one Telegram smoke-test message")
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
	if sendTest && (*dry || !cfg.Telegram.Enabled) {
		fmt.Fprintln(os.Stderr, "--telegram-test requires Telegram enabled and dry-run off")
		return 2
	}
	if command == "validate" {
		fmt.Printf("valid configuration: %d rules\n", len(rules))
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
	service := app.Service{Config: cfg, Rules: rules, Log: log, Version: version, DryRun: *dry}
	if command == "doctor" {
		err = service.Doctor(ctx, sendTest)
	} else {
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
