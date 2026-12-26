package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppExternalPortalSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-external-portal.
const AppExternalPortalSchemaName = "app_external_portal"

// AppExternalPortalTableNames lists all 4 tables provisioned inside schema `app_external_portal`.
var AppExternalPortalTableNames = []string{
	"portal_links",
	"portal_disputes",
	"portal_external_comments",
	"portal_internal_whispers",
}

// MigrationFile represents a single embedded SQL migration script.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded DDL migrations strictly inside schema `app_external_portal`
// using advisory locking and a versioned schema_migrations ledger without ever touching `public`.
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppExternalPortalSchemaName, migrations)
}
