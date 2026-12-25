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
		transport        = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint         = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath         = flag.String("socket", "", "host Unix Domain Socket path")
		token            = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dcsEndpoint      = flag.String("dcs-endpoint", os.Getenv("YOZO_DCS_ENDPOINT"), "customer-hosted Yozo DCS base URL")
		apiKey           = flag.String("api-key", os.Getenv("YOZO_DCS_API_KEY"), "Yozo DCS API Key")
		convertType      = flag.String("convert-type", defaultConvertType, "conversion mode: html_hd | pdf | html_standard")
		watermarkText    = flag.String("watermark-text", "", "optional watermark text")
		watermarkEnabled = flag.Bool("watermark", false, "enable watermark overlay")
		heartbeat        = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	adapter, err := NewAdapter(Config{
		Slug:              defaultYozoSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		DCSEndpoint:       *dcsEndpoint,
		APIKey:            *apiKey,
		ConvertType:       *convertType,
		WatermarkText:     *watermarkText,
		WatermarkEnabled:  *watermarkEnabled,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init ext-office-yozo failed", "error", scrubSecrets(err.Error(), *token, *apiKey))
		os.Exit(1)
	}
	defer adapter.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := adapter.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-office-yozo exited with error", "error", scrubSecrets(err.Error(), *token, *apiKey))
		os.Exit(1)
	}
}
