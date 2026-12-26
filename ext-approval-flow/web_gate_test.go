package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func testMemberPrincipal(userID string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      "org_demo",
		Role:       extsdk.RoleMember,
		SpaceSlug:  "ops",
		SpaceRoles: map[string]string{"ops": "write"},
	}
}

func testViewerPrincipal(userID string) extsdk.Principal {
	return extsdk.Principal{
		UserID:    userID,
		OrgID:     "org_demo",
		Role:      extsdk.RoleViewer,
		SpaceSlug: "ops",
	}
}

func invokeWireHTTP(t *testing.T, p *Plugin, params wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	rawParams, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal HTTPInvokeParams: %v", err)
	}
	rawRes, rpcErr := p.Dispatch(context.Background(), wireclient.MethodHTTPInvoke, rawParams)
	if rpcErr != nil {
		t.Fatalf("http.invoke RPC error: %+v", rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(rawRes, &out); err != nil {
		t.Fatalf("unmarshal HTTPInvokeResult: %v", err)
	}
	return out
}

func invokeInternalHTTP(t *testing.T, p *Plugin, principal extsdk.Principal, method, path, query string, body any) wireclient.HTTPInvokeResult {
	t.Helper()
	var rawBody json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rawBody = b
	}
	return invokeWireHTTP(t, p, wireclient.HTTPInvokeParams{
		Principal: principal,
		Method:    method,
		Path:      path,
		Query:     query,
		Body:      rawBody,
	})
}

func TestWebStaticAssetsServing_AndSecurityAndToneUIGates(t *testing.T) {
	plug := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)))
	member := testMemberPrincipal("usr_alice")

	// 1. Serving /apps/ext-approval-flow/* via http.invoke
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-approval-flow", "text/html", "no-cache"},
		{"/apps/ext-approval-flow/index.html", "text/html", "no-cache"},
		{"/apps/ext-approval-flow/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-approval-flow/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-approval-flow/app.js", "text/javascript", "public, max-age=300"},
	} {
		res := invokeInternalHTTP(t, plug, member, http.MethodGet, tc.path, "", nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", tc.path, res.StatusCode)
		}
		if !strings.HasPrefix(res.Headers["Content-Type"], tc.mime) {
			t.Fatalf("GET %s expected Content-Type %s*, got %q", tc.path, tc.mime, res.Headers["Content-Type"])
		}
		if res.Headers["Cache-Control"] != tc.cc {
			t.Fatalf("GET %s expected Cache-Control %q, got %q", tc.path, tc.cc, res.Headers["Cache-Control"])
		}
		if res.Headers[internalTransparentHeader] != "text" {
			t.Fatalf("GET %s missing transparent text marker header", tc.path)
		}
	}

	// HEAD allowed, POST rejected with 405
	if headRes := invokeInternalHTTP(t, plug, member, http.MethodHead, "/apps/ext-approval-flow/index.html", "", nil); headRes.StatusCode != http.StatusOK {
		t.Fatalf("HEAD index.html expected 200, got %d", headRes.StatusCode)
	}
	if postRes := invokeInternalHTTP(t, plug, member, http.MethodPost, "/apps/ext-approval-flow/index.html", "", nil); postRes.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST index.html expected 405, got %d", postRes.StatusCode)
	}

	// Path traversal MUST fail closed with 404
	for _, badPath := range []string{
		"/apps/ext-approval-flow/../main.go",
		"/apps/ext-approval-flow/..\\main.go",
		"/apps/ext-approval-flow/sub/index.html",
		"/apps/ext-approval-flow/does-not-exist.js",
	} {
		trav := invokeInternalHTTP(t, plug, member, http.MethodGet, badPath, "", nil)
		if trav.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, trav.StatusCode)
		}
	}

	// 2. Total gzip size budget STRICTLY <= 35 KiB
	infos, totalGzip, err := MeasureEmbeddedWebAssets()
	if err != nil {
		t.Fatalf("MeasureEmbeddedWebAssets: %v", err)
	}
	if len(infos) < 4 {
		t.Fatalf("expected >= 4 embedded web assets, got %d", len(infos))
	}
	if totalGzip > MaxWebAssetsGzipBytes {
		t.Fatalf("embedded web assets gzip size %d exceeds %d byte budget (35 KiB)", totalGzip, MaxWebAssetsGzipBytes)
	}
	t.Logf("ext-approval-flow/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Tone UI v1.3 + Sandboxed iframe security static checks across all web/* files
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	externalURLRe := regexp.MustCompile(`https?://`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)

	entries, err := fs.ReadDir(embeddedWebFS, "web")
	if err != nil {
		t.Fatalf("read web dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedWebFS, "web/"+e.Name())
		if err != nil {
			t.Fatalf("read web/%s: %v", e.Name(), err)
		}
		text := string(raw)

		if strings.Contains(text, "transition-all") {
			t.Fatalf("web/%s contains forbidden 'transition-all'", e.Name())
		}
		if strings.Contains(text, "document.cookie") {
			t.Fatalf("web/%s contains forbidden 'document.cookie'", e.Name())
		}
		if externalURLRe.MatchString(text) {
			t.Fatalf("web/%s contains forbidden external http(s):// URL", e.Name())
		}
		if e.Name() == "app.js" {
			if directFetchRe.MatchString(text) {
				t.Fatalf("web/app.js must route all API calls via HostRPCClient (found direct fetch())")
			}
			if strings.Contains(text, "innerHTML") {
				t.Fatalf("web/app.js must use XSS-safe DOM node creation instead of innerHTML")
			}
		}
		if e.Name() == "rpc.js" {
			for _, token := range []string{
				"fdbase.shell.rpc",
				"fdbase:rpc-init",
				"api_proxy",
				"get_context",
				"get_theme_state",
				"theme_state_changed",
				"/api/v1/ext/routes/ext-approval-flow",
			} {
				if !strings.Contains(text, token) {
					t.Fatalf("web/rpc.js missing required protocol token %q", token)
				}
			}
		}
		if strings.HasSuffix(e.Name(), ".css") {
			if m := hexColorRe.FindString(text); m != "" {
				t.Fatalf("web/%s contains forbidden hardcoded hex color %q", e.Name(), m)
			}
			for _, m := range fontSizeRe.FindAllStringSubmatch(text, -1) {
				px, _ := strconv.Atoi(m[1])
				if px < 12 {
					t.Fatalf("web/%s has font-size %dpx < 12px minimum", e.Name(), px)
				}
			}
		}
		if e.Name() == "index.html" {
			start := strings.Index(text, `class="approval-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing approval-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("Submit Approval L0 form has %d controls (max 4 allowed)", controls)
			}
		}
	}
}

func TestMigrationsSQLLintAndL2ManifestContract(t *testing.T) {
	migs, err := LoadMigrations()
	if err != nil || len(migs) == 0 {
		t.Fatalf("LoadMigrations failed: err=%v count=%d", err, len(migs))
	}
	if migs[0].Name != "0001_app_approval_flow.sql" {
		t.Fatalf("unexpected first migration name: %q", migs[0].Name)
	}
	sqlText := migs[0].SQL
	lowerSQL := strings.ToLower(sqlText)
	if strings.Contains(lowerSQL, "public.") {
		t.Fatalf("migration must NEVER reference public schema")
	}
	if strings.Contains(lowerSQL, "references ") {
		t.Fatalf("migration must not define cross-schema foreign keys")
	}
	if !strings.Contains(sqlText, "amount_cents BIGINT") || !strings.Contains(sqlText, "margin_bps BIGINT") {
		t.Fatalf("migration must store monetary/margin fields as BIGINT")
	}
	for _, tbl := range AppApprovalFlowTableNames {
		if !strings.Contains(sqlText, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Fatalf("migration missing idempotent table %s", tbl)
		}
	}
	if err := appstorekit.AuditRLSMigrations(AppApprovalFlowSchemaName, migs, AppApprovalFlowTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}

	plug := newTestPlugin(t, nil)
	m := plug.ManifestV2()
	if m.ID != "fdbase.ext-approval-flow" || m.Slug != "ext-approval-flow" || m.Version != "1.0.0" {
		t.Fatalf("unexpected manifest identity: id=%q slug=%q ver=%q", m.ID, m.Slug, m.Version)
	}
	if m.Runtime.Transport != extsdk.TransportUnixSocket || m.Runtime.Endpoint != "" {
		t.Fatalf("unexpected runtime: %+v", m.Runtime)
	}
	if m.Storage == nil || m.Storage.PGIsolation != "app_schema" || m.Storage.SchemaName != AppApprovalFlowSchemaName || m.Storage.MigrationsDir != "./migrations" {
		t.Fatalf("unexpected storage contract: %+v", m.Storage)
	}
	provSet := make(map[string]bool, len(m.Provides))
	for _, p := range m.Provides {
		provSet[p] = true
	}
	for _, req := range []string{
		"cap.approval.flow/v1",
		"http.invoke",
		"http.assets",
		"fdb.tool.provider",
		"tool.approval.upsert_template",
		"tool.approval.submit",
		"tool.approval.decide",
		"tool.approval.list_inbox",
		"tool.approval.get_detail",
		"tool.approval.check_sla_and_audit",
	} {
		if !provSet[req] {
			t.Fatalf("manifest provides missing %q", req)
		}
	}
	if len(m.UISlots) < 2 {
		t.Fatalf("expected >= 2 uiSlots, got %d", len(m.UISlots))
	}
	if err := RunPGMigrations(context.Background(), nil); err == nil {
		t.Fatalf("expected error for nil pgxpool in RunPGMigrations")
	}
}

func TestTransparentHTTPFrameRewrite(t *testing.T) {
	textRes := transparentTextResponse(http.StatusOK, "text/html; charset=utf-8", "<html>ok</html>", map[string]string{"Cache-Control": "no-cache"})
	rawFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": textRes})
	rewritten := rewriteTransparentHTTPFrame(rawFrame)
	var out struct {
		Result struct {
			StatusCode int               `json:"status_code"`
			Headers    map[string]string `json:"headers"`
			BodyText   string            `json:"body_text"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewritten, &out); err != nil {
		t.Fatalf("unmarshal rewritten text frame: %v", err)
	}
	if out.Result.BodyText != "<html>ok</html>" {
		t.Fatalf("unexpected body_text: %q", out.Result.BodyText)
	}
	if _, leaked := out.Result.Headers[internalTransparentHeader]; leaked {
		t.Fatalf("internal transparent header was not stripped")
	}

	binRes := transparentBytesResponse(http.StatusOK, "application/octet-stream", []byte{0xca, 0xfe, 0xba, 0xbe}, nil)
	rawBin, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": binRes})
	rewrittenBin := rewriteTransparentHTTPFrame(rawBin)
	var outBin struct {
		Result struct {
			BodyBase64 string `json:"body_base64"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewrittenBin, &outBin); err != nil || outBin.Result.BodyBase64 != "yv66vg==" {
		t.Fatalf("unexpected binary base64 rewrite: %q err=%v", outBin.Result.BodyBase64, err)
	}
}

func TestRESTRoutesAndAuthIsolation(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
	plug := newTestPlugin(t, clock)

	applicant := testMemberPrincipal("sales_rep")
	salesMgr := testMemberPrincipal("sales_mgr")
	viewer := testViewerPrincipal("usr_view")
	pub := extsdk.DerivePublicChannelPrincipal(applicant, "ops", nil)

	// 1. Healthz
	hz := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-approval-flow/healthz",
	})
	if hz.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 /healthz, got %d", hz.StatusCode)
	}
	var hzBody map[string]any
	_ = json.Unmarshal(hz.Body, &hzBody)
	if hzBody["schema"] != AppApprovalFlowSchemaName || hzBody["storage_mode"] != "memory" {
		t.Fatalf("unexpected healthz metadata: %+v", hzBody)
	}

	// 2. Auth isolation guards
	if res := invokeInternalHTTP(t, plug, extsdk.Principal{}, http.MethodGet, "/requests", "", nil); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /requests expected 401, got %d", res.StatusCode)
	}
	if res := invokeInternalHTTP(t, plug, pub, http.MethodGet, "/requests", "", nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("channel_public GET /requests expected 403, got %d", res.StatusCode)
	}
	if res := invokeInternalHTTP(t, plug, viewer, http.MethodPost, "/requests", "", map[string]any{
		"template_code": "general_expense", "title": "Viewer Write Attempt",
	}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer POST /requests expected 403, got %d", res.StatusCode)
	}

	// 3. List templates via REST
	tplRes := invokeInternalHTTP(t, plug, applicant, http.MethodGet, "/api/v1/ext/routes/ext-approval-flow/templates", "", nil)
	if tplRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /templates expected 200, got %d", tplRes.StatusCode)
	}

	// 4. Submit approval via REST
	subRes := invokeInternalHTTP(t, plug, applicant, http.MethodPost, "/api/v1/ext/routes/ext-approval-flow/requests", "", map[string]any{
		"template_code": "low_margin_discount",
		"title":         "华东客户年度特批报价",
		"amount_cents":  8800000,
		"margin_bps":    1600,
		"department":    "华东销售部",
		"summary":       "大客户续约特价申请",
	})
	if subRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /requests expected 201, got %d: %s", subRes.StatusCode, string(subRes.Body))
	}
	var subOut struct {
		Request ApprovalRequest `json:"request"`
	}
	_ = json.Unmarshal(subRes.Body, &subOut)
	reqID := subOut.Request.RequestID
	if reqID == "" || subOut.Request.Applicant != "sales_rep" {
		t.Fatalf("unexpected submit response: %+v", subOut.Request)
	}

	// 5. Anti-self-approval via REST returns 403
	selfRes := invokeInternalHTTP(t, plug, applicant, http.MethodPost, "/requests/"+reqID+"/decide", "", map[string]any{
		"action": "approve",
	})
	if selfRes.StatusCode != http.StatusForbidden {
		t.Fatalf("self-approval via REST expected 403, got %d: %s", selfRes.StatusCode, string(selfRes.Body))
	}

	// 6. Approver sees request in inbox, searches, and approves
	inboxRes := invokeInternalHTTP(t, plug, salesMgr, http.MethodGet, "/requests", "scope=inbox&q="+url.QueryEscape("华东"), nil)
	if inboxRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /requests inbox expected 200, got %d", inboxRes.StatusCode)
	}
	var inboxOut InboxResult
	_ = json.Unmarshal(inboxRes.Body, &inboxOut)
	if len(inboxOut.Requests) != 1 || inboxOut.Summary.PendingMyAction != 1 {
		t.Fatalf("unexpected inbox result: count=%d summary=%+v", len(inboxOut.Requests), inboxOut.Summary)
	}

	appRes := invokeInternalHTTP(t, plug, salesMgr, http.MethodPost, "/requests/"+reqID+"/decide", "", map[string]any{
		"action":  "approve",
		"comment": "同意续约特价",
	})
	if appRes.StatusCode != http.StatusOK {
		t.Fatalf("POST approve expected 200, got %d: %s", appRes.StatusCode, string(appRes.Body))
	}

	// 7. Get detail & verify audit chain via REST
	detRes := invokeInternalHTTP(t, plug, applicant, http.MethodGet, "/requests/"+reqID, "", nil)
	if detRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /requests/{id} expected 200, got %d", detRes.StatusCode)
	}
	var det ApprovalDetail
	_ = json.Unmarshal(detRes.Body, &det)
	if det.Request.Status != StatusApproved || !det.AuditVerification.Verified {
		t.Fatalf("unexpected detail: status=%s verified=%v", det.Request.Status, det.AuditVerification.Verified)
	}

	verRes := invokeInternalHTTP(t, plug, applicant, http.MethodGet, "/audit/verify", "", nil)
	if verRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /audit/verify expected 200, got %d", verRes.StatusCode)
	}
	var rep SLAAndAuditReport
	_ = json.Unmarshal(verRes.Body, &rep)
	if !rep.AuditVerification.Verified || rep.AuditVerification.TotalEntries != 2 {
		t.Fatalf("unexpected audit verify response: %+v", rep)
	}

	// 8. Secret scrubbing for PostgreSQL DSN
	dsn := "postgres://approval_user:TopSecretPass99@pg17.internal:5432/fdbase?sslmode=require"
	scrubbed := scrubSecrets("failed to connect to "+dsn, dsn)
	if strings.Contains(scrubbed, "TopSecretPass99") {
		t.Fatalf("DSN password leaked after scrubSecrets: %s", scrubbed)
	}
}
