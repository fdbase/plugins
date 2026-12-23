package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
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

func main() {
	var (
		serverURL     string
		udsSocket     string
		protocol      string
		token         string
		authMode      string
		adapter       string
		slug          string
		webhookListen string
		webhookSecret string
		configPath    string
		pingInterval  time.Duration
		dryRun        bool
		showVersion   bool
	)

	flag.StringVar(&serverURL, "server-url", envOrDefault("FDBASE_SERVER_URL", "http://127.0.0.1:8080"), "FDBase control plane URL (env: FDBASE_SERVER_URL)")
	flag.StringVar(&udsSocket, "uds-socket", envOrDefault("FDBASE_WIRE_UDS_SOCKET", ""), "Optional Unix Domain Socket path for local ext/wire v2 transport (env: FDBASE_WIRE_UDS_SOCKET)")
	flag.StringVar(&protocol, "protocol", envOrDefault("FDBASE_PLUGIN_PROTOCOL", "auto"), "Wire protocol mode: auto | wire_v2 | legacy (env: FDBASE_PLUGIN_PROTOCOL)")
	flag.StringVar(&token, "token", envOrDefault("FDBASE_PLUGIN_TOKEN", ""), "FDBase plugin auth token (env: FDBASE_PLUGIN_TOKEN)")
	flag.StringVar(&authMode, "auth-mode", envOrDefault("FDBASE_PLUGIN_AUTH_MODE", "both"), "WS auth header mode: both | header | bearer (env: FDBASE_PLUGIN_AUTH_MODE)")
	flag.StringVar(&adapter, "adapter", envOrDefault("FDBASE_PLUGIN_ADAPTER", ""), "Channel adapter: dingtalk | discord | slack | teams | telegram | wechat-clawbot | whatsapp-cloud | all")
	flag.StringVar(&slug, "slug", envOrDefault("FDBASE_PLUGIN_SLUG", ""), "Optional plugin slug override (defaults to channel-<adapter> or channel-all)")
	flag.StringVar(&webhookListen, "webhook-listen", envOrDefault("FDBASE_WEBHOOK_LISTEN", ""), "Optional HTTP listen address for external IM webhooks & /healthz (e.g. 127.0.0.1:8095)")
	flag.StringVar(&webhookSecret, "webhook-secret", envOrDefault("FDBASE_WEBHOOK_SECRET", ""), "Optional Mode B HMAC secret for X-FDBase-Signature verification")
	flag.StringVar(&configPath, "config", envOrDefault("FDBASE_PLUGIN_CONFIG", ""), "Optional path to JSON adapter config file or inline JSON")
	flag.DurationVar(&pingInterval, "ping-interval", defaultPingInterval, "Reverse WS channel.ping heartbeat interval")
	flag.BoolVar(&dryRun, "dry-run", envBool("FDBASE_PLUGIN_DRY_RUN"), "Enable dry-run mode without upstream IM HTTP requests")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Fprintf(os.Stdout, "fdbase-channel-plugin %s\n", Version)
		return
	}

	adapterConfigs, err := loadAdapterConfigs(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fdbase-channel-plugin: %v\n", err)
		os.Exit(2)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:      serverURL,
		UDSSocket:      udsSocket,
		Protocol:       protocol,
		Token:          token,
		AuthMode:       authMode,
		Adapter:        adapter,
		Slug:           slug,
		WebhookListen:  webhookListen,
		WebhookSecret:  webhookSecret,
		AdapterConfigs: adapterConfigs,
		DryRun:         dryRun,
		PingInterval:   pingInterval,
		Logger:         logger,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "fdbase-channel-plugin: %v\n", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := rt.Run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "fdbase-channel-plugin: %v\n", err)
		os.Exit(1)
	}
}
