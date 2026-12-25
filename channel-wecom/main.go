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
		transport      = flag.String("transport", "reverse_ws", "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint       = flag.String("endpoint", "ws://127.0.0.1:8080/api/v1/ext/channels/channel-wecom/ws", "host Reverse WS or Streamable HTTP endpoint")
		sockPath       = flag.String("socket", "", "host Unix Domain Socket path")
		token          = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		webhookListen  = flag.String("webhook-listen", os.Getenv("FDBASE_WEBHOOK_LISTEN"), "optional HTTP listen address for WeCom callbacks & /healthz")
		corpID         = flag.String("corp-id", os.Getenv("WECOM_CORP_ID"), "WeCom Corp ID")
		agentID        = flag.String("agent-id", os.Getenv("WECOM_AGENT_ID"), "WeCom Application Agent ID")
		secret         = flag.String("secret", os.Getenv("WECOM_SECRET"), "WeCom Application Secret")
		callbackToken  = flag.String("callback-token", os.Getenv("WECOM_CALLBACK_TOKEN"), "WeCom Callback Verification Token")
		encodingAESKey = flag.String("encoding-aes-key", os.Getenv("WECOM_ENCODING_AES_KEY"), "WeCom 43-char EncodingAESKey")
		apiBaseURL     = flag.String("api-base-url", defaultWeComAPIBase, "WeCom API base URL")
		defaultTarget  = flag.String("default-target", os.Getenv("WECOM_DEFAULT_TARGET"), "fallback WeCom target user/party/tag")
		pwaBaseURL     = flag.String("pwa-base-url", os.Getenv("FDBASE_PWA_BASE_URL"), "FDBase Mobile PWA base URL")
		dryRun         = flag.Bool("dry-run", false, "enable dry-run mode without upstream WeCom API calls")
		heartbeat      = flag.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
	)
	flag.Parse()

	p, err := NewPlugin(Config{
		Slug:              defaultWeComSlug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		WebhookListen:     *webhookListen,
		CorpID:            *corpID,
		AgentID:           *agentID,
		Secret:            *secret,
		CallbackToken:     *callbackToken,
		EncodingAESKey:    *encodingAESKey,
		APIBaseURL:        *apiBaseURL,
		DefaultTarget:     *defaultTarget,
		PWABaseURL:        *pwaBaseURL,
		DryRun:            *dryRun,
		HeartbeatInterval: *heartbeat,
	})
	if err != nil {
		slog.Error("init channel-wecom failed", "error", scrubSecrets(err.Error(), *token, *secret, *callbackToken, *encodingAESKey))
		os.Exit(1)
	}
	defer p.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := p.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("channel-wecom exited with error", "error", scrubSecrets(err.Error(), *token, *secret, *callbackToken, *encodingAESKey))
		os.Exit(1)
	}
}
