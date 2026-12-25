package migrations

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

// SchemaName is the isolated PostgreSQL 17 schema owned exclusively by ext-mail-archive.
// Strictly matches manifest/validator.go: "app_" + strings.ReplaceAll(slug, "-", "_").
const SchemaName = "app_ext_mail_archive"

// TableNames lists all 18 tables provisioned inside schema app_ext_mail_archive.
var TableNames = []string{
	"mail_accounts",
	"mail_folders",
	"mail_threads",
	"mail_message_dedup",
	"mail_messages",
	"mail_message_refs",
	"mail_attachments",
	"mail_acl_principals",
	"mail_message_bcc_secrets",
	"mail_delegated_grants",
	"mail_exclusion_rules",
	"mail_commitments",
	"mail_entity_links",
	"mail_domain_directory",
	"mail_blob_ledger",
	"mail_evidence_receipts",
	"mail_legal_holds",
	"mail_sync_jobs",
}

//go:embed *.sql
var embeddedFS embed.FS

// File represents a single embedded SQL migration file.
type File struct {
	Name string
	SQL  string
}

// Load returns all embedded SQL migrations in deterministic lexical order.
func Load() ([]File, error) {
	entries, err := fs.ReadDir(embeddedFS, ".")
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
	out := make([]File, 0, len(names))
	for _, name := range names {
		raw, err := fs.ReadFile(embeddedFS, name)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, err)
		}
		out = append(out, File{Name: name, SQL: string(raw)})
	}
	return out, nil
}
