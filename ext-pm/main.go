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

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = DefaultPluginVersion

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	dbFlags := appstorekit.RegisterDBFlags(flag.CommandLine, AppPMSchemaName)
	var (
		token     = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()
	dbCfg, err := dbFlags.Resolve()
	if err != nil {
		slog.Error("ext-pm startup refused (fail-closed storage configuration)", "error", err.Error())
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var store Store
	if dbCfg.Mode == appstorekit.StorageModePG17 {
		pgStore, err := NewPGStore(ctx, dbCfg.DatabaseURL)
		if err != nil {
			slog.Error("init app_pm pg17 store failed", "error", scrubSecret(err.Error(), dbCfg.DatabaseURL, *token))
			os.Exit(1)
		}
		store = pgStore
		slog.Info("ext-pm connected to isolated PostgreSQL 17 schema", "schema", AppPMSchemaName, "max_conns", dbCfg.MaxConns)
	} else {
		store = NewMemStore()
		slog.Warn("running ext-pm in explicit --dev-ephemeral in-memory mode; data will not persist across restarts")
	}

	plugin, err := NewPlugin(PluginConfig{
		Slug:              DefaultPluginSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		SocketPath:        wireCfg.SocketPath,
		Endpoint:          wireCfg.Endpoint,
		Token:             *token,
		HeartbeatInterval: *heartbeat,
		Store:             store,
	})
	if err != nil {
		slog.Error("init ext-pm plugin failed", "error", scrubSecret(err.Error(), dbCfg.DatabaseURL, *token))
		os.Exit(1)
	}
	defer func() { _ = plugin.Close() }()

	if err := plugin.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-pm exited with error", "error", scrubSecret(err.Error(), dbCfg.DatabaseURL, *token))
		os.Exit(1)
	}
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
