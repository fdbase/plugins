package main

import (
	"context"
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

	"github.com/fdbase/plugins/internal/netsecutil"
	"github.com/fdbase/plugins/internal/wireenv"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.12.0"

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

func envDuration(key string, fallback time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

// RunCLI parses CLI flags/env vars and runs the multiplexed channel worker until ctx is canceled.
func RunCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("fdbase-channel-worker", flag.ContinueOnError)
	fs.SetOutput(stderr)

	wireFlags := wireenv.RegisterFlags(fs, wireenv.TransportReverseWS)

	var (
		plugins         string
		token           string
		tokensJSON      string
		shutdownTimeout time.Duration
		dryRun          bool
		showVersion     bool
	)

	fs.StringVar(&plugins, "plugins", envOrDefault("FDBASE_WORKER_PLUGINS", "all"), "Comma-separated channel plugin slugs or 'all' (env: FDBASE_WORKER_PLUGINS)")
	fs.StringVar(&token, "token", envOrDefault("FDBASE_PLUGIN_TOKEN", ""), "Default X-FDBase-Plugin-Token bearer secret (env: FDBASE_PLUGIN_TOKEN)")
	fs.StringVar(&tokensJSON, "tokens-json", envOrDefault("FDBASE_WORKER_TOKENS_JSON", ""), "Optional JSON map of per-slug plugin tokens (env: FDBASE_WORKER_TOKENS_JSON)")
	fs.DurationVar(&shutdownTimeout, "shutdown-timeout", envDuration("FDBASE_WORKER_SHUTDOWN_TIMEOUT", DefaultShutdownTimeout), "Graceful drain timeout on shutdown (env: FDBASE_WORKER_SHUTDOWN_TIMEOUT)")
	fs.BoolVar(&dryRun, "dry-run", envBool("FDBASE_WORKER_DRY_RUN"), "Enable dry-run mode without upstream IM HTTP calls (env: FDBASE_WORKER_DRY_RUN)")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if showVersion {
		fmt.Fprintf(stdout, "fdbase-channel-worker %s\n", Version)
		return 0
	}

	wireCfg := wireFlags.Resolve()
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	worker, err := NewMultiplexWorker(WorkerConfig{
		Version:         Version,
		Plugins:         plugins,
		Transport:       wireCfg.Transport,
		Endpoint:        wireCfg.Endpoint,
		SocketPath:      wireCfg.SocketPath,
		Token:           token,
		TokensJSON:      tokensJSON,
		ShutdownTimeout: shutdownTimeout,
		DryRun:          dryRun,
		Logger:          logger,
	})
	if err != nil {
		fmt.Fprintf(stderr, "fdbase-channel-worker: %s\n", netsecutil.ScrubSecrets(err.Error(), token, tokensJSON))
		return 2
	}
	defer worker.Close()

	if err := worker.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "fdbase-channel-worker: %s\n", netsecutil.ScrubSecrets(err.Error(), token, tokensJSON))
		return 1
	}
	return 0
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if code := RunCLI(ctx, os.Args[1:], os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}
