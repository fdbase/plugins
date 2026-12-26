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
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestAppHandoverRLSMigrationsAudit_PoolAndFailClosedBoot(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) < 2 {
		t.Fatalf("expected >= 2 migrations (0001 + 0002 RLS), got %d", len(migrations))
	}
	if err := appstorekit.AuditRLSMigrations(AppHandoverSchemaName, migrations, AppHandoverTableNames); err != nil {
		t.Fatalf("app_atomic_handover RLS migration audit failed: %v", err)
	}

	// Pool hardening bounds check.
	cfg, err := appstorekit.BuildPoolConfigWithEnv("postgres://role_app_atomic_handover:pw@127.0.0.1:5432/fdb", AppHandoverSchemaName, func(string) string { return "" })
	if err != nil {
		t.Fatalf("BuildPoolConfigWithEnv: %v", err)
	}
	if cfg.MaxConns != appstorekit.DefaultMaxConns || cfg.MinConns != appstorekit.DefaultMinConns {
		t.Fatalf("unexpected pool bounds: MaxConns=%d MinConns=%d", cfg.MaxConns, cfg.MinConns)
	}
	if cfg.ConnConfig.RuntimeParams["search_path"] != AppHandoverSchemaName {
		t.Fatalf("expected search_path=%s, got %q", AppHandoverSchemaName, cfg.ConnConfig.RuntimeParams["search_path"])
	}

	// Fail-closed boot without DSN or --dev-ephemeral / --memory.
	for _, envKey := range []string{
		appstorekit.EnvPluginDatabaseURL,
		appstorekit.EnvAppSchemaDSN,
		appstorekit.EnvLegacyAppDSN,
		appstorekit.EnvDatabaseURL,
	} {
		t.Setenv(envKey, "")
	}
	fs := flag.NewFlagSet("handover-fail-closed", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseHandoverBootOptions(fs, nil); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired without DSN or --dev-ephemeral, got %v", err)
	}

	// Explicit --memory alias unlocks ephemeral mode.
	fs2 := flag.NewFlagSet("handover-memory", flag.ContinueOnError)
	fs2.SetOutput(io.Discard)
	opts2, err := parseHandoverBootOptions(fs2, []string{"-memory"})
	if err != nil || opts2.DB.Mode != appstorekit.StorageModeMemory {
		t.Fatalf("expected memory mode via -memory, got opts=%+v err=%v", opts2, err)
	}

	// Explicit --database-url selects pg17 mode.
	fs3 := flag.NewFlagSet("handover-pg", flag.ContinueOnError)
	fs3.SetOutput(io.Discard)
	opts3, err := parseHandoverBootOptions(fs3, []string{"-database-url", "postgres://u:p@127.0.0.1:5432/fdb"})
	if err != nil || opts3.DB.Mode != appstorekit.StorageModePG17 || opts3.DB.MaxConns != appstorekit.DefaultMaxConns {
		t.Fatalf("expected pg17 mode, got opts=%+v err=%v", opts3, err)
	}
}

func TestHandoverCrossTenantIsolation_AndRBAC(t *testing.T) {
	plug, err := NewPlugin(Config{
		Now: fixedClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	tenantAAdmin := extsdk.Principal{UserID: "u_a_adm", OrgID: "org_alpha", SpaceSlug: "sp_a", Role: extsdk.RoleAdmin}
	tenantAMember := extsdk.Principal{UserID: "u_a_mem", OrgID: "org_alpha", SpaceSlug: "sp_a", Role: extsdk.RoleMember}
	tenantAViewer := extsdk.Principal{UserID: "u_a_view", OrgID: "org_alpha", SpaceSlug: "sp_a", Role: extsdk.RoleViewer}
	tenantAPublic := extsdk.DerivePublicChannelPrincipal(tenantAAdmin, "sp_a", nil)
	tenantBAdmin := extsdk.Principal{UserID: "u_b_adm", OrgID: "org_beta", SpaceSlug: "sp_b", Role: extsdk.RoleAdmin}

	// 1. Unauthenticated / missing-tenant rejected.
	rUnauth := invokeHTTP(t, plug, http.MethodGet, "/plans", nil, extsdk.Principal{})
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated GET /plans, got %d", rUnauth.StatusCode)
	}
	rNoTenant := invokeHTTP(t, plug, http.MethodGet, "/plans", nil, extsdk.Principal{UserID: "u_orphan", Role: extsdk.RoleAdmin})
	if rNoTenant.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for missing tenant scope, got %d", rNoTenant.StatusCode)
	}

	// 2. POST /config requires admin/owner (rejects viewer, member, public_channel).
	for name, p := range map[string]extsdk.Principal{
		"viewer":         tenantAViewer,
		"member":         tenantAMember,
		"public_channel": tenantAPublic,
	} {
		r := invokeHTTP(t, plug, http.MethodPost, "/config", map[string]any{"max_playbook_todos": 15}, p)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /config expected 403, got %d (%s)", name, r.StatusCode, string(r.Body))
		}
	}
	rAdminCfg := invokeHTTP(t, plug, http.MethodPost, "/config", map[string]any{"max_playbook_todos": 15}, tenantAAdmin)
	if rAdminCfg.StatusCode != http.StatusOK {
		t.Fatalf("admin POST /config expected 200, got %d (%s)", rAdminCfg.StatusCode, string(rAdminCfg.Body))
	}

	// 3. Write HTTP routes & write MCP tools reject viewer and public_channel with 403 / IsError.
	planReq := CreatePlanRequest{
		PlanID:       "hdp_iso_01",
		FromEmployee: EmployeeInfo{ID: "emp_from", Name: "张三"},
		ToEmployee:   EmployeeInfo{ID: "emp_to", Name: "李四"},
		Assets:       sampleSixTypeAssets(),
	}
	for name, p := range map[string]extsdk.Principal{
		"viewer":         tenantAViewer,
		"public_channel": tenantAPublic,
	} {
		r := invokeHTTP(t, plug, http.MethodPost, "/plans", planReq, p)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /plans expected 403, got %d", name, r.StatusCode)
		}
		tRes := invokeTool(t, plug, ToolCreatePlan, planReq, p)
		if !tRes.IsError {
			t.Fatalf("%s handover.create_plan tool should be rejected", name)
		}
	}

	// Member in Tenant A creates & executes plan.
	rCreate := invokeHTTP(t, plug, http.MethodPost, "/plans", planReq, tenantAMember)
	if rCreate.StatusCode != http.StatusCreated {
		t.Fatalf("member POST /plans expected 201, got %d (%s)", rCreate.StatusCode, string(rCreate.Body))
	}

	// Viewer & public_channel cannot execute or rollback Tenant A's plan via HTTP or MCP tool.
	for name, p := range map[string]extsdk.Principal{
		"viewer":         tenantAViewer,
		"public_channel": tenantAPublic,
	} {
		re := invokeHTTP(t, plug, http.MethodPost, "/plans/hdp_iso_01/execute", map[string]any{}, p)
		if re.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /plans/{id}/execute expected 403, got %d", name, re.StatusCode)
		}
		te := invokeTool(t, plug, ToolExecute, ExecutePlanRequest{PlanID: "hdp_iso_01"}, p)
		if !te.IsError {
			t.Fatalf("%s handover.execute tool should be rejected", name)
		}
		tr := invokeTool(t, plug, ToolRollback, RollbackPlanRequest{PlanID: "hdp_iso_01", Reason: "nope"}, p)
		if !tr.IsError {
			t.Fatalf("%s handover.rollback tool should be rejected", name)
		}
	}

	// Member executes plan in Tenant A.
	rExec := invokeHTTP(t, plug, http.MethodPost, "/plans/hdp_iso_01/execute", map[string]any{"idempotency_key": "k-iso-1"}, tenantAMember)
	if rExec.StatusCode != http.StatusOK {
		t.Fatalf("member execute expected 200, got %d (%s)", rExec.StatusCode, string(rExec.Body))
	}

	// Viewer in Tenant A CAN read audit report.
	rAuditViewer := invokeHTTP(t, plug, http.MethodGet, "/plans/hdp_iso_01/audit", nil, tenantAViewer)
	if rAuditViewer.StatusCode != http.StatusOK {
		t.Fatalf("viewer GET /plans/{id}/audit expected 200, got %d", rAuditViewer.StatusCode)
	}

	// 4. Cross-tenant isolation: Tenant B MUST NOT read or mutate Tenant A's plans or live assets.
	rBPlans := invokeHTTP(t, plug, http.MethodGet, "/plans", nil, tenantBAdmin)
	var bAudit AuditReportResult
	_ = json.Unmarshal(rBPlans.Body, &bAudit)
	if len(bAudit.Plans) != 0 {
		t.Fatalf("Tenant B leaked Tenant A plans: %+v", bAudit.Plans)
	}

	rBGetPlan := invokeHTTP(t, plug, http.MethodGet, "/plans/hdp_iso_01", nil, tenantBAdmin)
	if rBGetPlan.StatusCode != http.StatusNotFound {
		t.Fatalf("Tenant B GET Tenant A plan expected 404, got %d", rBGetPlan.StatusCode)
	}

	rBGetAsset := invokeHTTP(t, plug, http.MethodGet, "/assets/cust_huasheng", nil, tenantBAdmin)
	if rBGetAsset.StatusCode != http.StatusNotFound {
		t.Fatalf("Tenant B GET Tenant A asset expected 404, got %d", rBGetAsset.StatusCode)
	}

	rBRollback := invokeHTTP(t, plug, http.MethodPost, "/plans/hdp_iso_01/rollback", map[string]any{"reason": "cross-tenant attack"}, tenantBAdmin)
	if rBRollback.StatusCode != http.StatusNotFound {
		t.Fatalf("Tenant B rollback of Tenant A plan expected 404, got %d", rBRollback.StatusCode)
	}
}

func TestHandoverMobileToneIR_ValidationAndXSSSanitization(t *testing.T) {
	plug, err := NewPlugin(Config{
		Now: fixedClock(time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	admin := testHandoverPrincipal("hr_admin", extsdk.RoleAdmin)
	pub := extsdk.DerivePublicChannelPrincipal(admin, admin.SpaceSlug, nil)

	// 1. Empty state passes ValidateToneIRDocument.
	resEmpty := invokeHTTP(t, plug, http.MethodGet, routeAPIPrefix+"/mobile/summary", nil, pub)
	if resEmpty.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary (empty) expected 200, got %d (%s)", resEmpty.StatusCode, string(resEmpty.Body))
	}
	if nodes, err := extsdk.ValidateToneIRDocument(resEmpty.Body); err != nil || nodes < 3 {
		t.Fatalf("ValidateToneIRDocument(empty) failed: nodes=%d err=%v body=%s", nodes, err, string(resEmpty.Body))
	}

	// 2. Populated plan with XSS payload in employee names & titles MUST sanitize and pass ValidateToneIRDocument.
	cRes := invokeHTTP(t, plug, http.MethodPost, "/plans", CreatePlanRequest{
		PlanID:       "hdp_xss_01",
		FromEmployee: EmployeeInfo{ID: "emp_1", Name: "<script>alert(1)</script> javascript:evil() 林敏"},
		ToEmployee:   EmployeeInfo{ID: "emp_2", Name: "<img src=x onerror=alert(1)> onclick=steal() 陈浩"},
		Assets: []AssetItem{
			{ID: "cust_xss", Type: AssetCustomer, Title: "<svg onload=alert(1)> 重点客户", AmountCents: 100000},
		},
	}, admin)
	if cRes.StatusCode != http.StatusCreated {
		t.Fatalf("create plan failed: %d %s", cRes.StatusCode, string(cRes.Body))
	}

	resPop := invokeHTTP(t, plug, http.MethodGet, "/mobile/summary", nil, admin)
	if resPop.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary (populated) expected 200, got %d", resPop.StatusCode)
	}
	bodyStr := string(resPop.Body)
	if strings.Contains(bodyStr, "<script>") || strings.Contains(strings.ToLower(bodyStr), "javascript:") || strings.Contains(strings.ToLower(bodyStr), "onclick=") || strings.Contains(strings.ToLower(bodyStr), "onerror=") {
		t.Fatalf("mobile Tone IR leaked unsanitized XSS payload: %s", bodyStr)
	}
	if nodes, err := extsdk.ValidateToneIRDocument(resPop.Body); err != nil || nodes < 4 {
		t.Fatalf("ValidateToneIRDocument(populated) failed: nodes=%d err=%v body=%s", nodes, err, bodyStr)
	}

	// 3. Unauthenticated rejected with 401.
	rUnauth := invokeHTTP(t, plug, http.MethodGet, "/mobile/summary", nil, extsdk.Principal{})
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /mobile/summary expected 401, got %d", rUnauth.StatusCode)
	}
}

func TestHandoverOntologyYAML_AndWireHandlers(t *testing.T) {
	rawYAML, err := os.ReadFile("ontology.yaml")
	if err != nil {
		t.Fatalf("read ontology.yaml: %v", err)
	}
	schema, err := extsdk.ParseOntologyYAML(rawYAML)
	if err != nil {
		t.Fatalf("ParseOntologyYAML failed: %v", err)
	}
	if schema.Namespace != "atomic_handover" || len(schema.ObjectTypes) != 3 {
		t.Fatalf("unexpected ontology schema: namespace=%q objectTypes=%d", schema.Namespace, len(schema.ObjectTypes))
	}

	plug, err := NewPlugin(Config{
		Now: fixedClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	adminA := extsdk.Principal{UserID: "u_a", OrgID: "org_a", SpaceSlug: "sp_1", Role: extsdk.RoleAdmin}
	viewerA := extsdk.Principal{UserID: "u_av", OrgID: "org_a", SpaceSlug: "sp_1", Role: extsdk.RoleViewer}
	adminB := extsdk.Principal{UserID: "u_b", OrgID: "org_b", SpaceSlug: "sp_2", Role: extsdk.RoleAdmin}

	// Seed a plan + playbook in Tenant A.
	cRes := invokeHTTP(t, plug, http.MethodPost, "/plans", CreatePlanRequest{
		PlanID:       "hdp_ont_01",
		FromEmployee: EmployeeInfo{ID: "emp_lin", Name: "林敏"},
		ToEmployee:   EmployeeInfo{ID: "emp_chen", Name: "陈浩"},
		Assets:       sampleSixTypeAssets(),
	}, adminA)
	if cRes.StatusCode != http.StatusCreated {
		t.Fatalf("seed plan failed: %d", cRes.StatusCode)
	}
	pbRes := invokeHTTP(t, plug, http.MethodPost, "/plans/hdp_ont_01/playbook", PlaybookRequest{}, adminA)
	if pbRes.StatusCode != http.StatusOK {
		t.Fatalf("seed playbook failed: %d", pbRes.StatusCode)
	}

	// 1. ontology.query for plan, live_asset, playbook in Tenant A vs Tenant B.
	for _, tc := range []struct {
		objType      string
		resourceType string
		wantMin      int
	}{
		{"handover_plan", "plan", 1},
		{"handover_live_asset", "live_asset", 6},
		{"handover_playbook", "playbook", 1},
	} {
		qA, _ := json.Marshal(wireclient.OntologyQueryParams{
			Request: extsdk.OntologyQueryRequest{
				SpaceSlug:    "sp_1",
				Namespace:    "atomic_handover",
				ObjectType:   tc.objType,
				ResourceType: tc.resourceType,
				Principal:    viewerA,
			},
		})
		rawA, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyQuery, qA)
		if rpcErr != nil {
			t.Fatalf("ontology.query %s Tenant A rpcErr: %v", tc.resourceType, rpcErr)
		}
		var respA extsdk.OntologyQueryResponse
		_ = json.Unmarshal(rawA, &respA)
		if respA.Total < tc.wantMin {
			t.Fatalf("Tenant A %s expected >= %d, got %d", tc.resourceType, tc.wantMin, respA.Total)
		}

		qB, _ := json.Marshal(wireclient.OntologyQueryParams{
			Request: extsdk.OntologyQueryRequest{
				SpaceSlug:    "sp_2",
				Namespace:    "atomic_handover",
				ObjectType:   tc.objType,
				ResourceType: tc.resourceType,
				Principal:    adminB,
			},
		})
		rawB, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyQuery, qB)
		if rpcErr != nil {
			t.Fatalf("ontology.query %s Tenant B rpcErr: %v", tc.resourceType, rpcErr)
		}
		var respB extsdk.OntologyQueryResponse
		_ = json.Unmarshal(rawB, &respB)
		if respB.Total != 0 {
			t.Fatalf("Tenant B leaked Tenant A %s records: %+v", tc.resourceType, respB)
		}
	}

	// 2. ontology.get plan in Tenant A succeeds, Tenant B returns Found=false.
	gA, _ := json.Marshal(wireclient.OntologyGetParams{
		Request: extsdk.OntologyGetRequest{
			SpaceSlug:    "sp_1",
			Namespace:    "atomic_handover",
			ObjectType:   "handover_plan",
			ResourceType: "plan",
			ObjectID:     "hdp_ont_01",
			Principal:    viewerA,
		},
	})
	rawGA, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyGet, gA)
	if rpcErr != nil {
		t.Fatalf("ontology.get Tenant A rpcErr: %v", rpcErr)
	}
	var gResA extsdk.OntologyGetResponse
	_ = json.Unmarshal(rawGA, &gResA)
	if !gResA.Found || gResA.Record == nil || gResA.Record.ID != "hdp_ont_01" {
		t.Fatalf("expected Found=true for hdp_ont_01 in Tenant A, got %+v", gResA)
	}

	gB, _ := json.Marshal(wireclient.OntologyGetParams{
		Request: extsdk.OntologyGetRequest{
			SpaceSlug:    "sp_2",
			Namespace:    "atomic_handover",
			ObjectType:   "handover_plan",
			ResourceType: "plan",
			ObjectID:     "hdp_ont_01",
			Principal:    adminB,
		},
	})
	rawGB, _ := plug.Dispatch(ctx, wireclient.MethodOntologyGet, gB)
	var gResB extsdk.OntologyGetResponse
	_ = json.Unmarshal(rawGB, &gResB)
	if gResB.Found {
		t.Fatalf("Tenant B must not find Tenant A plan via ontology.get")
	}

	// 3. ontology.mutate execute_handover_plan: viewer rejected, admin succeeds, then rollback succeeds.
	mutViewer, _ := json.Marshal(wireclient.OntologyMutateParams{
		Request: extsdk.OntologyMutateRequest{
			SpaceSlug:    "sp_1",
			Namespace:    "atomic_handover",
			ObjectType:   "handover_plan",
			ResourceType: "plan",
			Operation:    extsdk.OntologyMutateUpdate,
			ObjectID:     "hdp_ont_01",
			Patch:        map[string]any{"status": "executed", "note": "viewer attempt"},
			Principal:    viewerA,
		},
	})
	if _, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyMutate, mutViewer); rpcErr == nil {
		t.Fatalf("expected viewer ontology.mutate to be rejected")
	}

	mutExec, _ := json.Marshal(wireclient.OntologyMutateParams{
		Request: extsdk.OntologyMutateRequest{
			SpaceSlug:      "sp_1",
			Namespace:      "atomic_handover",
			ObjectType:     "handover_plan",
			ResourceType:   "plan",
			Operation:      extsdk.OntologyMutateUpdate,
			ObjectID:       "hdp_ont_01",
			IdempotencyKey: "ont-exec-1",
			Patch:          map[string]any{"status": "executed", "note": "HITL approved"},
			Principal:      adminA,
		},
	})
	rawExec, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyMutate, mutExec)
	if rpcErr != nil {
		t.Fatalf("admin ontology.mutate execute failed: %v", rpcErr)
	}
	var execRes extsdk.OntologyMutateResponse
	_ = json.Unmarshal(rawExec, &execRes)
	if execRes.Record == nil || execRes.Record.Properties["status"] != "executed" {
		t.Fatalf("unexpected execute mutate response: %+v", execRes)
	}

	mutRB, _ := json.Marshal(wireclient.OntologyMutateParams{
		Request: extsdk.OntologyMutateRequest{
			SpaceSlug:    "sp_1",
			Namespace:    "atomic_handover",
			ObjectType:   "handover_plan",
			ResourceType: "plan",
			Operation:    extsdk.OntologyMutateUpdate,
			ObjectID:     "hdp_ont_01",
			Patch:        map[string]any{"status": "rolled_back", "reason": "ontology rollback test"},
			Principal:    adminA,
		},
	})
	rawRB, rpcErr := plug.Dispatch(ctx, wireclient.MethodOntologyMutate, mutRB)
	if rpcErr != nil {
		t.Fatalf("admin ontology.mutate rollback failed: %v", rpcErr)
	}
	var rbRes extsdk.OntologyMutateResponse
	_ = json.Unmarshal(rawRB, &rbRes)
	if rbRes.Record == nil || rbRes.Record.Properties["status"] != "rolled_back" {
		t.Fatalf("unexpected rollback mutate response: %+v", rbRes)
	}
}
