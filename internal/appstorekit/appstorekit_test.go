package appstorekit

import (
	"context"
	"errors"
	"flag"
	"io"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func mapGetenv(m map[string]string) func(string) string {
	return func(k string) string {
		if m == nil {
			return ""
		}
		return m[k]
	}
}

func TestResolveDatabaseURLPrecedenceAndFailClosed(t *testing.T) {
	// 1. Fail-closed when no DSN and no --dev-ephemeral / --memory flag.
	if _, err := ResolveStorageConfigWithEnv("", false, mapGetenv(nil)); !errors.Is(err, ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired on empty env without dev-ephemeral, got %v", err)
	}

	// 2. Explicit --dev-ephemeral unlocks memory mode.
	cfg, err := ResolveStorageConfigWithEnv("", true, mapGetenv(nil))
	if err != nil {
		t.Fatalf("dev-ephemeral should succeed: %v", err)
	}
	if cfg.Mode != StorageModeMemory || !cfg.DevEphemeral {
		t.Fatalf("unexpected memory cfg: %+v", cfg)
	}

	// 3. DSN precedence: --database-url > FDBASE_PLUGIN_DATABASE_URL > FDBASE_APP_SCHEMA_DSN > FDBASE_APP_DSN > DATABASE_URL.
	envAll := map[string]string{
		EnvPluginDatabaseURL: "postgres://u:p@host:5432/plugin",
		EnvAppSchemaDSN:      "postgres://u:p@host:5432/schema",
		EnvLegacyAppDSN:      "postgres://u:p@host:5432/legacy",
		EnvDatabaseURL:       "postgres://u:p@host:5432/main",
	}
	if got := ResolveDatabaseURLWithEnv("postgres://u:p@host:5432/flag", mapGetenv(envAll)); got != "postgres://u:p@host:5432/flag" {
		t.Fatalf("flag precedence failed: got %q", got)
	}
	if got := ResolveDatabaseURLWithEnv("", mapGetenv(envAll)); got != "postgres://u:p@host:5432/plugin" {
		t.Fatalf("FDBASE_PLUGIN_DATABASE_URL precedence failed: got %q", got)
	}
	delete(envAll, EnvPluginDatabaseURL)
	if got := ResolveDatabaseURLWithEnv("", mapGetenv(envAll)); got != "postgres://u:p@host:5432/schema" {
		t.Fatalf("FDBASE_APP_SCHEMA_DSN precedence failed: got %q", got)
	}
	delete(envAll, EnvAppSchemaDSN)
	if got := ResolveDatabaseURLWithEnv("", mapGetenv(envAll)); got != "postgres://u:p@host:5432/legacy" {
		t.Fatalf("FDBASE_APP_DSN precedence failed: got %q", got)
	}
	delete(envAll, EnvLegacyAppDSN)
	if got := ResolveDatabaseURLWithEnv("", mapGetenv(envAll)); got != "postgres://u:p@host:5432/main" {
		t.Fatalf("DATABASE_URL fallback failed: got %q", got)
	}
}

func TestDBFlagsFailClosedAndMemoryAlias(t *testing.T) {
	// No flags, no env -> fail closed.
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := RegisterDBFlags(fs, "app_demo")
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := f.resolveWithEnv(mapGetenv(nil)); !errors.Is(err, ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired, got %v", err)
	}

	// --memory alias allows ephemeral mode.
	fs2 := flag.NewFlagSet("test2", flag.ContinueOnError)
	fs2.SetOutput(io.Discard)
	f2 := RegisterDBFlags(fs2, "app_demo")
	if err := fs2.Parse([]string{"-memory"}); err != nil {
		t.Fatalf("parse -memory: %v", err)
	}
	cfg, err := f2.resolveWithEnv(mapGetenv(nil))
	if err != nil || cfg.Mode != StorageModeMemory {
		t.Fatalf("expected memory mode via -memory, got cfg=%+v err=%v", cfg, err)
	}

	// --database-url selects pg17 mode.
	fs3 := flag.NewFlagSet("test3", flag.ContinueOnError)
	fs3.SetOutput(io.Discard)
	f3 := RegisterDBFlags(fs3, "app_demo")
	if err := fs3.Parse([]string{"-database-url", "postgres://user:pw@localhost:5432/fdb"}); err != nil {
		t.Fatalf("parse -database-url: %v", err)
	}
	cfg3, err := f3.resolveWithEnv(mapGetenv(nil))
	if err != nil || cfg3.Mode != StorageModePG17 || cfg3.MaxConns != DefaultMaxConns {
		t.Fatalf("expected pg17 mode with maxConns=%d, got cfg=%+v err=%v", DefaultMaxConns, cfg3, err)
	}
}

func TestBuildPoolConfigBoundsAndSchemaValidation(t *testing.T) {
	cfg, err := BuildPoolConfigWithEnv("postgres://user:pass@127.0.0.1:5432/fdb", "app_pm", mapGetenv(nil))
	if err != nil {
		t.Fatalf("BuildPoolConfigWithEnv: %v", err)
	}
	if cfg.MaxConns != 3 || cfg.MinConns != 0 {
		t.Fatalf("expected MaxConns=3 MinConns=0, got MaxConns=%d MinConns=%d", cfg.MaxConns, cfg.MinConns)
	}
	if cfg.ConnConfig.RuntimeParams["search_path"] != "app_pm" {
		t.Fatalf("expected search_path=app_pm, got %q", cfg.ConnConfig.RuntimeParams["search_path"])
	}

	// Env override within bounds.
	cfg2, err := BuildPoolConfigWithEnv("postgres://user:pass@127.0.0.1:5432/fdb", "app_pm", mapGetenv(map[string]string{
		EnvMaxConns: "6",
	}))
	if err != nil || cfg2.MaxConns != 6 {
		t.Fatalf("expected MaxConns=6, got cfg=%v err=%v", cfg2, err)
	}

	// Excessive override clamped to MaxAllowedConns.
	cfg3, err := BuildPoolConfigWithEnv("postgres://user:pass@127.0.0.1:5432/fdb", "app_pm", mapGetenv(map[string]string{
		EnvMaxConns: "999",
	}))
	if err != nil || cfg3.MaxConns != MaxAllowedConns {
		t.Fatalf("expected clamped MaxConns=%d, got %d", MaxAllowedConns, cfg3.MaxConns)
	}

	// Forbidden or invalid schema rejected.
	for _, bad := range []string{"public", "pg_catalog", "app-bad", "123bad", "app; DROP TABLE x"} {
		if _, err := BuildPoolConfigWithEnv("postgres://user:pass@127.0.0.1:5432/fdb", bad, mapGetenv(nil)); err == nil {
			t.Fatalf("expected error for invalid schema %q", bad)
		}
	}
}

func TestTenantExtractionContextAndRBAC(t *testing.T) {
	p := extsdk.Principal{
		UserID:    "u_alice",
		OrgID:     "org_acme",
		SpaceSlug: "sp_finance",
		Role:      extsdk.RoleMember,
	}
	ctx, scope, err := WithPrincipalAndTenant(context.Background(), p)
	if err != nil {
		t.Fatalf("WithPrincipalAndTenant: %v", err)
	}
	if scope.OrgID != "org_acme" || scope.SpaceID != "sp_finance" {
		t.Fatalf("unexpected scope: %+v", scope)
	}
	got, err := RequireTenantFromContext(ctx)
	if err != nil || got != scope {
		t.Fatalf("RequireTenantFromContext: got=%+v err=%v", got, err)
	}

	// Missing org or space must fail.
	if _, err := RequireTenant(extsdk.Principal{UserID: "u1", OrgID: "org_1"}); !errors.Is(err, ErrMissingTenantScope) {
		t.Fatalf("expected ErrMissingTenantScope, got %v", err)
	}
	if _, err := RequireTenant(extsdk.Principal{UserID: "u1", SpaceSlug: "sp_1"}); !errors.Is(err, ErrMissingTenantScope) {
		t.Fatalf("expected ErrMissingTenantScope, got %v", err)
	}

	// RBAC checks.
	viewer := extsdk.Principal{UserID: "u_view", OrgID: "org_1", SpaceSlug: "sp_1", Role: extsdk.RoleViewer}
	member := extsdk.Principal{UserID: "u_mem", OrgID: "org_1", SpaceSlug: "sp_1", Role: extsdk.RoleMember}
	admin := extsdk.Principal{UserID: "u_adm", OrgID: "org_1", SpaceSlug: "sp_1", Role: extsdk.RoleAdmin}
	pub := extsdk.DerivePublicChannelPrincipal(admin, "sp_1", nil)

	if err := RequireReadAccess(viewer); err != nil {
		t.Fatalf("viewer read denied: %v", err)
	}
	if err := RequireReadAccess(pub); err != nil {
		t.Fatalf("public channel read denied: %v", err)
	}
	if err := RequireReadAccess(extsdk.Principal{}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("empty principal should be unauthenticated, got %v", err)
	}

	if err := RequireWriteAccess(viewer); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer write should be forbidden, got %v", err)
	}
	if err := RequireWriteAccess(pub); !errors.Is(err, ErrPublicChannelWriteDenied) {
		t.Fatalf("public channel write should be denied, got %v", err)
	}
	if err := RequireWriteAccess(member); err != nil {
		t.Fatalf("member write should succeed: %v", err)
	}

	if err := RequireAdminAccess(member); !errors.Is(err, ErrForbidden) {
		t.Fatalf("member admin should be forbidden, got %v", err)
	}
	if err := RequireAdminAccess(pub); !errors.Is(err, ErrPublicChannelWriteDenied) {
		t.Fatalf("public channel admin should be denied, got %v", err)
	}
	if err := RequireAdminAccess(admin); err != nil {
		t.Fatalf("admin access should succeed: %v", err)
	}
}

func TestSecretBoxEncryptDecryptAndTamperDetection(t *testing.T) {
	box, err := NewSecretBoxFromEnvLookup("", mapGetenv(map[string]string{
		EnvSecretKey: "super-secret-erp-master-key-2026",
	}))
	if err != nil {
		t.Fatalf("NewSecretBoxFromEnvLookup: %v", err)
	}

	type creds struct {
		AppSecret string `json:"app_secret"`
		DSN       string `json:"dsn"`
	}
	in := creds{AppSecret: "kd_secret_999", DSN: "postgres://ro:pw@erp.internal/db"}
	sealed, err := box.EncryptJSON(in)
	if err != nil {
		t.Fatalf("EncryptJSON: %v", err)
	}
	if !IsSealed(sealed) {
		t.Fatalf("expected SealedPrefix, got %q", sealed)
	}
	if strings.Contains(sealed, "kd_secret_999") || strings.Contains(sealed, "erp.internal") {
		t.Fatalf("plaintext leaked into ciphertext: %q", sealed)
	}

	var out creds
	if err := box.DecryptJSON(sealed, &out); err != nil {
		t.Fatalf("DecryptJSON: %v", err)
	}
	if out != in {
		t.Fatalf("roundtrip mismatch: got %+v want %+v", out, in)
	}

	// Tampering must fail authentication.
	tampered := sealed[:len(sealed)-2] + "AA"
	if err := box.DecryptJSON(tampered, &out); err == nil {
		t.Fatalf("expected tampered ciphertext to fail")
	}

	// Wrong key must fail decryption.
	otherBox, _ := NewSecretBox([]byte("different-key"))
	if err := otherBox.DecryptJSON(sealed, &out); err == nil {
		t.Fatalf("expected wrong key to fail")
	}

	// Empty key material fails closed.
	if _, err := NewSecretBoxFromEnvLookup("", mapGetenv(nil)); !errors.Is(err, ErrEmptySecretKey) {
		t.Fatalf("expected ErrEmptySecretKey, got %v", err)
	}
}

func TestAuditRLSMigrations(t *testing.T) {
	goodSQL := `
CREATE SCHEMA IF NOT EXISTS app_demo;
CREATE TABLE IF NOT EXISTS demo_items (
    id TEXT PRIMARY KEY,
    org_id TEXT NOT NULL DEFAULT '',
    space_id TEXT NOT NULL DEFAULT ''
);
ALTER TABLE demo_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo_items FORCE ROW LEVEL SECURITY;
CREATE POLICY demo_items_tenant_isolation ON demo_items
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
`
	if err := AuditRLSMigrations("app_demo", []MigrationFile{{Name: "0001.sql", SQL: goodSQL}}, []string{"demo_items"}); err != nil {
		t.Fatalf("expected valid RLS migration to pass: %v", err)
	}

	badSQL := `
CREATE SCHEMA IF NOT EXISTS app_demo;
CREATE TABLE IF NOT EXISTS demo_items (id TEXT PRIMARY KEY);
`
	if err := AuditRLSMigrations("app_demo", []MigrationFile{{Name: "0001.sql", SQL: badSQL}}, []string{"demo_items"}); err == nil {
		t.Fatalf("expected missing RLS/tenant columns to fail audit")
	}

	// Bare current_setting without NULLIF(..., '') must be rejected.
	bareCurrentSettingSQL := `
CREATE SCHEMA IF NOT EXISTS app_demo;
CREATE TABLE IF NOT EXISTS demo_items (
    id TEXT PRIMARY KEY,
    org_id TEXT NOT NULL DEFAULT '',
    space_id TEXT NOT NULL DEFAULT ''
);
ALTER TABLE demo_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo_items FORCE ROW LEVEL SECURITY;
CREATE POLICY demo_items_tenant_isolation ON demo_items
    USING (
        org_id = current_setting('fdbase.org_id', true)
        AND space_id = current_setting('fdbase.space_id', true)
    );
`
	if err := AuditRLSMigrations("app_demo", []MigrationFile{{Name: "0001.sql", SQL: bareCurrentSettingSQL}}, []string{"demo_items"}); err == nil {
		t.Fatalf("expected bare current_setting without NULLIF(..., '') to fail audit")
	}

	// Single FOR ALL policy referencing '__builtin__' must be rejected (allows cross-tenant DELETE/UPDATE hijack).
	unsafeBuiltinAllSQL := `
CREATE SCHEMA IF NOT EXISTS app_demo;
CREATE TABLE IF NOT EXISTS demo_catalog (
    id TEXT PRIMARY KEY,
    org_id TEXT NOT NULL DEFAULT '__builtin__',
    space_id TEXT NOT NULL DEFAULT '__builtin__'
);
ALTER TABLE demo_catalog ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo_catalog FORCE ROW LEVEL SECURITY;
CREATE POLICY demo_catalog_all ON demo_catalog
    USING (
        (org_id = '__builtin__' AND space_id = '__builtin__')
        OR (
            org_id = NULLIF(current_setting('fdbase.org_id', true), '')
            AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
        )
    )
    WITH CHECK (
        org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
`
	if err := AuditRLSMigrations("app_demo", []MigrationFile{{Name: "0001.sql", SQL: unsafeBuiltinAllSQL}}, []string{"demo_catalog"}); err == nil {
		t.Fatalf("expected non-SELECT policy referencing '__builtin__' to fail audit")
	}

	// Properly split FOR SELECT (__builtin__ allowed) + FOR INSERT/UPDATE/DELETE (strict tenant) must pass.
	safeSplitBuiltinSQL := `
CREATE SCHEMA IF NOT EXISTS app_demo;
CREATE TABLE IF NOT EXISTS demo_catalog (
    id TEXT PRIMARY KEY,
    org_id TEXT NOT NULL DEFAULT '__builtin__',
    space_id TEXT NOT NULL DEFAULT '__builtin__'
);
ALTER TABLE demo_catalog ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo_catalog FORCE ROW LEVEL SECURITY;
CREATE POLICY demo_catalog_select ON demo_catalog
    FOR SELECT
    USING (
        (org_id = '__builtin__' AND space_id = '__builtin__')
        OR (
            org_id <> '' AND space_id <> ''
            AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
            AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
        )
    );
CREATE POLICY demo_catalog_insert ON demo_catalog
    FOR INSERT
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
CREATE POLICY demo_catalog_update ON demo_catalog
    FOR UPDATE
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
CREATE POLICY demo_catalog_delete ON demo_catalog
    FOR DELETE
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
`
	if err := AuditRLSMigrations("app_demo", []MigrationFile{{Name: "0001.sql", SQL: safeSplitBuiltinSQL}}, []string{"demo_catalog"}); err != nil {
		t.Fatalf("expected split SELECT/write __builtin__ RLS migration to pass: %v", err)
	}
}

func TestSanitizeToneIRText(t *testing.T) {
	dirty := `<script>alert(1)</script> javascript:evil() onclick=steal() "hello"`
	clean := SanitizeToneIRText(dirty, 80)
	if strings.Contains(clean, "<script>") || strings.Contains(strings.ToLower(clean), "javascript:") || strings.Contains(strings.ToLower(clean), "onclick=") {
		t.Fatalf("unsanitized Tone IR output: %q", clean)
	}
	if extsdk.HasUnsafeToneIRPayload(clean) {
		t.Fatalf("extsdk flagged sanitized output as unsafe: %q", clean)
	}
	doc := NewMobileSummaryDocument("demo_root", "Demo", "Desc", nil)
	if doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV1 {
		t.Fatalf("unexpected schema version: %q", doc.SchemaVersion)
	}
}
