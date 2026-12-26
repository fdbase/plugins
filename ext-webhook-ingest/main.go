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
var Version = "0.10.0"

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBoolOrDefault(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return v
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

func envInt64OrDefault(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return v
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportReverseWS)

	var (
		token               = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret (Vault)")
		heartbeat           = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		webhookEnabled      = flag.Bool("webhook-enabled", envBoolOrDefault("FDBASE_WEBHOOK_ENABLED", true), "enable standalone inbound webhook HTTP listener")
		webhookListen       = flag.String("webhook-listen", envOrDefault("FDBASE_WEBHOOK_LISTEN", defaultWebhookListenAddr), "inbound webhook HTTP listen host:port")
		requireAuth         = flag.Bool("require-auth", envBoolOrDefault("FDBASE_WEBHOOK_REQUIRE_AUTH", true), "require fail-closed HMAC or Bearer authentication on inbound webhooks")
		replayWindowSec     = flag.Int("replay-window-seconds", envIntOrDefault("FDBASE_WEBHOOK_REPLAY_WINDOW_SECONDS", defaultReplayWindowSeconds), "allowed replay timestamp skew in seconds")
		controlPlaneURL     = flag.String("control-plane-url", envOrDefault("FDBASE_CONTROL_PLANE_URL", defaultControlPlaneURL), "authorized FDBase control plane API base URL")
		allowedDomains      = flag.String("allowed-egress-domains", os.Getenv("FDBASE_ALLOWED_EGRESS_DOMAINS"), "comma-separated SSRF egress domain allowlist")
		defaultSpaceID      = flag.String("default-space-id", os.Getenv("FDBASE_DEFAULT_SPACE_ID"), "fallback space_id when omitted by webhook")
		defaultSpaceSlug    = flag.String("default-space-slug", os.Getenv("FDBASE_DEFAULT_SPACE_SLUG"), "fallback space_slug when omitted by webhook")
		maxJSONBytes        = flag.Int64("max-json-bytes", envInt64OrDefault("FDBASE_WEBHOOK_MAX_JSON_BYTES", defaultMaxJSONBytes), "maximum JSON webhook payload size in bytes (hard cap 4 MiB)")
		maxAudioBytes       = flag.Int64("max-audio-bytes", envInt64OrDefault("FDBASE_WEBHOOK_MAX_AUDIO_BYTES", defaultMaxAudioBytes), "maximum audio webhook payload size in bytes (hard cap 256 MiB)")
		dedupCacheSize      = flag.Int("dedup-cache-size", envIntOrDefault("FDBASE_WEBHOOK_DEDUP_CACHE_SIZE", defaultDedupCacheSize), "bounded FIFO idempotency deduplication cache capacity")
		deviceCardsDir      = flag.String("device-cards-dir", os.Getenv("FDBASE_DEVICE_CARDS_DIR"), "optional external directory containing additional Tier 1 JSON device cards")
		trustedCardPubKeys  = flag.String("device-card-trusted-pubkeys", firstNonEmptyStr(os.Getenv("FDBASE_DEVICE_CARD_TRUSTED_PUBKEYS"), os.Getenv("FDBASE_OFFICIAL_DEVICE_CARD_PUBKEYS"), os.Getenv("FDBASE_OFFICIAL_ROOT_PUBKEYS")), "comma-separated hex/base64 Ed25519 public keys trusted for Tier 1 device cards")
	)
	flag.Parse()

	wireCfg := wireFlags.Resolve()
	// Secrets are read strictly from Vault-injected environment variables (never CLI flags for HMAC/Bearer/CP token).
	hmacSecret := strings.TrimSpace(os.Getenv("FDBASE_WEBHOOK_HMAC_SECRET"))
	bearerToken := strings.TrimSpace(os.Getenv("FDBASE_WEBHOOK_BEARER_TOKEN"))
	cpToken := firstNonEmptyStr(os.Getenv("FDBASE_CONTROL_PLANE_TOKEN"), *token)

	plug, err := NewPlugin(Config{
		Slug:                     defaultPluginSlug,
		Version:                  Version,
		Transport:                wireCfg.Transport,
		Endpoint:                 wireCfg.Endpoint,
		SocketPath:               wireCfg.SocketPath,
		Token:                    *token,
		HeartbeatInterval:        *heartbeat,
		WebhookEnabled:           *webhookEnabled,
		WebhookListenAddr:        *webhookListen,
		RequireAuth:              *requireAuth,
		HMACSecret:               hmacSecret,
		BearerToken:              bearerToken,
		ReplayWindowSeconds:      *replayWindowSec,
		ControlPlaneBaseURL:      *controlPlaneURL,
		ControlPlaneAPIToken:     cpToken,
		AllowedEgressDomains:     splitCSV(*allowedDomains),
		DefaultSpaceID:           *defaultSpaceID,
		DefaultSpaceSlug:         *defaultSpaceSlug,
		MaxJSONBytes:             *maxJSONBytes,
		MaxAudioBytes:            *maxAudioBytes,
		DedupCacheSize:           *dedupCacheSize,
		DeviceCardsDir:           *deviceCardsDir,
		DeviceCardTrustedPubKeys: splitCSV(*trustedCardPubKeys),
	})
	if err != nil {
		slog.Error("init ext-webhook-ingest failed", "error", ScrubSecrets(err.Error(), *token, hmacSecret, bearerToken, cpToken))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-webhook-ingest exited with error", "error", ScrubSecrets(err.Error(), *token, hmacSecret, bearerToken, cpToken))
		os.Exit(1)
	}
}
