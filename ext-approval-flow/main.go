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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	dbFlags := appstorekit.RegisterDBFlags(flag.CommandLine, AppApprovalFlowSchemaName)
	var (
		token     = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		currency  = flag.String("default-currency", firstNonEmpty(os.Getenv("APPROVAL_DEFAULT_CURRENCY"), DefaultCurrency), "default ISO-4217 currency code")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	dbCfg, err := dbFlags.Resolve()
	if err != nil {
		slog.Error("ext-approval-flow startup refused (fail-closed database check)", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	plug, err := NewPlugin(Config{
		Slug:              DefaultPluginSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		SocketPath:        wireCfg.SocketPath,
		Endpoint:          wireCfg.Endpoint,
		Token:             *token,
		DatabaseURL:       dbCfg.DatabaseURL,
		DevEphemeral:      dbCfg.DevEphemeral,
		HeartbeatInterval: *heartbeat,
		DefaultCurrency:   *currency,
	})
	if err != nil {
		slog.Error("init ext-approval-flow failed", "error", scrubSecrets(err.Error(), dbCfg.DatabaseURL, *token))
		os.Exit(1)
	}
	defer func() { _ = plug.Close() }()

	if plug.StorageMode() == appstorekit.StorageModePG17 {
		slog.Info("ext-approval-flow connected to isolated PostgreSQL 17 schema", "schema", AppApprovalFlowSchemaName, "max_conns", dbCfg.MaxConns)
	} else {
		slog.Warn("running ext-approval-flow in explicit --dev-ephemeral in-memory mode")
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-approval-flow exited with error", "error", scrubSecrets(err.Error(), dbCfg.DatabaseURL, *token))
		os.Exit(1)
	}
}
