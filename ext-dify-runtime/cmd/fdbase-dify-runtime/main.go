// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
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

const archiveHashMarkerFile = ".difypkg.sha256"

type pluginLoadOptions struct {
	DataDir          string
	PluginsDir       string
	UnpackOptions    difypkg.UnpackOptions
	VenvManager      *venv.Manager
	AllowBarePython  bool
	Bridge           *wirebridge.Bridge
	Pool             *runner.Pool
	Proxy            runner.ProxyConfig
	Backcall         runner.BackcallHandler
	Logger           *slog.Logger
}

func main() {
	var (
		transport         = flag.String("transport", envOrDefault("FDBASE_WIRE_TRANSPORT", "reverse_ws"), "wire v2 transport: reverse_ws | unix_socket | streamable_http")
		endpoint          = flag.String("endpoint", envOrDefault("FDBASE_WIRE_ENDPOINT", "ws://127.0.0.1:8080/api/v1/ext/wire/ws"), "FDBase host Reverse WS endpoint")
		hostRPCEndpoint   = flag.String("host-rpc-endpoint", os.Getenv("FDBASE_HOST_RPC_ENDPOINT"), "Optional FDBase host HTTP JSON-RPC endpoint for outbound host.* calls in streamable_http mode")
		sockPath          = flag.String("socket", envOrDefault("FDBASE_WIRE_SOCKET", ""), "FDBase host Unix Domain Socket path")
		httpListen        = flag.String("http-listen", envOrDefault("FDBASE_DIFY_HTTP_LISTEN", "127.0.0.1:8091"), "HTTP listen address for /healthz (and authenticated /rpc in streamable_http mode)")
		token             = flag.String("token", os.Getenv("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		dataDir           = flag.String("data-dir", envOrDefault("FDBASE_DIFY_DATA_DIR", venv.DefaultDataDir), "Writable UID 10002 directory for plugins, venvs, and uv cache")
		wheelhouseDir     = flag.String("wheelhouse-dir", os.Getenv(venv.EnvWheelhouseDir), "Optional offline wheelhouse directory")
		uvBinary          = flag.String("uv-binary", envOrDefault("FDBASE_DIFY_UV_BIN", "uv"), "Path or name of uv executable for per-plugin venv provisioning")
		pythonBinary      = flag.String("python-binary", envOrDefault("FDBASE_DIFY_PYTHON_BIN", "python3.12"), "Base Python interpreter passed to uv venv")
		blockURLDeps      = flag.Bool("block-url-deps", envBoolOrDefault("FDBASE_DIFY_BLOCK_URL_DEPS", true), "Reject direct URL/VCS/local-path dependencies in plugin manifests")
		allowBarePython   = flag.Bool("allow-bare-python", envBoolOrDefault("FDBASE_DIFY_ALLOW_BARE_PYTHON", false), "Allow fallback to bare python3 when isolated .venv is unavailable (dev/testing only)")
		requireSignature  = flag.Bool("require-signature", envBoolOrDefault("FDBASE_DIFY_REQUIRE_SIGNATURE", false), "Require valid RSA-SHA256 signature on all .difypkg archives")
		publicKeysCSV     = flag.String("public-keys", os.Getenv("FDBASE_DIFY_PUBLIC_KEYS"), "Comma-separated PEM file or directory paths containing trusted .difypkg RSA public keys")
		httpProxy         = flag.String("http-proxy", os.Getenv("FDBASE_DIFY_HTTP_PROXY"), "Mandatory netsec HTTP proxy injected into Python plugins")
		httpsProxy        = flag.String("https-proxy", os.Getenv("FDBASE_DIFY_HTTPS_PROXY"), "Mandatory netsec HTTPS proxy injected into Python plugins")
		noProxy           = flag.String("no-proxy", envOrDefault("FDBASE_DIFY_NO_PROXY", ""), "NO_PROXY list for Python plugins (empty by default to prevent loopback netsec bypass)")
		requireProxy      = flag.Bool("require-proxy", envBoolOrDefault("FDBASE_DIFY_REQUIRE_PROXY", false), "Fail closed at startup if netsec HTTP/HTTPS proxy is missing or invalid")
		maxWarm           = flag.Int("max-warm", envIntOrDefault("FDBASE_DIFY_MAX_WARM", runner.DefaultMaxWarmPlugins), "Max warm Python plugin processes in LRU pool")
		idleTTL           = flag.Duration("idle-ttl", envDurOrDefault("FDBASE_DIFY_IDLE_TTL", runner.DefaultIdleTTL), "Idle hibernation TTL for resident Python processes")
		maxConcurrency    = flag.Int("max-concurrency", envIntOrDefault("FDBASE_DIFY_MAX_CONCURRENCY", runner.DefaultMaxConcurrency), "Max concurrent invocations")
		maxConcurrentRPCs = flag.Int("max-concurrent-rpcs", envIntOrDefault("FDBASE_DIFY_MAX_CONCURRENT_RPCS", wirebridge.DefaultMaxConcurrentRPCs), "Max concurrent inbound wire RPC handler goroutines")
		heartbeatInterval = flag.Duration("heartbeat-interval", envDurOrDefault("FDBASE_DIFY_HEARTBEAT_INTERVAL", wirebridge.DefaultHeartbeatInterval), "Interval for periodic plugin.health heartbeats")
	)
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	manifest, err := extdifyruntime.ParseEmbeddedManifest()
	if err != nil {
		logger.Error("failed to parse embedded fdbase-extension.json", "error", err)
		os.Exit(1)
	}

	proxyCfg := runner.ProxyConfig{
		HTTPProxy:    strings.TrimSpace(*httpProxy),
		HTTPSProxy:   strings.TrimSpace(*httpsProxy),
		NoProxy:      strings.TrimSpace(*noProxy),
		RequireProxy: *requireProxy,
	}
	if err := proxyCfg.Validate(); err != nil {
		logger.Error("invalid or missing netsec proxy configuration (fail-closed)", "error", err)
		os.Exit(2)
	}

	pubKeys, err := loadRSAPublicKeys(*publicKeysCSV)
	if err != nil {
		logger.Error("failed to load .difypkg RSA public keys", "error", err)
		os.Exit(2)
	}
	enforceSig := *requireSignature || len(pubKeys) > 0
	if enforceSig && len(pubKeys) == 0 {
		logger.Error("signature verification required (-require-signature) but no RSA public keys configured (-public-keys / FDBASE_DIFY_PUBLIC_KEYS)")
		os.Exit(2)
	}

	venvMgr, err := venv.NewManager(venv.Config{
		UVBinary:      *uvBinary,
		PythonBinary:  *pythonBinary,
		DataDir:       *dataDir,
		WheelhouseDir: strings.TrimSpace(*wheelhouseDir),
		HTTPProxy:     proxyCfg.HTTPProxy,
		HTTPSProxy:    proxyCfg.HTTPSProxy,
		NoProxy:       proxyCfg.NoProxy,
		BlockURLDeps:  *blockURLDeps,
	})
	if err != nil {
		logger.Error("failed to initialize uv venv manager", "error", err)
		os.Exit(1)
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
		Slug:              manifest.Slug,
		Version:           Version,
		Transport:         *transport,
		Endpoint:          *endpoint,
		HostRPCEndpoint:   *hostRPCEndpoint,
		SocketPath:        *sockPath,
		Token:             *token,
		HeartbeatInterval: *heartbeatInterval,
		MaxConcurrentRPCs: *maxConcurrentRPCs,
		Manifest:          manifest,
		Pool:              pool,
		Backcall:          bcBridge,
		Logger:            logger,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	loaded, loadErr := loadInstalledPlugins(ctx, pluginLoadOptions{
		DataDir:    *dataDir,
		PluginsDir: filepath.Join(*dataDir, "plugins"),
		UnpackOptions: difypkg.UnpackOptions{
			RequireSignature: enforceSig,
			PublicKeys:       pubKeys,
		},
		VenvManager:     venvMgr,
		AllowBarePython: *allowBarePython,
		Bridge:          bridge,
		Pool:            pool,
		Proxy:           proxyCfg,
		Backcall:        bcBridge,
		Logger:          logger,
	})
	if loadErr != nil {
		logger.Warn("plugin discovery completed with errors", "error", loadErr)
	}
	logger.Info("ext-dify-runtime initialized",
		"version", Version,
		"transport", *transport,
		"data_dir", *dataDir,
		"offline_wheelhouse", venvMgr.IsOffline(),
		"require_signature", enforceSig,
		"require_proxy", proxyCfg.RequireProxy,
		"loaded_plugins", loaded,
		"exposed_tools", len(bridge.ListTools()),
		"exposed_triggers", len(bridge.ListTriggers()),
	)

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

func loadInstalledPlugins(ctx context.Context, opts pluginLoadOptions) (int, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if err := opts.Proxy.Validate(); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(opts.PluginsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}

	stagingRoot := filepath.Join(opts.PluginsDir, ".staging")

	// Pass 1: Discover and safely unpack .difypkg archives (with optional RSA signature verification).
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".difypkg") {
			continue
		}
		stem := strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
		if stem == "" || strings.HasPrefix(stem, ".") || strings.ContainsAny(stem, `/\`) {
			logger.Warn("skipping .difypkg with unsafe filename", "file", name)
			continue
		}
		pkgPath := filepath.Join(opts.PluginsDir, name)
		targetDir := filepath.Join(opts.PluginsDir, stem)
		if err := unpackDifyPkgIfNeeded(pkgPath, targetDir, stagingRoot, opts.UnpackOptions); err != nil {
			logger.Warn("skipping invalid or untrusted .difypkg archive", "file", name, "error", err)
			continue
		}
	}

	// Pass 2: Parse unpacked directories, provision isolated uv venvs, and register into pool & bridge.
	entries, err = os.ReadDir(opts.PluginsDir)
	if err != nil {
		return 0, err
	}
	loaded := 0
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		dir := filepath.Join(opts.PluginsDir, entry.Name())
		pkg, err := difypkg.ParseDir(dir)
		if err != nil {
			logger.Warn("skipping invalid dify plugin dir", "dir", entry.Name(), "error", err)
			continue
		}

		pyBin, err := resolvePluginPython(ctx, dir, opts.VenvManager, opts.AllowBarePython)
		if err != nil {
			logger.Warn("skipping dify plugin due to venv provisioning failure",
				"dir", entry.Name(),
				"plugin_id", pkg.Manifest.PluginID(),
				"error", err,
			)
			continue
		}

		if err := opts.Pool.RegisterPlugin(runner.PluginRuntimeSpec{
			PluginID:     pkg.Manifest.PluginID(),
			WorkDir:      dir,
			PythonBinary: pyBin,
			Entrypoint:   pkg.Manifest.Meta.Runner.Entrypoint,
			Proxy:        opts.Proxy,
			Backcall:     opts.Backcall,
			Logger:       logger,
		}); err != nil {
			logger.Warn("skipping plugin registration", "plugin_id", pkg.Manifest.PluginID(), "error", err)
			continue
		}
		opts.Bridge.RegisterPackage(pkg)
		loaded++
	}
	return loaded, nil
}

func unpackDifyPkgIfNeeded(pkgPath, targetDir, stagingRoot string, unpackOpts difypkg.UnpackOptions) error {
	archiveDigest, err := fileSHA256Hex(pkgPath)
	if err != nil {
		return fmt.Errorf("hash archive: %w", err)
	}
	markerPath := filepath.Join(targetDir, archiveHashMarkerFile)
	if rawMarker, err := os.ReadFile(markerPath); err == nil {
		if strings.TrimSpace(string(rawMarker)) == archiveDigest {
			if _, parseErr := difypkg.ParseDir(targetDir); parseErr == nil {
				return nil
			}
		}
	}

	if err := os.MkdirAll(stagingRoot, 0o750); err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	stageDir, err := os.MkdirTemp(stagingRoot, "unpack-*")
	if err != nil {
		return fmt.Errorf("create temp stage dir: %w", err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if err := difypkg.UnpackFile(pkgPath, stageDir, unpackOpts); err != nil {
		return err
	}
	if _, err := difypkg.ParseDir(stageDir); err != nil {
		return fmt.Errorf("validate unpacked manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, archiveHashMarkerFile), []byte(archiveDigest+"\n"), 0o640); err != nil {
		return fmt.Errorf("write archive marker: %w", err)
	}

	if err := os.RemoveAll(targetDir); err != nil {
		return fmt.Errorf("replace existing plugin dir: %w", err)
	}
	if err := os.Rename(stageDir, targetDir); err != nil {
		return fmt.Errorf("promote unpacked plugin dir: %w", err)
	}
	cleanupStage = false
	return nil
}

func resolvePluginPython(ctx context.Context, pluginDir string, venvMgr *venv.Manager, allowBarePython bool) (string, error) {
	pyBin := venv.VenvPythonPath(pluginDir)
	if isRegularExecutableOrFile(pyBin) {
		if venvMgr != nil {
			if err := venvMgr.CheckDependencyPolicy(pluginDir); err != nil {
				return "", err
			}
		}
		return pyBin, nil
	}
	if venvMgr != nil {
		provisioned, err := venvMgr.EnsureVenv(ctx, pluginDir)
		if err != nil {
			return "", err
		}
		if isRegularExecutableOrFile(provisioned) {
			return provisioned, nil
		}
		return "", fmt.Errorf("venv provisioned for %q but python binary %q was not created", pluginDir, provisioned)
	}
	if allowBarePython {
		return "python3", nil
	}
	return "", fmt.Errorf("isolated venv python %q not found and bare python fallback is disabled", pyBin)
}

func loadRSAPublicKeys(pathsCSV string) ([]*rsa.PublicKey, error) {
	raw := strings.TrimSpace(pathsCSV)
	if raw == "" {
		return nil, nil
	}
	var keys []*rsa.PublicKey
	for _, entry := range strings.Split(raw, ",") {
		p := strings.TrimSpace(entry)
		if p == "" {
			continue
		}
		st, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("stat public key path %q: %w", p, err)
		}
		if st.IsDir() {
			dirEntries, err := os.ReadDir(p)
			if err != nil {
				return nil, fmt.Errorf("read public key dir %q: %w", p, err)
			}
			for _, de := range dirEntries {
				if de.IsDir() || !strings.HasSuffix(strings.ToLower(de.Name()), ".pem") {
					continue
				}
				pemBytes, err := os.ReadFile(filepath.Join(p, de.Name()))
				if err != nil {
					return nil, fmt.Errorf("read public key %q: %w", de.Name(), err)
				}
				pub, err := difypkg.ParseRSAPublicKeyPEM(pemBytes)
				if err != nil {
					return nil, fmt.Errorf("parse public key %q: %w", de.Name(), err)
				}
				keys = append(keys, pub)
			}
			continue
		}
		pemBytes, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read public key %q: %w", p, err)
		}
		pub, err := difypkg.ParseRSAPublicKeyPEM(pemBytes)
		if err != nil {
			return nil, fmt.Errorf("parse public key %q: %w", p, err)
		}
		keys = append(keys, pub)
	}
	return keys, nil
}

func fileSHA256Hex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func isRegularExecutableOrFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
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

func envBoolOrDefault(key string, def bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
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
