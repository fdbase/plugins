package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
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

func envIntOrDefault(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func envInt64OrDefault(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if d, err := time.ParseDuration(raw); err == nil {
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return fallback
}

func runHealthcheckProbe(targetURL string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck invalid url: %v\n", err)
		return 1
	}
	resp, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck request failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck returned HTTP %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

func startHealthServer(ctx context.Context, addr string, plug *Plugin) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		rep := plug.ProbeHealth(r.Context())
		w.Header().Set("Content-Type", "application/json")
		if !rep.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(rep)
	})
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("healthz server stopped", "addr", addr, "error", err)
		}
	}()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	return srv
}

func main() {
	wireFlags := wireenv.RegisterFlags(flag.CommandLine, wireenv.TransportReverseWS)
	var (
		healthProbeURL      = flag.String("healthcheck-url", "", "optional one-shot HTTP GET probe URL for scratch container healthchecks")
		token               = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat           = flag.Duration("heartbeat", envDurationOrDefault("FDBASE_WIRE_HEARTBEAT", defaultHeartbeatInterval), "plugin.health heartbeat interval")
		defaultEngine       = flag.String("default-engine", envOrDefault("REFINERY_PRO_DEFAULT_ENGINE", EngineAuto), "default parsing engine: auto | xberg | docling")
		xbergURL            = flag.String("xberg-url", envOrDefault("REFINERY_PRO_XBERG_URL", ""), "internal HTTP URL for Kreuzberg/Xberg (MIT) sidecar")
		xbergToken          = flag.String("xberg-token", os.Getenv("REFINERY_PRO_XBERG_TOKEN"), "optional Bearer token for Xberg sidecar")
		doclingURL          = flag.String("docling-url", envOrDefault("REFINERY_PRO_DOCLING_URL", ""), "internal HTTP URL for IBM Docling (MIT) sidecar")
		doclingToken        = flag.String("docling-token", os.Getenv("REFINERY_PRO_DOCLING_TOKEN"), "optional Bearer token for Docling sidecar")
		allowedSidecarHosts = flag.String("allowed-sidecar-hosts", envOrDefault("REFINERY_PRO_ALLOWED_SIDECAR_HOSTS", "xberg,docling,localhost,127.0.0.1"), "comma-separated allowlist of internal sidecar hostnames")
		allowedVFSBase      = flag.String("allowed-vfs-base", envOrDefault("REFINERY_PRO_ALLOWED_VFS_BASE", ""), "optional allowed origin/prefix for VFS stream URLs")
		maxFileBytes        = flag.Int64("max-file-bytes", envInt64OrDefault("REFINERY_PRO_MAX_FILE_BYTES", defaultMaxFileBytes), "maximum input document size in bytes")
		maxResponseBytes    = flag.Int64("max-response-bytes", envInt64OrDefault("REFINERY_PRO_MAX_RESPONSE_BYTES", defaultMaxResponseBytes), "maximum sidecar response size in bytes")
		timeout             = flag.Duration("timeout", envDurationOrDefault("REFINERY_PRO_TIMEOUT", defaultRequestTimeout), "per-document sidecar parse timeout")
		maxConcurrency      = flag.Int("max-concurrency", envIntOrDefault("REFINERY_PRO_MAX_CONCURRENCY", defaultMaxConcurrency), "maximum concurrent sidecar parse calls")
		healthAddr          = flag.String("health-addr", envOrDefault("REFINERY_PRO_HEALTH_ADDR", ""), "optional local HTTP address serving /healthz (e.g. :18095)")
	)
	flag.Parse()
	wireCfg := wireFlags.Resolve()

	if strings.TrimSpace(*healthProbeURL) != "" {
		os.Exit(runHealthcheckProbe(strings.TrimSpace(*healthProbeURL)))
	}

	plug, err := NewPlugin(Config{
		Slug:                defaultPluginSlug,
		Version:             Version,
		Transport:           wireCfg.Transport,
		Endpoint:            wireCfg.Endpoint,
		SocketPath:          wireCfg.SocketPath,
		Token:               *token,
		HeartbeatInterval:   *heartbeat,
		DefaultEngine:       *defaultEngine,
		XbergURL:            *xbergURL,
		XbergAPIToken:       *xbergToken,
		DoclingURL:          *doclingURL,
		DoclingAPIToken:     *doclingToken,
		AllowedSidecarHosts: *allowedSidecarHosts,
		AllowedVFSBaseURL:   *allowedVFSBase,
		MaxFileBytes:        *maxFileBytes,
		MaxResponseBytes:    *maxResponseBytes,
		RequestTimeout:      *timeout,
		MaxConcurrency:      *maxConcurrency,
	})
	if err != nil {
		slog.Error("init ext-office-refinery-pro failed", "error", scrubSecrets(err.Error(), *token, *xbergToken, *doclingToken))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if strings.TrimSpace(*healthAddr) != "" {
		startHealthServer(ctx, strings.TrimSpace(*healthAddr), plug)
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-office-refinery-pro exited with error", "error", scrubSecrets(err.Error(), *token, *xbergToken, *doclingToken))
		os.Exit(1)
	}
}
