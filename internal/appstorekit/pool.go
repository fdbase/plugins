package appstorekit

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DefaultMaxConns caps per-sidecar PostgreSQL 17 connections so 13 L2 apps
	// stay <= 39 peak connections (down from 208+), well below PG17 max_connections=100.
	DefaultMaxConns int32 = 3
	// DefaultMinConns keeps idle sidecars at 0 warm DB connections until active traffic arrives.
	DefaultMinConns int32 = 0
	// MaxAllowedConns prevents misconfiguration from exhausting PG17 connection slots.
	MaxAllowedConns int32 = 32

	EnvPluginDatabaseURL = "FDBASE_PLUGIN_DATABASE_URL"
	EnvAppSchemaDSN      = "FDBASE_APP_SCHEMA_DSN"
	EnvLegacyAppDSN      = "FDBASE_APP_DSN"
	EnvDatabaseURL       = "DATABASE_URL"
	EnvMaxConns          = "FDBASE_PLUGIN_DB_MAX_CONNS"
	EnvStorageMode       = "FDBASE_APP_STORAGE_MODE"

	StorageModePG17   = "pg17"
	StorageModeHostDB = "host-db"
	StorageModeMemory = "memory"

	defaultPingTimeout = 10 * time.Second
)

// ErrInvalidStorageMode is returned when --storage-mode or FDBASE_APP_STORAGE_MODE specifies an unknown backend.
var ErrInvalidStorageMode = errors.New("appstorekit: unsupported storage mode (expected pg17, host-db, or memory)")

// ErrDatabaseURLRequired is returned on startup when no PostgreSQL DSN is configured
// and explicit ephemeral mode (--dev-ephemeral / --memory) was not opted into.
var ErrDatabaseURLRequired = errors.New("appstorekit: database URL is required (set --database-url, FDBASE_PLUGIN_DATABASE_URL, FDBASE_APP_SCHEMA_DSN, or DATABASE_URL; pass --dev-ephemeral or --memory for local ephemeral dev mode)")

var validSchemaIdentRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// ValidateSchemaName ensures a PostgreSQL schema identifier is strictly safe for DDL interpolation.
func ValidateSchemaName(schema string) error {
	s := strings.TrimSpace(schema)
	if !validSchemaIdentRE.MatchString(s) {
		return fmt.Errorf("appstorekit: invalid schema name %q", schema)
	}
	if s == "public" || s == "pg_catalog" || s == "information_schema" {
		return fmt.Errorf("appstorekit: forbidden schema name %q", schema)
	}
	return nil
}

// DBConfig captures resolved storage startup parameters.
type DBConfig struct {
	DatabaseURL  string
	DevEphemeral bool
	Mode         string // "pg17", "host-db", or "memory"
	MaxConns     int32
}

// DBFlags binds standardized database flags on a FlagSet.
type DBFlags struct {
	fs           *flag.FlagSet
	databaseURL  string
	storageMode  string
	devEphemeral bool
	memoryAlias  bool
}

// RegisterDBFlags registers -database-url, -storage-mode, -dev-ephemeral, and -memory on fs (defaulting to flag.CommandLine).
func RegisterDBFlags(fs *flag.FlagSet, schemaName string) *DBFlags {
	if fs == nil {
		fs = flag.CommandLine
	}
	f := &DBFlags{fs: fs}
	desc := fmt.Sprintf("isolated PostgreSQL 17 %s database URL (env: %s > %s > %s)",
		schemaName, EnvPluginDatabaseURL, EnvAppSchemaDSN, EnvDatabaseURL)
	fs.StringVar(&f.databaseURL, "database-url", "", desc)
	fs.StringVar(&f.storageMode, "storage-mode", "", fmt.Sprintf("storage backend mode: pg17 | host-db | memory (env: %s)", EnvStorageMode))
	fs.BoolVar(&f.devEphemeral, "dev-ephemeral", false, "explicitly allow volatile in-memory storage when no database URL is configured (development/tests only)")
	fs.BoolVar(&f.memoryAlias, "memory", false, "alias for --dev-ephemeral: allow volatile in-memory storage when no database URL is configured")
	return f
}

// Resolve evaluates CLI flags and environment variables using fail-closed semantics.
func (f *DBFlags) Resolve() (DBConfig, error) {
	return f.resolveWithEnv(os.Getenv)
}

func (f *DBFlags) resolveWithEnv(getenv func(string) string) (DBConfig, error) {
	var (
		flagDSN         string
		flagDSNSet      bool
		flagMode        string
		flagModeSet     bool
		ephemeral       = f.devEphemeral || f.memoryAlias
	)
	if f.fs != nil {
		f.fs.Visit(func(fl *flag.Flag) {
			switch fl.Name {
			case "database-url":
				flagDSN = f.databaseURL
				flagDSNSet = true
			case "storage-mode":
				flagMode = f.storageMode
				flagModeSet = true
			case "dev-ephemeral", "memory":
				if f.devEphemeral || f.memoryAlias {
					ephemeral = true
				}
			}
		})
	}
	if !flagDSNSet {
		flagDSN = f.databaseURL
	}
	if !flagModeSet {
		flagMode = f.storageMode
	}
	return ResolveStorageConfigModeWithEnv(flagDSN, flagMode, ephemeral, getenv)
}

// ResolveDatabaseURL returns the highest-precedence non-empty DSN from:
// --database-url > FDBASE_PLUGIN_DATABASE_URL > FDBASE_APP_SCHEMA_DSN > FDBASE_APP_DSN > DATABASE_URL.
func ResolveDatabaseURL(flagDSN string) string {
	return ResolveDatabaseURLWithEnv(flagDSN, os.Getenv)
}

// ResolveDatabaseURLWithEnv is the deterministic, testable form of ResolveDatabaseURL.
func ResolveDatabaseURLWithEnv(flagDSN string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	candidates := []string{
		flagDSN,
		getenv(EnvPluginDatabaseURL),
		getenv(EnvAppSchemaDSN),
		getenv(EnvLegacyAppDSN),
		getenv(EnvDatabaseURL),
	}
	for _, c := range candidates {
		if s := strings.TrimSpace(c); s != "" {
			return s
		}
	}
	return ""
}

// ResolveMaxConns returns the configured per-plugin pool cap, defaulting to DefaultMaxConns (3).
func ResolveMaxConns() int32 {
	return ResolveMaxConnsWithEnv(os.Getenv)
}

// ResolveMaxConnsWithEnv is the testable form of ResolveMaxConns.
func ResolveMaxConnsWithEnv(getenv func(string) string) int32 {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv(EnvMaxConns))
	if raw == "" {
		return DefaultMaxConns
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return DefaultMaxConns
	}
	if int32(n) > MaxAllowedConns {
		return MaxAllowedConns
	}
	return int32(n)
}

// ResolveStorageConfig enforces fail-closed startup unless a DSN is provided, host-db mode is active, or devEphemeral is true.
func ResolveStorageConfig(flagDSN string, devEphemeral bool) (DBConfig, error) {
	return ResolveStorageConfigModeWithEnv(flagDSN, "", devEphemeral, os.Getenv)
}

// ResolveStorageConfigWithEnv is the testable form of ResolveStorageConfig.
func ResolveStorageConfigWithEnv(flagDSN string, devEphemeral bool, getenv func(string) string) (DBConfig, error) {
	return ResolveStorageConfigModeWithEnv(flagDSN, "", devEphemeral, getenv)
}

// ResolveStorageConfigModeWithEnv resolves explicit --storage-mode / FDBASE_APP_STORAGE_MODE alongside
// direct PG17 DSN and dev-ephemeral memory mode using fail-closed semantics.
func ResolveStorageConfigModeWithEnv(flagDSN, flagMode string, devEphemeral bool, getenv func(string) string) (DBConfig, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	mode := strings.ToLower(strings.TrimSpace(flagMode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(getenv(EnvStorageMode)))
	}
	dsn := ResolveDatabaseURLWithEnv(flagDSN, getenv)
	maxConns := ResolveMaxConnsWithEnv(getenv)

	switch mode {
	case StorageModeHostDB, "host_db":
		// Host AppPlanePool mode over Wire v2 UDS host.db.* requires zero direct PG17 connections or DSN.
		return DBConfig{
			DatabaseURL:  "",
			DevEphemeral: false,
			Mode:         StorageModeHostDB,
			MaxConns:     0,
		}, nil
	case StorageModeMemory:
		return DBConfig{
			DatabaseURL:  "",
			DevEphemeral: true,
			Mode:         StorageModeMemory,
			MaxConns:     0,
		}, nil
	case StorageModePG17:
		if dsn == "" {
			return DBConfig{}, ErrDatabaseURLRequired
		}
		return DBConfig{
			DatabaseURL:  dsn,
			DevEphemeral: false,
			Mode:         StorageModePG17,
			MaxConns:     maxConns,
		}, nil
	case "":
		if dsn != "" {
			return DBConfig{
				DatabaseURL:  dsn,
				DevEphemeral: false,
				Mode:         StorageModePG17,
				MaxConns:     maxConns,
			}, nil
		}
		if devEphemeral {
			return DBConfig{
				DatabaseURL:  "",
				DevEphemeral: true,
				Mode:         StorageModeMemory,
				MaxConns:     0,
			}, nil
		}
		return DBConfig{}, ErrDatabaseURLRequired
	default:
		return DBConfig{}, fmt.Errorf("%w: %q", ErrInvalidStorageMode, mode)
	}
}

// BuildPoolConfig constructs a hardened pgxpool.Config pinned to schemaName with bounded MaxConns.
func BuildPoolConfig(dsn, schemaName string) (*pgxpool.Config, error) {
	return BuildPoolConfigWithEnv(dsn, schemaName, os.Getenv)
}

// BuildPoolConfigWithEnv is the testable form of BuildPoolConfig.
func BuildPoolConfigWithEnv(dsn, schemaName string, getenv func(string) string) (*pgxpool.Config, error) {
	trimmedDSN := strings.TrimSpace(dsn)
	if trimmedDSN == "" {
		return nil, ErrDatabaseURLRequired
	}
	if err := ValidateSchemaName(schemaName); err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(trimmedDSN)
	if err != nil {
		return nil, fmt.Errorf("appstorekit: parse database url: %s", ScrubSecrets(err.Error(), trimmedDSN))
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = strings.TrimSpace(schemaName)
	cfg.MaxConns = ResolveMaxConnsWithEnv(getenv)
	cfg.MinConns = DefaultMinConns
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.HealthCheckPeriod = 1 * time.Minute
	return cfg, nil
}

// OpenPool connects to PostgreSQL 17 using BuildPoolConfig and verifies connectivity with a bounded ping.
func OpenPool(ctx context.Context, dsn, schemaName string) (*pgxpool.Pool, error) {
	cfg, err := BuildPoolConfig(dsn, schemaName)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("appstorekit: open pgxpool for %s: %s", schemaName, ScrubSecrets(err.Error(), dsn))
	}
	pingCtx, cancel := context.WithTimeout(ctx, defaultPingTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("appstorekit: ping pg17 %s: %s", schemaName, ScrubSecrets(err.Error(), dsn))
	}
	return pool, nil
}

// ScrubSecrets redacts any sensitive values (DSNs, tokens, passwords) from log or error messages.
func ScrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		}
	}
	return out
}
