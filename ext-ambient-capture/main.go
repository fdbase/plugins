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
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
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

func envFloatOrDefault(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return v
}

func main() {
	var (
		transport       = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "reverse_ws"), "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint        = flag.String("endpoint", envOrDefault("FDBASE_WIRE_ENDPOINT", "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		sockPath        = flag.String("socket", envOrDefault("FDBASE_WIRE_SOCKET", ""), "host Unix Domain Socket path")
		token           = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat       = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		companyName     = flag.String("company-name", envOrDefault("CAPTURE_COMPANY_NAME", defaultCompanyNameEN), "default English company letterhead")
		companyNameZH   = flag.String("company-name-zh", envOrDefault("CAPTURE_COMPANY_NAME_ZH", defaultCompanyNameZH), "default Chinese company letterhead")
		defaultCurrency = flag.String("default-currency", envOrDefault("CAPTURE_DEFAULT_CURRENCY", defaultFallbackCurrency), "fallback currency code (CNY, USD, EUR, ...)")
		minMarginPct    = flag.Float64("min-margin-pct", envFloatOrDefault("CAPTURE_MIN_MARGIN_PCT", defaultMinMarginPct), "minimum gross margin alert threshold (%)")
		storePath       = flag.String("store-path", envOrDefault("CAPTURE_STORE_PATH", ""), "optional local JSON file path for atomic persistence")
		maxInputBytes   = flag.Int("max-input-bytes", envIntOrDefault("CAPTURE_MAX_INPUT_BYTES", defaultMaxInputBytes), "max single input payload size in bytes")
	)
	flag.Parse()

	plug, err := NewPlugin(Config{
		Slug:              defaultCaptureSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		HeartbeatInterval: *heartbeat,
		CompanyName:       *companyName,
		CompanyNameZH:     *companyNameZH,
		DefaultCurrency:   *defaultCurrency,
		MinMarginPct:      *minMarginPct,
		HasMinMarginPct:   true,
		StorePath:         *storePath,
		MaxInputBytes:     *maxInputBytes,
	})
	if err != nil {
		slog.Error("init ext-ambient-capture plugin failed", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-ambient-capture plugin exited with error", "error", scrubSecrets(err.Error(), *token))
		os.Exit(1)
	}
}
