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

	"github.com/fdbase/plugins/ext-mail-archive/migrations"
	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.1.0"

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	dbFlags := appstorekit.RegisterDBFlags(flag.CommandLine, migrations.SchemaName)
	var (
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		casBaseURL        = flag.String("cas-base-url", os.Getenv("FDBASE_CAS_BASE_URL"), "L2-CAS-01 host base URL (e.g. http://127.0.0.1:8080)")
		localCASDir       = flag.String("local-cas-dir", defaultLocalCASDir(), "fallback local CAS directory when cas-base-url is unset")
		wormPolicy        = flag.String("worm-policy", firstNonEmpty(os.Getenv("FDBASE_MAIL_WORM_POLICY"), "adaptive_dkim"), "raw .eml retention policy: adaptive_dkim | full_worm | cas_stripped")
		internalDom       = flag.String("internal-domains", os.Getenv("FDBASE_MAIL_INTERNAL_DOMAINS"), "comma-separated internal corporate domains")
		m365ClientState   = flag.String("m365-webhook-client-state", os.Getenv("FDBASE_MAIL_M365_WEBHOOK_CLIENT_STATE"), "shared secret for Microsoft Graph subscription webhooks (fail-closed when empty)")
		gmailWebhookToken = flag.String("gmail-webhook-token", os.Getenv("FDBASE_MAIL_GMAIL_WEBHOOK_TOKEN"), "shared bearer token for Gmail Pub/Sub push webhooks (fail-closed when empty)")
		offlineImportRoot = flag.String("offline-import-root", os.Getenv("FDBASE_MAIL_OFFLINE_IMPORT_ROOT"), "sandboxed directory root allowed for offline .eml/.mbox/.zip/.tar.gz imports")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()
	dbCfg, err := dbFlags.Resolve()
	if err != nil {
		slog.Error("ext-mail-archive startup refused (fail-closed storage configuration)", "error", err.Error())
		os.Exit(1)
	}

	var internalDomains []string
	for _, d := range strings.Split(*internalDom, ",") {
		if s := strings.TrimSpace(d); s != "" {
			internalDomains = append(internalDomains, s)
		}
	}

	plug, err := NewPlugin(Config{
		Slug:                   defaultMailArchiveSlug,
		Version:                Version,
		Transport:              wireCfg.Transport,
		Endpoint:               wireCfg.Endpoint,
		SocketPath:             wireCfg.SocketPath,
		Token:                  *token,
		DatabaseURL:            dbCfg.DatabaseURL,
		CASBaseURL:             *casBaseURL,
		LocalCASDir:            *localCASDir,
		WORMPolicy:             *wormPolicy,
		InternalDomains:        internalDomains,
		M365WebhookClientState: *m365ClientState,
		GmailWebhookToken:      *gmailWebhookToken,
		OfflineImportRoot:      *offlineImportRoot,
		HeartbeatInterval:      *heartbeat,
	})
	if err != nil {
		slog.Error("init ext-mail-archive plugin failed", "error", scrubSecrets(err.Error(), *token, dbCfg.DatabaseURL, *m365ClientState, *gmailWebhookToken))
		os.Exit(1)
	}
	defer plug.Close()

	slog.Info("ext-mail-archive sidecar initialized",
		"schema", migrations.SchemaName,
		"storage_mode", plug.StorageMode(),
		"max_conns", dbCfg.MaxConns,
		"worm_policy", *wormPolicy,
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-mail-archive plugin exited with error", "error", scrubSecrets(err.Error(), *token, dbCfg.DatabaseURL, *m365ClientState, *gmailWebhookToken))
		os.Exit(1)
	}
}
