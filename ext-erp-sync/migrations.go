package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppERPSyncSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-erp-sync.
const AppERPSyncSchemaName = "app_erp_sync"

// AppERPSyncTableNames lists all 4 tables provisioned inside schema `app_erp_sync`.
var AppERPSyncTableNames = []string{
	"erp_connections",
	"erp_cursors",
	"erp_sync_runs",
	"erp_records",
}

// MigrationFile represents a single embedded SQL migration script.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded versioned DDL migrations strictly inside schema `app_erp_sync`
// using appstorekit.RunMigrations (pg_advisory_lock + schema_migrations checksum ledger).
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppERPSyncSchemaName, migrations)
}
