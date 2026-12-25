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
var Version = DefaultPluginVersion

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	var (
		token     = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL     = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_erp_sync database URL (memory mode when empty)")
		heartbeat = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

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
		DatabaseURL:       *dbURL,
		HeartbeatInterval: *heartbeat,
		DefaultCreds:      defaultCreds,
	})
	if err != nil {
		slog.Error("init ext-erp-sync plugin failed", "error", ScrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
	defer plugin.Close()

	slog.Info("ext-erp-sync started",
		"version", Version,
		"transport", wireCfg.Transport,
		"schema", AppERPSyncSchemaName,
		"storage_mode", plugin.StorageMode(),
	)

	if err := plugin.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-erp-sync exited with error", "error", ScrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
