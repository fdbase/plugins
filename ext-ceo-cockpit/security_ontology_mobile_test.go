package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestAppCockpitRLSMigrationsAudit_PoolAndFailClosedBoot(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) < 2 {
		t.Fatalf("expected >= 2 migrations (0001 + 0002 RLS), got %d", len(migrations))
	}
	if err := appstorekit.AuditRLSMigrations(AppCockpitSchemaName, migrations, AppCockpitTableNames); err != nil {
		t.Fatalf("app_ceo_cockpit RLS migration audit failed: %v", err)
	}

	// Pool hardening bounds check.
	cfg, err := appstorekit.BuildPoolConfigWithEnv("postgres://role_app_ceo_cockpit:pw@127.0.0.1:5432/fdb", AppCockpitSchemaName, func(string) string { return "" })
	if err != nil {
		t.Fatalf("BuildPoolConfigWithEnv: %v", err)
	}
	if cfg.MaxConns != appstorekit.DefaultMaxConns || cfg.MinConns != appstorekit.DefaultMinConns {
		t.Fatalf("unexpected pool bounds: MaxConns=%d MinConns=%d", cfg.MaxConns, cfg.MinConns)
	}
	if cfg.ConnConfig.RuntimeParams["search_path"] != AppCockpitSchemaName {
		t.Fatalf("expected search_path=%s, got %q", AppCockpitSchemaName, cfg.ConnConfig.RuntimeParams["search_path"])
	}

	// Fail-closed boot check via parseCockpitBootOptions.
	for _, envKey := range []string{
		appstorekit.EnvPluginDatabaseURL,
		appstorekit.EnvAppSchemaDSN,
		appstorekit.EnvLegacyAppDSN,
		appstorekit.EnvDatabaseURL,
	} {
		t.Setenv(envKey, "")
	}
	fs := flag.NewFlagSet("cockpit-fail-closed", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseCockpitBootOptions(fs, nil); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired without DSN or --dev-ephemeral, got %v", err)
	}

	// Explicit --dev-ephemeral unlocks memory mode.
	fs2 := flag.NewFlagSet("cockpit-ephemeral", flag.ContinueOnError)
	fs2.SetOutput(io.Discard)
	opts2, err := parseCockpitBootOptions(fs2, []string{"-dev-ephemeral"})
	if err != nil || opts2.DB.Mode != appstorekit.StorageModeMemory {
		t.Fatalf("expected memory mode via -dev-ephemeral, got opts=%+v err=%v", opts2, err)
	}

	// Explicit --database-url selects pg17 mode.
	fs3 := flag.NewFlagSet("cockpit-pg", flag.ContinueOnError)
	fs3.SetOutput(io.Discard)
	opts3, err := parseCockpitBootOptions(fs3, []string{"-database-url", "postgres://u:p@127.0.0.1:5432/fdb"})
	if err != nil || opts3.DB.Mode != appstorekit.StorageModePG17 || opts3.DB.MaxConns != appstorekit.DefaultMaxConns {
		t.Fatalf("expected pg17 mode, got opts=%+v err=%v", opts3, err)
	}
}

func TestCockpitCrossTenantIsolation_AndRBAC(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, Thresholds: DefaultThresholds()})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	tenantAAdmin := extsdk.Principal{UserID: "u_a_admin", OrgID: "org_alpha", SpaceSlug: "sp_a", Role: extsdk.RoleAdmin}
	tenantAMember := extsdk.Principal{UserID: "u_a_mem", OrgID: "org_alpha", SpaceSlug: "sp_a", Role: extsdk.RoleMember}
	tenantAViewer := extsdk.Principal{UserID: "u_a_view", OrgID: "org_alpha", SpaceSlug: "sp_a", Role: extsdk.RoleViewer}
	tenantAPublic := extsdk.DerivePublicChannelPrincipal(tenantAAdmin, "sp_a", nil)
	tenantBAdmin := extsdk.Principal{UserID: "u_b_admin", OrgID: "org_beta", SpaceSlug: "sp_b", Role: extsdk.RoleAdmin}

	// 1. Unauthenticated / missing-tenant calls fail closed.
	unauth := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/config"})
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated GET /config, got %d", unauth.StatusCode)
	}
	noTenant := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/config",
		Principal: extsdk.Principal{UserID: "u_orphan", Role: extsdk.RoleAdmin},
	})
	if noTenant.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for missing tenant scope, got %d", noTenant.StatusCode)
	}

	// 2. RBAC on POST /config (admin only).
	for name, p := range map[string]extsdk.Principal{
		"viewer":         tenantAViewer,
		"member":         tenantAMember,
		"public_channel": tenantAPublic,
	} {
		r := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodPost,
			Path:      "/config",
			Principal: p,
			Body:      json.RawMessage(`{"default_currency":"USD"}`),
		})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /config expected 403, got %d (%s)", name, r.StatusCode, string(r.Body))
		}
	}
	rAdminCfg := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/config",
		Principal: tenantAAdmin,
		Body:      json.RawMessage(`{"default_currency":"EUR","low_margin_threshold_bps":2200}`),
	})
	if rAdminCfg.StatusCode != http.StatusOK {
		t.Fatalf("admin POST /config expected 200, got %d (%s)", rAdminCfg.StatusCode, string(rAdminCfg.Body))
	}

	// 3. RBAC on write POST /morning-brief (reject viewer & public_channel, allow member).
	briefBody := json.RawMessage(`{
		"as_of_date": "2026-12-25",
		"company_name": "Alpha Secret Corp",
		"orders": [{"order_id":"SO-A1","customer_id":"C1","customer_name":"Alpha Cust","gross_revenue_cents":1000000,"procurement_cost_cents":600000}]
	}`)
	for name, p := range map[string]extsdk.Principal{
		"viewer":         tenantAViewer,
		"public_channel": tenantAPublic,
	} {
		r := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodPost,
			Path:      "/morning-brief",
			Principal: p,
			Body:      briefBody,
		})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /morning-brief expected 403, got %d", name, r.StatusCode)
		}
	}
	rMemberBrief := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/morning-brief",
		Principal: tenantAMember,
		Body:      briefBody,
	})
	if rMemberBrief.StatusCode != http.StatusOK {
		t.Fatalf("member POST /morning-brief expected 200, got %d (%s)", rMemberBrief.StatusCode, string(rMemberBrief.Body))
	}

	// Viewer running read-only MCP tool succeeds without persisting new history entries.
	hBefore := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/history", Principal: tenantAViewer})
	var histBefore struct{ Count int `json:"count"` }
	_ = json.Unmarshal(hBefore.Body, &histBefore)

	viewerToolRes := invokeWireToolWithPrincipal(t, plug, ctx, ToolProfitBreakdown, json.RawMessage(`{
		"orders":[{"order_id":"SO-V1","gross_revenue_cents":10000,"procurement_cost_cents":5000}]
	}`), tenantAViewer)
	if viewerToolRes.IsError {
		t.Fatalf("viewer L0 profit_breakdown tool should succeed read-only: %s", viewerToolRes.Content)
	}
	hAfter := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/history", Principal: tenantAViewer})
	var histAfter struct{ Count int `json:"count"` }
	_ = json.Unmarshal(hAfter.Body, &histAfter)
	if histAfter.Count != histBefore.Count {
		t.Fatalf("viewer L0 tool should not persist state: before=%d after=%d", histBefore.Count, histAfter.Count)
	}

	// 4. Cross-tenant isolation: Tenant B MUST NOT see Tenant A's thresholds, briefs, or history.
	rBCfg := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/config", Principal: tenantBAdmin})
	var bCfg CockpitThresholds
	_ = json.Unmarshal(rBCfg.Body, &bCfg)
	if bCfg.DefaultCurrency != "CNY" || bCfg.LowMarginThresholdBps != 1500 {
		t.Fatalf("Tenant B leaked Tenant A's settings: %+v", bCfg)
	}

	rBLatest := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/brief/latest", Principal: tenantBAdmin})
	if rBLatest.StatusCode != http.StatusNotFound {
		t.Fatalf("Tenant B should not see Tenant A's latest brief, got %d", rBLatest.StatusCode)
	}

	// Get Tenant A's brief ID and confirm Tenant B gets 404 when requesting it by ID.
	rAList := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/briefs", Principal: tenantAAdmin})
	var aBriefs struct {
		Briefs []BriefSummary `json:"briefs"`
	}
	_ = json.Unmarshal(rAList.Body, &aBriefs)
	if len(aBriefs.Briefs) != 1 {
		t.Fatalf("expected 1 brief in Tenant A, got %d", len(aBriefs.Briefs))
	}
	rBGetByID := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/briefs/" + aBriefs.Briefs[0].ID,
		Principal: tenantBAdmin,
	})
	if rBGetByID.StatusCode != http.StatusNotFound {
		t.Fatalf("Tenant B must get 404 for Tenant A's brief ID, got %d", rBGetByID.StatusCode)
	}

	rBHist := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/history", Principal: tenantBAdmin})
	var bHist struct{ Count int `json:"count"` }
	_ = json.Unmarshal(rBHist.Body, &bHist)
	if bHist.Count != 0 {
		t.Fatalf("Tenant B history should be empty, got %d", bHist.Count)
	}
}

func TestCockpitMobileToneIR_ValidationAndXSSSanitization(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	admin := testAdminPrincipal()
	pub := extsdk.DerivePublicChannelPrincipal(admin, admin.SpaceSlug, nil)

	// 1. Empty-state mobile summary passes ValidateToneIRDocument.
	resEmpty := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-ceo-cockpit/mobile/summary",
		Principal: pub,
	})
	if resEmpty.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary (empty) expected 200, got %d (%s)", resEmpty.StatusCode, string(resEmpty.Body))
	}
	if nodes, err := extsdk.ValidateToneIRDocument(resEmpty.Body); err != nil || nodes < 3 {
		t.Fatalf("ValidateToneIRDocument(empty) failed: nodes=%d err=%v body=%s", nodes, err, string(resEmpty.Body))
	}

	// 2. Populated brief with XSS payloads MUST be sanitized and pass ValidateToneIRDocument.
	xssBrief := json.RawMessage(`{
		"as_of_date": "2026-12-25",
		"company_name": "<script>alert(1)</script> javascript:evil() onclick=steal() 华星工贸",
		"orders": [
			{"order_id": "SO-XSS-1", "customer_id": "C1", "customer_name": "<img src=x onerror=alert(1)>", "gross_revenue_cents": 8000000, "procurement_cost_cents": 5000000}
		],
		"invoices": [
			{"invoice_id": "INV-XSS-1", "customer_id": "C1", "customer_name": "Cust", "due_date": "2026-10-01", "outstanding_cents": 2000000}
		]
	}`)
	rPost := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/morning-brief",
		Principal: admin,
		Body:      xssBrief,
	})
	if rPost.StatusCode != http.StatusOK {
		t.Fatalf("POST /morning-brief failed: %d %s", rPost.StatusCode, string(rPost.Body))
	}

	resPop := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Principal: admin,
	})
	if resPop.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary (populated) expected 200, got %d", resPop.StatusCode)
	}
	bodyStr := string(resPop.Body)
	if strings.Contains(bodyStr, "<script>") || strings.Contains(strings.ToLower(bodyStr), "javascript:") || strings.Contains(strings.ToLower(bodyStr), "onclick=") {
		t.Fatalf("mobile Tone IR leaked unsanitized XSS payload: %s", bodyStr)
	}
	if nodes, err := extsdk.ValidateToneIRDocument(resPop.Body); err != nil || nodes < 5 {
		t.Fatalf("ValidateToneIRDocument(populated) failed: nodes=%d err=%v body=%s", nodes, err, bodyStr)
	}

	// 3. Unauthenticated caller rejected.
	rUnauth := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/mobile/summary",
	})
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /mobile/summary expected 401, got %d", rUnauth.StatusCode)
	}
}

func TestCockpitOntologyYAML_AndWireHandlers(t *testing.T) {
	rawYAML, err := os.ReadFile("ontology.yaml")
	if err != nil {
		t.Fatalf("read ontology.yaml: %v", err)
	}
	schema, err := extsdk.ParseOntologyYAML(rawYAML)
	if err != nil {
		t.Fatalf("ParseOntologyYAML failed: %v", err)
	}
	if schema.Namespace != "ceo_cockpit" || len(schema.ObjectTypes) != 3 {
		t.Fatalf("unexpected ontology schema: namespace=%q objectTypes=%d", schema.Namespace, len(schema.ObjectTypes))
	}

	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	adminA := extsdk.Principal{UserID: "u_a", OrgID: "org_a", SpaceSlug: "sp_1", Role: extsdk.RoleAdmin}
	memberA := extsdk.Principal{UserID: "u_am", OrgID: "org_a", SpaceSlug: "sp_1", Role: extsdk.RoleMember}
	adminB := extsdk.Principal{UserID: "u_b", OrgID: "org_b", SpaceSlug: "sp_2", Role: extsdk.RoleAdmin}

	// Seed a morning brief in Tenant A.
	rPost := invokeWireHTTPRaw(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/morning-brief",
		Principal: adminA,
		Body: json.RawMessage(`{
			"as_of_date": "2026-12-25",
			"company_name": "Ontology Alpha",
			"orders": [{"order_id":"O1","customer_id":"C1","gross_revenue_cents":100000,"procurement_cost_cents":50000}]
		}`),
	})
	if rPost.StatusCode != http.StatusOK {
		t.Fatalf("seed brief failed: %d", rPost.StatusCode)
	}

	// 1. ontology.query brief_snapshot in Tenant A returns 1 record; Tenant B returns 0.
	qParamsA, _ := json.Marshal(wireclient.OntologyQueryParams{
		Request: extsdk.OntologyQueryRequest{
			SpaceSlug:    "sp_1",
			Namespace:    "ceo_cockpit",
			ObjectType:   "cockpit_brief_snapshot",
			ResourceType: "brief_snapshot",
			Principal:    adminA,
		},
	})
	rawQA, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyQuery, qParamsA)
	if rpcErr != nil {
		t.Fatalf("ontology.query Tenant A rpcErr: %v", rpcErr)
	}
	var qResA extsdk.OntologyQueryResponse
	_ = json.Unmarshal(rawQA, &qResA)
	if qResA.Total != 1 || len(qResA.Records) != 1 || qResA.Records[0].Properties["company_name"] != "Ontology Alpha" {
		t.Fatalf("unexpected Tenant A ontology.query result: %+v", qResA)
	}
	briefID := qResA.Records[0].ID

	qParamsB, _ := json.Marshal(wireclient.OntologyQueryParams{
		Request: extsdk.OntologyQueryRequest{
			SpaceSlug:    "sp_2",
			Namespace:    "ceo_cockpit",
			ObjectType:   "cockpit_brief_snapshot",
			ResourceType: "brief_snapshot",
			Principal:    adminB,
		},
	})
	rawQB, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyQuery, qParamsB)
	if rpcErr != nil {
		t.Fatalf("ontology.query Tenant B rpcErr: %v", rpcErr)
	}
	var qResB extsdk.OntologyQueryResponse
	_ = json.Unmarshal(rawQB, &qResB)
	if qResB.Total != 0 {
		t.Fatalf("Tenant B leaked Tenant A ontology records: %+v", qResB)
	}

	// 2. ontology.get works in Tenant A, returns Found=false in Tenant B.
	gParamsA, _ := json.Marshal(wireclient.OntologyGetParams{
		Request: extsdk.OntologyGetRequest{
			SpaceSlug:    "sp_1",
			Namespace:    "ceo_cockpit",
			ObjectType:   "cockpit_brief_snapshot",
			ResourceType: "brief_snapshot",
			ObjectID:     briefID,
			Principal:    memberA,
		},
	})
	rawGA, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyGet, gParamsA)
	if rpcErr != nil {
		t.Fatalf("ontology.get Tenant A rpcErr: %v", rpcErr)
	}
	var gResA extsdk.OntologyGetResponse
	_ = json.Unmarshal(rawGA, &gResA)
	if !gResA.Found || gResA.Record == nil || gResA.Record.ID != briefID {
		t.Fatalf("expected Found=true in Tenant A, got %+v", gResA)
	}

	gParamsB, _ := json.Marshal(wireclient.OntologyGetParams{
		Request: extsdk.OntologyGetRequest{
			SpaceSlug:    "sp_2",
			Namespace:    "ceo_cockpit",
			ObjectType:   "cockpit_brief_snapshot",
			ResourceType: "brief_snapshot",
			ObjectID:     briefID,
			Principal:    adminB,
		},
	})
	rawGB, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyGet, gParamsB)
	if rpcErr != nil {
		t.Fatalf("ontology.get Tenant B rpcErr: %v", rpcErr)
	}
	var gResB extsdk.OntologyGetResponse
	_ = json.Unmarshal(rawGB, &gResB)
	if gResB.Found {
		t.Fatalf("Tenant B must not find Tenant A brief via ontology.get")
	}

	// 3. ontology.mutate settings requires admin (member rejected, admin succeeds).
	mutMember, _ := json.Marshal(wireclient.OntologyMutateParams{
		Request: extsdk.OntologyMutateRequest{
			SpaceSlug:    "sp_1",
			Namespace:    "ceo_cockpit",
			ObjectType:   "cockpit_settings",
			ResourceType: "settings",
			Operation:    extsdk.OntologyMutateUpdate,
			ObjectID:     "org_a:sp_1",
			Patch:        map[string]any{"low_margin_threshold_bps": 2000},
			Principal:    memberA,
		},
	})
	if _, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyMutate, mutMember); rpcErr == nil {
		t.Fatalf("expected member ontology.mutate on settings to be rejected")
	}

	mutAdmin, _ := json.Marshal(wireclient.OntologyMutateParams{
		Request: extsdk.OntologyMutateRequest{
			SpaceSlug:    "sp_1",
			Namespace:    "ceo_cockpit",
			ObjectType:   "cockpit_settings",
			ResourceType: "settings",
			Operation:    extsdk.OntologyMutateUpdate,
			ObjectID:     "org_a:sp_1",
			Patch:        map[string]any{"low_margin_threshold_bps": 2000, "high_risk_overdue_days": 45},
			Principal:    adminA,
		},
	})
	rawMut, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyMutate, mutAdmin)
	if rpcErr != nil {
		t.Fatalf("admin ontology.mutate settings failed: %v", rpcErr)
	}
	var mutRes extsdk.OntologyMutateResponse
	_ = json.Unmarshal(rawMut, &mutRes)
	if mutRes.Record == nil || mutRes.Record.Properties["low_margin_threshold_bps"] != float64(2000) {
		t.Fatalf("unexpected ontology.mutate response: %+v", mutRes)
	}
}
