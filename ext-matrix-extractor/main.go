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
		transport         = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint          = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath          = flag.String("socket", "", "host Unix Domain Socket path")
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		maxWorkers        = flag.Int("max-workers", defaultMaxWorkers, "bounded worker pool size for batch document extraction")
		maxDocuments      = flag.Int("max-documents", defaultMaxDocuments, "maximum documents per batch extraction request")
		maxTasks          = flag.Int("max-tasks", defaultMaxTasks, "maximum matrix tasks retained in memory")
		outlierZThreshold = flag.Float64("outlier-z-threshold", defaultOutlierZThreshold, "statistical outlier z-score sensitivity threshold")
	)
	flag.Parse()

	plug, err := NewPlugin(Config{
		Slug:              defaultMatrixSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		HeartbeatInterval: *heartbeat,
		MaxWorkers:        *maxWorkers,
		MaxDocuments:      *maxDocuments,
		MaxTasks:          *maxTasks,
		OutlierZThreshold: *outlierZThreshold,
	})
	if err != nil {
		slog.Error("init ext-matrix-extractor plugin failed", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-matrix-extractor plugin exited with error", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
}
