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
var Version = "0.10.0"

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportReverseWS)
	var (
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		fdbaseInternalURL = flag.String("fdbase-internal-url", os.Getenv("FDBASE_INTERNAL_URL"), "Pinned internal FDBase origin for vfs-stream calls")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		maxArchiveBytes  = flag.Int64("max-archive-bytes", defaultMaxArchiveBytes, "max compressed OOXML archive bytes")
		maxUncompressed  = flag.Int64("max-uncompressed-bytes", defaultMaxUncompressedBytes, "max total uncompressed OOXML bytes")
		maxZipEntries    = flag.Int("max-zip-entries", defaultMaxZipEntries, "max ZIP entries per OOXML archive")
		maxCompressRatio = flag.Float64("max-compression-ratio", defaultMaxCompressionRatio, "max uncompressed/compressed ratio per ZIP entry")
		typstBin         = flag.String("typst-bin", os.Getenv("FDBASE_TYPST_BIN"), "optional path to Typst CLI binary (auto-detected via PATH if empty)")
		typstFontDir     = flag.String("typst-font-dir", os.Getenv("FDBASE_TYPST_FONT_DIR"), "optional font directory passed to Typst via --font-path")
		typstTimeout     = flag.Duration("typst-timeout", defaultTypstTimeout, "timeout for Typst PDF compilation")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	limits := DefaultZipLimits()
	limits.MaxArchiveBytes = *maxArchiveBytes
	limits.MaxTotalUncompressedBytes = *maxUncompressed
	limits.MaxEntries = *maxZipEntries
	limits.MaxCompressionRatio = *maxCompressRatio

	plug, err := NewPlugin(Config{
		Slug:              defaultOfficeToolsSlug,
		Version:           Version,
		Transport:         wireCfg.Transport,
		Endpoint:          wireCfg.Endpoint,
		SocketPath:        wireCfg.SocketPath,
		FDBaseInternalURL: *fdbaseInternalURL,
		Token:             *token,
		HeartbeatInterval: *heartbeat,
		ZipLimits:         limits,
		TypstBin:          *typstBin,
		TypstFontDir:      *typstFontDir,
		TypstTimeout:      *typstTimeout,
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
