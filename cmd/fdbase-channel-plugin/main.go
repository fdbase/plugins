package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(key)))
	return err == nil && v
}

func loadAdapterConfigs(spec string) (map[string]map[string]any, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	var raw []byte
	if strings.HasPrefix(spec, "{") {
		raw = []byte(spec)
	} else {
		var err error
		raw, err = os.ReadFile(spec)
		if err != nil {
			return nil, fmt.Errorf("read config file %q: %w", spec, err)
		}
	}

	// Support both {"slack": {...}, "telegram": {...}} and flat single-adapter config {"bot_token": "..."}.
	var nested map[string]map[string]any
	if err := json.Unmarshal(raw, &nested); err == nil {
		return nested, nil
	}
	var flat map[string]any
	if err := json.Unmarshal(raw, &flat); err != nil {
		return nil, fmt.Errorf("parse plugin config JSON: %w", err)
	}
	out := make(map[string]map[string]any, len(allAdapterKeys))
	for _, k := range allAdapterKeys {
		out[k] = flat
	}
	return out, nil
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("fdbase-channel-plugin", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		serverURL     string
		udsSocket     string
		protocol      string
		token         string
		authMode      string
		adapter       string
		slug          string
		webhookListen         string
		webhookSecret         string
		allowInsecureWebhooks bool
		configPath            string
		pingInterval          time.Duration
		dryRun                bool
		showVersion           bool
	)

	fs.StringVar(&serverURL, "server-url", envOrDefault("FDBASE_SERVER_URL", "http://127.0.0.1:8080"), "FDBase control plane URL (env: FDBASE_SERVER_URL)")
	fs.StringVar(&udsSocket, "uds-socket", envOrDefault("FDBASE_WIRE_UDS_SOCKET", ""), "Optional Unix Domain Socket path for local ext/wire v2 transport (env: FDBASE_WIRE_UDS_SOCKET)")
	fs.StringVar(&protocol, "protocol", envOrDefault("FDBASE_PLUGIN_PROTOCOL", "auto"), "Wire protocol mode: auto | wire_v2 | legacy (env: FDBASE_PLUGIN_PROTOCOL)")
	fs.StringVar(&token, "token", envOrDefault("FDBASE_PLUGIN_TOKEN", ""), "FDBase plugin auth token (env: FDBASE_PLUGIN_TOKEN)")
	fs.StringVar(&authMode, "auth-mode", envOrDefault("FDBASE_PLUGIN_AUTH_MODE", "both"), "WS auth header mode: both | header | bearer (env: FDBASE_PLUGIN_AUTH_MODE)")
	fs.StringVar(&adapter, "adapter", envOrDefault("FDBASE_PLUGIN_ADAPTER", ""), "Channel adapter: dingtalk | discord | slack | teams | telegram | wechat-clawbot | whatsapp-cloud | all")
	fs.StringVar(&slug, "slug", envOrDefault("FDBASE_PLUGIN_SLUG", ""), "Optional plugin slug override (defaults to channel-<adapter> or channel-all)")
	fs.StringVar(&webhookListen, "webhook-listen", envOrDefault("FDBASE_WEBHOOK_LISTEN", ""), "Optional HTTP listen address for external IM webhooks & /healthz (e.g. 127.0.0.1:8095)")
	fs.StringVar(&webhookSecret, "webhook-secret", envOrDefault("FDBASE_WEBHOOK_SECRET", ""), "Optional Mode B HMAC secret for X-FDBase-Signature verification")
	fs.BoolVar(&allowInsecureWebhooks, "allow-insecure-webhooks", envBool("FDBASE_ALLOW_INSECURE_WEBHOOKS"), "Allow unauthenticated webhooks when neither Mode B nor adapter secret is configured (dev only)")
	fs.StringVar(&configPath, "config", envOrDefault("FDBASE_PLUGIN_CONFIG", ""), "Optional path to JSON adapter config file or inline JSON")
	fs.DurationVar(&pingInterval, "ping-interval", defaultPingInterval, "Reverse WS channel.ping heartbeat interval")
	fs.BoolVar(&dryRun, "dry-run", envBool("FDBASE_PLUGIN_DRY_RUN"), "Enable dry-run mode without upstream IM HTTP requests")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if showVersion {
		fmt.Fprintf(stdout, "fdbase-channel-plugin %s\n", Version)
		return 0
	}

	adapterConfigs, err := loadAdapterConfigs(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "fdbase-channel-plugin: %v\n", err)
		return 2
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:      serverURL,
		UDSSocket:      udsSocket,
		Protocol:       protocol,
		Token:          token,
		AuthMode:       authMode,
		Adapter:        adapter,
		Slug:           slug,
		WebhookListen:         webhookListen,
		WebhookSecret:         webhookSecret,
		AllowInsecureWebhooks: allowInsecureWebhooks,
		AdapterConfigs:        adapterConfigs,
		DryRun:         dryRun,
		PingInterval:   pingInterval,
		Logger:         logger,
	})
	if err != nil {
		fmt.Fprintf(stderr, "fdbase-channel-plugin: %v\n", err)
		return 2
	}

	if err := rt.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "fdbase-channel-plugin: %v\n", err)
		return 1
	}
	return 0
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if code := runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}
