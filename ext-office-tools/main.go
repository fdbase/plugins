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
		transport         = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint          = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath          = flag.String("socket", "", "host Unix Domain Socket path")
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		maxArchiveBytes   = flag.Int64("max-archive-bytes", defaultMaxArchiveBytes, "max compressed OOXML archive bytes")
		maxUncompressed   = flag.Int64("max-uncompressed-bytes", defaultMaxUncompressedBytes, "max total uncompressed OOXML bytes")
		maxZipEntries     = flag.Int("max-zip-entries", defaultMaxZipEntries, "max ZIP entries per OOXML archive")
		maxCompressRatio  = flag.Float64("max-compression-ratio", defaultMaxCompressionRatio, "max uncompressed/compressed ratio per ZIP entry")
	)
	flag.Parse()

	limits := DefaultZipLimits()
	limits.MaxArchiveBytes = *maxArchiveBytes
	limits.MaxTotalUncompressedBytes = *maxUncompressed
	limits.MaxEntries = *maxZipEntries
	limits.MaxCompressionRatio = *maxCompressRatio

	plug, err := NewPlugin(Config{
		Slug:              defaultOfficeToolsSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		HeartbeatInterval: *heartbeat,
		ZipLimits:         limits,
	})
	if err != nil {
		slog.Error("init ext-office-tools plugin failed", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-office-tools plugin exited with error", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
}
