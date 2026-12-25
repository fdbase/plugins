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

func envBoolOrDefault(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return v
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

func main() {
	var (
		transport          = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "reverse_ws"), "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint           = flag.String("endpoint", envOrDefault("FDBASE_WIRE_ENDPOINT", "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		sockPath           = flag.String("socket", envOrDefault("FDBASE_WIRE_SOCKET", ""), "host Unix Domain Socket path")
		token              = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat          = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		wopiListenAddr     = flag.String("wopi-listen", envOrDefault("WOPI_LISTEN_ADDR", defaultWOPIListenAddr), "WOPI Host HTTP listen address")
		engineKind         = flag.String("engine-kind", envOrDefault("WOPI_ENGINE_KIND", EngineKindCollabora), "WOPI engine kind: collabora | onlyoffice")
		enginePublicURL    = flag.String("engine-public-url", envOrDefault("WOPI_ENGINE_PUBLIC_URL", ""), "Browser-facing dedicated HTTPS origin for the Office engine")
		engineInternalURL  = flag.String("engine-internal-url", envOrDefault("WOPI_ENGINE_INTERNAL_URL", "http://collabora:9980"), "Internal URL used to fetch /hosting/discovery XML")
		callbackBaseURL    = flag.String("wopi-callback-base-url", envOrDefault("WOPI_CALLBACK_BASE_URL", "http://ext-office-wopi:8092"), "Internal callback URL embedded in WOPISrc")
		fdbaseInternalURL  = flag.String("fdbase-internal-url", envOrDefault("FDBASE_INTERNAL_URL", "http://127.0.0.1:8080"), "Internal FDBase URL for vfs-stream fallback")
		allowEdit          = flag.Bool("allow-edit", envBoolOrDefault("WOPI_ALLOW_EDIT", false), "Enable collaborative editing and write-back (default false)")
		wopiTokenSecret    = flag.String("wopi-token-secret", os.Getenv("WOPI_TOKEN_SECRET"), "HMAC-SHA256 secret (>=16 bytes) for WOPI access_token signing")
		onlyOfficeMinVer   = flag.String("onlyoffice-min-version", envOrDefault("WOPI_ONLYOFFICE_MIN_VERSION", HardOnlyOfficeMinVersion), "Minimum allowed ONLYOFFICE SemVer (hard floor 10.0.0)")
		sessionTTLSeconds  = flag.Int("session-ttl-seconds", envIntOrDefault("WOPI_SESSION_TTL_SECONDS", 1800), "WOPI access_token TTL in seconds")
		verifyEngineAtBoot = flag.Bool("verify-engine-at-boot", envBoolOrDefault("WOPI_VERIFY_ENGINE_AT_BOOT", true), "Verify ONLYOFFICE >= 10.0.0 version redline on startup")
	)
	flag.Parse()

	plug, err := NewPlugin(Config{
		Slug:                 defaultWOPISlug,
		Version:              Version,
		Transport:            *transport,
		Endpoint:             *endpoint,
		SocketPath:           *sockPath,
		Token:                *token,
		HeartbeatInterval:    *heartbeat,
		WOPIListenAddr:       *wopiListenAddr,
		EngineKind:           *engineKind,
		EnginePublicURL:      *enginePublicURL,
		EngineInternalURL:    *engineInternalURL,
		WOPICallbackBaseURL:  *callbackBaseURL,
		FDBaseInternalURL:    *fdbaseInternalURL,
		AllowEdit:            *allowEdit,
		WOPITokenSecret:      *wopiTokenSecret,
		OnlyOfficeMinVersion: *onlyOfficeMinVer,
		SessionTTL:           time.Duration(*sessionTTLSeconds) * time.Second,
	})
	if err != nil {
		slog.Error("init ext-office-wopi failed", "error", scrubSecrets(err.Error(), *token, *wopiTokenSecret))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *verifyEngineAtBoot && strings.EqualFold(*engineKind, EngineKindOnlyOffice) {
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		res, probeErr := plug.CheckEngineVersion(probeCtx)
		cancel()
		if probeErr != nil {
			slog.Error("ONLYOFFICE security version guardrail blocked startup",
				"detected", res.Detected,
				"minimum", res.Minimum,
				"error", scrubSecrets(probeErr.Error(), *token, *wopiTokenSecret),
			)
			os.Exit(1)
		}
		slog.Info("ONLYOFFICE version guardrail passed", "detected", res.Detected, "minimum", res.Minimum)
	}

	httpSrv := &http.Server{
		Addr:              *wopiListenAddr,
		Handler:           plug.WOPIHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		slog.Info("starting WOPI Host HTTP server",
			"addr", *wopiListenAddr,
			"engine_kind", *engineKind,
			"allow_edit", *allowEdit,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	go func() {
		if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
	case runErr := <-errCh:
		slog.Error("ext-office-wopi exited with error", "error", scrubSecrets(runErr.Error(), *token, *wopiTokenSecret))
		stop()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(shutdownCtx)
		cancel()
		os.Exit(1)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}
