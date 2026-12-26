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

func invokeLedgerHTTPRaw(t *testing.T, p *Plugin, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	rawParams, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal http params: %v", err)
	}
	resRaw, rpcErr := p.Dispatch(context.Background(), wireclient.MethodHTTPInvoke, rawParams)
	if rpcErr != nil {
		t.Fatalf("http.invoke %s %s rpcErr: %v", req.Method, req.Path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(resRaw, &out); err != nil {
		t.Fatalf("unmarshal http result: %v", err)
	}
	return out
}

func TestLedgerFailClosedBoot_RequiresDSNOrDevEphemeral(t *testing.T) {
	_, err := NewPlugin(Config{Now: fixedNow})
	if err == nil {
		t.Fatal("expected fail-closed error when neither DatabaseURL nor DevEphemeral is set")
	}
	if !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired, got: %v", err)
	}
}

func TestLedgerRBAC_AndCrossTenantIsolation(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()

	tenantAEditor := extsdk.Principal{
		UserID:    "usr-a-editor",
		OrgID:     "org-alpha",
		SpaceSlug: "space-fin",
		Role:      extsdk.RoleMember,
	}
	tenantAAdmin := extsdk.Principal{
		UserID:    "usr-a-admin",
		OrgID:     "org-alpha",
		SpaceSlug: "space-fin",
		Role:      extsdk.RoleAdmin,
	}
	tenantAViewer := extsdk.Principal{
		UserID:    "usr-a-viewer",
		OrgID:     "org-alpha",
		SpaceSlug: "space-fin",
		Role:      extsdk.RoleViewer,
	}
	publicChannel := extsdk.DerivePublicChannelPrincipal(tenantAEditor, "space-fin", nil)
	tenantBAdmin := extsdk.Principal{
		UserID:    "usr-b-admin",
		OrgID:     "org-beta",
		SpaceSlug: "space-fin",
		Role:      extsdk.RoleAdmin,
	}

	// 1. Unauthenticated read rejected with 401
	unauth := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/summary",
	})
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated GET /summary, got %d", unauth.StatusCode)
	}

	// 2. Viewer cannot record usage (403); public channel cannot record usage (403)
	for _, tc := range []struct {
		name string
		p    extsdk.Principal
	}{
		{"viewer", tenantAViewer},
		{"public_channel", publicChannel},
	} {
		res := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
			Method:    http.MethodPost,
			Path:      "/usage",
			Principal: tc.p,
			Body:      json.RawMessage(`{"model":"deepseek-chat","cost":"10.00"}`),
		})
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /usage expected 403, got %d (%s)", tc.name, res.StatusCode, string(res.Body))
		}
	}

	// 3. Regular member CANNOT mutate settings, pricing, or budgets (admin-only -> 403)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/settings", `{"hourly_rate":"250.00"}`},
		{http.MethodPost, "/pricing", `{"model":"custom-x","currency":"CNY","input_cents_per_1m":100,"output_cents_per_1m":200}`},
		{http.MethodPost, "/budgets", `{"scope_type":"global","period_month":"2026-12","hard_cap":"100.00"}`},
	} {
		res := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
			Method:    tc.method,
			Path:      tc.path,
			Principal: tenantAEditor,
			Body:      json.RawMessage(tc.body),
		})
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("member %s %s expected 403, got %d", tc.method, tc.path, res.StatusCode)
		}
	}

	// 4. Member CAN record usage, Admin CAN set budget/pricing/settings
	recRes := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/usage",
		Principal: tenantAEditor,
		Body:      json.RawMessage(`{"idempotency_key":"k-1","occurred_at":"2026-12-10T09:00:00Z","department":"<script>alert(1)</script>研发部","employee":"张三","model":"deepseek-chat","cost":"88.00","saved_minutes":120}`),
	})
	if recRes.StatusCode != http.StatusOK {
		t.Fatalf("member POST /usage expected 200, got %d (%s)", recRes.StatusCode, string(recRes.Body))
	}
	budRes := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/budgets",
		Principal: tenantAAdmin,
		Body:      json.RawMessage(`{"scope_type":"global","period_month":"2026-12","hard_cap":"500.00"}`),
	})
	if budRes.StatusCode != http.StatusOK {
		t.Fatalf("admin POST /budgets expected 200, got %d (%s)", budRes.StatusCode, string(budRes.Body))
	}

	// 5. Cross-tenant isolation: Tenant B sees ZERO events & ZERO budgets from Tenant A
	bSumRes := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/summary",
		Query:     "period_month=2026-12",
		Principal: tenantBAdmin,
	})
	if bSumRes.StatusCode != http.StatusOK {
		t.Fatalf("tenant B GET /summary expected 200, got %d", bSumRes.StatusCode)
	}
	var bSum SummaryResult
	if err := json.Unmarshal(bSumRes.Body, &bSum); err != nil {
		t.Fatalf("unmarshal tenant B summary: %v", err)
	}
	if bSum.TotalTasks != 0 || bSum.TotalCostCents != 0 {
		t.Fatalf("cross-tenant leak detected in tenant B summary: %+v", bSum)
	}

	bBudRes := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/budgets",
		Principal: tenantBAdmin,
	})
	var bBud struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(bBudRes.Body, &bBud)
	if bBud.Count != 0 {
		t.Fatalf("cross-tenant budget leak in tenant B: count=%d", bBud.Count)
	}

	// 6. Mobile Tone IR endpoint returns sanitized tone.blocks/v1 for Tenant A (including viewer)
	mobRes := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-ai-ledger/mobile/summary",
		Query:     "period_month=2026-12",
		Principal: tenantAViewer,
	})
	if mobRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary expected 200, got %d (%s)", mobRes.StatusCode, string(mobRes.Body))
	}
	bodyStr := string(mobRes.Body)
	if strings.Contains(bodyStr, "<script>") {
		t.Fatalf("mobile summary failed to sanitize HTML/script payload: %s", bodyStr)
	}
	var doc appstorekit.ToneIRDocument
	if err := json.Unmarshal(mobRes.Body, &doc); err != nil {
		t.Fatalf("unmarshal ToneIRDocument: %v", err)
	}
	if doc.SchemaVersion != "tone.blocks/v1" || doc.Root == nil || len(doc.Root.Children) < 3 {
		t.Fatalf("unexpected ToneIRDocument: %+v", doc)
	}

	// Tenant B mobile summary must stay empty (no leak)
	mobB := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Query:     "period_month=2026-12",
		Principal: tenantBAdmin,
	})
	if mobB.StatusCode != http.StatusOK || strings.Contains(string(mobB.Body), "研发部") {
		t.Fatalf("tenant B mobile summary leaked tenant A data: status=%d body=%s", mobB.StatusCode, string(mobB.Body))
	}
}

func TestMobileSummaryToneIRV2(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()

	viewer := extsdk.Principal{
		UserID:    "usr-v2-viewer",
		OrgID:     "org-v2",
		SpaceSlug: "space-fin",
		Role:      extsdk.RoleViewer,
	}

	for _, query := range []string{"period_month=2026-12", "period_month=2026-12&schema=v1"} {
		res := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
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

	v2Res := invokeLedgerHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Query:     "period_month=2026-12&schema=v2",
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
