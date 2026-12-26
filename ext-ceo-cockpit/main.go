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
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

type cockpitBootOptions struct {
	Transport         string
	SocketPath        string
	Endpoint          string
	Token             string
	HeartbeatInterval time.Duration
	Thresholds        CockpitThresholds
	DB                appstorekit.DBConfig
}

func parseCockpitBootOptions(fs *flag.FlagSet, args []string) (cockpitBootOptions, error) {
	if fs == nil {
		fs = flag.CommandLine
	}
	dbFlags := appstorekit.RegisterDBFlags(fs, AppCockpitSchemaName)
	var (
		transport         = fs.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "unix_socket"), "wire v2 transport: unix_socket | reverse_ws | streamable_http")
		socketPath        = fs.String("socket", os.Getenv("FDBASE_WIRE_SOCKET"), "host Unix Domain Socket path")
		endpoint          = fs.String("endpoint", firstNonEmpty(os.Getenv("FDBASE_WIRE_URL"), os.Getenv("FDBASE_WIRE_ENDPOINT"), "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		token             = fs.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat         = fs.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		currency          = fs.String("currency", defaultCurrency, "default settlement currency code (e.g. CNY, USD, EUR)")
		lowMarginBps      = fs.Int64("low-margin-bps", defaultLowMarginThresholdBps, "low margin warning threshold in basis points (1500 = 15.00%)")
		stagnantDays      = fs.Int("stagnant-days", defaultStagnantDaysThreshold, "idle days threshold for stagnant inventory")
		highRiskOverdue   = fs.Int("high-risk-overdue-days", defaultHighRiskOverdueDays, "overdue days threshold for high-risk receivables")
		consecLossMin     = fs.Int("consecutive-loss-orders", defaultConsecutiveLossOrders, "minimum consecutive loss orders per customer to raise alert")
		maxHistoryRecords = fs.Int("max-history-records", defaultMaxHistoryRecords, "maximum analysis records retained")
	)
	if err := fs.Parse(args); err != nil {
		return cockpitBootOptions{}, err
	}
	dbCfg, err := dbFlags.Resolve()
	if err != nil {
		return cockpitBootOptions{}, err
	}
	return cockpitBootOptions{
		Transport:         *transport,
		SocketPath:        *socketPath,
		Endpoint:          *endpoint,
		Token:             *token,
		HeartbeatInterval: *heartbeat,
		Thresholds: CockpitThresholds{
			DefaultCurrency:          *currency,
			LowMarginThresholdBps:    *lowMarginBps,
			StagnantDaysThreshold:    *stagnantDays,
			HighRiskOverdueDays:      *highRiskOverdue,
			ConsecutiveLossMinOrders: *consecLossMin,
			MaxHistoryRecords:        *maxHistoryRecords,
		},
		DB: dbCfg,
	}, nil
}

func main() {
	opts, err := parseCockpitBootOptions(flag.CommandLine, os.Args[1:])
	if err != nil {
		slog.Error("ext-ceo-cockpit startup refused (fail-closed storage configuration)", "error", err.Error())
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var store CockpitStorage
	if opts.DB.Mode == appstorekit.StorageModePG17 {
		pgStore, err := NewPGStore(ctx, opts.DB.DatabaseURL, opts.Thresholds, time.Now)
		if err != nil {
			slog.Error("init app_ceo_cockpit pg17 store failed", "error", scrubSecrets(err.Error(), opts.DB.DatabaseURL, opts.Token))
			os.Exit(1)
		}
		store = pgStore
		slog.Info("ext-ceo-cockpit connected to isolated PostgreSQL 17 schema", "schema", AppCockpitSchemaName, "max_conns", opts.DB.MaxConns)
	} else {
		store = NewCockpitStore(opts.Thresholds, time.Now)
		slog.Warn("running ext-ceo-cockpit in explicit --dev-ephemeral in-memory mode; data will not persist across restarts")
	}

	plug, err := NewPlugin(Config{
		Slug:              defaultCockpitSlug,
		Version:           Version,
		Transport:         opts.Transport,
		Endpoint:          opts.Endpoint,
		SocketPath:        opts.SocketPath,
		Token:             opts.Token,
		DatabaseURL:       opts.DB.DatabaseURL,
		HeartbeatInterval: opts.HeartbeatInterval,
		Thresholds:        opts.Thresholds,
		Store:             store,
	})
	if err != nil {
		store.Close()
		slog.Error("init ext-ceo-cockpit plugin failed", "error", scrubSecrets(err.Error(), opts.DB.DatabaseURL, opts.Token))
		os.Exit(1)
	}
	defer func() { _ = plug.Close() }()

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-ceo-cockpit plugin exited with error", "error", scrubSecrets(err.Error(), opts.DB.DatabaseURL, opts.Token))
		os.Exit(1)
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
