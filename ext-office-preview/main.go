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

func envBoolOrDefault(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return b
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
		st := plug.PreviewStatus(r.Context())
		w.Header().Set("Content-Type", "application/json")
		if !st.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(st)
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
	var (
		healthProbeURL        = flag.String("healthcheck-url", "", "optional one-shot HTTP GET probe URL for scratch container healthchecks")
		transport             = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "reverse_ws"), "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint              = flag.String("endpoint", envOrDefault("FDBASE_WIRE_ENDPOINT", "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "host Reverse WS or Streamable HTTP endpoint")
		sockPath              = flag.String("socket", envOrDefault("FDBASE_WIRE_SOCKET", ""), "host Unix Domain Socket path")
		token                 = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat             = flag.Duration("heartbeat", envDurationOrDefault("FDBASE_WIRE_HEARTBEAT", defaultHeartbeatInterval), "plugin.health heartbeat interval")
		backend               = flag.String("backend", envOrDefault("OFFICE_PREVIEW_BACKEND", backendAuto), "conversion backend: auto | gotenberg | local_soffice | unoserver")
		gotenbergURL          = flag.String("gotenberg-url", envOrDefault("OFFICE_PREVIEW_GOTENBERG_URL", ""), "Gotenberg v9 HTTP URL (e.g. http://gotenberg:3000)")
		gotenbergUser         = flag.String("gotenberg-user", envOrDefault("OFFICE_PREVIEW_GOTENBERG_USER", ""), "optional Gotenberg Basic Auth username")
		gotenbergPassword     = flag.String("gotenberg-password", os.Getenv("OFFICE_PREVIEW_GOTENBERG_PASSWORD"), "optional Gotenberg Basic Auth password")
		gotenbergToken        = flag.String("gotenberg-token", os.Getenv("OFFICE_PREVIEW_GOTENBERG_TOKEN"), "optional Gotenberg Bearer token")
		sofficeBin            = flag.String("soffice-bin", envOrDefault("OFFICE_PREVIEW_SOFFICE_BIN", ""), "optional explicit soffice/libreoffice binary path")
		unoserverBin          = flag.String("unoserver-bin", envOrDefault("OFFICE_PREVIEW_UNOSERVER_BIN", ""), "optional explicit unoconvert binary path")
		unoserverHost         = flag.String("unoserver-interface", envOrDefault("OFFICE_PREVIEW_UNOSERVER_INTERFACE", "127.0.0.1"), "local unoserver bind address")
		unoserverPort         = flag.Int("unoserver-port", envIntOrDefault("OFFICE_PREVIEW_UNOSERVER_PORT", 2003), "local unoserver TCP port")
		cacheDir              = flag.String("cache-dir", envOrDefault("OFFICE_PREVIEW_CACHE_DIR", "/var/cache/fdbase-office-preview"), "SHA-256 disk cache directory")
		cacheMaxBytes         = flag.Int64("cache-max-bytes", envInt64OrDefault("OFFICE_PREVIEW_CACHE_MAX_BYTES", defaultCacheMaxBytes), "maximum disk cache size in bytes")
		maxConcurrency        = flag.Int("max-concurrency", envIntOrDefault("OFFICE_PREVIEW_MAX_CONCURRENCY", defaultMaxConcurrency), "maximum concurrent conversions")
		convertTimeout        = flag.Duration("convert-timeout", envDurationOrDefault("OFFICE_PREVIEW_CONVERT_TIMEOUT", defaultConvertTimeout), "per-document conversion timeout")
		spreadsheetSinglePage = flag.Bool("spreadsheet-single-page", envBoolOrDefault("OFFICE_PREVIEW_SPREADSHEET_SINGLE_PAGE", true), "enable Gotenberg v9 singlePage=true for spreadsheets")
		allowedVFSBase        = flag.String("allowed-vfs-base", envOrDefault("OFFICE_PREVIEW_ALLOWED_VFS_BASE", ""), "optional allowed origin/prefix for VFS stream and upload URLs")
		healthAddr            = flag.String("health-addr", envOrDefault("OFFICE_PREVIEW_HEALTH_ADDR", ""), "optional local HTTP address serving /healthz (e.g. :18090)")
	)
	flag.Parse()

	if strings.TrimSpace(*healthProbeURL) != "" {
		os.Exit(runHealthcheckProbe(strings.TrimSpace(*healthProbeURL)))
	}

	singlePage := *spreadsheetSinglePage
	plug, err := NewPlugin(Config{
		Slug:                   defaultPluginSlug,
		Version:                Version,
		Transport:              *transport,
		Endpoint:               *endpoint,
		SocketPath:             *sockPath,
		Token:                  *token,
		HeartbeatInterval:      *heartbeat,
		Backend:                *backend,
		GotenbergURL:           *gotenbergURL,
		GotenbergBasicUser:     *gotenbergUser,
		GotenbergBasicPassword: *gotenbergPassword,
		GotenbergAPIToken:      *gotenbergToken,
		SofficeBin:             *sofficeBin,
		UnoserverBin:           *unoserverBin,
		UnoserverInterface:     *unoserverHost,
		UnoserverPort:          *unoserverPort,
		CacheDir:               *cacheDir,
		CacheMaxBytes:          *cacheMaxBytes,
		MaxConcurrency:         *maxConcurrency,
		ConvertTimeout:         *convertTimeout,
		SpreadsheetSinglePage:  &singlePage,
		AllowedVFSBaseURL:      *allowedVFSBase,
	})
	if err != nil {
		slog.Error("init ext-office-preview failed", "error", scrubSecrets(err.Error(), *token, *gotenbergPassword, *gotenbergToken))
		os.Exit(1)
	}
	defer plug.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if strings.TrimSpace(*healthAddr) != "" {
		startHealthServer(ctx, strings.TrimSpace(*healthAddr), plug)
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-office-preview exited with error", "error", scrubSecrets(err.Error(), *token, *gotenbergPassword, *gotenbergToken))
		os.Exit(1)
	}
}
