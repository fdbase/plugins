package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppCaptureSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-ambient-capture.
const AppCaptureSchemaName = "app_ambient_capture"

// AppCaptureTableNames lists all tables provisioned inside schema `app_ambient_capture`.
var AppCaptureTableNames = []string{
	"capture_drafts",
}

// MigrationFile aliases the shared appstorekit.MigrationFile descriptor.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded DDL migrations strictly inside schema `app_ambient_capture`
// using the versioned schema_migrations ledger and schema-scoped pg_advisory_lock.
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppCaptureSchemaName, migrations)
}
