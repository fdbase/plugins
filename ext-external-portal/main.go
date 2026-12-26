package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/fdbase/plugins/internal/wireenv"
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
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

type portalBootConfig struct {
	Wire             wireenv.Config
	DB               appstorekit.DBConfig
	Token            string
	Heartbeat        time.Duration
	SigningSecret    string
	PublicBaseURL    string
	DefaultTTLHours  int
	DataDir          string
	ExtraStripFields []string
	ListenAddr       string
}

func parsePortalBootFlags(fs *flag.FlagSet, args []string, getenv func(string) string) (portalBootConfig, error) {
	if fs == nil {
		fs = flag.NewFlagSet("ext-external-portal", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
	}
	envLookup := getenv
	if envLookup == nil {
		envLookup = os.Getenv
	}
	envStr := func(key, fallback string) string {
		if v := strings.TrimSpace(envLookup(key)); v != "" {
			return v
		}
		return fallback
	}
	envInt := func(key string, fallback int) int {
		raw := strings.TrimSpace(envLookup(key))
		if raw == "" {
			return fallback
		}
		v, err := strconv.Atoi(raw)
		if err != nil {
			return fallback
		}
		return v
	}

	wireFlags := wireenv.RegisterFlags(fs, wireenv.TransportUnixSocket)
	dbFlags := appstorekit.RegisterDBFlags(fs, AppExternalPortalSchemaName)
	var (
		token            = fs.String("token", envLookup("FDBASE_PLUGIN_TOKEN"), "X-FDBase-Plugin-Token bearer secret")
		heartbeat        = fs.Duration("heartbeat", 15*time.Second, "plugin.health heartbeat interval")
		signingSecret    = fs.String("signing-secret", envLookup("PORTAL_SIGNING_SECRET"), "HMAC-SHA256 signing secret (>= 16 bytes; random ephemeral key if omitted)")
		publicBaseURL    = fs.String("public-base-url", envStr("PORTAL_PUBLIC_BASE_URL", defaultPublicBaseURL), "Base URL used to build shareable partner reconciliation links")
		defaultTTL       = fs.Int("default-ttl-hours", envInt("PORTAL_DEFAULT_TTL_HOURS", defaultTTLHours), "Default link validity in hours")
		dataDir          = fs.String("data-dir", envStr("PORTAL_DATA_DIR", ""), "Optional local directory for atomic JSON state persistence in --dev-ephemeral mode")
		extraStripFields = fs.String("extra-strip-fields", envStr("PORTAL_EXTRA_STRIP_FIELDS", ""), "Optional comma-separated extra confidential fields to strip")
		listenAddr       = fs.String("listen", envStr("PORTAL_LISTEN_ADDR", ""), "Optional standalone HTTP listen address for direct guest portal access")
	)
	if err := fs.Parse(args); err != nil {
		return portalBootConfig{}, err
	}

	var (
		dbCfg appstorekit.DBConfig
		err   error
	)
	if getenv == nil {
		dbCfg, err = dbFlags.Resolve()
	} else {
		var flagDSN string
		var ephemeral bool
		fs.Visit(func(fl *flag.Flag) {
			switch fl.Name {
			case "database-url":
				flagDSN = fl.Value.String()
			case "dev-ephemeral", "memory":
				if fl.Value.String() == "true" {
					ephemeral = true
				}
			}
		})
		dbCfg, err = appstorekit.ResolveStorageConfigWithEnv(flagDSN, ephemeral, getenv)
	}
	if err != nil {
		return portalBootConfig{}, err
	}

	return portalBootConfig{
		Wire:             wireFlags.Resolve(),
		DB:               dbCfg,
		Token:            *token,
		Heartbeat:        *heartbeat,
		SigningSecret:    *signingSecret,
		PublicBaseURL:    *publicBaseURL,
		DefaultTTLHours:  *defaultTTL,
		DataDir:          *dataDir,
		ExtraStripFields: splitCSV(*extraStripFields),
		ListenAddr:       *listenAddr,
	}, nil
}

func main() {
	boot, err := parsePortalBootFlags(flag.CommandLine, os.Args[1:], nil)
	if err != nil {
		slog.Error("ext-external-portal startup refused (fail-closed storage configuration)", "error", scrubSecrets(err.Error()))
		os.Exit(1)
	}

	cfg := Config{
		Slug:              defaultPortalSlug,
		Version:           Version,
		Transport:         boot.Wire.Transport,
		Endpoint:          boot.Wire.Endpoint,
		SocketPath:        boot.Wire.SocketPath,
		Token:             boot.Token,
		HeartbeatInterval: boot.Heartbeat,
		SigningSecret:     boot.SigningSecret,
		PublicBaseURL:     boot.PublicBaseURL,
		DefaultTTLHours:   boot.DefaultTTLHours,
		ExtraStripFields:  boot.ExtraStripFields,
	}
	if boot.DB.Mode == appstorekit.StorageModePG17 {
		cfg.DatabaseURL = boot.DB.DatabaseURL
	} else {
		cfg.DataDir = boot.DataDir
	}

	plug, err := NewPlugin(cfg)
	if err != nil {
		slog.Error("init ext-external-portal failed", "error", scrubSecrets(err.Error(), boot.Token, boot.SigningSecret, boot.DB.DatabaseURL))
		os.Exit(1)
	}
	defer plug.Close()

	if plug.StorageMode() == appstorekit.StorageModePG17 {
		slog.Info("ext-external-portal connected to isolated PostgreSQL 17 schema", "schema", AppExternalPortalSchemaName, "max_conns", boot.DB.MaxConns)
	} else {
		slog.Warn("running ext-external-portal in explicit --dev-ephemeral in-memory mode; data will not persist across restarts unless data-dir is set", "mode", plug.StorageMode())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if addr := strings.TrimSpace(boot.ListenAddr); addr != "" {
		srv := &http.Server{
			Addr:              addr,
			Handler:           plug.PortalHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
		go func() {
			slog.Info("ext-external-portal standalone HTTP listening", "addr", addr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("standalone HTTP server error", "error", scrubSecrets(err.Error(), boot.Token, boot.SigningSecret, boot.DB.DatabaseURL))
			}
		}()
	}

	if err := plug.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("ext-external-portal exited with error", "error", scrubSecrets(err.Error(), boot.Token, boot.SigningSecret, boot.DB.DatabaseURL))
		os.Exit(1)
	}
}
