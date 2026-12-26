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
var Version = "0.9.0"

type handoverBootOptions struct {
	Wire                    wireenv.Config
	Token                   string
	HeartbeatInterval       time.Duration
	StateFile               string
	HighValueThresholdCents int64
	MaxAssetsPerPlan        int
	MaxPlaybookTodos        int
	DB                      appstorekit.DBConfig
}

func parseHandoverBootOptions(fs *flag.FlagSet, args []string) (handoverBootOptions, error) {
	if fs == nil {
		fs = flag.CommandLine
	}
	wireFlags := wireenv.RegisterFlags(fs, wireenv.TransportUnixSocket)
	dbFlags := appstorekit.RegisterDBFlags(fs, AppHandoverSchemaName)
	var (
		token              = fs.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat          = fs.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		stateFile          = fs.String("state-file", os.Getenv("FDBASE_HANDOVER_STATE_FILE"), "optional local JSON persistence path when running in --dev-ephemeral mode")
		highValueThreshold = fs.Int64("high-value-threshold-cents", defaultHighValueThresholdCents, "high-value overdue risk threshold in cents")
		maxAssets          = fs.Int("max-assets-per-plan", defaultMaxAssetsPerPlan, "maximum business assets allowed per handover plan")
		maxTodos           = fs.Int("max-playbook-todos", defaultMaxPlaybookTodos, "default cap on next-week top urgent todos in playbook")
	)
	if err := fs.Parse(args); err != nil {
		return handoverBootOptions{}, err
	}
	dbCfg, err := dbFlags.Resolve()
	if err != nil {
		return handoverBootOptions{}, err
	}
	return handoverBootOptions{
		Wire:                    wireFlags.Resolve(),
		Token:                   *token,
		HeartbeatInterval:       *heartbeat,
		StateFile:               *stateFile,
		HighValueThresholdCents: *highValueThreshold,
		MaxAssetsPerPlan:        *maxAssets,
		MaxPlaybookTodos:        *maxTodos,
		DB:                      dbCfg,
	}, nil
}

func main() {
	opts, err := parseHandoverBootOptions(flag.CommandLine, os.Args[1:])
	if err != nil {
		slog.Error("ext-atomic-handover startup refused (fail-closed storage configuration)", "error", err.Error())
		os.Exit(1)
	}

	plug, err := NewPlugin(Config{
		Slug:                    defaultHandoverSlug,
		Version:                 Version,
		Transport:               opts.Wire.Transport,
		Endpoint:                opts.Wire.Endpoint,
		SocketPath:              opts.Wire.SocketPath,
		Token:                   opts.Token,
		DatabaseURL:             opts.DB.DatabaseURL,
		HeartbeatInterval:       opts.HeartbeatInterval,
		StateFile:               opts.StateFile,
		HighValueThresholdCents: opts.HighValueThresholdCents,
		MaxAssetsPerPlan:        opts.MaxAssetsPerPlan,
		MaxPlaybookTodos:        opts.MaxPlaybookTodos,
	})
	if err != nil {
		slog.Error("init ext-atomic-handover plugin failed", "error", scrubSecrets(err.Error(), opts.Token, opts.DB.DatabaseURL))
		os.Exit(1)
	}
	defer plug.Close()

	if plug.StorageMode() == StorageModePG17 {
		slog.Info("ext-atomic-handover connected to isolated PostgreSQL 17 schema", "schema", AppHandoverSchemaName, "max_conns", opts.DB.MaxConns)
	} else {
		slog.Warn("running ext-atomic-handover in explicit --dev-ephemeral local mode", "storage_mode", plug.StorageMode())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-atomic-handover plugin exited with error", "error", scrubSecrets(err.Error(), opts.Token, opts.DB.DatabaseURL))
		os.Exit(1)
	}
}
