package main

import (
	"context"
	"errors"
	"flag"
	"io"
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

type matrixBootConfig struct {
	Wire              wireenv.Config
	DB                appstorekit.DBConfig
	Token             string
	Heartbeat         time.Duration
	MaxWorkers        int
	MaxDocuments      int
	MaxTasks          int
	OutlierZThreshold float64
}

func parseMatrixBootFlags(fs *flag.FlagSet, args []string, getenv func(string) string) (matrixBootConfig, error) {
	if fs == nil {
		fs = flag.NewFlagSet("ext-matrix-extractor", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
	}
	envLookup := getenv
	if envLookup == nil {
		envLookup = os.Getenv
	}

	wireFlags := wireenv.RegisterFlags(fs, wireenv.TransportUnixSocket)
	dbFlags := appstorekit.RegisterDBFlags(fs, AppMatrixSchemaName)
	var (
		token             = fs.String("token", envLookup("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat         = fs.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		maxWorkers        = fs.Int("max-workers", defaultMaxWorkers, "bounded worker pool size for batch document extraction")
		maxDocuments      = fs.Int("max-documents", defaultMaxDocuments, "maximum documents per batch extraction request")
		maxTasks          = fs.Int("max-tasks", defaultMaxTasks, "maximum matrix tasks retained in memory")
		outlierZThreshold = fs.Float64("outlier-z-threshold", defaultOutlierZThreshold, "statistical outlier z-score sensitivity threshold")
	)
	if err := fs.Parse(args); err != nil {
		return matrixBootConfig{}, err
	}

	var (
		dbCfg appstorekit.DBConfig
		err   error
	)
	if getenv == nil {
		dbCfg, err = dbFlags.Resolve()
	} else {
		var flagDSN string
		var ephemeral bool
		fs.Visit(func(fl *flag.Flag) {
			switch fl.Name {
			case "database-url":
				flagDSN = fl.Value.String()
			case "dev-ephemeral", "memory":
				if fl.Value.String() == "true" {
					ephemeral = true
				}
			}
		})
		dbCfg, err = appstorekit.ResolveStorageConfigWithEnv(flagDSN, ephemeral, getenv)
	}
	if err != nil {
		return matrixBootConfig{}, err
	}

	return matrixBootConfig{
		Wire:              wireFlags.Resolve(),
		DB:                dbCfg,
		Token:             *token,
		Heartbeat:         *heartbeat,
		MaxWorkers:        *maxWorkers,
		MaxDocuments:      *maxDocuments,
		MaxTasks:          *maxTasks,
		OutlierZThreshold: *outlierZThreshold,
	}, nil
}

func main() {
	boot, err := parseMatrixBootFlags(flag.CommandLine, os.Args[1:], nil)
	if err != nil {
		slog.Error("ext-matrix-extractor startup refused (fail-closed storage configuration)", "error", scrubSecrets(err.Error()))
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var store MatrixStorage
	if boot.DB.Mode == appstorekit.StorageModePG17 {
		pgStore, err := NewPGStore(ctx, boot.DB.DatabaseURL, time.Now)
		if err != nil {
			slog.Error("init app_matrix_extractor pg17 store failed", "error", scrubSecrets(err.Error(), boot.DB.DatabaseURL, boot.Token))
			os.Exit(1)
		}
		store = pgStore
		slog.Info("ext-matrix-extractor connected to isolated PostgreSQL 17 schema", "schema", AppMatrixSchemaName, "max_conns", boot.DB.MaxConns)
	} else {
		store = NewMatrixStore(boot.MaxTasks, time.Now)
		slog.Warn("running ext-matrix-extractor in explicit --dev-ephemeral in-memory mode; data will not persist across restarts")
	}

	plug, err := NewPlugin(Config{
		Slug:              defaultMatrixSlug,
		Version:           Version,
		Transport:         boot.Wire.Transport,
		Endpoint:          boot.Wire.Endpoint,
		SocketPath:        boot.Wire.SocketPath,
		Token:             boot.Token,
		DatabaseURL:       boot.DB.DatabaseURL,
		HeartbeatInterval: boot.Heartbeat,
		MaxWorkers:        boot.MaxWorkers,
		MaxDocuments:      boot.MaxDocuments,
		MaxTasks:          boot.MaxTasks,
		OutlierZThreshold: boot.OutlierZThreshold,
		Store:             store,
	})
	if err != nil {
		store.Close()
		slog.Error("init ext-matrix-extractor plugin failed", "error", scrubSecrets(err.Error(), boot.DB.DatabaseURL, boot.Token))
		os.Exit(1)
	}
	defer plug.Close()

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-matrix-extractor plugin exited with error", "error", scrubSecrets(err.Error(), boot.DB.DatabaseURL, boot.Token))
		os.Exit(1)
	}
}
