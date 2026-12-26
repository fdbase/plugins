package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppApprovalFlowSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-approval-flow.
const AppApprovalFlowSchemaName = "app_approval_flow"

// AppApprovalFlowTableNames lists all tables provisioned inside schema `app_approval_flow`.
var AppApprovalFlowTableNames = []string{
	"approval_templates",
	"approval_requests",
	"approval_audit_ledger",
}

// MigrationFile represents a single embedded SQL migration script.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded versioned DDL migrations strictly inside schema `app_approval_flow`
// with pg_advisory_lock serialization and schema_migrations checksum ledger tracking.
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppApprovalFlowSchemaName, migrations)
}
