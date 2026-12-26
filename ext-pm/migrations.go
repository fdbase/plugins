package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppPMSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-pm.
const AppPMSchemaName = "app_pm"

// AppPMTableNames lists all 10 tables provisioned inside schema `app_pm`.
var AppPMTableNames = []string{
	"pm_boards",
	"pm_cycles",
	"pm_milestones",
	"pm_work_items",
	"pm_dependencies",
	"pm_comments",
	"pm_intake_items",
	"pm_external_links",
	"pm_risk_snapshots",
	"pm_activity_log",
}

// MigrationFile represents a single embedded SQL migration script.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded DDL migrations strictly inside schema `app_pm`
// using advisory locking and a versioned schema_migrations ledger without ever touching `public`.
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppPMSchemaName, migrations)
}
