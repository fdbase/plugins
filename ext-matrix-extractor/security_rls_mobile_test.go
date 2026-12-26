package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func testMatrixAdminPrincipal(userID, orgID, spaceSlug string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      orgID,
		Role:       extsdk.RoleAdmin,
		SpaceSlug:  spaceSlug,
		SpaceRoles: map[string]string{spaceSlug: "admin"},
		Scopes:     []string{"space:read", "space:write", "space:admin"},
	}
}

func testMatrixViewerPrincipal(userID, orgID, spaceSlug string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      orgID,
		Role:       extsdk.RoleViewer,
		SpaceSlug:  spaceSlug,
		SpaceRoles: map[string]string{spaceSlug: "read"},
		Scopes:     []string{"space:read"},
	}
}

func TestMatrixBootFlagsFailClosedAndEphemeralModes(t *testing.T) {
	emptyEnv := func(string) string { return "" }

	// 1. Fail-closed without DSN and without --dev-ephemeral / --memory.
	fs1 := flag.NewFlagSet("matrix-fail-closed", flag.ContinueOnError)
	fs1.SetOutput(io.Discard)
	if _, err := parseMatrixBootFlags(fs1, nil, emptyEnv); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired, got %v", err)
	}

	// 2. --dev-ephemeral selects memory mode.
	fs2 := flag.NewFlagSet("matrix-dev-ephemeral", flag.ContinueOnError)
	fs2.SetOutput(io.Discard)
	boot2, err := parseMatrixBootFlags(fs2, []string{"-dev-ephemeral"}, emptyEnv)
	if err != nil || boot2.DB.Mode != appstorekit.StorageModeMemory || !boot2.DB.DevEphemeral {
		t.Fatalf("expected memory mode via -dev-ephemeral, got cfg=%+v err=%v", boot2.DB, err)
	}

	// 3. --memory alias selects memory mode.
	fs3 := flag.NewFlagSet("matrix-memory", flag.ContinueOnError)
	fs3.SetOutput(io.Discard)
	boot3, err := parseMatrixBootFlags(fs3, []string{"-memory"}, emptyEnv)
	if err != nil || boot3.DB.Mode != appstorekit.StorageModeMemory {
		t.Fatalf("expected memory mode via -memory, got cfg=%+v err=%v", boot3.DB, err)
	}

	// 4. Env DSN selects pg17 mode with bounded default MaxConns=3.
	fs4 := flag.NewFlagSet("matrix-pg", flag.ContinueOnError)
	fs4.SetOutput(io.Discard)
	boot4, err := parseMatrixBootFlags(fs4, nil, func(k string) string {
		if k == appstorekit.EnvPluginDatabaseURL {
			return "postgres://u:pw@127.0.0.1:5432/fdb"
		}
		return ""
	})
	if err != nil || boot4.DB.Mode != appstorekit.StorageModePG17 || boot4.DB.MaxConns != appstorekit.DefaultMaxConns {
		t.Fatalf("expected pg17 mode with MaxConns=%d, got cfg=%+v err=%v", appstorekit.DefaultMaxConns, boot4.DB, err)
	}
}

func TestMatrixRLSMigrationsAndManifestMobileContract(t *testing.T) {
	migs, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if err := appstorekit.AuditRLSMigrations(AppMatrixSchemaName, migs, AppMatrixTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}

	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	for _, slot := range plug.ManifestV2().UISlots {
		if slot.Props["mobile_fallback"] != "tone_ir_compact" {
			t.Fatalf("slot %s expected mobile_fallback=tone_ir_compact, got %v", slot.ID, slot.Props["mobile_fallback"])
		}
		if slot.Props["tone_ir_endpoint"] != "/api/v1/ext/routes/ext-matrix-extractor/mobile/summary" {
			t.Fatalf("slot %s unexpected tone_ir_endpoint: %v", slot.ID, slot.Props["tone_ir_endpoint"])
		}
	}
}

func TestMatrixCrossTenantIsolationAndRBAC(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	ctx := context.Background()
	tenantA := testMatrixMemberPrincipal("usr_a", "org_alpha", "sp_legal")
	tenantB := testMatrixMemberPrincipal("usr_b", "org_beta", "sp_legal")
	tenantASpace2 := testMatrixMemberPrincipal("usr_a2", "org_alpha", "sp_finance")
	viewerA := testMatrixViewerPrincipal("usr_view", "org_alpha", "sp_legal")
	adminA := testMatrixAdminPrincipal("usr_adm", "org_alpha", "sp_legal")
	pubA := extsdk.DerivePublicChannelPrincipal(adminA, "sp_legal", nil)

	// 1. Unauthenticated callers get 401; missing tenant scope gets 403.
	if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices"}); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /matrices expected 401, got %d", r.StatusCode)
	}
	missingTenant := extsdk.Principal{UserID: "u_no_space", OrgID: "org_alpha", Role: extsdk.RoleMember}
	if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices", Principal: missingTenant}); r.StatusCode != http.StatusForbidden {
		t.Fatalf("missing space GET /matrices expected 403, got %d", r.StatusCode)
	}

	// 2. Tenant A creates a matrix with explicit matrix_id "mtx_shared_name".
	createPayloadA, _ := json.Marshal(CreateAndExtractInput{
		MatrixID:  "mtx_shared_name",
		Name:      "Alpha Secret Contracts",
		AutoAudit: true,
		Columns: []ColumnSpec{
			{Key: "amount", Title: "总价", Type: "amount"},
			{Key: "payment", Title: "账期", Type: "payment_term"},
		},
		Documents: []DocumentInput{
			{DocID: "d1", Filename: "alpha-1.pdf", Content: "合同总价：¥100,000\n付款周期：月结90天"},
		},
	})

	// Viewer and public channel MUST be rejected on POST /matrices and write tools!
	for _, denied := range []extsdk.Principal{viewerA, pubA} {
		r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodPost,
			Path:      "/matrices",
			Body:      createPayloadA,
			Principal: denied,
		})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /matrices expected 403 for role=%s pub=%v, got %d", denied.Role, denied.IsPublicChannelPrincipal(), r.StatusCode)
		}
		tr := invokeWireToolAs(t, plug, ctx, denied, ToolMatrixCreateAndExtract, createPayloadA)
		if !tr.IsError {
			t.Fatalf("tool create_and_extract should fail for role=%s pub=%v", denied.Role, denied.IsPublicChannelPrincipal())
		}
	}

	// Member A succeeds.
	rCreateA := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/matrices",
		Body:      createPayloadA,
		Principal: tenantA,
	})
	if rCreateA.StatusCode != http.StatusCreated {
		t.Fatalf("tenantA POST /matrices expected 201, got %d: %s", rCreateA.StatusCode, string(rCreateA.Body))
	}

	// Viewer A can read, audit (read-only), and export, but CANNOT patch cells or POST audit.
	if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices/mtx_shared_name", Principal: viewerA}); r.StatusCode != http.StatusOK {
		t.Fatalf("viewerA GET /matrices/{id} expected 200, got %d", r.StatusCode)
	}
	patchBody, _ := json.Marshal(UpdateCellInput{DocID: "d1", ColumnKey: "payment", Value: "月结30天"})
	for _, denied := range []extsdk.Principal{viewerA, pubA} {
		if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodPatch, Path: "/matrices/mtx_shared_name/cells", Body: patchBody, Principal: denied}); r.StatusCode != http.StatusForbidden {
			t.Fatalf("PATCH /cells expected 403 for role=%s pub=%v, got %d", denied.Role, denied.IsPublicChannelPrincipal(), r.StatusCode)
		}
		if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodPost, Path: "/matrices/mtx_shared_name/audit", Body: json.RawMessage(`{}`), Principal: denied}); r.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /audit expected 403 for role=%s pub=%v, got %d", denied.Role, denied.IsPublicChannelPrincipal(), r.StatusCode)
		}
		updTool := invokeWireToolAs(t, plug, ctx, denied, ToolMatrixUpdateCell, json.RawMessage(`{"matrix_id":"mtx_shared_name","doc_id":"d1","column_key":"payment","value":"月结30天"}`))
		if !updTool.IsError {
			t.Fatalf("tool update_cell should fail for role=%s pub=%v", denied.Role, denied.IsPublicChannelPrincipal())
		}
	}

	// 3. Cross-tenant isolation: Tenant B and Tenant A (other space) cannot see or mutate Tenant A's matrix.
	for _, intruder := range []extsdk.Principal{tenantB, tenantASpace2} {
		listRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices", Principal: intruder})
		if listRes.StatusCode != http.StatusOK {
			t.Fatalf("intruder GET /matrices expected 200, got %d", listRes.StatusCode)
		}
		if strings.Contains(string(listRes.Body), "Alpha Secret Contracts") {
			t.Fatalf("TENANT LEAK: %s/%s saw Tenant A matrix: %s", intruder.OrgID, intruder.SpaceSlug, string(listRes.Body))
		}
		if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices/mtx_shared_name", Principal: intruder}); r.StatusCode != http.StatusNotFound {
			t.Fatalf("intruder GET /matrices/{id} expected 404, got %d", r.StatusCode)
		}
		if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodPatch, Path: "/matrices/mtx_shared_name/cells", Body: patchBody, Principal: intruder}); r.StatusCode != http.StatusNotFound {
			t.Fatalf("intruder PATCH /cells expected 404, got %d", r.StatusCode)
		}
		if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices/mtx_shared_name/export", Query: "format=json", Principal: intruder}); r.StatusCode != http.StatusNotFound {
			t.Fatalf("intruder GET /export expected 404, got %d", r.StatusCode)
		}
	}

	// Tenant B can independently create its OWN matrix with the exact same matrix_id without colliding!
	createPayloadB, _ := json.Marshal(CreateAndExtractInput{
		MatrixID: "mtx_shared_name",
		Name:     "Beta Independent Matrix",
		Columns:  []ColumnSpec{{Key: "amount", Type: "amount"}},
		Documents: []DocumentInput{
			{DocID: "b1", Filename: "beta.pdf", Content: "Total Amount: $5,000"},
		},
	})
	if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodPost, Path: "/matrices", Body: createPayloadB, Principal: tenantB}); r.StatusCode != http.StatusCreated {
		t.Fatalf("tenantB POST /matrices expected 201, got %d", r.StatusCode)
	}
	getA := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices/mtx_shared_name", Principal: tenantA})
	if !strings.Contains(string(getA.Body), "Alpha Secret Contracts") || strings.Contains(string(getA.Body), "Beta Independent Matrix") {
		t.Fatalf("tenantA matrix corrupted by tenantB: %s", string(getA.Body))
	}

	// 4. Settings RBAC: PUT /settings requires admin/owner (viewer, member, pub -> 403).
	for _, denied := range []extsdk.Principal{viewerA, tenantA, pubA} {
		r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodPut,
			Path:      "/settings",
			Body:      json.RawMessage(`{"outlier_z_threshold":2.2}`),
			Principal: denied,
		})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("PUT /settings expected 403 for role=%s pub=%v, got %d", denied.Role, denied.IsPublicChannelPrincipal(), r.StatusCode)
		}
	}
	rAdminSet := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPut,
		Path:      "/settings",
		Body:      json.RawMessage(`{"outlier_z_threshold":2.2,"max_workers":6}`),
		Principal: adminA,
	})
	if rAdminSet.StatusCode != http.StatusOK || !strings.Contains(string(rAdminSet.Body), `"outlier_z_threshold":2.2`) {
		t.Fatalf("admin PUT /settings expected 200, got %d: %s", rAdminSet.StatusCode, string(rAdminSet.Body))
	}
}

func TestMatrixMobileSummaryToneIR_RBAC_IsolationAndXSSSanitization(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	ctx := context.Background()
	tenantA := testMatrixMemberPrincipal("usr_a", "org_1", "sp_legal")
	viewerA := testMatrixViewerPrincipal("usr_v", "org_1", "sp_legal")
	tenantB := testMatrixMemberPrincipal("usr_b", "org_2", "sp_legal")

	// Unauth -> 401; POST -> 405.
	if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/mobile/summary"}); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /mobile/summary expected 401, got %d", r.StatusCode)
	}
	if r := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodPost, Path: "/mobile/summary", Principal: tenantA}); r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /mobile/summary expected 405, got %d", r.StatusCode)
	}

	// Empty state returns valid Tone IR.
	emptyRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-matrix-extractor/mobile/summary",
		Principal: viewerA,
	})
	if emptyRes.StatusCode != http.StatusOK {
		t.Fatalf("empty GET /mobile/summary expected 200, got %d: %s", emptyRes.StatusCode, string(emptyRes.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(emptyRes.Body); err != nil {
		t.Fatalf("empty mobile Tone IR invalid: %v\nbody=%s", err, string(emptyRes.Body))
	}

	// Seed matrix with XSS payloads in tenantA and another in tenantB.
	_, err = plug.CreateAndExtract(testMatrixCtx(tenantA), CreateAndExtractInput{
		MatrixID:  "mtx_xss",
		Name:      `采购对照 <script>alert(1)</script> onclick=evil() javascript:steal()`,
		AutoAudit: true,
		Columns:   []ColumnSpec{{Key: "payment", Type: "payment_term"}},
		Documents: []DocumentInput{{DocID: "d1", Filename: "a.pdf", Content: "付款周期：月结90天"}},
	})
	if err != nil {
		t.Fatalf("CreateAndExtract tenantA: %v", err)
	}
	_, err = plug.CreateAndExtract(testMatrixCtx(tenantB), CreateAndExtractInput{
		MatrixID:  "mtx_org2",
		Name:      "ORG2_SECRET_MATRIX",
		Columns:   []ColumnSpec{{Key: "amount", Type: "amount"}},
		Documents: []DocumentInput{{DocID: "d1", Filename: "b.pdf", Content: "总价：¥100"}},
	})
	if err != nil {
		t.Fatalf("CreateAndExtract tenantB: %v", err)
	}

	sumRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Principal: viewerA,
	})
	if sumRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary expected 200, got %d: %s", sumRes.StatusCode, string(sumRes.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(sumRes.Body); err != nil {
		t.Fatalf("populated mobile Tone IR invalid: %v\nbody=%s", err, string(sumRes.Body))
	}
	body := string(sumRes.Body)
	if !strings.Contains(body, "采购对照") || !strings.Contains(body, "1 份高风险") {
		t.Fatalf("expected authorized matrix summary in response, got %s", body)
	}
	for _, forbidden := range []string{"<script>", "onclick=", "javascript:", "ORG2_SECRET_MATRIX"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(forbidden)) {
			t.Fatalf("XSS/tenant leak %q in mobile summary: %s", forbidden, body)
		}
	}
}

func TestMobileSummaryToneIRV2(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	ctx := context.Background()
	viewer := testMatrixViewerPrincipal("usr_v", "org_v2", "sp_legal")

	for _, query := range []string{"", "schema=v1"} {
		res := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodGet,
			Path:      "/mobile/summary",
			Query:     query,
			Principal: viewer,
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
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Query:     "schema=v2",
		Principal: viewer,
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
