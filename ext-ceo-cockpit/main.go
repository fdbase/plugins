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
var Version = "0.9.0"

func main() {
	var (
		transport         = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "unix_socket"), "wire v2 transport: unix_socket | reverse_ws | streamable_http")
		socketPath        = flag.String("socket", os.Getenv("FDBASE_WIRE_SOCKET"), "host Unix Domain Socket path")
		endpoint          = flag.String("endpoint", firstNonEmpty(os.Getenv("FDBASE_WIRE_URL"), os.Getenv("FDBASE_WIRE_ENDPOINT"), "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL             = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_ceo_cockpit database URL (memory mode when empty)")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		currency          = flag.String("currency", defaultCurrency, "default settlement currency code (e.g. CNY, USD, EUR)")
		lowMarginBps      = flag.Int64("low-margin-bps", defaultLowMarginThresholdBps, "low margin warning threshold in basis points (1500 = 15.00%)")
		stagnantDays      = flag.Int("stagnant-days", defaultStagnantDaysThreshold, "idle days threshold for stagnant inventory")
		highRiskOverdue   = flag.Int("high-risk-overdue-days", defaultHighRiskOverdueDays, "overdue days threshold for high-risk receivables")
		consecLossMin     = flag.Int("consecutive-loss-orders", defaultConsecutiveLossOrders, "minimum consecutive loss orders per customer to raise alert")
		maxHistoryRecords = flag.Int("max-history-records", defaultMaxHistoryRecords, "maximum analysis records retained")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	thresholds := CockpitThresholds{
		DefaultCurrency:          *currency,
		LowMarginThresholdBps:    *lowMarginBps,
		StagnantDaysThreshold:    *stagnantDays,
		HighRiskOverdueDays:      *highRiskOverdue,
		ConsecutiveLossMinOrders: *consecLossMin,
		MaxHistoryRecords:        *maxHistoryRecords,
	}

	var store CockpitStorage
	if strings.TrimSpace(*dbURL) != "" {
		pgStore, err := NewPGStore(ctx, *dbURL, thresholds, time.Now)
		if err != nil {
			slog.Error("init app_ceo_cockpit pg17 store failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
			os.Exit(1)
		}
		store = pgStore
		slog.Info("ext-ceo-cockpit connected to isolated PostgreSQL 17 schema", "schema", AppCockpitSchemaName)
	} else {
		store = NewCockpitStore(thresholds, time.Now)
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-ceo-cockpit with in-memory store")
	}

	plug, err := NewPlugin(Config{
		Slug:              defaultCockpitSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *socketPath,
		Token:             *token,
		DatabaseURL:       *dbURL,
		HeartbeatInterval: *heartbeat,
		Thresholds:        thresholds,
		Store:             store,
	})
	if err != nil {
		store.Close()
		slog.Error("init ext-ceo-cockpit plugin failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
	defer func() { _ = plug.Close() }()

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-ceo-cockpit plugin exited with error", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
