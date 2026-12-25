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
		transport      = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint       = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath       = flag.String("socket", "", "host Unix Domain Socket path")
		token          = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		baseURL        = flag.String("base-url", "", "Jira Cloud or Data Center HTTPS base URL")
		deploymentMode = flag.String("deployment-mode", "cloud", "Jira deployment mode: cloud | datacenter")
		authEmail      = flag.String("auth-email", "", "Atlassian account email for Jira Cloud Basic auth")
		heartbeat      = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	conn, err := NewConnector(Config{
		Slug:              defaultJiraSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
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
