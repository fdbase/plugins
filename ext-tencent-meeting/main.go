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

	"github.com/fdbase/plugins/ext-tencent-meeting/security"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.2.0"

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportReverseWS)
	dbFlags := appstorekit.RegisterDBFlags(flag.CommandLine, store.SchemaName)
	var (
		token       = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		storePath   = flag.String("store-path", os.Getenv("WEMEET_STORE_PATH"), "optional atomic JSON fallback path when database-url is empty")
		apiBaseURL  = flag.String("api-base-url", firstNonEmpty(os.Getenv("FDBASE_API_BASE_URL"), defaultAPIBaseURL), "FDBase control plane API base URL for VFS mirror and Meetings Center sinks")
		webhookAddr = flag.String("webhook-addr", os.Getenv("WEMEET_WEBHOOK_ADDR"), "optional standalone HTTP listener address for /webhook/wemeet and /healthz (e.g. 0.0.0.0:8091)")
		heartbeat   = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()
	dbCfg, err := dbFlags.Resolve()
	if err != nil {
		if strings.TrimSpace(*storePath) == "" {
			slog.Error("ext-tencent-meeting startup refused (fail-closed storage configuration)", "error", err.Error())
			os.Exit(1)
		}
		dbCfg = appstorekit.DBConfig{
			Mode:         appstorekit.StorageModeMemory,
			DevEphemeral: true,
		}
	}

	plug, err := NewPlugin(PluginConfig{
		Slug:              defaultPluginSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		Endpoint:          wireCfg.Endpoint,
		SocketPath:        wireCfg.SocketPath,
		Token:             *token,
		DatabaseURL:       dbCfg.DatabaseURL,
		StorePath:         *storePath,
		APIBaseURL:        *apiBaseURL,
		WebhookAddr:       *webhookAddr,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init ext-tencent-meeting plugin failed", "error", security.ScrubSecrets(err.Error(), *token, dbCfg.DatabaseURL))
		os.Exit(1)
	}
	defer plug.Close()

	if plug.StorageMode() == store.StorageModePG17 {
		slog.Info("ext-tencent-meeting connected to isolated PostgreSQL 17 schema", "schema", store.SchemaName, "max_conns", dbCfg.MaxConns)
	} else {
		slog.Warn("running ext-tencent-meeting with explicit local/ephemeral store", "mode", plug.StorageMode())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-tencent-meeting plugin exited with error", "error", security.ScrubSecrets(err.Error(), *token, dbCfg.DatabaseURL))
		os.Exit(1)
	}
}
