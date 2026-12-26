package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func testAdminPrincipal(userID, orgID, spaceSlug string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      orgID,
		Role:       extsdk.RoleAdmin,
		SpaceSlug:  spaceSlug,
		SpaceRoles: map[string]string{spaceSlug: "admin"},
		Scopes:     []string{"space:read", "space:write", "space:admin"},
	}
}

func testTenantMemberPrincipal(userID, orgID, spaceSlug string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      orgID,
		Role:       extsdk.RoleMember,
		SpaceSlug:  spaceSlug,
		SpaceRoles: map[string]string{spaceSlug: "write"},
		Scopes:     []string{"space:read", "space:write"},
	}
}

func TestPortalBootFlagsFailClosedAndEphemeralModes(t *testing.T) {
	emptyEnv := func(string) string { return "" }

	// 1. No DSN and no --dev-ephemeral / --memory must fail closed.
	fs1 := flag.NewFlagSet("portal-fail-closed", flag.ContinueOnError)
	fs1.SetOutput(io.Discard)
	if _, err := parsePortalBootFlags(fs1, nil, emptyEnv); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired when no DSN and no ephemeral flag, got %v", err)
	}

	// 2. --dev-ephemeral unlocks memory mode.
	fs2 := flag.NewFlagSet("portal-dev-ephemeral", flag.ContinueOnError)
	fs2.SetOutput(io.Discard)
	boot2, err := parsePortalBootFlags(fs2, []string{"-dev-ephemeral"}, emptyEnv)
	if err != nil || boot2.DB.Mode != appstorekit.StorageModeMemory || !boot2.DB.DevEphemeral {
		t.Fatalf("expected memory mode via -dev-ephemeral, got cfg=%+v err=%v", boot2.DB, err)
	}

	// 3. --memory alias unlocks memory mode.
	fs3 := flag.NewFlagSet("portal-memory", flag.ContinueOnError)
	fs3.SetOutput(io.Discard)
	boot3, err := parsePortalBootFlags(fs3, []string{"-memory"}, emptyEnv)
	if err != nil || boot3.DB.Mode != appstorekit.StorageModeMemory {
		t.Fatalf("expected memory mode via -memory, got cfg=%+v err=%v", boot3.DB, err)
	}

	// 4. Env DSN selects pg17 mode with bounded default MaxConns=3.
	fs4 := flag.NewFlagSet("portal-pg", flag.ContinueOnError)
	fs4.SetOutput(io.Discard)
	boot4, err := parsePortalBootFlags(fs4, nil, func(k string) string {
		if k == appstorekit.EnvPluginDatabaseURL {
			return "postgres://u:pw@127.0.0.1:5432/fdb"
		}
		return ""
	})
	if err != nil || boot4.DB.Mode != appstorekit.StorageModePG17 || boot4.DB.MaxConns != appstorekit.DefaultMaxConns {
		t.Fatalf("expected pg17 mode with MaxConns=%d, got cfg=%+v err=%v", appstorekit.DefaultMaxConns, boot4.DB, err)
	}
}

func TestPortalRLSMigrationsAndManifestPublicRoutesContract(t *testing.T) {
	migs, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if err := appstorekit.AuditRLSMigrations(AppExternalPortalSchemaName, migs, AppExternalPortalTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}

	manifest, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2(embeddedManifest): %v", err)
	}

	routeSet := make(map[string]bool, len(manifest.PublicRoutes))
	for _, r := range manifest.PublicRoutes {
		routeSet[r] = true
	}
	for _, wantPath := range []string{"/portal", "/api/portal", "/api/disputes", "/api/comments", "/api/signoff"} {
		if !routeSet[wantPath] {
			t.Fatalf("publicRoutes missing %q: %+v", wantPath, manifest.PublicRoutes)
		}
	}

	for _, s := range manifest.UISlots {
		if s.Props["mobile_fallback"] != "tone_ir_compact" {
			t.Fatalf("slot %s expected mobile_fallback=tone_ir_compact, got %v", s.ID, s.Props["mobile_fallback"])
		}
		if s.Props["tone_ir_endpoint"] != "/api/v1/ext/routes/ext-external-portal/mobile/summary" {
			t.Fatalf("slot %s unexpected tone_ir_endpoint: %v", s.ID, s.Props["tone_ir_endpoint"])
		}
	}
}

func TestPortalCrossTenantIsolation_GuestTokenBinding_AndPublicRoutes(t *testing.T) {
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	tenantA := testTenantMemberPrincipal("usr_a", "org_alpha", "sp_sales")
	tenantB := testTenantMemberPrincipal("usr_b", "org_beta", "sp_sales")
	tenantASpace2 := testTenantMemberPrincipal("usr_a2", "org_alpha", "sp_procurement")

	// Tenant A creates a portal link.
	resA := invokeToolAs(t, plug, tenantA, ToolPortalCreateLink, map[string]any{
		"doc_no":       "DZ-ALPHA-001",
		"title":        "Alpha Monthly Statement",
		"partner_name": "Alpha Customer Ltd.",
		"line_items":   []map[string]any{{"line_id": "L1", "name": "Servo", "qty": 10, "cost_price": 50}},
	})
	if resA.IsError {
		t.Fatalf("tenantA create_link failed: %s", resA.Content)
	}
	var createdA struct {
		PortalID   string `json:"portal_id"`
		OrgID      string `json:"org_id"`
		SpaceID    string `json:"space_id"`
		Token      string `json:"token"`
		PublicPath string `json:"public_path"`
	}
	_ = json.Unmarshal(resA.Data, &createdA)
	if createdA.OrgID != "org_alpha" || createdA.SpaceID != "sp_sales" {
		t.Fatalf("expected org_alpha/sp_sales on created portal, got %+v", createdA)
	}
	if !strings.HasPrefix(createdA.PublicPath, "/public/ext/ext-external-portal/portal?token=") {
		t.Fatalf("unexpected public_path: %q", createdA.PublicPath)
	}

	// Verify HMAC guest token binds (org_id, space_id).
	claims, err := plug.signer.Verify(createdA.Token)
	if err != nil {
		t.Fatalf("Verify guest token: %v", err)
	}
	if claims.OrgID != "org_alpha" || claims.SpaceID != "sp_sales" {
		t.Fatalf("guest token claims missing tenant binding: %+v", claims)
	}

	// Tampering oid inside token payload must fail HMAC verification (401).
	parts := strings.SplitN(createdA.Token, ".", 2)
	tamperedClaims := claims
	tamperedClaims.OrgID = "org_beta"
	rawTampered, _ := json.Marshal(tamperedClaims)
	tamperedToken := base64.RawURLEncoding.EncodeToString(rawTampered) + "." + parts[1]
	rTamper := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodGet,
		Path:    "/public/ext/ext-external-portal/api/portal",
		Headers: map[string]string{"X-Portal-Token": tamperedToken},
	})
	if rTamper.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered tenant token expected 401, got %d", rTamper.StatusCode)
	}

	// Tenant B and Tenant A (other space) MUST NOT see or mutate Tenant A's portal.
	for _, intruder := range []extsdk.Principal{tenantB, tenantASpace2} {
		listRes := invokeInternalHTTP(t, plug, intruder, http.MethodGet, "/portals", "", nil)
		if listRes.StatusCode != http.StatusOK {
			t.Fatalf("intruder list expected 200 empty, got %d", listRes.StatusCode)
		}
		if strings.Contains(string(listRes.Body), createdA.PortalID) || strings.Contains(string(listRes.Body), "DZ-ALPHA-001") {
			t.Fatalf("TENANT LEAK: %s/%s saw Tenant A portal: %s", intruder.OrgID, intruder.SpaceSlug, string(listRes.Body))
		}

		getRes := invokeInternalHTTP(t, plug, intruder, http.MethodGet, "/portals/"+createdA.PortalID, "", nil)
		if getRes.StatusCode != http.StatusNotFound {
			t.Fatalf("intruder GET /portals/{id} expected 404, got %d", getRes.StatusCode)
		}

		revRes := invokeInternalHTTP(t, plug, intruder, http.MethodPost, "/portals/"+createdA.PortalID+"/revoke", "", map[string]any{"reason": "hijack"})
		if revRes.StatusCode != http.StatusNotFound {
			t.Fatalf("intruder POST revoke expected 404, got %d", revRes.StatusCode)
		}

		wTool := invokeToolAs(t, plug, intruder, ToolPortalAddInternalWhisper, map[string]any{
			"portal_id": createdA.PortalID,
			"message":   "cross-tenant whisper",
		})
		if !wTool.IsError {
			t.Fatalf("intruder tool add_internal_whisper should fail")
		}
	}

	// Public guest prefix `/public/ext/ext-external-portal/*` works WITHOUT FDBase principal for guest routes...
	rPubHTML := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/public/ext/ext-external-portal/portal",
		Query:  "token=" + url.QueryEscape(createdA.Token),
	})
	if rPubHTML.StatusCode != http.StatusOK {
		t.Fatalf("public GET /portal expected 200, got %d", rPubHTML.StatusCode)
	}

	dispBody, _ := json.Marshal(ExternalDisputeInput{LineID: "L1", Author: "Guest", Reason: "Qty diff"})
	rPubDisp := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/public/ext/ext-external-portal/api/disputes",
		Headers: map[string]string{"X-Portal-Token": createdA.Token},
		Body:    dispBody,
	})
	if rPubDisp.StatusCode != http.StatusCreated {
		t.Fatalf("public POST /api/disputes expected 201, got %d: %s", rPubDisp.StatusCode, string(rPubDisp.Body))
	}

	cmtBody, _ := json.Marshal(ExternalCommentInput{Author: "Guest", Kind: "receipt", ReceiptRef: "RCPT-1"})
	rPubCmt := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/public/ext/ext-external-portal/api/comments",
		Headers: map[string]string{"X-Portal-Token": createdA.Token},
		Body:    cmtBody,
	})
	if rPubCmt.StatusCode != http.StatusCreated {
		t.Fatalf("public POST /api/comments expected 201, got %d: %s", rPubCmt.StatusCode, string(rPubCmt.Body))
	}

	signBody, _ := json.Marshal(ExternalSignoffInput{SignerName: "Partner CFO"})
	rPubSign := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/public/ext/ext-external-portal/api/signoff",
		Headers: map[string]string{"X-Portal-Token": createdA.Token},
		Body:    signBody,
	})
	if rPubSign.StatusCode != http.StatusOK {
		t.Fatalf("public POST /api/signoff expected 200, got %d: %s", rPubSign.StatusCode, string(rPubSign.Body))
	}

	// ...and MUST strictly block internal routes under `/public/ext/ext-external-portal/*` with 403!
	for _, blockedPath := range []string{
		"/public/ext/ext-external-portal/portals",
		"/public/ext/ext-external-portal/disputes",
		"/public/ext/ext-external-portal/mobile/summary",
		"/public/ext/ext-external-portal/settings",
	} {
		rBlocked := invokeInternalHTTP(t, plug, tenantA, http.MethodGet, blockedPath, "", nil)
		if rBlocked.StatusCode != http.StatusForbidden {
			t.Fatalf("public prefix %s expected 403, got %d", blockedPath, rBlocked.StatusCode)
		}
	}
}

func TestPortalRBAC_ToolsSettingsAndMobileSummaryToneIR(t *testing.T) {
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	member := testTenantMemberPrincipal("usr_mem", "org_1", "sp_sales")
	viewer := extsdk.Principal{UserID: "usr_view", OrgID: "org_1", SpaceSlug: "sp_sales", Role: extsdk.RoleViewer}
	admin := testAdminPrincipal("usr_adm", "org_1", "sp_sales")
	otherTenant := testTenantMemberPrincipal("usr_other", "org_2", "sp_sales")
	pub := extsdk.DerivePublicChannelPrincipal(admin, "sp_sales", nil)

	// 1. Tool RBAC: viewer and public channel MUST be rejected on write tools; missing tenant rejected.
	for _, tc := range []struct {
		name string
		p    extsdk.Principal
	}{
		{"viewer", viewer},
		{"public_channel", pub},
		{"empty_principal", extsdk.Principal{}},
		{"missing_space", extsdk.Principal{UserID: "u1", OrgID: "org_1", Role: extsdk.RoleMember}},
	} {
		r := invokeToolAs(t, plug, tc.p, ToolPortalCreateLink, map[string]any{
			"doc_no":       "DENY-01",
			"partner_name": "Denied Co",
		})
		if !r.IsError {
			t.Fatalf("expected create_link denied for %s", tc.name)
		}
	}

	// 2. Settings RBAC: PUT /settings requires admin/owner (viewer, member, pub -> 403).
	for _, p := range []extsdk.Principal{viewer, member, pub} {
		r := invokeInternalHTTP(t, plug, p, http.MethodPut, "/settings", "", map[string]any{"default_ttl_hours": 72})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("PUT /settings expected 403 for role=%s pub=%v, got %d", p.Role, p.IsPublicChannelPrincipal(), r.StatusCode)
		}
	}
	rAdminSet := invokeInternalHTTP(t, plug, admin, http.MethodPut, "/settings", "", map[string]any{"default_ttl_hours": 72})
	if rAdminSet.StatusCode != http.StatusOK {
		t.Fatalf("admin PUT /settings expected 200, got %d: %s", rAdminSet.StatusCode, string(rAdminSet.Body))
	}

	// 3. Mobile Tone IR: unauth -> 401, pub -> 403, POST -> 405, empty state valid Tone IR.
	if r := invokeInternalHTTP(t, plug, extsdk.Principal{}, http.MethodGet, "/mobile/summary", "", nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /mobile/summary expected 401, got %d", r.StatusCode)
	}
	if r := invokeInternalHTTP(t, plug, pub, http.MethodGet, "/mobile/summary", "", nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("pub GET /mobile/summary expected 403, got %d", r.StatusCode)
	}
	if r := invokeInternalHTTP(t, plug, member, http.MethodPost, "/mobile/summary", "", nil); r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /mobile/summary expected 405, got %d", r.StatusCode)
	}
	emptyRes := invokeInternalHTTP(t, plug, viewer, http.MethodGet, "/api/v1/ext/routes/ext-external-portal/mobile/summary", "", nil)
	if emptyRes.StatusCode != http.StatusOK {
		t.Fatalf("viewer empty GET /mobile/summary expected 200, got %d: %s", emptyRes.StatusCode, string(emptyRes.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(emptyRes.Body); err != nil {
		t.Fatalf("empty mobile Tone IR invalid: %v\nbody=%s", err, string(emptyRes.Body))
	}

	// 4. Seed portal with XSS payloads + internal whisper in org_1, and another portal in org_2.
	created := invokeToolAs(t, plug, member, ToolPortalCreateLink, map[string]any{
		"doc_no":       "DZ-MOB-01",
		"title":        `月结对账 <script>alert(1)</script> onclick=evil()`,
		"partner_name": `客户 javascript:steal()`,
		"currency":     "CNY",
		"total_amount": "12000.00",
	})
	if created.IsError {
		t.Fatalf("create_link failed: %s", created.Content)
	}
	var cOut struct {
		PortalID string `json:"portal_id"`
	}
	_ = json.Unmarshal(created.Data, &cOut)
	const secretWhisper = "TOP_SECRET_WHISPER_NEVER_IN_MOBILE"
	_ = invokeToolAs(t, plug, member, ToolPortalAddInternalWhisper, map[string]any{
		"portal_id": cOut.PortalID,
		"message":   secretWhisper,
	})
	_ = invokeToolAs(t, plug, otherTenant, ToolPortalCreateLink, map[string]any{
		"doc_no":       "ORG2-SECRET-DOC",
		"partner_name": "ORG2_SECRET_PARTNER",
	})

	sumRes := invokeInternalHTTP(t, plug, viewer, http.MethodGet, "/mobile/summary", "", nil)
	if sumRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary expected 200, got %d: %s", sumRes.StatusCode, string(sumRes.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(sumRes.Body); err != nil {
		t.Fatalf("populated mobile Tone IR invalid: %v\nbody=%s", err, string(sumRes.Body))
	}
	body := string(sumRes.Body)
	if !strings.Contains(body, "DZ-MOB-01") {
		t.Fatalf("expected DZ-MOB-01 in mobile summary, got %s", body)
	}
	for _, forbidden := range []string{"<script>", "onclick=", "javascript:", secretWhisper, "ORG2-SECRET-DOC", "ORG2_SECRET_PARTNER"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(forbidden)) {
			t.Fatalf("XSS/isolation leak %q in mobile summary: %s", forbidden, body)
		}
	}

	// Ensure context cancellation & signer nil checks work cleanly.
	if _, err := plug.store.GetInternalStatus(context.Background(), appstorekit.TenantScope{}, cOut.PortalID); !errors.Is(err, appstorekit.ErrMissingTenantScope) {
		t.Fatalf("expected ErrMissingTenantScope on empty TenantScope, got %v", err)
	}
}

func TestMobileSummaryToneIRV2(t *testing.T) {
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	viewer := extsdk.Principal{UserID: "usr_view", OrgID: "org_v2", SpaceSlug: "sp_sales", Role: extsdk.RoleViewer}

	// Default and ?schema=v1 return tone.blocks/v1 and pass extsdk.ValidateToneIRDocument.
	for _, query := range []string{"", "schema=v1"} {
		res := invokeInternalHTTP(t, plug, viewer, http.MethodGet, "/mobile/summary", query, nil)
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

	// ?schema=v2 returns tone.blocks/v2 with non-nil data_query and action_submit and passes extsdk.ValidateToneIRDocument.
	v2Res := invokeInternalHTTP(t, plug, viewer, http.MethodGet, "/mobile/summary", "schema=v2", nil)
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
