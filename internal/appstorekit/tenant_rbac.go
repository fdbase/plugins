package appstorekit

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrUnauthenticated indicates a missing authenticated actor identity.
	ErrUnauthenticated = errors.New("appstorekit: authentication required")
	// ErrForbidden indicates the principal lacks required role or scope permissions.
	ErrForbidden = errors.New("appstorekit: forbidden")
	// ErrPublicChannelWriteDenied indicates a downgraded public #channel principal attempted a write/admin action.
	ErrPublicChannelWriteDenied = errors.New("appstorekit: public channel principal cannot perform write or admin actions")
	// ErrMissingTenantScope indicates org_id or space_id could not be derived from the request/principal.
	ErrMissingTenantScope = errors.New("appstorekit: missing required tenant scope (org_id and space_id)")
)

const (
	// BuiltinTenantID marks shared read-only system templates/pricing rows readable across tenants via RLS.
	BuiltinTenantID = "__builtin__"
)

// BuiltinTenantScope is the dedicated RLS scope for shared read-only built-in rows (e.g. approval templates, model pricing).
var BuiltinTenantScope = TenantScope{
	OrgID:   BuiltinTenantID,
	SpaceID: BuiltinTenantID,
}

// TenantScope identifies the tenant boundary enforced in Go stores and PG17 RLS session settings.
type TenantScope struct {
	OrgID   string
	SpaceID string
}

// Validate enforces that both OrgID and SpaceID are non-empty.
func (t TenantScope) Validate() error {
	if strings.TrimSpace(t.OrgID) == "" || strings.TrimSpace(t.SpaceID) == "" {
		return ErrMissingTenantScope
	}
	return nil
}

// IsEmpty reports whether either OrgID or SpaceID is missing.
func (t TenantScope) IsEmpty() bool {
	return strings.TrimSpace(t.OrgID) == "" || strings.TrimSpace(t.SpaceID) == ""
}

// Normalized returns a whitespace-trimmed copy of TenantScope.
func (t TenantScope) Normalized() TenantScope {
	return TenantScope{
		OrgID:   strings.TrimSpace(t.OrgID),
		SpaceID: strings.TrimSpace(t.SpaceID),
	}
}

type tenantContextKey struct{}

// WithTenant attaches a TenantScope to ctx.
func WithTenant(ctx context.Context, scope TenantScope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tenantContextKey{}, scope.Normalized())
}

// TenantFromContext retrieves TenantScope from ctx, falling back to extsdk.PrincipalFromContext(ctx).
func TenantFromContext(ctx context.Context) (TenantScope, bool) {
	if ctx == nil {
		return TenantScope{}, false
	}
	if scope, ok := ctx.Value(tenantContextKey{}).(TenantScope); ok && !scope.IsEmpty() {
		return scope.Normalized(), true
	}
	if p, ok := extsdk.PrincipalFromContext(ctx); ok {
		scope := ExtractTenant(p)
		if !scope.IsEmpty() {
			return scope, true
		}
	}
	return TenantScope{}, false
}

// RequireTenantFromContext returns a validated non-empty TenantScope from ctx or ErrMissingTenantScope.
func RequireTenantFromContext(ctx context.Context) (TenantScope, error) {
	scope, ok := TenantFromContext(ctx)
	if !ok {
		return TenantScope{}, ErrMissingTenantScope
	}
	if err := scope.Validate(); err != nil {
		return TenantScope{}, err
	}
	return scope, nil
}

// ExtractTenant extracts (org_id, space_id) strictly from an authenticated extsdk.Principal.
// SpaceID prefers Attrs["space_id"], then SpaceSlug, then a single SpaceRoles key, then Attrs["public_space_id"].
func ExtractTenant(p extsdk.Principal) TenantScope {
	orgID := strings.TrimSpace(p.OrgID)
	if orgID == "" {
		if raw, ok := p.Attr("org_id"); ok {
			if s, ok := raw.(string); ok {
				orgID = strings.TrimSpace(s)
			}
		}
	}

	spaceID := ""
	if raw, ok := p.Attr("space_id"); ok {
		if s, ok := raw.(string); ok {
			spaceID = strings.TrimSpace(s)
		}
	}
	if spaceID == "" {
		spaceID = strings.TrimSpace(p.SpaceSlug)
	}
	if spaceID == "" && len(p.SpaceRoles) == 1 {
		for k := range p.SpaceRoles {
			if s := strings.TrimSpace(k); s != "" {
				spaceID = s
			}
		}
	}
	if spaceID == "" {
		if raw, ok := p.Attr("public_space_id"); ok {
			if s, ok := raw.(string); ok {
				spaceID = strings.TrimSpace(s)
			}
		}
	}
	return TenantScope{
		OrgID:   orgID,
		SpaceID: spaceID,
	}
}

// RequireTenant extracts and strictly validates non-empty (org_id, space_id) from Principal.
func RequireTenant(p extsdk.Principal) (TenantScope, error) {
	scope := ExtractTenant(p)
	if err := scope.Validate(); err != nil {
		return TenantScope{}, err
	}
	return scope, nil
}

// WithPrincipalAndTenant attaches both p and its validated TenantScope onto ctx.
func WithPrincipalAndTenant(ctx context.Context, p extsdk.Principal) (context.Context, TenantScope, error) {
	scope, err := RequireTenant(p)
	if err != nil {
		return ctx, TenantScope{}, err
	}
	ctx = extsdk.WithPrincipal(ctx, p)
	ctx = WithTenant(ctx, scope)
	return ctx, scope, nil
}

// SetLocalTenantConfig sets transaction-local PG17 RLS GUC settings (`fdbase.org_id`, `fdbase.space_id`).
func SetLocalTenantConfig(ctx context.Context, tx pgx.Tx, scope TenantScope) error {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		"SELECT set_config('fdbase.org_id', $1, true), set_config('fdbase.space_id', $2, true)",
		norm.OrgID, norm.SpaceID,
	); err != nil {
		return fmt.Errorf("appstorekit: set local tenant RLS config: %w", err)
	}
	return nil
}

// WithTenantTx runs fn inside a PostgreSQL transaction with transaction-local `fdbase.org_id`
// and `fdbase.space_id` RLS settings applied unconditionally before any query executes.
func WithTenantTx(ctx context.Context, pool *pgxpool.Pool, scope TenantScope, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if pool == nil {
		return errors.New("appstorekit: pgxpool is nil")
	}
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("appstorekit: begin tenant tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := SetLocalTenantConfig(ctx, tx, norm); err != nil {
		return err
	}
	txCtx := WithTenant(ctx, norm)
	if err := fn(txCtx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("appstorekit: commit tenant tx: %w", err)
	}
	return nil
}

// RequireReadAccess allows any authenticated user or least-privilege public #channel principal
// (when read scopes are not explicitly contradicted).
func RequireReadAccess(p extsdk.Principal) error {
	if p.IsPublicChannelPrincipal() {
		return nil
	}
	if strings.TrimSpace(p.UserID) == "" {
		return ErrUnauthenticated
	}
	return nil
}

// RequireWriteAccess enforces authenticated non-public-channel write authorization.
// Rejects public channel principals, unauthenticated callers, viewer-only roles, and empty roles
// unless an explicit write scope is granted.
func RequireWriteAccess(p extsdk.Principal, extraWriteScopes ...string) error {
	if p.IsPublicChannelPrincipal() {
		return ErrPublicChannelWriteDenied
	}
	if strings.TrimSpace(p.UserID) == "" {
		return ErrUnauthenticated
	}
	role := strings.ToLower(strings.TrimSpace(p.Role))
	if role == extsdk.RoleViewer {
		return ErrForbidden
	}
	if role == extsdk.RoleOwner || role == extsdk.RoleAdmin || role == extsdk.RoleFDE || role == extsdk.RoleMember || role == "editor" {
		return nil
	}
	for _, sc := range append([]string{"write", "space:write"}, extraWriteScopes...) {
		if sc != "" && p.HasScope(sc) {
			return nil
		}
	}
	return ErrForbidden
}

// RequireAdminAccess enforces owner/admin (or explicit admin scope) authorization and blocks public channel principals.
func RequireAdminAccess(p extsdk.Principal, extraAdminScopes ...string) error {
	if p.IsPublicChannelPrincipal() {
		return ErrPublicChannelWriteDenied
	}
	if strings.TrimSpace(p.UserID) == "" {
		return ErrUnauthenticated
	}
	if p.HasMinRole(extsdk.RoleAdmin) {
		return nil
	}
	for _, sc := range append([]string{"admin", "space:admin"}, extraAdminScopes...) {
		if sc != "" && p.HasScope(sc) {
			return nil
		}
	}
	return ErrForbidden
}
