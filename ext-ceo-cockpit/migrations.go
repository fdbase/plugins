package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppCockpitSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-ceo-cockpit.
const AppCockpitSchemaName = "app_ceo_cockpit"

// AppCockpitTableNames lists all tables provisioned inside schema `app_ceo_cockpit`.
var AppCockpitTableNames = []string{
	"cockpit_settings",
	"cockpit_analysis_runs",
	"cockpit_brief_snapshots",
}

// MigrationFile represents a single embedded SQL migration script.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded DDL migrations strictly inside schema `app_ceo_cockpit`
// using advisory locking and a versioned schema_migrations ledger.
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppCockpitSchemaName, migrations)
}
