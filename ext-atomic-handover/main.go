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

	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	var (
		token              = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL              = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_atomic_handover database URL (local fallback when empty)")
		heartbeat          = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		stateFile          = flag.String("state-file", os.Getenv("FDBASE_HANDOVER_STATE_FILE"), "optional local JSON persistence path when database-url is empty")
		highValueThreshold = flag.Int64("high-value-threshold-cents", defaultHighValueThresholdCents, "high-value overdue risk threshold in cents")
		maxAssets          = flag.Int("max-assets-per-plan", defaultMaxAssetsPerPlan, "maximum business assets allowed per handover plan")
		maxTodos           = flag.Int("max-playbook-todos", defaultMaxPlaybookTodos, "default cap on next-week top urgent todos in playbook")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	plug, err := NewPlugin(Config{
		Slug:                    defaultHandoverSlug,
		Version:                 Version,
		Transport:               wireCfg.Transport,
		Endpoint:                wireCfg.Endpoint,
		SocketPath:              wireCfg.SocketPath,
		Token:                   *token,
		DatabaseURL:             *dbURL,
		HeartbeatInterval:       *heartbeat,
		StateFile:               *stateFile,
		HighValueThresholdCents: *highValueThreshold,
		MaxAssetsPerPlan:        *maxAssets,
		MaxPlaybookTodos:        *maxTodos,
	})
	if err != nil {
		slog.Error("init ext-atomic-handover plugin failed", "error", scrubSecrets(err.Error(), *token, *dbURL))
		os.Exit(1)
	}
	defer plug.Close()

	if plug.StorageMode() == StorageModePG17 {
		slog.Info("ext-atomic-handover connected to isolated PostgreSQL 17 schema", "schema", AppHandoverSchemaName)
	} else {
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-atomic-handover with local fallback store", "storage_mode", plug.StorageMode())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-atomic-handover plugin exited with error", "error", scrubSecrets(err.Error(), *token, *dbURL))
		os.Exit(1)
	}
}
