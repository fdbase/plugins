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
		endpoint          = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/channels/channel-feishu/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath          = flag.String("socket", "", "host Unix Domain Socket path")
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		webhookListen     = flag.String("webhook-listen", os.Getenv("FDBASE_WEBHOOK_LISTEN"), "optional HTTP listen address for Feishu callbacks & /healthz")
		appID             = flag.String("app-id", os.Getenv("FEISHU_APP_ID"), "Feishu/Lark App ID")
		appSecret         = flag.String("app-secret", os.Getenv("FEISHU_APP_SECRET"), "Feishu/Lark App Secret")
		verificationToken = flag.String("verification-token", os.Getenv("FEISHU_VERIFICATION_TOKEN"), "Feishu Event Verification Token")
		encryptKey        = flag.String("encrypt-key", os.Getenv("FEISHU_ENCRYPT_KEY"), "Feishu Callback Encrypt Key")
		apiBaseURL        = flag.String("api-base-url", defaultFeishuOpenAPIBase, "Feishu/Lark OpenAPI base URL")
		defaultReceiveID  = flag.String("default-receive-id", os.Getenv("FEISHU_DEFAULT_RECEIVE_ID"), "fallback Feishu receive_id")
		pwaBaseURL        = flag.String("pwa-base-url", os.Getenv("FDBASE_PWA_BASE_URL"), "FDBase Mobile PWA base URL")
		dryRun            = flag.Bool("dry-run", false, "enable dry-run mode without upstream Feishu API calls")
		heartbeat         = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	p, err := NewPlugin(Config{
		Slug:              defaultFeishuSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		WebhookListen:     *webhookListen,
		AppID:             *appID,
		AppSecret:         *appSecret,
		VerificationToken: *verificationToken,
		EncryptKey:        *encryptKey,
		APIBaseURL:        *apiBaseURL,
		DefaultReceiveID:  *defaultReceiveID,
		PWABaseURL:        *pwaBaseURL,
		DryRun:            *dryRun,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init channel-feishu failed", "error", scrubSecrets(err.Error(), *token, *appSecret, *verificationToken, *encryptKey))
		os.Exit(1)
	}
	defer p.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := p.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("channel-feishu exited with error", "error", scrubSecrets(err.Error(), *token, *appSecret, *verificationToken, *encryptKey))
		os.Exit(1)
	}
}
