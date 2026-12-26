package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = defaultSandboxVersion

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	dbFlags := appstorekit.RegisterDBFlags(flag.CommandLine, AppSandboxSchemaName)
	var (
		token              = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat          = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		currency           = flag.String("currency", defaultCurrency, "default settlement currency code (e.g. CNY, USD, EUR)")
		healthyMarginBps   = flag.Int64("healthy-margin-bps", defaultHealthyMarginBps, "healthy net margin threshold in basis points (1200 = 12.00%)")
		cautionMarginBps   = flag.Int64("caution-margin-bps", defaultCautionMarginBps, "caution net margin threshold in basis points (500 = 5.00%)")
		minCashBufferWeeks = flag.Int("min-cash-buffer-weeks", defaultMinCashBufferWeeks, "minimum cash buffer measured in weeks of fixed overhead")
		maxSnapshots       = flag.Int("max-snapshots", defaultMaxSnapshots, "maximum retained scenario snapshots")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	dbCfg, err := dbFlags.Resolve()
	if err != nil {
		slog.Error("ext-scenario-sandbox startup refused (fail-closed database check)", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	thresholds := SandboxThresholds{
		DefaultCurrency:    *currency,
		HealthyMarginBps:   *healthyMarginBps,
		CautionMarginBps:   *cautionMarginBps,
		MinCashBufferWeeks: *minCashBufferWeeks,
		MaxSnapshots:       *maxSnapshots,
	}

	plug, err := NewPlugin(Config{
		Slug:              defaultSandboxSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		SocketPath:        wireCfg.SocketPath,
		Endpoint:          wireCfg.Endpoint,
		Token:             *token,
		DatabaseURL:       dbCfg.DatabaseURL,
		DevEphemeral:      dbCfg.DevEphemeral,
		HeartbeatInterval: *heartbeat,
		Thresholds:        thresholds,
	})
	if err != nil {
		slog.Error("init ext-scenario-sandbox plugin failed", "error", scrubSecrets(err.Error(), dbCfg.DatabaseURL, *token))
		os.Exit(1)
	}
	defer func() { _ = plug.Close() }()

	if plug.store.StorageMode() == appstorekit.StorageModePG17 {
		slog.Info("ext-scenario-sandbox connected to isolated PostgreSQL 17 schema", "schema", AppSandboxSchemaName, "max_conns", dbCfg.MaxConns)
	} else {
		slog.Warn("running ext-scenario-sandbox in explicit --dev-ephemeral in-memory mode")
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-scenario-sandbox plugin exited with error", "error", scrubSecrets(err.Error(), dbCfg.DatabaseURL, *token))
		os.Exit(1)
	}
}
