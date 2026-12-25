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
		token          = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		baseURL        = flag.String("base-url", "", "Jira Cloud or Data Center HTTPS base URL")
		deploymentMode = flag.String("deployment-mode", "cloud", "Jira deployment mode: cloud | datacenter")
		authEmail      = flag.String("auth-email", "", "Atlassian account email for Jira Cloud Basic auth")
		heartbeat      = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	conn, err := NewConnector(Config{
		Slug:              defaultJiraSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		Endpoint:          wireCfg.Endpoint,
		SocketPath:        wireCfg.SocketPath,
		Token:             *token,
		BaseURL:           *baseURL,
		DeploymentMode:    *deploymentMode,
		AuthEmail:         *authEmail,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init jira connector failed", "error", scrubSecrets(err.Error(), nil, *token))
		os.Exit(1)
	}
	defer conn.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := conn.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("jira connector exited with error", "error", scrubSecrets(err.Error(), nil, *token))
		os.Exit(1)
	}
}
