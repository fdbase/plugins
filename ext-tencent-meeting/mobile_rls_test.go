package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestTencentMeetingRLSMigrationsAndPoolConfig(t *testing.T) {
	files, err := appstorekit.LoadMigrationsFromFS(embeddedMigrationsFS, "migrations")
	if err != nil {
		t.Fatalf("LoadMigrationsFromFS: %v", err)
	}
	if err := appstorekit.AuditRLSMigrations(store.SchemaName, files, store.TableNames); err != nil {
		t.Fatalf("RLS audit failed: %v", err)
	}

	cfg, err := appstorekit.BuildPoolConfigWithEnv("postgres://role_app_tencent_meeting:pw@127.0.0.1:5432/fdb", store.SchemaName, func(string) string { return "" })
	if err != nil {
		t.Fatalf("BuildPoolConfigWithEnv: %v", err)
	}
	if cfg.MaxConns != appstorekit.DefaultMaxConns || cfg.MinConns != appstorekit.DefaultMinConns {
		t.Fatalf("unexpected pool config: MaxConns=%d MinConns=%d", cfg.MaxConns, cfg.MinConns)
	}
	if _, err := appstorekit.ResolveStorageConfigWithEnv("", false, func(string) string { return "" }); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected fail-closed ErrDatabaseURLRequired, got %v", err)
	}
}

func TestTencentMeetingCrossTenantRBACAndMobileToneIR(t *testing.T) {
	ctx := context.Background()
	plug, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	tenantA := extsdk.Principal{UserID: "u_a", OrgID: "org_alpha", SpaceSlug: "sp_a", Role: extsdk.RoleMember}
	tenantB := extsdk.Principal{UserID: "u_b", OrgID: "org_beta", SpaceSlug: "sp_b", Role: extsdk.RoleMember}
	viewer := extsdk.Principal{UserID: "u_v", OrgID: "org_alpha", SpaceSlug: "sp_a", Role: extsdk.RoleViewer}
	pub := extsdk.DerivePublicChannelPrincipal(tenantA, "sp_a", nil)

	// 1. Unauthenticated rejected (401).
	unauth, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/meetings",
	})
	if err != nil || unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got status=%d err=%v", unauth.StatusCode, err)
	}

	// 2. Viewer and public channel blocked from config and ingest writes (403).
	for _, p := range []extsdk.Principal{viewer, pub} {
		cfgRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodPost,
			Path:      "/config",
			Principal: p,
			Body:      json.RawMessage(`{"auth_mode":"manual_only"}`),
		})
		if cfgRes.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for role=%s on POST /config, got %d", p.Role, cfgRes.StatusCode)
		}
		ingRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodPost,
			Path:      "/ingest/file",
			Principal: p,
			Body:      json.RawMessage(`{"filename":"a.txt","content_base64":"aGVsbG8=","consent_ack":true}`),
		})
		if ingRes.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for role=%s on POST /ingest/file, got %d", p.Role, ingRes.StatusCode)
		}
	}

	// 3. Tenant A ingests a meeting with XSS attempt in title.
	body, _ := json.Marshal(map[string]any{
		"filename":         "q3.txt",
		"content_base64":   base64.StdEncoding.EncodeToString([]byte("[00:00:05] Alice: Q3 budget discussion.")),
		"space_slug":       "sp_a",
		"title":            `<script>alert(1)</script> Q3 Board Review`,
		"consent_ack":      true,
		"consent_mode":     "explicit_banner",
		"retention_policy": "keep",
	})
	ingOK, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/ingest/file",
		Principal: tenantA,
		Body:      body,
	})
	if err != nil || ingOK.StatusCode != http.StatusOK {
		t.Fatalf("tenantA ingest failed: status=%d err=%v body=%s", ingOK.StatusCode, err, string(ingOK.Body))
	}

	// 4. Tenant B MUST NOT see Tenant A's meetings (cross-tenant isolation).
	listB, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/meetings",
		Principal: tenantB,
	})
	if err != nil || listB.StatusCode != http.StatusOK {
		t.Fatalf("tenantB list failed: status=%d err=%v", listB.StatusCode, err)
	}
	if strings.Contains(string(listB.Body), "Q3 Board Review") {
		t.Fatalf("cross-tenant leak detected in Tenant B response: %s", string(listB.Body))
	}

	// 5. Tenant A GET /mobile/summary returns sanitized Tone IR v1 document.
	mobRes, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Principal: tenantA,
	})
	if err != nil || mobRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary failed: status=%d err=%v body=%s", mobRes.StatusCode, err, string(mobRes.Body))
	}
	var doc appstorekit.ToneIRDocument
	if err := json.Unmarshal(mobRes.Body, &doc); err != nil {
		t.Fatalf("unmarshal ToneIRDocument: %v", err)
	}
	if doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV1 || doc.Root == nil || doc.Root.Type != "AppPage" {
		t.Fatalf("unexpected Tone IR doc: %+v", doc)
	}
	rawStr := string(mobRes.Body)
	if strings.Contains(rawStr, "<script>") {
		t.Fatalf("unsanitized script tag in Tone IR response: %s", rawStr)
	}
	if !strings.Contains(rawStr, "Q3 Board Review") {
		t.Fatalf("expected meeting title in Tenant A mobile summary: %s", rawStr)
	}

	// 6. Tenant B GET /mobile/summary MUST NOT see Tenant A's meetings.
	mobB, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Principal: tenantB,
	})
	if strings.Contains(string(mobB.Body), "Q3 Board Review") {
		t.Fatalf("cross-tenant leak in mobile summary: %s", string(mobB.Body))
	}
}

func TestMobileSummaryToneIRV2(t *testing.T) {
	ctx := context.Background()
	plug, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	viewer := extsdk.Principal{UserID: "u_v2", OrgID: "org_v2", SpaceSlug: "sp_a", Role: extsdk.RoleViewer}

	for _, query := range []string{"", "schema=v1"} {
		res, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodGet,
			Path:      "/mobile/summary",
			Query:     query,
			Principal: viewer,
		})
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET /mobile/summary?%s expected 200, got %d err=%v body=%s", query, res.StatusCode, err, string(res.Body))
		}
		if _, err := extsdk.ValidateToneIRDocument(res.Body); err != nil {
			t.Fatalf("GET /mobile/summary?%s failed ValidateToneIRDocument: %v", query, err)
		}
		var doc appstorekit.ToneIRDocument
		if err := json.Unmarshal(res.Body, &doc); err != nil {
			t.Fatalf("unmarshal v1 doc: %v", err)
		}
		if doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV1 {
			t.Fatalf("query=%q schema_version=%q, want %q", query, doc.SchemaVersion, extsdk.ToneBlocksSchemaVersionV1)
		}
	}

	v2Res, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Query:     "schema=v2",
		Principal: viewer,
	})
	if err != nil || v2Res.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary?schema=v2 expected 200, got %d err=%v body=%s", v2Res.StatusCode, err, string(v2Res.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(v2Res.Body); err != nil {
		t.Fatalf("GET /mobile/summary?schema=v2 failed ValidateToneIRDocument: %v\nbody=%s", err, string(v2Res.Body))
	}
	var v2Doc appstorekit.ToneIRDocument
	if err := json.Unmarshal(v2Res.Body, &v2Doc); err != nil {
		t.Fatalf("unmarshal v2 doc: %v", err)
	}
	if v2Doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV2 || v2Doc.Root == nil {
		t.Fatalf("expected tone.blocks/v2 doc, got %+v", v2Doc)
	}
	var hasDQ, hasAS bool
	var walk func(b *appstorekit.ToneIRBlock)
	walk = func(b *appstorekit.ToneIRBlock) {
		if b == nil {
			return
		}
		if b.DataQuery != nil {
			hasDQ = true
		}
		if b.ActionSubmit != nil {
			hasAS = true
		}
		for _, ch := range b.Children {
			walk(ch)
		}
	}
	walk(v2Doc.Root)
	if !hasDQ || !hasAS {
		t.Fatalf("v2 doc missing declarative bindings: hasDQ=%v hasAS=%v body=%s", hasDQ, hasAS, string(v2Res.Body))
	}
}
