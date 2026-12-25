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
		transport       = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "unix_socket"), "wire v2 transport: unix_socket | reverse_ws | streamable_http")
		sockPath        = flag.String("socket", os.Getenv("FDBASE_WIRE_SOCKET"), "host Unix Domain Socket path")
		endpoint        = flag.String("endpoint", firstNonEmpty(os.Getenv("FDBASE_WIRE_URL"), os.Getenv("FDBASE_WIRE_ENDPOINT"), "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		token           = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dbURL           = flag.String("database-url", firstNonEmpty(os.Getenv("FDBASE_PLUGIN_DATABASE_URL"), os.Getenv("FDBASE_APP_DSN")), "isolated PostgreSQL 17 app_ambient_capture database URL (local fallback when empty)")
		heartbeat       = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		companyName     = flag.String("company-name", envOrDefault("CAPTURE_COMPANY_NAME", defaultCompanyNameEN), "default English company letterhead")
		companyNameZH   = flag.String("company-name-zh", envOrDefault("CAPTURE_COMPANY_NAME_ZH", defaultCompanyNameZH), "default Chinese company letterhead")
		defaultCurrency = flag.String("default-currency", envOrDefault("CAPTURE_DEFAULT_CURRENCY", defaultFallbackCurrency), "fallback currency code (CNY, USD, EUR, ...)")
		minMarginPct    = flag.Float64("min-margin-pct", envFloatOrDefault("CAPTURE_MIN_MARGIN_PCT", defaultMinMarginPct), "minimum gross margin alert threshold (%)")
		storePath       = flag.String("store-path", envOrDefault("CAPTURE_STORE_PATH", ""), "optional local JSON file path for atomic persistence when database-url is empty")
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
		DatabaseURL:       *dbURL,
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
		slog.Error("init ext-ambient-capture plugin failed", "error", scrubSecrets(err.Error(), *token, *dbURL))
		os.Exit(1)
	}
	defer plug.Close()

	if plug.StorageMode() == StorageModePG17 {
		slog.Info("ext-ambient-capture connected to isolated PostgreSQL 17 schema", "schema", AppCaptureSchemaName)
	} else {
		slog.Warn("FDBASE_PLUGIN_DATABASE_URL not set; running ext-ambient-capture with local fallback store")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-ambient-capture plugin exited with error", "error", scrubSecrets(err.Error(), *token, *dbURL))
		os.Exit(1)
	}
}
