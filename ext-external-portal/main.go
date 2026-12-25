package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func envIntOrDefault(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func main() {
	var (
		transport        = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "unix_socket"), "wire v2 transport: unix_socket | reverse_ws | streamable_http")
		sockPath         = flag.String("socket", os.Getenv("FDBASE_WIRE_SOCKET"), "host Unix Domain Socket path")
		endpoint         = flag.String("endpoint", firstNonEmpty(os.Getenv("FDBASE_WIRE_URL"), os.Getenv("FDBASE_WIRE_ENDPOINT"), "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		token            = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL            = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_external_portal database URL (memory/file fallback when empty)")
		heartbeat        = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		signingSecret    = flag.String("signing-secret", os.Getenv("PORTAL_SIGNING_SECRET"), "HMAC-SHA256 signing secret (>= 16 bytes; random ephemeral key if omitted)")
		publicBaseURL    = flag.String("public-base-url", envOrDefault("PORTAL_PUBLIC_BASE_URL", defaultPublicBaseURL), "Base URL used to build shareable partner reconciliation links")
		defaultTTL       = flag.Int("default-ttl-hours", envIntOrDefault("PORTAL_DEFAULT_TTL_HOURS", defaultTTLHours), "Default link validity in hours")
		dataDir          = flag.String("data-dir", envOrDefault("PORTAL_DATA_DIR", ""), "Optional local directory for atomic JSON state persistence when database-url is empty")
		extraStripFields = flag.String("extra-strip-fields", envOrDefault("PORTAL_EXTRA_STRIP_FIELDS", ""), "Optional comma-separated extra confidential fields to strip")
		listenAddr       = flag.String("listen", envOrDefault("PORTAL_LISTEN_ADDR", ""), "Optional standalone HTTP listen address for direct guest portal access")
	)
	flag.Parse()

	plug, err := NewPlugin(Config{
		Slug:              defaultPortalSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		DatabaseURL:       *dbURL,
		HeartbeatInterval: *heartbeat,
		SigningSecret:     *signingSecret,
		PublicBaseURL:     *publicBaseURL,
		DefaultTTLHours:   *defaultTTL,
		DataDir:           *dataDir,
		ExtraStripFields:  splitCSV(*extraStripFields),
	})
	if err != nil {
		slog.Error("init ext-external-portal failed", "error", scrubSecrets(err.Error(), *token, *signingSecret, *dbURL))
		os.Exit(1)
	}
	defer plug.Close()

	if plug.StorageMode() == "pg17" {
		slog.Info("ext-external-portal connected to isolated PostgreSQL 17 schema", "schema", AppExternalPortalSchemaName)
	} else {
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-external-portal with fallback store", "mode", plug.StorageMode())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if addr := strings.TrimSpace(*listenAddr); addr != "" {
		srv := &http.Server{
			Addr:              addr,
			Handler:           plug.PortalHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
		go func() {
			slog.Info("ext-external-portal standalone HTTP listening", "addr", addr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("standalone HTTP server error", "error", scrubSecrets(err.Error(), *token, *signingSecret, *dbURL))
			}
		}()
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-external-portal exited with error", "error", scrubSecrets(err.Error(), *token, *signingSecret, *dbURL))
		os.Exit(1)
	}
}
