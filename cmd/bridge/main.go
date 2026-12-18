// Command bridge bridges one Slack channel and one Discord channel.
//
//	bridge run      [-config bridge.toml]   run the bridge
//	bridge check    [-config bridge.toml]   validate tokens, scopes, permissions
//	bridge selftest [-config bridge.toml]   exercise a running bridge end to end
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"bridge/internal/config"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	path := fs.String("config", envOr("BRIDGE_CONFIG", "bridge.toml"), "path to the TOML config file")
	fs.Parse(os.Args[2:])

	switch cmd {
	case "run", "check", "selftest":
	case "version", "-version", "--version":
		fmt.Println(version)
		return
	default:
		usage()
		os.Exit(2)
	}

	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "config problems:\n  %s\n", strings.ReplaceAll(err.Error(), "\n", "\n  "))
		os.Exit(1)
	}
	log := newLogger(cfg.LogLevel)

	var code int
	switch cmd {
	case "run":
		code = run(cfg, log)
	case "check":
		code = check(cfg)
	case "selftest":
		code = selftest(cfg, log)
	}
	os.Exit(code)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: bridge <run|check|selftest|version> [-config bridge.toml]")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		l = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}
