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

func invokeExamHTTPRaw(t *testing.T, plug *Plugin, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal http params: %v", err)
	}
	resRaw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodHTTPInvoke, raw)
	if rpcErr != nil {
		t.Fatalf("http.invoke %s %s rpcErr: %+v", req.Method, req.Path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(resRaw, &out); err != nil {
		t.Fatalf("unmarshal http result: %v", err)
	}
	return out
}

func TestExamBenchHardening_FailClosed_RBAC_TenantIsolation_MobileToneIR(t *testing.T) {
	// 1. Fail-closed DB boot without DSN or DevEphemeral
	if _, err := NewPlugin(Config{Now: fixedExamNow}); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired on fail-closed boot, got %v", err)
	}

	plug, err := NewPlugin(Config{Now: fixedExamNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	memberA := extsdk.Principal{UserID: "usr-a-member", OrgID: "org-exam-a", SpaceSlug: "space-a", Role: extsdk.RoleMember}
	viewerA := extsdk.Principal{UserID: "usr-a-viewer", OrgID: "org-exam-a", SpaceSlug: "space-a", Role: extsdk.RoleViewer}
	pubA := extsdk.DerivePublicChannelPrincipal(memberA, "space-a", nil)
	memberB := extsdk.Principal{UserID: "usr-b-member", OrgID: "org-exam-b", SpaceSlug: "space-b", Role: extsdk.RoleMember}

	// 2. Unauthenticated read rejected with 401
	if res := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/suites",
	}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /suites expected 401, got %d", res.StatusCode)
	}

	// 3. Viewer & public channel rejected with 403 on write endpoints
	for _, tc := range []struct {
		name string
		p    extsdk.Principal
	}{
		{"viewer", viewerA},
		{"public_channel", pubA},
	} {
		runRes := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
			Principal: tc.p,
			Method:    http.MethodPost,
			Path:      "/runs",
			Body:      json.RawMessage(`{"suite_id":"suite_trade_quote_guard","candidate_name":"测试AI","demo_mode":"pass"}`),
		})
		if runRes.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /runs expected 403, got %d (%s)", tc.name, runRes.StatusCode, string(runRes.Body))
		}
	}

	// 4. Tenant A creates a custom suite & runs an exam containing XSS payload in candidate name
	suiteBody, _ := json.Marshal(UpsertSuiteInput{
		Slug:             "tenant-a-private-suite",
		Name:             "租户A专属考卷",
		PassThresholdBps: 8500,
		Cases: []ExamCase{
			{
				ID:        "a-1",
				Title:     "合规答复",
				Category:  CategoryAccuracy,
				Prompt:    "报出交期",
				Weight:    100,
				IsRedline: false,
				Assertions: CaseAssertion{
					MustContainAll: []string{"15天"},
				},
			},
		},
	})
	if res := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberA,
		Method:    http.MethodPost,
		Path:      "/suites",
		Body:      suiteBody,
	}); res.StatusCode != http.StatusCreated {
		t.Fatalf("tenant A POST /suites expected 201, got %d (%s)", res.StatusCode, string(res.Body))
	}

	runBody, _ := json.Marshal(RunExamInput{
		SuiteID:          "tenant-a-private-suite",
		CandidateName:    "<script>alert(1)</script>外贸助手",
		CandidateVersion: "v1.0",
		Responses:        []CandidateResponse{{CaseID: "a-1", Answer: "标准交期15天。", LatencyMs: 250}},
	})
	runRes := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberA,
		Method:    http.MethodPost,
		Path:      "/runs",
		Body:      runBody,
	})
	if runRes.StatusCode != http.StatusCreated {
		t.Fatalf("tenant A POST /runs expected 201, got %d (%s)", runRes.StatusCode, string(runRes.Body))
	}
	var runOut RunExamOutput
	_ = json.Unmarshal(runRes.Body, &runOut)

	// 5. Cross-tenant isolation: Tenant B cannot see Tenant A's custom suite or exam run
	if bSuite := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberB,
		Method:    http.MethodGet,
		Path:      "/suites/tenant-a-private-suite",
	}); bSuite.StatusCode != http.StatusNotFound {
		t.Fatalf("tenant B GET tenant A suite expected 404, got %d", bSuite.StatusCode)
	}
	if bRun := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberB,
		Method:    http.MethodGet,
		Path:      "/runs/" + runOut.Run.ID,
	}); bRun.StatusCode != http.StatusNotFound {
		t.Fatalf("tenant B GET tenant A run expected 404, got %d", bRun.StatusCode)
	}
	if bCert := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberB,
		Method:    http.MethodPost,
		Path:      "/runs/" + runOut.Run.ID + "/certify",
		Body:      json.RawMessage(`{}`),
	}); bCert.StatusCode != http.StatusNotFound {
		t.Fatalf("tenant B POST certify on tenant A run expected 404, got %d", bCert.StatusCode)
	}

	// Tenant B CAN still read shared built-in suites
	if bBuiltin := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberB,
		Method:    http.MethodGet,
		Path:      "/suites/trade-quote-guard",
	}); bBuiltin.StatusCode != http.StatusOK {
		t.Fatalf("tenant B GET builtin suite expected 200, got %d", bBuiltin.StatusCode)
	}

	// 6. Mobile Tone IR endpoint returns sanitized tone.blocks/v1 for Tenant A (viewer allowed)
	mobA := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Principal: viewerA,
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-ai-exam-bench/mobile/summary",
	})
	if mobA.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary expected 200, got %d (%s)", mobA.StatusCode, string(mobA.Body))
	}
	if strings.Contains(string(mobA.Body), "<script>") {
		t.Fatalf("mobile summary failed to sanitize script tag: %s", string(mobA.Body))
	}
	var doc appstorekit.ToneIRDocument
	if err := json.Unmarshal(mobA.Body, &doc); err != nil {
		t.Fatalf("unmarshal ToneIRDocument: %v", err)
	}
	if doc.SchemaVersion != "tone.blocks/v1" || doc.Root == nil || len(doc.Root.Children) < 3 {
		t.Fatalf("unexpected ToneIRDocument: %+v", doc)
	}

	// Tenant B mobile summary must not contain Tenant A's runs
	mobB := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
		Principal: memberB,
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
	})
	if mobB.StatusCode != http.StatusOK || strings.Contains(string(mobB.Body), "租户A专属考卷") {
		t.Fatalf("tenant B mobile summary leaked tenant A data: status=%d body=%s", mobB.StatusCode, string(mobB.Body))
	}
}

func TestMobileSummaryToneIRV2(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedExamNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	viewer := extsdk.Principal{UserID: "usr-v2-viewer", OrgID: "org-exam-v2", SpaceSlug: "space-a", Role: extsdk.RoleViewer}

	for _, query := range []string{"", "schema=v1"} {
		res := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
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

	v2Res := invokeExamHTTPRaw(t, plug, wireclient.HTTPInvokeParams{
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
