package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = DefaultPluginVersion

func main() {
	var (
		transport = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "unix_socket"), "wire v2 transport: unix_socket | reverse_ws | streamable_http")
		socket    = flag.String("socket", os.Getenv("FDBASE_WIRE_SOCKET"), "host Unix Domain Socket path")
		endpoint  = flag.String("endpoint", envOrDefault("FDBASE_WIRE_ENDPOINT", "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		token     = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL     = flag.String("database-url", os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), "isolated PostgreSQL 17 app_pm database URL (memory mode when empty)")
		heartbeat = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var store Store
	if strings.TrimSpace(*dbURL) != "" {
		pgStore, err := NewPGStore(ctx, *dbURL)
		if err != nil {
			slog.Error("init app_pm pg17 store failed", "error", scrubSecret(err.Error(), *dbURL, *token))
			os.Exit(1)
		}
		store = pgStore
		slog.Info("ext-pm connected to isolated PostgreSQL 17 schema", "schema", AppPMSchemaName)
	} else {
		store = NewMemStore()
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-pm with in-memory store")
	}

	plugin, err := NewPlugin(PluginConfig{
		Slug:              DefaultPluginSlug,
		Version:           Version,
		Transport:         *transport,
		SocketPath:        *socket,
		Endpoint:          *endpoint,
		Token:             *token,
		HeartbeatInterval: *heartbeat,
		Store:             store,
	})
	if err != nil {
		slog.Error("init ext-pm plugin failed", "error", scrubSecret(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
	defer func() { _ = plugin.Close() }()

	if err := plugin.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-pm exited with error", "error", scrubSecret(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func scrubSecret(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if strings.TrimSpace(s) != "" {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}
