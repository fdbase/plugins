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
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

func main() {
	var (
		transport = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint  = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath  = flag.String("socket", "", "host Unix Domain Socket path")
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		baseURL           = flag.String("base-url", defaultFeishuDriveBaseURL, "Feishu/Lark OpenAPI base URL")
		fdbaseInternalURL = flag.String("fdbase-internal-url", os.Getenv("FDBASE_INTERNAL_URL"), "Pinned FDBase internal origin for VFS/CAS uploads")
		vfsUploadURL      = flag.String("vfs-upload-url", os.Getenv("FDBASE_VFS_UPLOAD_URL"), "Optional FDBase host VFS upload URL")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	conn, err := NewConnector(Config{
		Slug:              defaultFeishuDriveSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		BaseURL:           *baseURL,
		FDBaseInternalURL: *fdbaseInternalURL,
		VFSUploadURL:      *vfsUploadURL,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init feishu-drive connector failed", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
	defer conn.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := conn.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("feishu-drive connector exited with error", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
}
