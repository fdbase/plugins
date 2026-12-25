package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = DefaultPluginVersion

func main() {
	var (
		transport      = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "unix_socket"), "wire v2 transport: unix_socket | reverse_ws | streamable_http")
		socket         = flag.String("socket", os.Getenv("FDBASE_WIRE_SOCKET"), "host Unix Domain Socket path")
		endpoint       = flag.String("endpoint", envOrDefault("FDBASE_WIRE_ENDPOINT", "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		token          = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		collabIdleTimeout = flag.Duration("collab-idle-timeout", DefaultCollabIdleTimeout, "idle timeout after last member leaves before HOT room evicts to COLD")
		standaloneAddr    = flag.String("standalone-addr", "", "optional local HTTP address (e.g. 127.0.0.1:8093) to preview ext-doc outside FDBase")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	plugin, err := NewPlugin(PluginConfig{
		Slug:              DefaultPluginSlug,
		Version:           Version,
		Transport:         *transport,
		SocketPath:        *socket,
		Endpoint:          *endpoint,
		Token:             *token,
		HeartbeatInterval: *heartbeat,
		CollabIdleTimeout: *collabIdleTimeout,
	})
	if err != nil {
		slog.Error("init ext-doc plugin failed", "error", scrubSecret(err.Error(), *token))
		os.Exit(1)
	}
	defer func() { _ = plugin.Close() }()

	if addr := strings.TrimSpace(*standaloneAddr); addr != "" {
		srv := &http.Server{
			Addr:              addr,
			Handler:           plugin.StandaloneHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		}()
		slog.Info("ext-doc standalone preview listening", "addr", addr, "url", "http://"+addr+"/apps/ext-doc/")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("ext-doc standalone server error", "error", err)
			os.Exit(1)
		}
		return
	}

	if err := plugin.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-doc exited with error", "error", scrubSecret(err.Error(), *token))
		os.Exit(1)
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func scrubSecret(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if strings.TrimSpace(s) != "" {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}
