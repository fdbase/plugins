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
var Version = defaultLedgerVersion

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	var (
		token           = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL           = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_ai_ledger database URL (memory mode when empty)")
		heartbeat       = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		currency        = flag.String("currency", defaultCurrency, "default settlement currency code (e.g. CNY, USD, EUR)")
		hourlyRateCents = flag.Int64("hourly-rate-cents", defaultHourlyRateCents, "default human hourly rate in integer cents for ROI calculation")
		defaultWarn     = flag.Int64("default-warn-bps", defaultWarnBps, "default budget soft warning threshold in basis points (8000 = 80.00%)")
		spikeMultBps    = flag.Int64("spike-multiplier-bps", defaultSpikeMultiplierBps, "daily spend spike multiplier in basis points (25000 = 2.50x)")
		spikeMinCents   = flag.Int64("spike-min-cents", defaultSpikeMinCents, "minimum daily spend floor in cents before raising spike anomaly alerts")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	settings := LedgerSettings{
		DefaultCurrency:    *currency,
		HourlyRateCents:    *hourlyRateCents,
		DefaultWarnBps:     *defaultWarn,
		SpikeMultiplierBps: *spikeMultBps,
		SpikeMinCents:      *spikeMinCents,
	}

	var store LedgerStore
	if strings.TrimSpace(*dbURL) != "" {
		pgStore, err := NewPGStore(ctx, *dbURL, settings, time.Now)
		if err != nil {
			slog.Error("init app_ai_ledger pg17 store failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
			os.Exit(1)
		}
		store = pgStore
		slog.Info("ext-ai-ledger connected to isolated PostgreSQL 17 schema", "schema", AppLedgerSchemaName)
	} else {
		store = NewMemStore(settings, time.Now)
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-ai-ledger with in-memory store")
	}

	plug, err := NewPlugin(Config{
		Slug:              defaultLedgerSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		SocketPath:        wireCfg.SocketPath,
		Endpoint:          wireCfg.Endpoint,
		Token:             *token,
		DatabaseURL:       *dbURL,
		HeartbeatInterval: *heartbeat,
		Settings:          settings,
		Store:             store,
	})
	if err != nil {
		store.Close()
		slog.Error("init ext-ai-ledger plugin failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
	defer func() { _ = plug.Close() }()

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-ai-ledger plugin exited with error", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
}
