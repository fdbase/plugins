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
		token            = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dcsEndpoint      = flag.String("dcs-endpoint", os.Getenv("YOZO_DCS_ENDPOINT"), "customer-hosted Yozo DCS base URL")
		apiKey           = flag.String("api-key", os.Getenv("YOZO_DCS_API_KEY"), "Yozo DCS API Key")
		convertType      = flag.String("convert-type", defaultConvertType, "conversion mode: html_hd | pdf | html_standard")
		watermarkText    = flag.String("watermark-text", "", "optional watermark text")
		watermarkEnabled = flag.Bool("watermark", false, "enable watermark overlay")
		heartbeat        = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	adapter, err := NewAdapter(Config{
		Slug:              defaultYozoSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		Endpoint:          wireCfg.Endpoint,
		SocketPath:        wireCfg.SocketPath,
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
