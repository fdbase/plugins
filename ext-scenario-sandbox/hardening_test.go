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

func invokeRawHTTP(t *testing.T, plug *Plugin, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	rawParams, _ := json.Marshal(req)
	rawRes, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodHTTPInvoke, rawParams)
	if rpcErr != nil {
		t.Fatalf("HTTP dispatch %s %s failed: %v", req.Method, req.Path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(rawRes, &out); err != nil {
		t.Fatalf("unmarshal HTTPInvokeResult: %v", err)
	}
	return out
}

func TestSandboxHardening_FailClosed_RBAC_TenantIsolation_MobileToneIR(t *testing.T) {
	// 1. Fail-closed DB boot without DSN or DevEphemeral
	if _, err := NewPlugin(Config{Now: fixedNow}); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired on fail-closed boot, got %v", err)
	}

	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()

	adminA := extsdk.Principal{UserID: "admin_a", OrgID: "org_a", SpaceSlug: "sp_a", Role: extsdk.RoleAdmin}
	memberA := extsdk.Principal{UserID: "member_a", OrgID: "org_a", SpaceSlug: "sp_a", Role: extsdk.RoleMember}
	viewerA := extsdk.Principal{UserID: "viewer_a", OrgID: "org_a", SpaceSlug: "sp_a", Role: extsdk.RoleViewer}
	pubA := extsdk.DerivePublicChannelPrincipal(memberA, "sp_a", nil)
	memberB := extsdk.Principal{UserID: "member_b", OrgID: "org_b", SpaceSlug: "sp_b", Role: extsdk.RoleMember}

	// 2. Unauthenticated rejected with 401
	if res := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/baselines",
	}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /baselines expected 401, got %d", res.StatusCode)
	}

	// 3. RBAC: POST/PUT /config requires admin/owner (member, viewer, public channel -> 403)
	for _, tc := range []struct {
		name string
		p    extsdk.Principal
	}{
		{"member", memberA},
		{"viewer", viewerA},
		{"public_channel", pubA},
	} {
		res := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
			Principal: tc.p,
			Method:    http.MethodPost,
			Path:      "/config",
			Body:      json.RawMessage(`{"healthy_margin_bps":1400}`),
		})
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /config expected 403, got %d: %s", tc.name, res.StatusCode, string(res.Body))
		}
	}
	if res := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
		Principal: adminA,
		Method:    http.MethodPost,
		Path:      "/config",
		Body:      json.RawMessage(`{"healthy_margin_bps":1400}`),
	}); res.StatusCode != http.StatusOK {
		t.Fatalf("admin POST /config expected 200, got %d: %s", res.StatusCode, string(res.Body))
	}

	// 4. RBAC: writes reject viewer & public channel with 403
	for _, tc := range []struct {
		name string
		p    extsdk.Principal
	}{
		{"viewer", viewerA},
		{"public_channel", pubA},
	} {
		if res := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
			Principal: tc.p,
			Method:    http.MethodPost,
			Path:      "/baselines",
			Body:      json.RawMessage(`{"name":"blocked","revenue":"100000"}`),
		}); res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /baselines expected 403, got %d", tc.name, res.StatusCode)
		}
		if res := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
			Principal: tc.p,
			Method:    http.MethodPost,
			Path:      "/demo",
			Body:      json.RawMessage(`{}`),
		}); res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /demo expected 403, got %d", tc.name, res.StatusCode)
		}
	}

	// 5. Cross-tenant isolation + XSS sanitization in GET /mobile/summary
	createA := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberA,
		Method:    http.MethodPost,
		Path:      "/baselines",
		Body:      json.RawMessage(`{"name":"Tenant A 基线","revenue":"1000000.00","unit_cost":"600000.00","fixed_overhead":"100000.00","starting_cash":"300000.00"}`),
	})
	if createA.StatusCode != http.StatusOK {
		t.Fatalf("memberA POST /baselines failed: %d %s", createA.StatusCode, string(createA.Body))
	}
	var baseOut struct {
		Baseline BaselineModel `json:"baseline"`
	}
	_ = json.Unmarshal(createA.Body, &baseOut)

	simA := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberA,
		Method:    http.MethodPost,
		Path:      "/simulate",
		Body:      json.RawMessage(`{"baseline_id":"` + baseOut.Baseline.ID + `","scenario_name":"提价 <script>alert(1)</script> javascript:xss()","save_snapshot":true,"shock":{"price_change_bps":300}}`),
	})
	if simA.StatusCode != http.StatusOK {
		t.Fatalf("memberA POST /simulate failed: %d %s", simA.StatusCode, string(simA.Body))
	}

	// Tenant B MUST NOT see Tenant A's baseline or snapshot!
	listB := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberB,
		Method:    http.MethodGet,
		Path:      "/baselines",
	})
	if listB.StatusCode != http.StatusOK {
		t.Fatalf("memberB GET /baselines failed: %d", listB.StatusCode)
	}
	var bOut struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(listB.Body, &bOut)
	if bOut.Count != 0 {
		t.Fatalf("cross-tenant leak! memberB saw %d baselines", bOut.Count)
	}

	// GET /mobile/summary returns sanitized Tone IR
	mobA := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
		Principal: viewerA,
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-scenario-sandbox/mobile/summary",
	})
	if mobA.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary expected 200, got %d: %s", mobA.StatusCode, string(mobA.Body))
	}
	if strings.Contains(string(mobA.Body), "<script>") || strings.Contains(string(mobA.Body), "javascript:") {
		t.Fatalf("XSS leaked into sandbox mobile summary: %s", string(mobA.Body))
	}
	var doc appstorekit.ToneIRDocument
	if err := json.Unmarshal(mobA.Body, &doc); err != nil {
		t.Fatalf("unmarshal ToneIRDocument: %v", err)
	}
	if doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV1 || doc.Root == nil || len(doc.Root.Children) < 2 {
		t.Fatalf("unexpected ToneIRDocument: %+v", doc)
	}
}

func TestMobileSummaryToneIRV2(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()

	viewer := extsdk.Principal{UserID: "viewer_v2", OrgID: "org_v2", SpaceSlug: "sp_a", Role: extsdk.RoleViewer}

	for _, query := range []string{"", "schema=v1"} {
		res := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
			Principal: viewer,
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

	v2Res := invokeRawHTTP(t, plug, wireclient.HTTPInvokeParams{
		Principal: viewer,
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
