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

func main() {
	var (
		transport        = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint         = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/channels/channel-email/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath         = flag.String("socket", "", "host Unix Domain Socket path")
		token            = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		preset           = flag.String("preset", os.Getenv("EMAIL_PROVIDER_PRESET"), "provider preset: generic | gmail | microsoft365")
		authMode         = flag.String("auth-mode", os.Getenv("EMAIL_AUTH_MODE"), "auth mode: xoauth2 | password")
		imapHost         = flag.String("imap-host", os.Getenv("EMAIL_IMAP_HOST"), "IMAP server host")
		imapPort         = flag.Int("imap-port", 993, "IMAP server TLS port")
		smtpHost         = flag.String("smtp-host", os.Getenv("EMAIL_SMTP_HOST"), "SMTP server host")
		smtpPort         = flag.Int("smtp-port", 587, "SMTP server port")
		username         = flag.String("username", os.Getenv("EMAIL_USERNAME"), "mailbox username")
		password         = flag.String("password", os.Getenv("EMAIL_PASSWORD"), "mailbox password/app password")
		oauthTenantID    = flag.String("oauth-tenant-id", os.Getenv("EMAIL_OAUTH_TENANT_ID"), "Microsoft 365 tenant ID")
		oauthEndpointURL = flag.String("oauth-endpoint-url", os.Getenv("EMAIL_OAUTH_ENDPOINT_URL"), "custom OAuth2 token endpoint URL")
		oauthClientID    = flag.String("oauth-client-id", os.Getenv("EMAIL_OAUTH_CLIENT_ID"), "OAuth2 client ID")
		oauthSecret      = flag.String("oauth-client-secret", os.Getenv("EMAIL_OAUTH_CLIENT_SECRET"), "OAuth2 client secret")
		oauthRefresh     = flag.String("oauth-refresh-token", os.Getenv("EMAIL_OAUTH_REFRESH_TOKEN"), "OAuth2 refresh token")
		oauthAccess      = flag.String("oauth-access-token", os.Getenv("EMAIL_OAUTH_ACCESS_TOKEN"), "static OAuth2 access token")
		fromAddress      = flag.String("from-address", os.Getenv("EMAIL_FROM_ADDRESS"), "sender email address")
		defaultRecipient = flag.String("default-recipient", os.Getenv("EMAIL_DEFAULT_RECIPIENT"), "default recipient email address")
		pollInterval     = flag.Duration("poll-interval", 30*time.Second, "IMAP polling interval")
		pwaBaseURL          = flag.String("pwa-base-url", os.Getenv("FDBASE_PWA_BASE_URL"), "FDBase Mobile PWA base URL")
		pwaSignSecret       = flag.String("pwa-sign-secret", os.Getenv("FDBASE_PWA_SIGN_SECRET"), "HMAC secret for signing PWA approval links")
		dryRun              = flag.Bool("dry-run", false, "enable dry-run mode without SMTP/IMAP network IO")
		disableIMAPPolling  = flag.Bool("disable-imap-polling", parseEnvBool("EMAIL_DISABLE_IMAP_POLLING"), "disable standalone IMAP polling (delegate inbound approval replies to ext-mail-archive events)")
		hostAPIBaseURL      = flag.String("host-api-base-url", os.Getenv("FDBASE_HOST_API_URL"), "FDBase host API base URL for L1 approval verification and controlled CAS/VFS attachment streaming")
		allowedRcptDomains  = flag.String("allowed-recipient-domains", os.Getenv("EMAIL_ALLOWED_RECIPIENT_DOMAINS"), "optional comma-separated recipient domain allowlist")
		maxOutboundWindow   = flag.Int("max-outbound-per-window", parseEnvInt("EMAIL_MAX_OUTBOUND_PER_WINDOW", defaultMaxOutboundPerWindow), "max governed outbound emails per thread/recipient within rate window")
		outboundRateWindow  = flag.Duration("outbound-rate-window", defaultOutboundRateWindow, "sliding rate-limit window for outbound anti-loop circuit breaker")
		maxAttachmentBytes  = flag.Int64("max-attachment-bytes", defaultMaxAttachmentBytes, "maximum single attachment size in bytes")
		heartbeat           = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	p, err := NewPlugin(Config{
		Slug:              defaultEmailSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		ProviderPreset:    *preset,
		AuthMode:          *authMode,
		IMAPHost:          *imapHost,
		IMAPPort:          *imapPort,
		SMTPHost:          *smtpHost,
		SMTPPort:          *smtpPort,
		Username:          *username,
		Password:          *password,
		OAuthTenantID:     *oauthTenantID,
		OAuthEndpointURL:  *oauthEndpointURL,
		OAuthClientID:     *oauthClientID,
		OAuthClientSecret: *oauthSecret,
		OAuthRefreshToken: *oauthRefresh,
		OAuthAccessToken:  *oauthAccess,
		FromAddress:       *fromAddress,
		DefaultRecipient:  *defaultRecipient,
		PollInterval:      *pollInterval,
		PWABaseURL:              *pwaBaseURL,
		PWASignSecret:           *pwaSignSecret,
		DryRun:                  *dryRun,
		DisableIMAPPolling:      *disableIMAPPolling,
		HostAPIBaseURL:          *hostAPIBaseURL,
		AllowedRecipientDomains: splitCSV(*allowedRcptDomains),
		MaxOutboundPerWindow:    *maxOutboundWindow,
		OutboundRateWindow:      *outboundRateWindow,
		MaxAttachmentBytes:      *maxAttachmentBytes,
		HeartbeatInterval:       *heartbeat,
	})
	if err != nil {
		slog.Error("init channel-email failed", "error", scrubSecrets(err.Error(), *token, *password, *oauthSecret, *oauthRefresh, *oauthAccess, *pwaSignSecret))
		os.Exit(1)
	}
	defer p.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := p.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("channel-email exited with error", "error", scrubSecrets(err.Error(), *token, *password, *oauthSecret, *oauthRefresh, *oauthAccess, *pwaSignSecret))
		os.Exit(1)
	}
}

func parseEnvBool(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return false
	}
	b, _ := strconv.ParseBool(v)
	return b
}

func parseEnvInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}
