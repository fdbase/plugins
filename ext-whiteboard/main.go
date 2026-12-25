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

	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = DefaultPluginVersion

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	var (
		token          = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat      = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		maxElements    = flag.Int("max-elements", DefaultMaxElements, "maximum elements/nodes per board")
		svgPadding     = flag.Float64("svg-padding", DefaultSVGPadding, "outer padding (px) for exported SVG snapshots")
		standaloneAddr = flag.String("standalone-addr", "", "optional local HTTP preview listen address (e.g. 127.0.0.1:8787); skips ext/wire v2 dial when set")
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
		HeartbeatInterval: *heartbeat,
		MaxElements:       *maxElements,
		SVGPadding:        *svgPadding,
	})
	if err != nil {
		slog.Error("init ext-whiteboard plugin failed", "error", scrubSecret(err.Error(), *token))
		os.Exit(1)
	}
	defer func() { _ = plug.Close() }()

	if addr := strings.TrimSpace(*standaloneAddr); addr != "" {
		srv := &http.Server{
			Addr:              addr,
			Handler:           plug.StandaloneHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
		slog.Info("ext-whiteboard standalone preview listening", "addr", addr, "url", "http://"+addr+"/apps/ext-whiteboard/")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("ext-whiteboard standalone server error", "error", err)
			os.Exit(1)
		}
		return
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-whiteboard exited with error", "error", scrubSecret(err.Error(), *token))
		os.Exit(1)
	}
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
