package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportReverseWS)
	var (
		token           = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		callbackAddr    = flag.String("callback-addr", ":8091", "HTTP listen address for WPS v3 /v3/3rd/* callbacks and /healthz")
		wpsEndpoint     = flag.String("wps-endpoint", os.Getenv("WPS_ENDPOINT"), "customer-hosted WPS WebOffice base URL")
		appID           = flag.String("app-id", os.Getenv("WPS_APP_ID"), "WPS WebOffice App ID")
		appSecret       = flag.String("app-secret", os.Getenv("WPS_APP_SECRET"), "WPS WebOffice App Secret")
		callbackBaseURL = flag.String("callback-base-url", os.Getenv("WPS_CALLBACK_BASE_URL"), "internally reachable callback base URL")
		allowEdit       = flag.Bool("allow-edit", false, "enable writeback editing to FDBase VFS")
		watermark       = flag.Bool("watermark", false, "enable watermark in WPS WebOffice sessions")
		heartbeat       = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	adapter, err := NewAdapter(Config{
		Slug:              defaultWPSSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		Endpoint:          wireCfg.Endpoint,
		SocketPath:        wireCfg.SocketPath,
		Token:             *token,
		WPSEndpoint:       *wpsEndpoint,
		AppID:             *appID,
		AppSecret:         *appSecret,
		CallbackBaseURL:   *callbackBaseURL,
		AllowEdit:         *allowEdit,
		WatermarkEnabled:  *watermark,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init ext-office-wps failed", "error", scrubSecrets(err.Error(), *token, *appSecret))
		os.Exit(1)
	}
	defer adapter.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              *callbackAddr,
		Handler:           adapter.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if lErr := srv.ListenAndServe(); lErr != nil && !errors.Is(lErr, http.ErrServerClosed) {
			errCh <- lErr
		}
		close(errCh)
	}()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	runErr := adapter.Run(ctx)
	if srvErr := <-errCh; srvErr != nil && runErr == nil {
		runErr = srvErr
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		slog.Error("ext-office-wps exited with error", "error", scrubSecrets(runErr.Error(), *token, *appSecret))
		os.Exit(1)
	}
}
