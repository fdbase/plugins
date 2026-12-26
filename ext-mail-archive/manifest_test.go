package main_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/ext-mail-archive/migrations"
)

func TestManifestV2AndSchemaAlignment(t *testing.T) {
	raw, err := os.ReadFile("fdbase-extension.json")
	if err != nil {
		t.Fatalf("read fdbase-extension.json: %v", err)
	}
	m, err := extsdk.ParseManifestV2(raw)
	if err != nil {
		t.Fatalf("extsdk.ParseManifestV2 failed: %v", err)
	}
	if m.Slug != "ext-mail-archive" {
		t.Fatalf("slug = %q, want ext-mail-archive", m.Slug)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("license = %q, want Apache-2.0", m.License)
	}
	if m.Storage == nil || m.Storage.PGIsolation != extsdk.IsolationAppSchema {
		t.Fatalf("expected app_schema PG isolation, got %+v", m.Storage)
	}
	// Microkernel manifest/validator.go invariant: schemaName == "app_" + strings.ReplaceAll(slug, "-", "_").
	wantSchema := "app_" + strings.ReplaceAll(m.Slug, "-", "_")
	if m.Storage.SchemaName != wantSchema || m.Storage.SchemaName != migrations.SchemaName {
		t.Fatalf("storage.schemaName = %q, want %q", m.Storage.SchemaName, wantSchema)
	}
	// Verify all plugin-owned events follow ext.<slug>.* prefix or standard resource.* events.
	if m.Events == nil || len(m.Events.Emits) == 0 {
		t.Fatalf("expected declared emits in manifest")
	}
	for _, ev := range m.Events.Emits {
		if ev == "resource.upserted" || ev == "resource.deleted" {
			continue
		}
		if !strings.HasPrefix(ev, "ext."+m.Slug+".") {
			t.Fatalf("event %q does not match required prefix ext.%s.*", ev, m.Slug)
		}
	}
}

func TestOntologyYAMLConformanceAndOSPSyntax(t *testing.T) {
	raw, err := os.ReadFile("mail.ontology.yaml")
	if err != nil {
		t.Fatalf("read mail.ontology.yaml: %v", err)
	}
	schema, err := extsdk.ParseOntologyYAML(raw)
	if err != nil {
		t.Fatalf("extsdk.ParseOntologyYAML failed: %v", err)
	}
	if err := schema.Validate(); err != nil {
		t.Fatalf("OntologySchema.Validate failed: %v", err)
	}
	if schema.Namespace != "mail" {
		t.Fatalf("namespace = %q, want mail", schema.Namespace)
	}
	if len(schema.ObjectTypes) != 4 {
		t.Fatalf("objectTypes count = %d, want 4", len(schema.ObjectTypes))
	}

	reBareLogical := regexp.MustCompile(`\b(and|or)\b`)
	for _, obj := range schema.ObjectTypes {
		if obj.Backing.Kind != extsdk.BackingKindWireProvider || obj.Backing.PluginSlug != "ext-mail-archive" {
			t.Fatalf("object %q must use wire_provider ext-mail-archive, got %+v", obj.ID, obj.Backing)
		}
		if obj.Policies == nil || strings.TrimSpace(obj.Policies.RowFilter) == "" {
			t.Fatalf("object %q missing fail-closed rowFilter", obj.ID)
		}
		rf := obj.Policies.RowFilter
		if reBareLogical.MatchString(rf) {
			t.Fatalf("object %q rowFilter uses unsupported bare and/or instead of &&/||: %s", obj.ID, rf)
		}
		if strings.Contains(rf, "principal.space_id") {
			t.Fatalf("object %q rowFilter references non-existent principal.space_id: %s", obj.ID, rf)
		}
		if !strings.Contains(rf, "principal.attrs.public_space_id") || !strings.Contains(rf, "authorized_reader_ids") {
			t.Fatalf("object %q rowFilter must reference principal.attrs.public_space_id and authorized_reader_ids: %s", obj.ID, rf)
		}
		if err := extsdk.ValidateOntologyPolicyExpr(rf); err != nil {
			t.Fatalf("object %q rowFilter invalid: %v", obj.ID, err)
		}
		for _, mask := range obj.Policies.PropertyMasks {
			if reBareLogical.MatchString(mask.AllowWhen) {
				t.Fatalf("object %q propertyMask %q uses bare and/or: %s", obj.ID, mask.Property, mask.AllowWhen)
			}
			if err := extsdk.ValidateOntologyPolicyExpr(mask.AllowWhen); err != nil {
				t.Fatalf("object %q propertyMask %q invalid: %v", obj.ID, mask.Property, err)
			}
		}
	}

	// Verify send_governed_reply enforces HITL alwaysRequire.
	foundReply := false
	for _, act := range schema.ActionTypes {
		if act.ID == "send_governed_reply" {
			foundReply = true
			if act.HITL == nil || !act.HITL.AlwaysRequire {
				t.Fatalf("send_governed_reply must enforce hitl.alwaysRequire = true")
			}
		}
	}
	if !foundReply {
		t.Fatalf("missing required actionType send_governed_reply")
	}
}

func TestMigrations18TablesAndZeroPublicSchema(t *testing.T) {
	files, err := migrations.Load()
	if err != nil {
		t.Fatalf("migrations.Load: %v", err)
	}
	if len(files) < 2 {
		t.Fatalf("expected >= 2 migration files (schema + RLS), got %d", len(files))
	}
	var allSQL strings.Builder
	for _, f := range files {
		allSQL.WriteString(f.SQL)
		allSQL.WriteString("\n")
	}
	sqlText := allSQL.String()
	if len(migrations.TableNames) != 18 {
		t.Fatalf("expected 18 tables, got %d", len(migrations.TableNames))
	}
	for _, tbl := range migrations.TableNames {
		needle := "CREATE TABLE IF NOT EXISTS " + tbl
		if !strings.Contains(sqlText, needle) {
			t.Fatalf("migration SQL missing table DDL %q", needle)
		}
	}
	if strings.Contains(strings.ToLower(sqlText), "public.") {
		t.Fatalf("migration SQL must NEVER reference schema public")
	}
}

func TestIconAndBilingualDocsAndPermissiveLicenses(t *testing.T) {
	for _, doc := range []string{"README.md", "README.zh-CN.md", "icon.svg"} {
		raw, err := os.ReadFile(doc)
		if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
			t.Fatalf("required Extension Standard v1 file %s missing or empty", doc)
		}
	}
	svgBytes, _ := os.ReadFile("icon.svg")
	svgLower := strings.ToLower(string(svgBytes))
	for _, bad := range []string{"<script", "<foreignobject", "javascript:", "http://", "https://", "onload="} {
		// Ignore xmlns="http://www.w3.org/2000/svg"
		cleaned := strings.ReplaceAll(svgLower, `xmlns="http://www.w3.org/2000/svg"`, "")
		if strings.Contains(cleaned, bad) {
			t.Fatalf("icon.svg contains forbidden pattern %q", bad)
		}
	}

	// Verify go.mod has zero replace directives and zero forbidden GPL/AGPL/proprietary dependencies.
	gomodPath := filepath.Join("..", "go.mod")
	gomodBytes, err := os.ReadFile(gomodPath)
	if err != nil {
		t.Fatalf("read ../go.mod: %v", err)
	}
	gomod := strings.ToLower(string(gomodBytes))
	if regexp.MustCompile(`(?m)^\s*replace\s+`).MatchString(gomod) {
		t.Fatalf("go.mod must not contain local replace directives")
	}
	for _, banned := range []string{"libpst", "readpst", "mailpile", "stalwart", "roundcube", "snappymail", "mailpiler", "aspose", "chilkat"} {
		if strings.Contains(gomod, banned) {
			t.Fatalf("go.mod contains forbidden non-permissive dependency %q", banned)
		}
	}
}
