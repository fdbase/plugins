package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppLedgerSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-ai-ledger.
const AppLedgerSchemaName = "app_ai_ledger"

// AppLedgerTableNames lists all tables provisioned inside schema `app_ai_ledger`.
var AppLedgerTableNames = []string{
	"ledger_settings",
	"ledger_model_pricing",
	"ledger_usage_events",
	"ledger_budgets",
}

// MigrationFile represents a single embedded SQL migration script.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded versioned DDL migrations strictly inside schema `app_ai_ledger`
// using appstorekit.RunMigrations (pg_advisory_lock + schema_migrations checksum ledger).
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppLedgerSchemaName, migrations)
}
