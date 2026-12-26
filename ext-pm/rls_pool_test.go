package main

import (
	"context"
	"errors"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestAppPMRLSMigrationsAudit(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) < 2 {
		t.Fatalf("expected >= 2 migrations (schema + RLS), got %d", len(migrations))
	}
	if err := appstorekit.AuditRLSMigrations(AppPMSchemaName, migrations, AppPMTableNames); err != nil {
		t.Fatalf("app_pm RLS migration audit failed: %v", err)
	}
}

func TestAppPMPoolConfigAndFailClosedBoot(t *testing.T) {
	cfg, err := appstorekit.BuildPoolConfigWithEnv("postgres://role_app_pm:pw@127.0.0.1:5432/fdb", AppPMSchemaName, func(string) string { return "" })
	if err != nil {
		t.Fatalf("BuildPoolConfigWithEnv: %v", err)
	}
	if cfg.MaxConns != appstorekit.DefaultMaxConns || cfg.MinConns != appstorekit.DefaultMinConns {
		t.Fatalf("unexpected pool bounds: MaxConns=%d MinConns=%d", cfg.MaxConns, cfg.MinConns)
	}
	if cfg.ConnConfig.RuntimeParams["search_path"] != AppPMSchemaName {
		t.Fatalf("expected search_path=%s, got %q", AppPMSchemaName, cfg.ConnConfig.RuntimeParams["search_path"])
	}
	if _, err := appstorekit.ResolveStorageConfigWithEnv("", false, func(string) string { return "" }); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected fail-closed ErrDatabaseURLRequired, got %v", err)
	}
}

func TestResolvePMTenantRejectsEmptyScope(t *testing.T) {
	if _, err := resolvePMTenant(context.Background(), "", ""); !errors.Is(err, appstorekit.ErrMissingTenantScope) {
		t.Fatalf("expected ErrMissingTenantScope, got %v", err)
	}
	ctx := withPMTenantContext(context.Background(), extsdk.Principal{
		UserID:    "u1",
		OrgID:     "org_alpha",
		SpaceSlug: "sp_eng",
		Role:      extsdk.RoleMember,
	}, "")
	scope, err := resolvePMTenant(ctx, "", "")
	if err != nil {
		t.Fatalf("resolvePMTenant from ctx: %v", err)
	}
	if scope.OrgID != "org_alpha" || scope.SpaceID != "sp_eng" {
		t.Fatalf("unexpected resolved scope: %+v", scope)
	}
}
