package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	var (
		transport = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint  = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath  = flag.String("socket", "", "host Unix Domain Socket path")
		token     = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		baseURL   = flag.String("base-url", "", "Confluence Cloud or Data Center base URL")
		heartbeat = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	conn, err := NewConnector(Config{
		Slug:              defaultConfluenceSlug,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		BaseURL:           *baseURL,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init confluence connector failed", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := conn.Run(ctx); err != nil {
		slog.Error("confluence connector exited with error", "error", err)
		os.Exit(1)
	}
}
