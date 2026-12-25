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
	var (
		token     = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL     = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_approval_flow database URL (memory fallback when empty)")
		heartbeat = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		currency  = flag.String("default-currency", firstNonEmpty(os.Getenv("APPROVAL_DEFAULT_CURRENCY"), DefaultCurrency), "default ISO-4217 currency code")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	plug, err := NewPlugin(Config{
		Slug:              DefaultPluginSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		SocketPath:        wireCfg.SocketPath,
		Endpoint:          wireCfg.Endpoint,
		Token:             *token,
		DatabaseURL:       *dbURL,
		HeartbeatInterval: *heartbeat,
		DefaultCurrency:   *currency,
	})
	if err != nil {
		slog.Error("init ext-approval-flow failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
	defer func() { _ = plug.Close() }()

	if plug.StorageMode() == "pg17" {
		slog.Info("ext-approval-flow connected to isolated PostgreSQL 17 schema", "schema", AppApprovalFlowSchemaName)
	} else {
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-approval-flow with in-memory store")
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-approval-flow exited with error", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
}
