package appstorekit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MigrationFile represents a single versioned embedded SQL migration script.
type MigrationFile struct {
	Name string
	SQL  string
}

// LoadMigrationsFromFS reads all .sql migration scripts from dir in deterministic lexical order.
func LoadMigrationsFromFS(fsys fs.FS, dir string) ([]MigrationFile, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("appstorekit: read migrations dir %q: %w", dir, err)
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
		raw, err := fs.ReadFile(fsys, dir+"/"+name)
		if err != nil {
			return nil, fmt.Errorf("appstorekit: read migration %s: %w", name, err)
		}
		out = append(out, MigrationFile{
			Name: name,
			SQL:  string(raw),
		})
	}
	return out, nil
}

// SchemaAdvisoryLockKey returns a deterministic int64 PostgreSQL advisory lock key for schemaName.
func SchemaAdvisoryLockKey(schemaName string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("fdbase:appstorekit:migrate:" + strings.TrimSpace(schemaName)))
	return int64(h.Sum64())
}

// MigrationChecksum returns the SHA-256 hex digest of a migration's SQL text.
func MigrationChecksum(sqlText string) string {
	sum := sha256.Sum256([]byte(sqlText))
	return hex.EncodeToString(sum[:])
}

// RunMigrations applies versioned SQL migrations strictly inside schemaName, serialized
// with a schema-scoped pg_advisory_lock and tracked in <schemaName>.schema_migrations.
func RunMigrations(ctx context.Context, pool *pgxpool.Pool, schemaName string, migrations []MigrationFile) error {
	if pool == nil {
		return errors.New("appstorekit: pgxpool is nil")
	}
	if err := ValidateSchemaName(schemaName); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("appstorekit: acquire connection for %s migrations: %w", schemaName, err)
	}
	defer conn.Release()

	lockKey := SchemaAdvisoryLockKey(schemaName)
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockKey); err != nil {
		return fmt.Errorf("appstorekit: acquire advisory lock for %s: %w", schemaName, err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", lockKey)
	}()

	// Ensure schema exists when the role has CREATE on database; tolerate 42501 when
	// the host supervisor pre-created app_<slug> for a least-privilege role_app_<slug>.
	if _, err := conn.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+schemaName); err != nil {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			return fmt.Errorf("appstorekit: create schema %s: %w", schemaName, err)
		}
	}

	if _, err := conn.Exec(ctx, "SET search_path TO "+schemaName); err != nil {
		return fmt.Errorf("appstorekit: pin search_path to %s: %w", schemaName, err)
	}

	const ledgerDDL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    TEXT PRIMARY KEY,
	checksum   TEXT NOT NULL,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
)`
	if _, err := conn.Exec(ctx, ledgerDDL); err != nil {
		return fmt.Errorf("appstorekit: ensure %s.schema_migrations: %w", schemaName, err)
	}

	for _, m := range migrations {
		checksum := MigrationChecksum(m.SQL)
		var existingChecksum string
		err := conn.QueryRow(ctx, "SELECT checksum FROM schema_migrations WHERE version = $1", m.Name).Scan(&existingChecksum)
		if err == nil {
			continue
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("appstorekit: begin migration tx %s: %w", m.Name, err)
		}
		if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+schemaName); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("appstorekit: pin local search_path %s for %s: %w", schemaName, m.Name, err)
		}
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("appstorekit: apply migration %s: %w", m.Name, err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, checksum) VALUES ($1, $2)", m.Name, checksum); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("appstorekit: record migration %s: %w", m.Name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("appstorekit: commit migration %s: %w", m.Name, err)
		}
	}
	return nil
}

// AuditRLSMigrations statically verifies that embedded SQL migrations for an L2 app:
//  1. Declare `CREATE SCHEMA IF NOT EXISTS <schemaName>`,
//  2. Define or add `org_id` and `space_id` tenant columns for every expected table,
//  3. Enable and force PG17 Row-Level Security (`ENABLE ROW LEVEL SECURITY` + `FORCE ROW LEVEL SECURITY`) on every expected table,
//  4. Attach a tenant-isolation policy keyed on `current_setting('fdbase.org_id', true)` and `current_setting('fdbase.space_id', true)` on every expected table.
func AuditRLSMigrations(schemaName string, migrations []MigrationFile, expectedTables []string) error {
	if err := ValidateSchemaName(schemaName); err != nil {
		return err
	}
	if len(migrations) == 0 {
		return fmt.Errorf("appstorekit: no SQL migrations found for schema %s", schemaName)
	}
	var sb strings.Builder
	for _, m := range migrations {
		sb.WriteString(m.SQL)
		sb.WriteString("\n")
	}
	allSQL := sb.String()

	schemaRe := regexp.MustCompile(`(?i)CREATE\s+SCHEMA\s+IF\s+NOT\s+EXISTS\s+` + regexp.QuoteMeta(schemaName) + `\b`)
	if !schemaRe.MatchString(allSQL) {
		return fmt.Errorf("appstorekit: migrations for %s missing CREATE SCHEMA IF NOT EXISTS %s", schemaName, schemaName)
	}

	var errs []string
	for _, tbl := range expectedTables {
		t := strings.TrimSpace(tbl)
		if t == "" {
			continue
		}
		qTbl := regexp.QuoteMeta(t)
		createRe := regexp.MustCompile(`(?is)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:` + regexp.QuoteMeta(schemaName) + `\.)?` + qTbl + `\s*\((.*?)\n\);`)
		createMatch := createRe.FindStringSubmatch(allSQL)
		if createMatch == nil {
			// Also support compact single-line or partitioned CREATE TABLE forms.
			altCreateRe := regexp.MustCompile(`(?i)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:` + regexp.QuoteMeta(schemaName) + `\.)?` + qTbl + `\b`)
			if !altCreateRe.MatchString(allSQL) {
				errs = append(errs, fmt.Sprintf("table %s: missing CREATE TABLE", t))
				continue
			}
		}

		body := ""
		if len(createMatch) > 1 {
			body = createMatch[1]
		}
		alterOrgRe := regexp.MustCompile(`(?i)ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:` + regexp.QuoteMeta(schemaName) + `\.)?` + qTbl + `\s+ADD\s+COLUMN\s+(?:IF\s+NOT\s+EXISTS\s+)?org_id\b`)
		alterSpaceRe := regexp.MustCompile(`(?i)ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:` + regexp.QuoteMeta(schemaName) + `\.)?` + qTbl + `\s+ADD\s+COLUMN\s+(?:IF\s+NOT\s+EXISTS\s+)?space_id\b`)
		if !regexp.MustCompile(`(?i)\borg_id\b`).MatchString(body) && !alterOrgRe.MatchString(allSQL) {
			errs = append(errs, fmt.Sprintf("table %s: missing org_id column", t))
		}
		if !regexp.MustCompile(`(?i)\bspace_id\b`).MatchString(body) && !alterSpaceRe.MatchString(allSQL) {
			errs = append(errs, fmt.Sprintf("table %s: missing space_id column", t))
		}

		enableRLSRe := regexp.MustCompile(`(?i)ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:` + regexp.QuoteMeta(schemaName) + `\.)?` + qTbl + `\s+ENABLE\s+ROW\s+LEVEL\s+SECURITY\b`)
		if !enableRLSRe.MatchString(allSQL) {
			errs = append(errs, fmt.Sprintf("table %s: missing ENABLE ROW LEVEL SECURITY", t))
		}

		forceRLSRe := regexp.MustCompile(`(?i)ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:` + regexp.QuoteMeta(schemaName) + `\.)?` + qTbl + `\s+FORCE\s+ROW\s+LEVEL\s+SECURITY\b`)
		if !forceRLSRe.MatchString(allSQL) {
			errs = append(errs, fmt.Sprintf("table %s: missing FORCE ROW LEVEL SECURITY", t))
		}

		policyRe := regexp.MustCompile(`(?is)CREATE\s+POLICY\s+([a-zA-Z0-9_]+)\s+ON\s+(?:` + regexp.QuoteMeta(schemaName) + `\.)?` + qTbl + `\b(.*?);`)
		polMatches := policyRe.FindAllStringSubmatch(allSQL, -1)
		if len(polMatches) == 0 {
			errs = append(errs, fmt.Sprintf("table %s: missing CREATE POLICY", t))
		} else {
			forSelectRe := regexp.MustCompile(`(?i)\bFOR\s+SELECT\b`)
			nullifOrgRe := regexp.MustCompile(`(?i)NULLIF\s*\(\s*current_setting\s*\(\s*'fdbase\.org_id'\s*,\s*true\s*\)\s*,\s*''\s*\)`)
			nullifSpaceRe := regexp.MustCompile(`(?i)NULLIF\s*\(\s*current_setting\s*\(\s*'fdbase\.space_id'\s*,\s*true\s*\)\s*,\s*''\s*\)`)
			bareOrgRe := regexp.MustCompile(`(?i)current_setting\s*\(\s*'fdbase\.org_id'\s*,\s*true\s*\)`)
			bareSpaceRe := regexp.MustCompile(`(?i)current_setting\s*\(\s*'fdbase\.space_id'\s*,\s*true\s*\)`)
			for _, pm := range polMatches {
				polName := pm[1]
				polBody := pm[2]
				orgWrapped := len(nullifOrgRe.FindAllStringIndex(polBody, -1))
				orgTotal := len(bareOrgRe.FindAllStringIndex(polBody, -1))
				if orgWrapped == 0 || orgWrapped != orgTotal {
					errs = append(errs, fmt.Sprintf("table %s policy %s: must wrap every current_setting('fdbase.org_id', true) in NULLIF(..., '')", t, polName))
				}
				spaceWrapped := len(nullifSpaceRe.FindAllStringIndex(polBody, -1))
				spaceTotal := len(bareSpaceRe.FindAllStringIndex(polBody, -1))
				if spaceWrapped == 0 || spaceWrapped != spaceTotal {
					errs = append(errs, fmt.Sprintf("table %s policy %s: must wrap every current_setting('fdbase.space_id', true) in NULLIF(..., '')", t, polName))
				}
				if !forSelectRe.MatchString(polBody) && strings.Contains(polBody, "'__builtin__'") {
					errs = append(errs, fmt.Sprintf("table %s policy %s: non-SELECT policy must not reference '__builtin__' (split read FOR SELECT vs write policies)", t, polName))
				}
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("appstorekit: RLS migration audit failed for %s:\n  - %s", schemaName, strings.Join(errs, "\n  - "))
	}
	return nil
}
