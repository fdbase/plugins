package main

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func testMemberPrincipal(userID string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      "org_demo",
		Role:       extsdk.RoleMember,
		SpaceSlug:  "sales",
		SpaceRoles: map[string]string{"sales": "write"},
	}
}

func testViewerPrincipal(userID string) extsdk.Principal {
	return extsdk.Principal{
		UserID:    userID,
		OrgID:     "org_demo",
		Role:      extsdk.RoleViewer,
		SpaceSlug: "sales",
	}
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
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	member := testMemberPrincipal("usr_alice")

	// 1. Serving /apps/ext-external-portal/* via http.invoke
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-external-portal", "text/html", "no-cache"},
		{"/apps/ext-external-portal/index.html", "text/html", "no-cache"},
		{"/apps/ext-external-portal/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-external-portal/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-external-portal/app.js", "text/javascript", "public, max-age=300"},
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
	headRes := invokeInternalHTTP(t, plug, member, http.MethodHead, "/apps/ext-external-portal/index.html", "", nil)
	if headRes.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /apps/ext-external-portal/index.html expected 200, got %d", headRes.StatusCode)
	}
	postRes := invokeInternalHTTP(t, plug, member, http.MethodPost, "/apps/ext-external-portal/index.html", "", nil)
	if postRes.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /apps/ext-external-portal/index.html expected 405, got %d", postRes.StatusCode)
	}

	// Path traversal MUST fail closed with 404
	for _, badPath := range []string{
		"/apps/ext-external-portal/../main.go",
		"/apps/ext-external-portal/..\\main.go",
		"/apps/ext-external-portal/sub/index.html",
		"/apps/ext-external-portal/does-not-exist.js",
	} {
		trav := invokeInternalHTTP(t, plug, member, http.MethodGet, badPath, "", nil)
		if trav.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, trav.StatusCode)
		}
	}

	// Standalone PortalHandler serves embedded assets without leaking internal transparent header
	srv := httptest.NewServer(plug.PortalHandler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/apps/ext-external-portal/index.html")
	if err != nil {
		t.Fatalf("standalone GET index.html: %v", err)
	}
	defer resp.Body.Close()
	rawHTML, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(rawHTML), "<!doctype html>") {
		t.Fatalf("unexpected standalone index.html response: status=%d", resp.StatusCode)
	}
	if resp.Header.Get(internalTransparentHeader) != "" {
		t.Fatalf("internal transparent header leaked on standalone HTTP response")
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
	t.Logf("ext-external-portal/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Automated Tone UI v1.3 + Sandboxed iframe security static checks across all web/* files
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
				"/api/v1/ext/routes/ext-external-portal",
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
			start := strings.Index(text, `class="portal-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing portal-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("New Portal Link L0 form has %d controls (max 4 allowed)", controls)
			}
		}
	}
}

func TestMigrationsSQLLintAndL2ManifestContract(t *testing.T) {
	migs, err := LoadMigrations()
	if err != nil || len(migs) < 2 {
		t.Fatalf("LoadMigrations failed: err=%v count=%d", err, len(migs))
	}
	if migs[0].Name != "0001_app_external_portal.sql" {
		t.Fatalf("unexpected first migration name: %q", migs[0].Name)
	}
	if err := appstorekit.AuditRLSMigrations(AppExternalPortalSchemaName, migs, AppExternalPortalTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}
	for _, mig := range migs {
		if strings.Contains(strings.ToLower(mig.SQL), "public.") {
			t.Fatalf("migration %s must NEVER reference public schema", mig.Name)
		}
	}
	for _, tbl := range AppExternalPortalTableNames {
		if !strings.Contains(migs[0].SQL, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Fatalf("migration missing idempotent table %s", tbl)
		}
	}

	// Verify embedded manifest L2 contract
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m := plug.ManifestV2()
	if m.Runtime.Transport != extsdk.TransportUnixSocket {
		t.Fatalf("expected runtime.transport=unix_socket, got %q", m.Runtime.Transport)
	}
	if m.Runtime.Endpoint != "" {
		t.Fatalf("expected empty runtime.endpoint for unix_socket, got %q", m.Runtime.Endpoint)
	}
	if m.Storage == nil || m.Storage.PGIsolation != "app_schema" || m.Storage.SchemaName != AppExternalPortalSchemaName || m.Storage.MigrationsDir != "./migrations" {
		t.Fatalf("unexpected storage contract: %+v", m.Storage)
	}
	provSet := make(map[string]bool, len(m.Provides))
	for _, p := range m.Provides {
		provSet[p] = true
	}
	for _, req := range []string{"http.invoke", "http.assets", "fdb.tool.provider", "cap.external.portal/v1"} {
		if !provSet[req] {
			t.Fatalf("manifest provides missing %q", req)
		}
	}
	if len(m.UISlots) < 2 {
		t.Fatalf("expected >= 2 uiSlots (nav.workspace + view.route), got %d", len(m.UISlots))
	}
}

func TestTransparentHTTPFrameRewrite(t *testing.T) {
	// Text frame (SSR HTML & static assets)
	textRes := htmlWireResponse(http.StatusOK, "<html><body>ok</body></html>")
	rawFrame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result":  textRes,
	})
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	rewritten := rewriteTransparentHTTPFrame(rawFrame)
	var out struct {
		Result struct {
			StatusCode int               `json:"status_code"`
			Headers    map[string]string `json:"headers"`
			BodyText   string            `json:"body_text"`
			BodyBase64 string            `json:"body_base64"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewritten, &out); err != nil {
		t.Fatalf("unmarshal rewritten text frame: %v", err)
	}
	if out.Result.BodyText != "<html><body>ok</body></html>" {
		t.Fatalf("unexpected body_text: %q", out.Result.BodyText)
	}
	if _, leaked := out.Result.Headers[internalTransparentHeader]; leaked {
		t.Fatalf("internal transparent marker header was not stripped")
	}
	if out.Result.Headers["Content-Security-Policy"] == "" || out.Result.Headers["X-Content-Type-Options"] != "nosniff" {
		t.Fatalf("security headers lost during rewrite: %+v", out.Result.Headers)
	}

	// Binary base64 frame
	binRes := transparentBytesResponse(http.StatusOK, "application/octet-stream", []byte{0xde, 0xad, 0xbe, 0xef}, nil)
	rawBin, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": binRes})
	rewrittenBin := rewriteTransparentHTTPFrame(rawBin)
	var outBin struct {
		Result struct {
			BodyBase64 string `json:"body_base64"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewrittenBin, &outBin); err != nil {
		t.Fatalf("unmarshal rewritten binary frame: %v", err)
	}
	if outBin.Result.BodyBase64 != "3q2+7w==" {
		t.Fatalf("unexpected body_base64: %q", outBin.Result.BodyBase64)
	}
}

func TestInternalWorkbenchRESTRoutesAndAuthIsolation(t *testing.T) {
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	member := testMemberPrincipal("usr_ops")
	viewer := testViewerPrincipal("usr_view")
	pub := extsdk.DerivePublicChannelPrincipal(member, "sales", nil)

	// 1. Healthz includes schema & storage_mode
	hz := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-external-portal/healthz",
	})
	if hz.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 /healthz, got %d", hz.StatusCode)
	}
	var hzBody map[string]any
	_ = json.Unmarshal(hz.Body, &hzBody)
	if hzBody["schema"] != AppExternalPortalSchemaName || hzBody["storage_mode"] != "memory" {
		t.Fatalf("unexpected healthz metadata: %+v", hzBody)
	}

	// 2. Unauthenticated, public channel, and viewer write guards
	if res := invokeInternalHTTP(t, plug, extsdk.Principal{}, http.MethodGet, "/portals", "", nil); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /portals expected 401, got %d", res.StatusCode)
	}
	if res := invokeInternalHTTP(t, plug, pub, http.MethodGet, "/portals", "", nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("channel_public GET /portals expected 403, got %d", res.StatusCode)
	}
	if res := invokeInternalHTTP(t, plug, viewer, http.MethodPost, "/portals", "", map[string]any{
		"doc_no": "V-01", "partner_name": "Viewer Test",
	}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer POST /portals expected 403, got %d", res.StatusCode)
	}

	// 3. Create link via REST with full /api/v1/ext/routes/ext-external-portal prefix
	createRes := invokeInternalHTTP(t, plug, member, http.MethodPost, "/api/v1/ext/routes/ext-external-portal/portals", "", map[string]any{
		"doc_no":       "DZ-WEB-001",
		"doc_type":     "monthly_statement",
		"title":        "2026年12月对账单",
		"partner_name": "长三角智造有限公司",
		"partner_role": "customer",
		"currency":     "CNY",
		"total_amount": "42000.00",
		"document":     map[string]any{"cost_price": 21000, "period": "2026-12"},
		"line_items":   []map[string]any{{"line_id": "L1", "name": "控制器", "qty": 20, "unit_price": 2100, "amount": 42000, "margin": "50%"}},
	})
	if createRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /portals expected 201, got %d: %s", createRes.StatusCode, string(createRes.Body))
	}
	var created struct {
		PortalID       string   `json:"portal_id"`
		Token          string   `json:"token"`
		PortalURL      string   `json:"portal_url"`
		StrippedFields []string `json:"stripped_fields"`
	}
	_ = json.Unmarshal(createRes.Body, &created)
	if created.PortalID == "" || created.Token == "" || len(created.StrippedFields) < 2 {
		t.Fatalf("unexpected create response: %+v", created)
	}

	// 4. Add internal whisper via REST
	const secretNote = "内部私语：客户尾款已批复可宽限5天"
	wRes := invokeInternalHTTP(t, plug, member, http.MethodPost, "/portals/"+created.PortalID+"/whispers", "", map[string]any{
		"message": secretNote,
	})
	if wRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /portals/{id}/whispers expected 201, got %d: %s", wRes.StatusCode, string(wRes.Body))
	}

	// 5. Guest submits dispute, internal workbench lists & resolves it
	dispBody, _ := json.Marshal(ExternalDisputeInput{
		LineID:        "L1",
		Author:        "王经理",
		Reason:        "数量核对差1台",
		ExpectedValue: "19台",
	})
	gDisp := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/api/v1/ext/routes/ext-external-portal/api/disputes",
		Headers: map[string]string{"X-Portal-Token": created.Token},
		Body:    dispBody,
	})
	if gDisp.StatusCode != http.StatusCreated {
		t.Fatalf("guest POST /api/disputes expected 201, got %d", gDisp.StatusCode)
	}

	listDisp := invokeInternalHTTP(t, plug, member, http.MethodGet, "/disputes", "status=open", nil)
	if listDisp.StatusCode != http.StatusOK {
		t.Fatalf("GET /disputes expected 200, got %d", listDisp.StatusCode)
	}
	var dispOut struct {
		Count    int               `json:"count"`
		Disputes []DisputeListItem `json:"disputes"`
	}
	_ = json.Unmarshal(listDisp.Body, &dispOut)
	if dispOut.Count != 1 {
		t.Fatalf("expected 1 open dispute, got %d", dispOut.Count)
	}

	// Resolve dispute via internal REST endpoint
	disputeID := dispOut.Disputes[0].Dispute.ID
	resDisp := invokeInternalHTTP(t, plug, member, http.MethodPost, "/portals/"+created.PortalID+"/disputes/"+disputeID+"/resolve", "", map[string]any{
		"note": "已补发1台并核对一致",
	})
	if resDisp.StatusCode != http.StatusOK {
		t.Fatalf("POST resolve dispute expected 200, got %d: %s", resDisp.StatusCode, string(resDisp.Body))
	}

	// Portal status should revert from disputed back to active once all disputes resolved
	detRes := invokeInternalHTTP(t, plug, member, http.MethodGet, "/portals/"+created.PortalID, "", nil)
	if detRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /portals/{id} expected 200, got %d", detRes.StatusCode)
	}
	var rec PortalRecord
	_ = json.Unmarshal(detRes.Body, &rec)
	if rec.Status != StatusActive || len(rec.InternalWhispers) != 1 || rec.Disputes[0].Status != "resolved" {
		t.Fatalf("unexpected portal state after dispute resolution: status=%s whispers=%d dispute=%+v", rec.Status, len(rec.InternalWhispers), rec.Disputes[0])
	}

	// 6. List portals with filter & query
	listRes := invokeInternalHTTP(t, plug, member, http.MethodGet, "/portals", "status=active&role=customer&q="+url.QueryEscape("长三角"), nil)
	if listRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /portals expected 200, got %d", listRes.StatusCode)
	}
	var listOut struct {
		Portals []PortalRecord `json:"portals"`
		Summary PortalSummary  `json:"summary"`
	}
	_ = json.Unmarshal(listRes.Body, &listOut)
	if len(listOut.Portals) != 1 || listOut.Summary.Total != 1 || listOut.Summary.OpenDisputes != 0 {
		t.Fatalf("unexpected GET /portals output: count=%d summary=%+v", len(listOut.Portals), listOut.Summary)
	}

	// 7. Guest signoff & internal proof export (verifies zero whisper leak)
	signBody, _ := json.Marshal(ExternalSignoffInput{SignerName: "赵总", Statement: "确认无误"})
	signRes := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/api/signoff",
		Headers: map[string]string{"X-Portal-Token": created.Token},
		Body:    signBody,
	})
	if signRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/signoff expected 200, got %d", signRes.StatusCode)
	}

	proofRes := invokeInternalHTTP(t, plug, member, http.MethodGet, "/portals/"+created.PortalID+"/proof", "", nil)
	if proofRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /portals/{id}/proof expected 200, got %d", proofRes.StatusCode)
	}
	if strings.Contains(string(proofRes.Body), secretNote) || strings.Contains(string(proofRes.Body), "internal_whispers") {
		t.Fatalf("ISOLATION BREACH: internal whisper leaked into REST proof export")
	}
	var bundle SignoffProofBundle
	_ = json.Unmarshal(proofRes.Body, &bundle)
	if !bundle.Verified {
		t.Fatalf("expected verified proof bundle, got %+v", bundle)
	}

	// 8. Revoke via REST
	revRes := invokeInternalHTTP(t, plug, member, http.MethodPost, "/portals/"+created.PortalID+"/revoke", "", map[string]any{
		"reason": "归档撤销",
	})
	if revRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /portals/{id}/revoke expected 200, got %d", revRes.StatusCode)
	}
	// Guest access now fails with 410 Gone
	afterRev := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodGet,
		Path:    "/api/portal",
		Headers: map[string]string{"X-Portal-Token": created.Token},
	})
	if afterRev.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone after REST revoke, got %d", afterRev.StatusCode)
	}

	// 9. Verify DSN credential scrubbing
	dsn := "postgres://portal_user:SuperSecretPgPass123@pg17.internal:5432/fdbase?sslmode=require"
	scrubbed := scrubSecrets("failed to connect to "+dsn, dsn)
	if strings.Contains(scrubbed, "SuperSecretPgPass123") {
		t.Fatalf("DSN password leaked after scrubSecrets: %s", scrubbed)
	}

	// 10. Ensure RunPGMigrations nil-pool guard returns error cleanly
	if err := RunPGMigrations(context.Background(), nil); err == nil {
		t.Fatalf("expected error for nil pgxpool in RunPGMigrations")
	}
}
