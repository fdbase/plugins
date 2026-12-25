// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	extdifyruntime "github.com/fdbase/plugins/ext-dify-runtime"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/backcall"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/venv"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/wirebridge"
)

// Version is injected at build time via -ldflags "-X main.Version=...".
var Version = "0.1.0"

func main() {
	var (
		transport      = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "reverse_ws"), "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint       = flag.String("endpoint", envOrDefault("FDBASE_WIRE_ENDPOINT", "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "FDBase host Reverse WS endpoint")
		sockPath       = flag.String("socket", envOrDefault("FDBASE_WIRE_SOCKET", ""), "FDBase host Unix Domain Socket path")
		httpListen     = flag.String("http-listen", envOrDefault("FDBASE_DIFY_HTTP_LISTEN", "127.0.0.1:8091"), "HTTP listen address for /healthz (and authenticated /rpc in streamable_http mode)")
		token          = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dataDir        = flag.String("data-dir", envOrDefault("FDBASE_DIFY_DATA_DIR", venv.DefaultDataDir), "Writable UID 10002 directory for plugins, venvs, and uv cache")
		wheelhouseDir  = flag.String("wheelhouse-dir", os.Getenv(venv.EnvWheelhouseDir), "Optional offline wheelhouse directory")
		httpProxy      = flag.String("http-proxy", os.Getenv("FDBASE_DIFY_HTTP_PROXY"), "Mandatory netsec HTTP proxy injected into Python plugins")
		httpsProxy     = flag.String("https-proxy", os.Getenv("FDBASE_DIFY_HTTPS_PROXY"), "Mandatory netsec HTTPS proxy injected into Python plugins")
		noProxy        = flag.String("no-proxy", envOrDefault("FDBASE_DIFY_NO_PROXY", ""), "NO_PROXY list for Python plugins (empty by default to prevent loopback netsec bypass)")
		maxWarm        = flag.Int("max-warm", envIntOrDefault("FDBASE_DIFY_MAX_WARM", runner.DefaultMaxWarmPlugins), "Max warm Python plugin processes in LRU pool")
		idleTTL        = flag.Duration("idle-ttl", envDurOrDefault("FDBASE_DIFY_IDLE_TTL", runner.DefaultIdleTTL), "Idle hibernation TTL for resident Python processes")
		maxConcurrency = flag.Int("max-concurrency", envIntOrDefault("FDBASE_DIFY_MAX_CONCURRENCY", runner.DefaultMaxConcurrency), "Max concurrent invocations")
	)
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	manifest, err := extdifyruntime.ParseEmbeddedManifest()
	if err != nil {
		logger.Error("failed to parse embedded fdbase-extension.json", "error", err)
		os.Exit(1)
	}

	proxyCfg := runner.ProxyConfig{
		HTTPProxy:  *httpProxy,
		HTTPSProxy: *httpsProxy,
		NoProxy:    *noProxy,
	}

	var bridge *wirebridge.Bridge
	bcBridge := backcall.NewBridge(
		callerFunc(func(ctx context.Context, method string, params any, result any) error {
			if bridge == nil {
				return errors.New("bridge not initialized")
			}
			return bridge.CallHost(ctx, method, params, result)
		}),
		func(pluginID string) *difypkg.PermissionSpec {
			if bridge == nil {
				return nil
			}
			return bridge.PermissionForPlugin(pluginID)
		},
	)

	pool := runner.NewPool(runner.PoolConfig{
		MaxWarmPlugins: *maxWarm,
		IdleTTL:        *idleTTL,
		MaxConcurrency: *maxConcurrency,
		Proxy:          proxyCfg,
		Backcall:       bcBridge,
		Logger:         logger,
	})
	defer func() {
		logger.Info("shutting down dify python process pool")
		_ = pool.Close()
	}()

	bridge = wirebridge.NewBridge(wirebridge.Config{
		Slug:       manifest.Slug,
		Version:    Version,
		Transport:  *transport,
		Endpoint:   *endpoint,
		SocketPath: *sockPath,
		Token:      *token,
		Manifest:   manifest,
		Pool:       pool,
		Backcall:   bcBridge,
		Logger:     logger,
	})

	loaded := loadInstalledPlugins(filepath.Join(*dataDir, "plugins"), bridge, pool, proxyCfg, bcBridge, logger)
	logger.Info("ext-dify-runtime initialized",
		"version", Version,
		"transport", *transport,
		"data_dir", *dataDir,
		"offline_wheelhouse", strings.TrimSpace(*wheelhouseDir) != "",
		"loaded_plugins", loaded,
		"exposed_tools", len(bridge.ListTools()),
		"exposed_triggers", len(bridge.ListTriggers()),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var httpSrv *http.Server
	if strings.TrimSpace(*httpListen) != "" {
		httpSrv = &http.Server{
			Addr:              *httpListen,
			Handler:           bridge.HTTPHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			logger.Info("starting health/rpc HTTP server", "addr", *httpListen)
			if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("http server error", "error", err)
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(shutCtx)
		}()
	}

	switch strings.ToLower(strings.TrimSpace(*transport)) {
	case "reverse_ws":
		runWithReconnect(ctx, logger, func(rctx context.Context) error {
			return bridge.RunReverseWS(rctx, *endpoint, *token)
		})
	case "unix_socket":
		if strings.TrimSpace(*sockPath) == "" {
			logger.Error("unix_socket transport requires -socket / FDBASE_WIRE_SOCKET")
			os.Exit(2)
		}
		runWithReconnect(ctx, logger, func(rctx context.Context) error {
			return bridge.DialUDS(rctx, *sockPath)
		})
	case "streamable_http", "http":
		<-ctx.Done()
	default:
		logger.Error("unsupported wire transport", "transport", *transport)
		os.Exit(2)
	}
}

func runWithReconnect(ctx context.Context, logger *slog.Logger, fn func(context.Context) error) {
	backoff := 500 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		err := fn(ctx)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return
		}
		logger.Warn("wire transport disconnected; reconnecting", "error", err, "backoff", backoff.String())
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff *= 2
		if backoff > 10*time.Second {
			backoff = 10 * time.Second
		}
	}
}

func loadInstalledPlugins(pluginsDir string, bridge *wirebridge.Bridge, pool *runner.Pool, proxy runner.ProxyConfig, bc runner.BackcallHandler, logger *slog.Logger) int {
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return 0
	}
	loaded := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(pluginsDir, entry.Name())
		pkg, err := difypkg.ParseDir(dir)
		if err != nil {
			logger.Warn("skipping invalid dify plugin dir", "dir", entry.Name(), "error", err)
			continue
		}
		pyBin := venv.VenvPythonPath(dir)
		if _, err := os.Stat(pyBin); err != nil {
			pyBin = "python3"
		}
		if err := pool.RegisterPlugin(runner.PluginRuntimeSpec{
			PluginID:     pkg.Manifest.PluginID(),
			WorkDir:      dir,
			PythonBinary: pyBin,
			Entrypoint:   pkg.Manifest.Meta.Runner.Entrypoint,
			Proxy:        proxy,
			Backcall:     bc,
			Logger:       logger,
		}); err != nil {
			logger.Warn("skipping plugin registration", "plugin_id", pkg.Manifest.PluginID(), "error", err)
			continue
		}
		bridge.RegisterPackage(pkg)
		loaded++
	}
	return loaded
}

type callerFunc func(ctx context.Context, method string, params any, result any) error

func (f callerFunc) CallHost(ctx context.Context, method string, params any, result any) error {
	return f(ctx, method, params, result)
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envIntOrDefault(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func envDurOrDefault(key string, def time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}
