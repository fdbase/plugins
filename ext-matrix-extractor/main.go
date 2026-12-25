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
var Version = "0.9.0"

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	var (
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL             = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_matrix_extractor database URL (memory mode when empty)")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		maxWorkers        = flag.Int("max-workers", defaultMaxWorkers, "bounded worker pool size for batch document extraction")
		maxDocuments      = flag.Int("max-documents", defaultMaxDocuments, "maximum documents per batch extraction request")
		maxTasks          = flag.Int("max-tasks", defaultMaxTasks, "maximum matrix tasks retained in memory")
		outlierZThreshold = flag.Float64("outlier-z-threshold", defaultOutlierZThreshold, "statistical outlier z-score sensitivity threshold")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var store MatrixStorage
	if strings.TrimSpace(*dbURL) != "" {
		pgStore, err := NewPGStore(ctx, *dbURL, time.Now)
		if err != nil {
			slog.Error("init app_matrix_extractor pg17 store failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
			os.Exit(1)
		}
		store = pgStore
		slog.Info("ext-matrix-extractor connected to isolated PostgreSQL 17 schema", "schema", AppMatrixSchemaName)
	} else {
		store = NewMatrixStore(*maxTasks, time.Now)
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-matrix-extractor with in-memory store")
	}

	plug, err := NewPlugin(Config{
		Slug:              defaultMatrixSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		Endpoint:          wireCfg.Endpoint,
		SocketPath:        wireCfg.SocketPath,
		Token:             *token,
		DatabaseURL:       *dbURL,
		HeartbeatInterval: *heartbeat,
		MaxWorkers:        *maxWorkers,
		MaxDocuments:      *maxDocuments,
		MaxTasks:          *maxTasks,
		OutlierZThreshold: *outlierZThreshold,
		Store:             store,
	})
	if err != nil {
		store.Close()
		slog.Error("init ext-matrix-extractor plugin failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
	defer plug.Close()

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-matrix-extractor plugin exited with error", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
