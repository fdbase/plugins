package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = DefaultPluginVersion

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func envIntOrDefault(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportUnixSocket)
	var (
		token            = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL            = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_ai_exam_bench database URL (memory mode when empty)")
		heartbeat        = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		passThresholdBps = flag.Int("pass-threshold-bps", envIntOrDefault("EXAM_PASS_THRESHOLD_BPS", DefaultPassThresholdBps), "default pass threshold in basis points (8500 = 85.00%)")
		maxPayloadBytes  = flag.Int("max-payload-bytes", envIntOrDefault("EXAM_MAX_PAYLOAD_BYTES", DefaultMaxPayloadBytes), "max request payload size in bytes")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	plug, err := NewPlugin(Config{
		Slug:                    DefaultPluginSlug,
		Version:                 Version,
		Transport:               wireCfg.Transport,
		SocketPath:              wireCfg.SocketPath,
		Endpoint:                wireCfg.Endpoint,
		Token:                   *token,
		DatabaseURL:             *dbURL,
		HeartbeatInterval:       *heartbeat,
		DefaultPassThresholdBps: *passThresholdBps,
		MaxPayloadBytes:         *maxPayloadBytes,
	})
	if err != nil {
		slog.Error("init ext-ai-exam-bench plugin failed", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
	defer plug.Close()

	if plug.StorageMode() == StorageModePG17 {
		slog.Info("ext-ai-exam-bench connected to isolated PostgreSQL 17 schema", "schema", AppExamBenchSchemaName)
	} else {
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-ai-exam-bench with in-memory store")
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-ai-exam-bench exited with error", "error", scrubSecrets(err.Error(), *dbURL, *token))
		os.Exit(1)
	}
}
