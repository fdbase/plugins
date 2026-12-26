package main

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func invokeWireHTTP(t *testing.T, p *Plugin, params wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	rawParams, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal http.invoke params: %v", err)
	}
	rawRes, rpcErr := p.Dispatch(context.Background(), wireclient.MethodHTTPInvoke, rawParams)
	if rpcErr != nil {
		t.Fatalf("http.invoke RPC error: code=%d msg=%s", rpcErr.Code, rpcErr.Message)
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
	plug, err := NewPlugin(Config{DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	admin := testAdminPrincipal("usr_admin")

	// 1. Serving /apps/ext-erp-sync/* via http.invoke
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-erp-sync", "text/html", "no-cache"},
		{"/apps/ext-erp-sync/index.html", "text/html", "no-cache"},
		{"/apps/ext-erp-sync/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-erp-sync/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-erp-sync/app.js", "text/javascript", "public, max-age=300"},
	} {
		res := invokeInternalHTTP(t, plug, admin, http.MethodGet, tc.path, "", nil)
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
	if res := invokeInternalHTTP(t, plug, admin, http.MethodHead, "/apps/ext-erp-sync/index.html", "", nil); res.StatusCode != http.StatusOK {
		t.Fatalf("HEAD index.html expected 200, got %d", res.StatusCode)
	}
	if res := invokeInternalHTTP(t, plug, admin, http.MethodPost, "/apps/ext-erp-sync/index.html", "", nil); res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST index.html expected 405, got %d", res.StatusCode)
	}

	// Path traversal MUST fail closed with 404
	for _, badPath := range []string{
		"/apps/ext-erp-sync/../main.go",
		"/apps/ext-erp-sync/..\\main.go",
		"/apps/ext-erp-sync/sub/index.html",
		"/apps/ext-erp-sync/nonexistent.js",
	} {
		if res := invokeInternalHTTP(t, plug, admin, http.MethodGet, badPath, "", nil); res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, res.StatusCode)
		}
	}

	// Standalone Handler strips internal transparent header
	srv := httptest.NewServer(plug.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/apps/ext-erp-sync/index.html")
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
	t.Logf("ext-erp-sync/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Automated Tone UI v1.3 + Sandboxed iframe security checks across all web/* files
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
				"/api/v1/ext/routes/ext-erp-sync",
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
			start := strings.Index(text, `class="erp-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing erp-l0-fields or l2-disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("New Connection L0 form has %d controls (max 4 allowed)", controls)
			}
		}
	}
}

func TestMigrationsSQLLintAndL2ManifestContract(t *testing.T) {
	migs, err := LoadMigrations()
	if err != nil || len(migs) == 0 {
		t.Fatalf("LoadMigrations failed: err=%v count=%d", err, len(migs))
	}
	if migs[0].Name != "0001_app_erp_sync.sql" {
		t.Fatalf("unexpected first migration name: %q", migs[0].Name)
	}
	sqlText := migs[0].SQL
	lowerSQL := strings.ToLower(sqlText)
	if strings.Contains(lowerSQL, "public.") {
		t.Fatalf("migration must NEVER reference public schema")
	}
	if !strings.Contains(lowerSQL, "amount_cents         bigint") && !strings.Contains(lowerSQL, "amount_cents bigint") {
		t.Fatalf("migration must use BIGINT for amount_cents")
	}
	for _, tbl := range AppERPSyncTableNames {
		if !strings.Contains(sqlText, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Fatalf("migration missing idempotent table %s", tbl)
		}
	}
	if err := appstorekit.AuditRLSMigrations(AppERPSyncSchemaName, migs, AppERPSyncTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}

	// Verify embedded manifest L2 contract & strict x-secret / egressDomains hygiene
	plug, err := NewPlugin(Config{DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m := plug.ManifestV2()
	if m.ID != "fdbase.ext-erp-sync" || m.Slug != "ext-erp-sync" || m.Version != "1.0.0" {
		t.Fatalf("unexpected manifest identity: id=%s slug=%s ver=%s", m.ID, m.Slug, m.Version)
	}
	if m.Runtime.Transport != extsdk.TransportUnixSocket || m.Runtime.Endpoint != "" {
		t.Fatalf("unexpected runtime: %+v", m.Runtime)
	}
	if m.Storage == nil || m.Storage.PGIsolation != "app_schema" || m.Storage.SchemaName != AppERPSyncSchemaName || m.Storage.MigrationsDir != "./migrations" {
		t.Fatalf("unexpected storage contract: %+v", m.Storage)
	}
	provSet := make(map[string]bool, len(m.Provides))
	for _, p := range m.Provides {
		provSet[p] = true
	}
	for _, req := range []string{
		"cap.erp.sync/v1", "http.invoke", "http.assets", "fdb.tool.provider",
		"tool.erp.upsert_connection", "tool.erp.list_connections", "tool.erp.test_connection",
		"tool.erp.sync_run", "tool.erp.list_records", "tool.erp.resolve_conflict",
	} {
		if !provSet[req] {
			t.Fatalf("manifest provides missing %q", req)
		}
	}
	if len(m.UISlots) < 2 {
		t.Fatalf("expected >= 2 uiSlots, got %d", len(m.UISlots))
	}
	for _, dom := range m.Permissions.EgressDomains {
		if strings.Contains(dom, "*") || strings.Contains(dom, "localhost") {
			t.Fatalf("egressDomains must not contain wildcards or localhost: %q", dom)
		}
	}

	// Every secret/password/token/dsn property in configSchema MUST declare format=password, writeOnly=true, x-secret=true
	props, _ := m.ConfigSchema["properties"].(map[string]any)
	for fieldName, rawDef := range props {
		lower := strings.ToLower(fieldName)
		if strings.Contains(lower, "secret") || strings.Contains(lower, "password") || strings.Contains(lower, "token") || strings.Contains(lower, "dsn") {
			def, _ := rawDef.(map[string]any)
			if def["format"] != "password" || def["writeOnly"] != true || def["x-secret"] != true {
				t.Fatalf("configSchema secret field %q missing format=password / writeOnly=true / x-secret=true: %+v", fieldName, def)
			}
		}
	}

	// RunPGMigrations nil-pool guard
	if err := RunPGMigrations(context.Background(), nil); err == nil {
		t.Fatalf("expected error for nil pgxpool in RunPGMigrations")
	}
}

func TestTransparentHTTPFrameRewrite(t *testing.T) {
	textRes := transparentTextResponse(http.StatusOK, "text/html; charset=utf-8", "<html>erp</html>", map[string]string{
		"X-Content-Type-Options": "nosniff",
	})
	rawFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": textRes})
	rewritten := rewriteTransparentHTTPFrame(rawFrame)
	var out struct {
		Result struct {
			Headers  map[string]string `json:"headers"`
			BodyText string            `json:"body_text"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewritten, &out); err != nil {
		t.Fatalf("unmarshal rewritten text frame: %v", err)
	}
	if out.Result.BodyText != "<html>erp</html>" {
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
	_ = json.Unmarshal(rewrittenBin, &outBin)
	if outBin.Result.BodyBase64 != "yv66vg==" {
		t.Fatalf("unexpected body_base64: %q", outBin.Result.BodyBase64)
	}
}

func TestRESTRoutesAndAuthIsolation(t *testing.T) {
	plug, err := NewPlugin(Config{DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	admin := testAdminPrincipal("usr_admin")
	viewer := extsdk.Principal{UserID: "usr_view", OrgID: "org_erp_demo", Role: extsdk.RoleViewer, SpaceSlug: "finance"}
	pub := extsdk.DerivePublicChannelPrincipal(admin, "finance", nil)

	// 1. Healthz
	hz := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-erp-sync/healthz",
	})
	if hz.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 /healthz, got %d", hz.StatusCode)
	}
	var hzBody map[string]any
	_ = json.Unmarshal(hz.Body, &hzBody)
	if hzBody["schema"] != AppERPSyncSchemaName || hzBody["storage_mode"] != "memory" {
		t.Fatalf("unexpected healthz body: %+v", hzBody)
	}

	// 2. Auth & RBAC isolation
	if res := invokeInternalHTTP(t, plug, extsdk.Principal{}, http.MethodGet, "/connections", "", nil); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /connections expected 401, got %d", res.StatusCode)
	}
	if res := invokeInternalHTTP(t, plug, pub, http.MethodGet, "/connections", "", nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("channel_public GET /connections expected 403, got %d", res.StatusCode)
	}
	if res := invokeInternalHTTP(t, plug, viewer, http.MethodPost, "/connections", "", map[string]any{
		"name": "Unauthorized", "adapter_kind": AdapterStructuredPayload,
	}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer POST /connections expected 403, got %d", res.StatusCode)
	}

	// 3. Full REST lifecycle under /api/v1/ext/routes/ext-erp-sync prefix
	createRes := invokeInternalHTTP(t, plug, admin, http.MethodPost, "/api/v1/ext/routes/ext-erp-sync/connections", "", map[string]any{
		"name":           "REST 测试桥接",
		"adapter_kind":   AdapterStructuredPayload,
		"default_entity": EntityCustomers,
	})
	if createRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /connections expected 201, got %d: %s", createRes.StatusCode, string(createRes.Body))
	}
	var conn ERPConnection
	_ = json.Unmarshal(createRes.Body, &conn)

	// Presets endpoint
	preRes := invokeInternalHTTP(t, plug, admin, http.MethodGet, "/api/v1/ext/routes/ext-erp-sync/presets", "", nil)
	if preRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /presets expected 200, got %d", preRes.StatusCode)
	}

	// Dry-run + Commit sync via REST
	runRes := invokeInternalHTTP(t, plug, admin, http.MethodPost, "/api/v1/ext/routes/ext-erp-sync/sync/run", "", map[string]any{
		"connection_id": conn.ConnectionID,
		"entity_type":   EntityCustomers,
		"dry_run":       false,
		"rows": []map[string]any{
			{"external_id": "CUST-01", "code": "C001", "name": "浙江精密机械", "currency": "CNY", "amount": "50000.00", "updated_at": "2026-12-25T08:00:00Z"},
		},
	})
	if runRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /sync/run expected 200, got %d: %s", runRes.StatusCode, string(runRes.Body))
	}

	recRes := invokeInternalHTTP(t, plug, admin, http.MethodGet, "/api/v1/ext/routes/ext-erp-sync/records", "entity_type=customers&q=精密", nil)
	if recRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /records expected 200, got %d", recRes.StatusCode)
	}
	var recOut struct {
		Count   int            `json:"count"`
		Records []SyncedRecord `json:"records"`
	}
	_ = json.Unmarshal(recRes.Body, &recOut)
	if recOut.Count != 1 || recOut.Records[0].AmountCents != 5000000 {
		t.Fatalf("unexpected GET /records output: %+v", recOut)
	}

	runsRes := invokeInternalHTTP(t, plug, admin, http.MethodGet, "/api/v1/ext/routes/ext-erp-sync/runs", "connection_id="+conn.ConnectionID, nil)
	if runsRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /runs expected 200, got %d", runsRes.StatusCode)
	}

	delRes := invokeInternalHTTP(t, plug, admin, http.MethodDelete, "/api/v1/ext/routes/ext-erp-sync/connections/"+conn.ConnectionID, "", nil)
	if delRes.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /connections/{id} expected 200, got %d", delRes.StatusCode)
	}
}
