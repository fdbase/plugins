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
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		graphURL          = flag.String("graph-url", defaultM365GraphBaseURL, "Microsoft Graph API base URL")
		authURL           = flag.String("auth-url", defaultM365AuthBaseURL, "Microsoft Entra ID OAuth2 base URL")
		fdbaseInternalURL = flag.String("fdbase-internal-url", os.Getenv("FDBASE_INTERNAL_URL"), "Pinned FDBase internal origin for VFS/CAS uploads")
		vfsUploadURL      = flag.String("vfs-upload-url", os.Getenv("FDBASE_VFS_UPLOAD_URL"), "Optional FDBase host VFS upload URL")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	conn, err := NewConnector(Config{
		Slug:              defaultM365Slug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		Endpoint:          wireCfg.Endpoint,
		SocketPath:        wireCfg.SocketPath,
		Token:             *token,
		GraphBaseURL:      *graphURL,
		AuthBaseURL:       *authURL,
		FDBaseInternalURL: *fdbaseInternalURL,
		VFSUploadURL:      *vfsUploadURL,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init m365 connector failed", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
	defer conn.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := conn.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("m365 connector exited with error", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
}
