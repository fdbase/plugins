package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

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
type MigrationFile struct {
	Name string
	SQL  string
}

// LoadMigrations reads and returns all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]MigrationFile, error) {
	entries, err := fs.ReadDir(embeddedMigrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	out := make([]MigrationFile, 0, len(names))
	for _, name := range names {
		raw, err := fs.ReadFile(embeddedMigrationsFS, "migrations/"+name)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, err)
		}
		out = append(out, MigrationFile{Name: name, SQL: string(raw)})
	}
	return out, nil
}

// RunPGMigrations applies all embedded DDL migrations strictly inside schema `app_external_portal`
// without ever referencing or altering `public`.
func RunPGMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return fmt.Errorf("pgx pool is nil")
	}
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for migrations: %w", err)
	}
	defer conn.Release()

	// Pin search_path strictly to app_external_portal (never public).
	if _, err := conn.Exec(ctx, "SET search_path TO "+AppExternalPortalSchemaName); err != nil {
		return fmt.Errorf("pin search_path to %s: %w", AppExternalPortalSchemaName, err)
	}
	for _, m := range migrations {
		if _, err := conn.Exec(ctx, m.SQL); err != nil {
			return fmt.Errorf("apply migration %s: %w", m.Name, err)
		}
	}
	return nil
}
