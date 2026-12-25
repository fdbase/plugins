package channelkit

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

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/wireenv"
)

// CLISpec configures a standalone single-channel executable entrypoint.
type CLISpec struct {
	Slug         string
	Version      string
	ManifestJSON []byte
	NewAdapter   func() ProviderAdapter
}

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

// LoadSingleAdapterConfig loads a flat JSON object or selects this adapter's nested entry
// from a JSON file or inline JSON string.
func LoadSingleAdapterConfig(spec string, adp ProviderAdapter) (map[string]any, error) {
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

	var nested map[string]map[string]any
	if err := json.Unmarshal(raw, &nested); err == nil {
		out := make(map[string]any)
		for _, key := range []string{adp.AdapterKey(), adp.Driver(), adp.Slug()} {
			for k, v := range nested[key] {
				out[k] = v
			}
		}
		return out, nil
	}
	var flat map[string]any
	if err := json.Unmarshal(raw, &flat); err != nil {
		return nil, fmt.Errorf("parse plugin config JSON: %w", err)
	}
	return flat, nil
}

// RunCLI parses flags/env vars and runs a standalone single-channel ext/wire v2 runtime.
func RunCLI(ctx context.Context, spec CLISpec, args []string, stdout, stderr io.Writer) int {
	name := strings.TrimSpace(spec.Slug)
	if name == "" {
		name = "fdbase-channel"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)

	wireFlags := wireenv.RegisterFlags(fs, wireenv.TransportReverseWS)

	var (
		serverURL             string
		udsSocket             string
		token                 string
		authMode              string
		slug                  string
		webhookListen         string
		webhookSecret         string
		allowInsecureWebhooks bool
		configPath            string
		pingInterval          time.Duration
		dryRun                bool
		showVersion           bool
	)

	fs.StringVar(&serverURL, "server-url", envOrDefault("FDBASE_SERVER_URL", ""), "FDBase control plane URL (alias for --endpoint; env: FDBASE_SERVER_URL)")
	fs.StringVar(&udsSocket, "uds-socket", envOrDefault("FDBASE_WIRE_UDS_SOCKET", ""), "Optional Unix Domain Socket path (alias for --socket; env: FDBASE_WIRE_UDS_SOCKET)")
	fs.StringVar(&token, "token", envOrDefault("FDBASE_PLUGIN_TOKEN", ""), "FDBase plugin auth token (env: FDBASE_PLUGIN_TOKEN)")
	fs.StringVar(&authMode, "auth-mode", envOrDefault("FDBASE_PLUGIN_AUTH_MODE", "both"), "WS auth header mode: both | header | bearer (env: FDBASE_PLUGIN_AUTH_MODE)")
	fs.StringVar(&slug, "slug", envOrDefault("FDBASE_PLUGIN_SLUG", spec.Slug), "Plugin slug (defaults to manifest slug)")
	fs.StringVar(&webhookListen, "webhook-listen", envOrDefault("FDBASE_WEBHOOK_LISTEN", ""), "Optional HTTP listen address for external IM webhooks & /healthz (e.g. 127.0.0.1:8095)")
	fs.StringVar(&webhookSecret, "webhook-secret", envOrDefault("FDBASE_WEBHOOK_SECRET", ""), "Optional Mode B HMAC secret for X-FDBase-Signature verification")
	fs.BoolVar(&allowInsecureWebhooks, "allow-insecure-webhooks", envBool("FDBASE_ALLOW_INSECURE_WEBHOOKS"), "Allow unauthenticated webhooks when neither Mode B nor adapter secret is configured (dev only)")
	fs.StringVar(&configPath, "config", envOrDefault("FDBASE_PLUGIN_CONFIG", ""), "Optional path to JSON adapter config file or inline JSON")
	fs.DurationVar(&pingInterval, "ping-interval", DefaultPingInterval, "ext/wire v2 plugin.health heartbeat interval")
	fs.DurationVar(&pingInterval, "heartbeat", DefaultPingInterval, "alias for --ping-interval")
	fs.BoolVar(&dryRun, "dry-run", envBool("FDBASE_PLUGIN_DRY_RUN"), "Enable dry-run mode without upstream IM HTTP requests")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ver := strings.TrimSpace(spec.Version)
	if ver == "" {
		ver = "0.10.0"
	}
	if showVersion {
		fmt.Fprintf(stdout, "%s %s\n", name, ver)
		return 0
	}

	if spec.NewAdapter == nil {
		fmt.Fprintf(stderr, "%s: adapter factory is nil\n", name)
		return 2
	}
	adp := spec.NewAdapter()

	var manifestV2 *extsdk.ManifestV2
	if len(spec.ManifestJSON) > 0 {
		var err error
		manifestV2, err = extsdk.ParseManifestV2(spec.ManifestJSON)
		if err != nil {
			fmt.Fprintf(stderr, "%s: parse embedded manifest: %v\n", name, err)
			return 2
		}
	}

	adpCfg, err := LoadSingleAdapterConfig(configPath, adp)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}

	wireCfg := wireFlags.Resolve()
	resolvedEndpoint, resolvedSocket := resolveCLIWireTarget(fs, wireCfg, serverURL, udsSocket, os.Getenv)

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	rt, err := NewRuntime(RuntimeConfig{
		Version:               ver,
		Manifest:              manifestV2,
		Adapter:               adp,
		Endpoint:              resolvedEndpoint,
		UDSSocket:             resolvedSocket,
		Token:                 token,
		AuthMode:              authMode,
		Slug:                  slug,
		WebhookListen:         webhookListen,
		WebhookSecret:         webhookSecret,
		AllowInsecureWebhooks: allowInsecureWebhooks,
		AdapterConfig:         adpCfg,
		DryRun:                dryRun,
		PingInterval:          pingInterval,
		Logger:                logger,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}

	if err := rt.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}

// RunMain runs a standalone single-channel executable with signal handling.
func RunMain(spec CLISpec) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if code := RunCLI(ctx, spec, os.Args[1:], os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

// resolveCLIWireTarget derives the final ext/wire v2 endpoint URL and UDS socket path,
// ensuring wireCfg.SocketPath (e.g. FDBASE_WIRE_SOCKET) is only inherited when
// wireCfg.Transport actually resolves to unix_socket.
func resolveCLIWireTarget(
	fs *flag.FlagSet,
	wireCfg wireenv.Config,
	serverURL string,
	udsSocket string,
	getenv func(string) string,
) (resolvedEndpoint, resolvedSocket string) {
	if getenv == nil {
		getenv = os.Getenv
	}
	resolvedSocket = strings.TrimSpace(udsSocket)
	if resolvedSocket == "" && wireCfg.Transport == wireenv.TransportUnixSocket {
		resolvedSocket = strings.TrimSpace(wireCfg.SocketPath)
	}
	resolvedEndpoint = strings.TrimSpace(wireCfg.Endpoint)
	if strings.TrimSpace(serverURL) != "" {
		endpointExplicit := false
		if fs != nil {
			fs.Visit(func(f *flag.Flag) {
				if f.Name == "endpoint" {
					endpointExplicit = true
				}
			})
		}
		if !endpointExplicit && strings.TrimSpace(getenv(wireenv.EnvWireURL)) == "" && strings.TrimSpace(getenv(wireenv.EnvWireEndpoint)) == "" {
			resolvedEndpoint = strings.TrimSpace(serverURL)
		}
	}
	return resolvedEndpoint, resolvedSocket
}
