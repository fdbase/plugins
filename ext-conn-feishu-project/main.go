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
		transport  = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint   = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath   = flag.String("socket", "", "host Unix Domain Socket path")
		token      = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		baseURL    = flag.String("base-url", defaultFeishuProjectBaseURL, "Feishu Project OpenAPI base URL")
		pluginID   = flag.String("plugin-id", "", "Feishu Project OpenAPI plugin_id")
		userKey    = flag.String("user-key", "", "Feishu Project operator X-USER-KEY")
		projectKey = flag.String("project-key", "", "Feishu Project space project_key")
		heartbeat  = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	conn, err := NewConnector(Config{
		Slug:              defaultFeishuProjectSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		BaseURL:           *baseURL,
		PluginID:          *pluginID,
		UserKey:           *userKey,
		ProjectKey:        *projectKey,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init feishu-project connector failed", "error", scrubSecrets(err.Error(), nil, *token))
		os.Exit(1)
	}
	defer conn.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := conn.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("feishu-project connector exited with error", "error", scrubSecrets(err.Error(), nil, *token))
		os.Exit(1)
	}
}
