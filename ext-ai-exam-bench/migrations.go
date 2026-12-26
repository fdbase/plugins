package main

import (
	"context"
	"embed"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

// AppExamBenchSchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-ai-exam-bench.
const AppExamBenchSchemaName = "app_ai_exam_bench"

// AppExamBenchTableNames lists all tables provisioned inside schema `app_ai_exam_bench`.
var AppExamBenchTableNames = []string{
	"exam_suites",
	"exam_runs",
	"exam_certifications",
}

// MigrationFile represents a single embedded SQL migration script.
type MigrationFile = appstorekit.MigrationFile

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	return appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
}

// RunPGMigrations applies all embedded DDL migrations strictly inside schema `app_ai_exam_bench`.
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	return appstorekit.RunMigrations(ctx, pool, AppExamBenchSchemaName, migrations)
}
