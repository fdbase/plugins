package appstorekit

import (
	"context"
	"errors"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/appkit"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

// ErrHostDBNotConfigured is returned when host-db operations are attempted without a wired DBClient.
var ErrHostDBNotConfigured = errors.New("appstorekit: host-db client is not configured")

// HostDBClient wraps extsdk/appkit.DBClient to execute tenant-scoped SQL against the FDBase
// host AppPlanePool over Wire v2 UDS (`host.db.query`, `host.db.exec`, `host.db.tx_batch`).
// Unlike PG17 direct mode, HostDBClient holds zero pgxpool connections and requires zero DATABASE_URL.
type HostDBClient struct {
	schema string
	db     *appkit.DBClient
}

// NewHostDBClient builds a tenant-enforcing HostDBClient backed by extsdk/appkit.DBClient.
func NewHostDBClient(schema string, wire *wireclient.Client, runToken string) (*HostDBClient, error) {
	if err := ValidateSchemaName(schema); err != nil {
		return nil, err
	}
	if wire == nil {
		return nil, ErrHostDBNotConfigured
	}
	return &HostDBClient{
		schema: strings.TrimSpace(schema),
		db:     appkit.NewDBClient(wire, runToken),
	}, nil
}

// StorageMode reports StorageModeHostDB ("host-db").
func (c *HostDBClient) StorageMode() string {
	return StorageModeHostDB
}

// Schema returns the isolated app_<slug> schema name associated with this client.
func (c *HostDBClient) Schema() string {
	if c == nil {
		return ""
	}
	return c.schema
}

// SDKClient returns the underlying extsdk/appkit.DBClient.
func (c *HostDBClient) SDKClient() *appkit.DBClient {
	if c == nil {
		return nil
	}
	return c.db
}

func toAppkitScope(scope TenantScope) (appkit.TenantScope, error) {
	if err := scope.Validate(); err != nil {
		return appkit.TenantScope{}, err
	}
	norm := scope.Normalized()
	return appkit.TenantScope{
		OrgID:   norm.OrgID,
		SpaceID: norm.SpaceID,
	}, nil
}

// Query executes a tenant-scoped read query via Wire v2 `host.db.query`.
func (c *HostDBClient) Query(ctx context.Context, scope TenantScope, sqlText string, args ...any) (*extsdk.WireHostDBQueryResult, error) {
	if c == nil || c.db == nil {
		return nil, ErrHostDBNotConfigured
	}
	akScope, err := toAppkitScope(scope)
	if err != nil {
		return nil, err
	}
	return c.db.Query(ctx, akScope, sqlText, args...)
}

// QueryFromContext extracts the validated TenantScope from ctx and executes `host.db.query`.
func (c *HostDBClient) QueryFromContext(ctx context.Context, sqlText string, args ...any) (*extsdk.WireHostDBQueryResult, error) {
	scope, err := RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return c.Query(ctx, scope, sqlText, args...)
}

// HostDBQueryInto executes a tenant-scoped `host.db.query` and decodes rows into typed slice []T.
func HostDBQueryInto[T any](ctx context.Context, c *HostDBClient, scope TenantScope, sqlText string, args ...any) ([]T, error) {
	if c == nil || c.db == nil {
		return nil, ErrHostDBNotConfigured
	}
	akScope, err := toAppkitScope(scope)
	if err != nil {
		return nil, err
	}
	return appkit.QueryInto[T](ctx, c.db, akScope, sqlText, args...)
}

// Exec executes a tenant-scoped DML statement via Wire v2 `host.db.exec`.
func (c *HostDBClient) Exec(ctx context.Context, scope TenantScope, sqlText string, args ...any) (int64, error) {
	if c == nil || c.db == nil {
		return 0, ErrHostDBNotConfigured
	}
	akScope, err := toAppkitScope(scope)
	if err != nil {
		return 0, err
	}
	return c.db.Exec(ctx, akScope, sqlText, args...)
}

// ExecFromContext extracts the validated TenantScope from ctx and executes `host.db.exec`.
func (c *HostDBClient) ExecFromContext(ctx context.Context, sqlText string, args ...any) (int64, error) {
	scope, err := RequireTenantFromContext(ctx)
	if err != nil {
		return 0, err
	}
	return c.Exec(ctx, scope, sqlText, args...)
}

// TxBatch executes multiple statements atomically inside a single kernel-isolated PG17 transaction
// via Wire v2 `host.db.tx_batch`.
func (c *HostDBClient) TxBatch(ctx context.Context, scope TenantScope, stmts []extsdk.WireHostDBTxStatement) (*extsdk.WireHostDBTxBatchResult, error) {
	if c == nil || c.db == nil {
		return nil, ErrHostDBNotConfigured
	}
	akScope, err := toAppkitScope(scope)
	if err != nil {
		return nil, err
	}
	return c.db.TxBatch(ctx, akScope, stmts)
}

// TxBatchFromContext extracts the validated TenantScope from ctx and executes `host.db.tx_batch`.
func (c *HostDBClient) TxBatchFromContext(ctx context.Context, stmts []extsdk.WireHostDBTxStatement) (*extsdk.WireHostDBTxBatchResult, error) {
	scope, err := RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return c.TxBatch(ctx, scope, stmts)
}
