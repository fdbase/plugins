package main

import (
	"errors"
	"testing"

	"github.com/fdbase/plugins/ext-mail-archive/migrations"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestMailArchiveRLSMigrationsAndPoolConfig(t *testing.T) {
	files, err := migrations.Load()
	if err != nil {
		t.Fatalf("migrations.Load: %v", err)
	}
	kitFiles := make([]appstorekit.MigrationFile, 0, len(files))
	for _, f := range files {
		kitFiles = append(kitFiles, appstorekit.MigrationFile{Name: f.Name, SQL: f.SQL})
	}
	if err := appstorekit.AuditRLSMigrations(migrations.SchemaName, kitFiles, migrations.TableNames); err != nil {
		t.Fatalf("app_ext_mail_archive RLS audit failed: %v", err)
	}

	cfg, err := appstorekit.BuildPoolConfigWithEnv("postgres://role_app_ext_mail_archive:pw@127.0.0.1:5432/fdb", migrations.SchemaName, func(string) string { return "" })
	if err != nil {
		t.Fatalf("BuildPoolConfigWithEnv: %v", err)
	}
	if cfg.MaxConns != appstorekit.DefaultMaxConns || cfg.MinConns != appstorekit.DefaultMinConns {
		t.Fatalf("unexpected pool bounds: MaxConns=%d MinConns=%d", cfg.MaxConns, cfg.MinConns)
	}
	if _, err := appstorekit.ResolveStorageConfigWithEnv("", false, func(string) string { return "" }); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected fail-closed ErrDatabaseURLRequired, got %v", err)
	}
}
