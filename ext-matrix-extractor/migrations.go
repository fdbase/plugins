package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppMatrixSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-matrix-extractor.
const AppMatrixSchemaName = "app_matrix_extractor"

// AppMatrixTableNames lists all 5 tables provisioned inside schema `app_matrix_extractor`.
var AppMatrixTableNames = []string{
	"matrix_tasks",
	"matrix_rows",
	"matrix_cells",
	"matrix_audit_findings",
	"matrix_cell_edits",
}

// MigrationFile represents a single embedded SQL migration script.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded DDL migrations strictly inside schema `app_matrix_extractor`
// using advisory locking and a versioned schema_migrations ledger without ever touching `public`.
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppMatrixSchemaName, migrations)
}
