package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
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
		token         = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		baseURL       = flag.String("base-url", defaultFeishuBaseURL, "Feishu/Lark OpenAPI base URL")
		vfsEndpoint   = flag.String("vfs-endpoint", os.Getenv("FDBASE_VFS_ENDPOINT"), "FDBase host VFS streaming upload endpoint (env: FDBASE_VFS_ENDPOINT)")
		stateDir      = flag.String("state-dir", os.Getenv("FDBASE_STATE_DIR"), "Optional directory for atomic JSON persistence of anti-loop and idempotency caches (env: FDBASE_STATE_DIR)")
		heartbeat     = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		maxMediaBytes = flag.Int64("max-media-bytes", defaultMaxMediaSizeBytes, "per-file attachment download size quota in bytes")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	vfsSink := NewHostVFSMediaSink(HostVFSSinkConfig{
		Endpoint: *vfsEndpoint,
		Token:    *token,
	})

	conn, err := NewConnector(Config{
		Slug:              defaultBitableSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		Endpoint:          wireCfg.Endpoint,
		SocketPath:        wireCfg.SocketPath,
		Token:             *token,
		BaseURL:           *baseURL,
		VFSEndpoint:       *vfsEndpoint,
		StateDir:          *stateDir,
		MediaSink:         vfsSink,
		HeartbeatInterval: *heartbeat,
		MaxMediaSizeBytes: *maxMediaBytes,
	})
	if err != nil {
		slog.Error("init feishu-bitable connector failed", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
	defer conn.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := conn.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("feishu-bitable connector exited with error", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
}
