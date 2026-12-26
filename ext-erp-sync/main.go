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
	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = DefaultPluginVersion

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	dbFlags := appstorekit.RegisterDBFlags(flag.CommandLine, AppERPSyncSchemaName)
	var (
		token     = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	dbCfg, err := dbFlags.Resolve()
	if err != nil {
		slog.Error("ext-erp-sync startup refused (fail-closed database check)", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	defaultCreds := map[string]ConnectionCredentials{
		AdapterKingdeeK3Cloud: {
			AppSecret: strings.TrimSpace(os.Getenv("FDBASE_ERP_KINGDEE_APP_SECRET")),
			Password:  strings.TrimSpace(os.Getenv("FDBASE_ERP_DEFAULT_PASSWORD")),
			Token:     strings.TrimSpace(os.Getenv("FDBASE_ERP_DEFAULT_TOKEN")),
		},
		AdapterYonyouYonSuite: {
			AppSecret: strings.TrimSpace(os.Getenv("FDBASE_ERP_YONYOU_APP_SECRET")),
			Token:     strings.TrimSpace(os.Getenv("FDBASE_ERP_DEFAULT_TOKEN")),
		},
		AdapterPostgresReadOnly: {
			DSN: strings.TrimSpace(os.Getenv("FDBASE_ERP_POSTGRES_READONLY_DSN")),
		},
	}

	plugin, err := NewPlugin(Config{
		Slug:              DefaultPluginSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		SocketPath:        wireCfg.SocketPath,
		Endpoint:          wireCfg.Endpoint,
		Token:             *token,
		DatabaseURL:       dbCfg.DatabaseURL,
		DevEphemeral:      dbCfg.DevEphemeral,
		HeartbeatInterval: *heartbeat,
		DefaultCreds:      defaultCreds,
	})
	if err != nil {
		slog.Error("init ext-erp-sync plugin failed", "error", ScrubSecrets(err.Error(), dbCfg.DatabaseURL, *token))
		os.Exit(1)
	}
	defer plugin.Close()

	slog.Info("ext-erp-sync started",
		"version", Version,
		"transport", wireCfg.Transport,
		"schema", AppERPSyncSchemaName,
		"storage_mode", plugin.StorageMode(),
		"max_conns", dbCfg.MaxConns,
	)

	if err := plugin.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-erp-sync exited with error", "error", ScrubSecrets(err.Error(), dbCfg.DatabaseURL, *token))
		os.Exit(1)
	}
}
