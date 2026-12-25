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
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

func main() {
	var (
		transport          = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint           = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath           = flag.String("socket", "", "host Unix Domain Socket path")
		token              = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat          = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		currency           = flag.String("currency", defaultCurrency, "default settlement currency code (e.g. CNY, USD, EUR)")
		lowMarginBps       = flag.Int64("low-margin-bps", defaultLowMarginThresholdBps, "low margin warning threshold in basis points (1500 = 15.00%)")
		stagnantDays       = flag.Int("stagnant-days", defaultStagnantDaysThreshold, "idle days threshold for stagnant inventory")
		highRiskOverdue    = flag.Int("high-risk-overdue-days", defaultHighRiskOverdueDays, "overdue days threshold for high-risk receivables")
		consecLossMin      = flag.Int("consecutive-loss-orders", defaultConsecutiveLossOrders, "minimum consecutive loss orders per customer to raise alert")
		maxHistoryRecords  = flag.Int("max-history-records", defaultMaxHistoryRecords, "maximum analysis records retained in memory")
	)
	flag.Parse()

	plug, err := NewPlugin(Config{
		Slug:              defaultCockpitSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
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
	})
	if err != nil {
		slog.Error("init ext-ceo-cockpit plugin failed", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-ceo-cockpit plugin exited with error", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
}
