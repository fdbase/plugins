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

	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = defaultSandboxVersion

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	var (
		token              = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL              = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_scenario_sandbox database URL (memory mode when empty)")
		heartbeat          = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		currency           = flag.String("currency", defaultCurrency, "default settlement currency code (e.g. CNY, USD, EUR)")
		healthyMarginBps   = flag.Int64("healthy-margin-bps", defaultHealthyMarginBps, "healthy net margin threshold in basis points (1200 = 12.00%)")
		cautionMarginBps   = flag.Int64("caution-margin-bps", defaultCautionMarginBps, "caution net margin threshold in basis points (500 = 5.00%)")
		minCashBufferWeeks = flag.Int("min-cash-buffer-weeks", defaultMinCashBufferWeeks, "minimum cash buffer measured in weeks of fixed overhead")
		maxSnapshots       = flag.Int("max-snapshots", defaultMaxSnapshots, "maximum retained scenario snapshots")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	thresholds := SandboxThresholds{
		DefaultCurrency:    *currency,
		HealthyMarginBps:   *healthyMarginBps,
		CautionMarginBps:   *cautionMarginBps,
		MinCashBufferWeeks: *minCashBufferWeeks,
		MaxSnapshots:       *maxSnapshots,
	}

	var store SandboxStorage
	if strings.TrimSpace(*dbURL) != "" {
		pgStore, err := NewPGStore(ctx, *dbURL, thresholds, time.Now)
		if err != nil {
			slog.Error("init app_scenario_sandbox pg17 store failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
			os.Exit(1)
		}
		store = pgStore
		slog.Info("ext-scenario-sandbox connected to isolated PostgreSQL 17 schema", "schema", AppSandboxSchemaName)
	} else {
		store = NewMemStore(thresholds, time.Now)
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-scenario-sandbox with in-memory store")
	}

	plug, err := NewPlugin(Config{
		Slug:              defaultSandboxSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		SocketPath:        wireCfg.SocketPath,
		Endpoint:          wireCfg.Endpoint,
		Token:             *token,
		DatabaseURL:       *dbURL,
		HeartbeatInterval: *heartbeat,
		Thresholds:        thresholds,
		Store:             store,
	})
	if err != nil {
		store.Close()
		slog.Error("init ext-scenario-sandbox plugin failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
	defer func() { _ = plug.Close() }()

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-scenario-sandbox plugin exited with error", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
}
