package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestFailClosedDBBootAndPrecedence(t *testing.T) {
	for _, k := range []string{
		appstorekit.EnvPluginDatabaseURL,
		appstorekit.EnvAppSchemaDSN,
		appstorekit.EnvLegacyAppDSN,
		appstorekit.EnvDatabaseURL,
	} {
		t.Setenv(k, "")
	}

	// Without DSN or --dev-ephemeral/--memory -> fail-closed
	if _, err := parseBootDBConfig(nil); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired without DSN, got %v", err)
	}

	// Explicit --dev-ephemeral and --memory both succeed in memory mode
	for _, fl := range []string{"--dev-ephemeral", "--memory"} {
		cfg, err := parseBootDBConfig([]string{fl})
		if err != nil {
			t.Fatalf("parseBootDBConfig(%s): %v", fl, err)
		}
		if cfg.Mode != appstorekit.StorageModeMemory || !cfg.DevEphemeral {
			t.Fatalf("expected ephemeral memory mode for %s, got %+v", fl, cfg)
		}
	}

	// DSN precedence: --database-url > FDBASE_PLUGIN_DATABASE_URL > FDBASE_APP_SCHEMA_DSN > DATABASE_URL
	t.Setenv(appstorekit.EnvDatabaseURL, "postgres://db/env4")
	cfg, err := parseBootDBConfig(nil)
	if err != nil || cfg.DatabaseURL != "postgres://db/env4" {
		t.Fatalf("expected DATABASE_URL fallback, got %+v err=%v", cfg, err)
	}
	t.Setenv(appstorekit.EnvAppSchemaDSN, "postgres://db/env3")
	cfg, err = parseBootDBConfig(nil)
	if err != nil || cfg.DatabaseURL != "postgres://db/env3" {
		t.Fatalf("expected FDBASE_APP_SCHEMA_DSN override, got %+v err=%v", cfg, err)
	}
	t.Setenv(appstorekit.EnvPluginDatabaseURL, "postgres://db/env2")
	cfg, err = parseBootDBConfig(nil)
	if err != nil || cfg.DatabaseURL != "postgres://db/env2" {
		t.Fatalf("expected FDBASE_PLUGIN_DATABASE_URL override, got %+v err=%v", cfg, err)
	}
	cfg, err = parseBootDBConfig([]string{"--database-url=postgres://db/flag1"})
	if err != nil || cfg.DatabaseURL != "postgres://db/flag1" || cfg.MaxConns != appstorekit.DefaultMaxConns {
		t.Fatalf("expected --database-url highest precedence with DefaultMaxConns=3, got %+v err=%v", cfg, err)
	}
}

func TestCrossTenantIsolation_HTTPAndTools(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	tenantA := extsdk.Principal{UserID: "alice", OrgID: "org_alpha", SpaceSlug: "space_a", Role: extsdk.RoleMember}
	tenantB := extsdk.Principal{UserID: "bob", OrgID: "org_beta", SpaceSlug: "space_b", Role: extsdk.RoleMember}

	// Tenant A ingests a draft with an idempotency key
	bodyA, _ := json.Marshal(IngestInput{
		SourceType:     SourceTypeEmail,
		IdempotencyKey: "shared-idem-001",
		RawText:        "Customer: Alpha Secret Corp\n1. Part A - 10 pcs x $100.00 = $1,000.00\nTotal: $1,000.00",
	})
	resA := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: tenantA,
		Method:    http.MethodPost,
		Path:      "/ingest",
		Body:      bodyA,
	})
	if resA.StatusCode != http.StatusCreated {
		t.Fatalf("tenantA ingest status=%d body=%s", resA.StatusCode, string(resA.Body))
	}
	var outA IngestOutput
	_ = json.Unmarshal(resA.Body, &outA)

	// Tenant B using the SAME idempotency key gets its own isolated draft (NOT Tenant A's!)
	bodyB, _ := json.Marshal(IngestInput{
		SourceType:     SourceTypeEmail,
		IdempotencyKey: "shared-idem-001",
		RawText:        "Customer: Beta Corp\n1. Part B - 5 pcs x $20.00 = $100.00\nTotal: $100.00",
	})
	resB := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: tenantB,
		Method:    http.MethodPost,
		Path:      "/ingest",
		Body:      bodyB,
	})
	if resB.StatusCode != http.StatusCreated {
		t.Fatalf("tenantB ingest status=%d body=%s", resB.StatusCode, string(resB.Body))
	}
	var outB IngestOutput
	_ = json.Unmarshal(resB.Body, &outB)
	if outB.Idempotent || outB.Draft.ID == outA.Draft.ID {
		t.Fatalf("cross-tenant idempotency collision: A=%s B=%s idem=%v", outA.Draft.ID, outB.Draft.ID, outB.Idempotent)
	}

	// Tenant B cannot GET, PATCH, confirm, reject, or quote Tenant A's draft
	for _, tc := range []struct {
		method string
		path   string
		body   json.RawMessage
	}{
		{http.MethodGet, "/drafts/" + outA.Draft.ID, nil},
		{http.MethodPatch, "/drafts/" + outA.Draft.ID, json.RawMessage(`{"notes":"hijack"}`)},
		{http.MethodPost, "/drafts/" + outA.Draft.ID + "/confirm", json.RawMessage(`{}`)},
		{http.MethodPost, "/drafts/" + outA.Draft.ID + "/reject", json.RawMessage(`{"reason":"hijack"}`)},
		{http.MethodGet, "/drafts/" + outA.Draft.ID + "/quote", nil},
	} {
		r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Principal: tenantB,
			Method:    tc.method,
			Path:      tc.path,
			Body:      tc.body,
		})
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("cross-tenant %s %s expected 404, got %d (%s)", tc.method, tc.path, r.StatusCode, string(r.Body))
		}
	}

	// Tenant B list & weekly report see only Tenant B's draft
	listBRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: tenantB,
		Method:    http.MethodGet,
		Path:      "/drafts",
	})
	var listB ListDraftsOutput
	_ = json.Unmarshal(listBRes.Body, &listB)
	if listB.Total != 1 || len(listB.Drafts) != 1 || listB.Drafts[0].ID != outB.Draft.ID {
		t.Fatalf("tenantB list leaked cross-tenant drafts: %+v", listB)
	}

	// Tool cross-tenant check
	qArgs, _ := json.Marshal(RenderQuoteInput{DraftID: outA.Draft.ID})
	toolRes := invokeWireToolWithPrincipal(t, plug, ctx, tenantB, ToolCaptureRenderQuote, qArgs)
	if !toolRes.IsError {
		t.Fatalf("expected cross-tenant capture.render_quote tool to fail")
	}
}

func TestRBACEnforcement_ViewerAndPublicChannelDeniedWrites(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	member := extsdk.Principal{UserID: "alice", OrgID: "org_1", SpaceSlug: "sp_1", Role: extsdk.RoleMember}
	viewer := extsdk.Principal{UserID: "view1", OrgID: "org_1", SpaceSlug: "sp_1", Role: extsdk.RoleViewer}
	pubChan := extsdk.DerivePublicChannelPrincipal(member, "sp_1", nil)
	noTenant := extsdk.Principal{UserID: "orphan", Role: extsdk.RoleMember}

	// Seed one draft as member
	seedBody, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeEmail,
		RawText:    "Customer: RBAC Co\n1. Item - 2 pcs x $50.00 = $100.00",
	})
	seedRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: member,
		Method:    http.MethodPost,
		Path:      "/ingest",
		Body:      seedBody,
	})
	if seedRes.StatusCode != http.StatusCreated {
		t.Fatalf("member seed ingest failed: %d", seedRes.StatusCode)
	}
	var seeded IngestOutput
	_ = json.Unmarshal(seedRes.Body, &seeded)

	// Unauthenticated -> 401
	unauth := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/drafts",
	})
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /drafts expected 401, got %d", unauth.StatusCode)
	}

	// Missing tenant -> 403
	missingT := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: noTenant,
		Method:    http.MethodGet,
		Path:      "/drafts",
	})
	if missingT.StatusCode != http.StatusForbidden {
		t.Fatalf("missing tenant GET /drafts expected 403, got %d", missingT.StatusCode)
	}

	// Viewer & PublicChannel CAN read /drafts and /mobile/summary
	for name, p := range map[string]extsdk.Principal{"viewer": viewer, "public_channel": pubChan} {
		if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Principal: p, Method: http.MethodGet, Path: "/drafts"}); r.StatusCode != http.StatusOK {
			t.Fatalf("%s GET /drafts expected 200, got %d (%s)", name, r.StatusCode, string(r.Body))
		}
		if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Principal: p, Method: http.MethodGet, Path: "/mobile/summary"}); r.StatusCode != http.StatusOK {
			t.Fatalf("%s GET /mobile/summary expected 200, got %d (%s)", name, r.StatusCode, string(r.Body))
		}

		// Viewer & PublicChannel MUST be rejected with 403 on ALL write endpoints
		for _, tc := range []struct {
			method string
			path   string
			body   json.RawMessage
		}{
			{http.MethodPost, "/ingest", seedBody},
			{http.MethodPatch, "/drafts/" + seeded.Draft.ID, json.RawMessage(`{"notes":"x"}`)},
			{http.MethodPost, "/drafts/" + seeded.Draft.ID + "/confirm", json.RawMessage(`{}`)},
			{http.MethodPost, "/drafts/" + seeded.Draft.ID + "/reject", json.RawMessage(`{"reason":"x"}`)},
		} {
			r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
				Principal: p,
				Method:    tc.method,
				Path:      tc.path,
				Body:      tc.body,
			})
			if r.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s %s expected 403, got %d (%s)", name, tc.method, tc.path, r.StatusCode, string(r.Body))
			}
		}

		// Write tools must fail for viewer & public channel
		for _, tool := range []struct {
			name string
			args json.RawMessage
		}{
			{ToolCaptureIngest, seedBody},
			{ToolCaptureConfirmDraft, json.RawMessage(`{"draft_id":"` + seeded.Draft.ID + `"}`)},
			{ToolCaptureRejectDraft, json.RawMessage(`{"draft_id":"` + seeded.Draft.ID + `","reason":"nope"}`)},
		} {
			tr := invokeWireToolWithPrincipal(t, plug, ctx, p, tool.name, tool.args)
			if !tr.IsError {
				t.Fatalf("%s tool %s expected error, got success", name, tool.name)
			}
		}
	}
}

func TestMobileSummaryToneIR_XSSSanitizationAndManifestContract(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// Verify manifest declares mobile_fallback=tone_ir_compact + tone_ir_endpoint
	m := plug.ManifestV2()
	for _, s := range m.UISlots {
		fb, _ := s.Props["mobile_fallback"].(string)
		ep, _ := s.Props["tone_ir_endpoint"].(string)
		if fb != "tone_ir_compact" || ep != "/api/v1/ext/routes/ext-ambient-capture/mobile/summary" {
			t.Fatalf("slot %q expected tone_ir_compact + /mobile/summary endpoint, got fb=%q ep=%q", s.ID, fb, ep)
		}
	}

	pA := extsdk.Principal{UserID: "alice", OrgID: "org_a", SpaceSlug: "sp_a", Role: extsdk.RoleMember}
	pB := extsdk.Principal{UserID: "bob", OrgID: "org_b", SpaceSlug: "sp_b", Role: extsdk.RoleMember}

	// Empty state returns valid tone.blocks/v1 document
	emptyRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pA,
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
	})
	if emptyRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary empty status=%d body=%s", emptyRes.StatusCode, string(emptyRes.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(emptyRes.Body); err != nil {
		t.Fatalf("empty mobile summary failed ValidateToneIRDocument: %v\nbody=%s", err, string(emptyRes.Body))
	}

	// Non-GET returns 405
	postRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pA,
		Method:    http.MethodPost,
		Path:      "/mobile/summary",
	})
	if postRes.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /mobile/summary expected 405, got %d", postRes.StatusCode)
	}

	// Ingest draft with XSS payload in customer name
	xssBody, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeEmail,
		RawText:    "Customer: <script>alert(1)</script> javascript:evil() onclick=steal() SafeCo\n1. Part - 10 pcs x $12.00 = $120.00",
	})
	_ = invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pA,
		Method:    http.MethodPost,
		Path:      "/ingest",
		Body:      xssBody,
	})

	sumRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pA,
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-ambient-capture/mobile/summary",
	})
	if sumRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary populated status=%d", sumRes.StatusCode)
	}
	if _, err := extsdk.ValidateToneIRDocument(sumRes.Body); err != nil {
		t.Fatalf("populated mobile summary failed ValidateToneIRDocument: %v\nbody=%s", err, string(sumRes.Body))
	}
	bodyStr := string(sumRes.Body)
	if strings.Contains(bodyStr, "<script>") || strings.Contains(strings.ToLower(bodyStr), "javascript:") || strings.Contains(strings.ToLower(bodyStr), "onclick=") {
		t.Fatalf("XSS payload leaked into mobile Tone IR: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, "SafeCo") {
		t.Fatalf("expected sanitized customer name in mobile Tone IR: %s", bodyStr)
	}

	// Tenant B does not see Tenant A's data in /mobile/summary
	sumB := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pB,
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
	})
	if strings.Contains(string(sumB.Body), "SafeCo") {
		t.Fatalf("cross-tenant leak in /mobile/summary for tenant B: %s", string(sumB.Body))
	}
}

func TestMobileSummaryToneIRV2(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	ctx := context.Background()
	pA := extsdk.Principal{UserID: "alice", OrgID: "org_v2", SpaceSlug: "sp_a", Role: extsdk.RoleMember}

	for _, query := range []string{"", "schema=v1"} {
		res := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Principal: pA,
			Method:    http.MethodGet,
			Path:      "/mobile/summary",
			Query:     query,
		})
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET /mobile/summary?%s expected 200, got %d: %s", query, res.StatusCode, string(res.Body))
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

	v2Res := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pA,
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Query:     "schema=v2",
	})
	if v2Res.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary?schema=v2 expected 200, got %d: %s", v2Res.StatusCode, string(v2Res.Body))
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
