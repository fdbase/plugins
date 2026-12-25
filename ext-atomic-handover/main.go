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
		stateFile          = flag.String("state-file", os.Getenv("FDBASE_HANDOVER_STATE_FILE"), "optional local JSON persistence path")
		highValueThreshold = flag.Int64("high-value-threshold-cents", defaultHighValueThresholdCents, "high-value overdue risk threshold in cents")
		maxAssets          = flag.Int("max-assets-per-plan", defaultMaxAssetsPerPlan, "maximum business assets allowed per handover plan")
		maxTodos           = flag.Int("max-playbook-todos", defaultMaxPlaybookTodos, "default cap on next-week top urgent todos in playbook")
	)
	flag.Parse()

	plug, err := NewPlugin(Config{
		Slug:                    defaultHandoverSlug,
		Version:                 Version,
		Transport:               *transport,
		Endpoint:                *endpoint,
		SocketPath:              *sockPath,
		Token:                   *token,
		HeartbeatInterval:       *heartbeat,
		StateFile:               *stateFile,
		HighValueThresholdCents: *highValueThreshold,
		MaxAssetsPerPlan:        *maxAssets,
		MaxPlaybookTodos:        *maxTodos,
	})
	if err != nil {
		slog.Error("init ext-atomic-handover plugin failed", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-atomic-handover plugin exited with error", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
}
