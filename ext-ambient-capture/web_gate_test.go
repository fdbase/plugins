package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestWebStaticAssetsServing_AndSecurityAndToneUIGates(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// 1. Serving /apps/ext-ambient-capture/* via http.invoke
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-ambient-capture", "text/html", "no-cache"},
		{"/apps/ext-ambient-capture/index.html", "text/html", "no-cache"},
		{"/apps/ext-ambient-capture/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-ambient-capture/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-ambient-capture/app.js", "text/javascript", "public, max-age=300"},
	} {
		res := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method: http.MethodGet,
			Path:   tc.path,
		})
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
			t.Fatalf("GET %s expected %s=text header", tc.path, internalTransparentHeader)
		}
	}

	// Path traversal MUST fail closed with 404, non-GET/HEAD MUST return 405
	for _, badPath := range []string{
		"/apps/ext-ambient-capture/../main.go",
		"/apps/ext-ambient-capture/..\\main.go",
		"/apps/ext-ambient-capture/sub/index.html",
		"/apps/ext-ambient-capture/does-not-exist.js",
	} {
		trav := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method: http.MethodGet,
			Path:   badPath,
		})
		if trav.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, trav.StatusCode)
		}
	}
	postAsset := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/apps/ext-ambient-capture/index.html",
	})
	if postAsset.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST static asset expected 405, got %d", postAsset.StatusCode)
	}

	// 2. Transparent HTTP frame rewrite (text and base64 modes)
	textRes := transparentTextResponse(http.StatusOK, "text/html; charset=utf-8", "<h1>ok</h1>", map[string]string{"Cache-Control": "no-cache"})
	textFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": textRes})
	rewrittenText := rewriteTransparentHTTPFrame(textFrame)
	if strings.Contains(string(rewrittenText), internalTransparentHeader) {
		t.Fatalf("rewritten text frame leaked internal header: %s", string(rewrittenText))
	}
	var parsedText struct {
		Result struct {
			StatusCode int               `json:"status_code"`
			Headers    map[string]string `json:"headers"`
			BodyText   string            `json:"body_text"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewrittenText, &parsedText); err != nil {
		t.Fatalf("unmarshal rewritten text frame: %v", err)
	}
	if parsedText.Result.BodyText != "<h1>ok</h1>" || parsedText.Result.Headers["Cache-Control"] != "no-cache" {
		t.Fatalf("unexpected rewritten text result: %+v", parsedText.Result)
	}

	binRes := transparentBytesResponse(http.StatusOK, "application/octet-stream", []byte{1, 2, 3}, nil)
	binFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": binRes})
	rewrittenBin := rewriteTransparentHTTPFrame(binFrame)
	if !strings.Contains(string(rewrittenBin), `"body_base64":"AQID"`) {
		t.Fatalf("unexpected rewritten binary frame: %s", string(rewrittenBin))
	}

	// 3. Total gzip size budget STRICTLY <= 35 KiB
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
	t.Logf("ext-ambient-capture/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 4. Tone UI v1.3 + sandboxed iframe security static gates across all web/* files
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
		if m := externalURLRe.FindString(text); m != "" {
			t.Fatalf("web/%s contains forbidden external URL %q (offline invariant)", e.Name(), m)
		}
		if e.Name() == "app.js" && directFetchRe.MatchString(text) {
			t.Fatalf("web/app.js contains forbidden direct fetch() call; must route via rpc.js")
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
			start := strings.Index(text, `class="cap-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing cap-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("Quick Capture L0 form has %d controls (max 4 allowed)", controls)
			}
		}
	}
}

func TestMigrationsSQLLint_AndL2ManifestContract(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("expected at least one embedded SQL migration")
	}
	var allSQL strings.Builder
	for _, m := range migrations {
		if strings.Contains(strings.ToLower(m.SQL), "public.") {
			t.Fatalf("migration %s must not reference public schema", m.Name)
		}
		allSQL.WriteString(m.SQL)
		allSQL.WriteByte('\n')
	}
	if err := appstorekit.AuditRLSMigrations(AppCaptureSchemaName, migrations, AppCaptureTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}
	sqlText := allSQL.String()
	for _, required := range []string{
		"CREATE SEQUENCE IF NOT EXISTS capture_draft_seq",
		"CREATE TABLE IF NOT EXISTS capture_drafts",
		"stated_total_cents BIGINT",
		"total_cents        BIGINT",
		"total_cost_cents   BIGINT",
		"gross_profit_cents BIGINT",
		"uq_capture_drafts_idempotency",
	} {
		if !strings.Contains(sqlText, required) {
			t.Fatalf("migrations SQL missing required DDL token %q", required)
		}
	}

	// Verify L2 ManifestV2 contract
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	m := plug.ManifestV2()
	if m.Runtime.Transport != extsdk.TransportUnixSocket || m.Runtime.Endpoint != "" {
		t.Fatalf("expected unix_socket with empty endpoint, got transport=%q endpoint=%q", m.Runtime.Transport, m.Runtime.Endpoint)
	}
	if m.Storage == nil || m.Storage.PGIsolation != "app_schema" || m.Storage.SchemaName != AppCaptureSchemaName || m.Storage.MigrationsDir != "./migrations" {
		t.Fatalf("unexpected storage spec: %+v", m.Storage)
	}
	hasProvides := map[string]bool{}
	for _, tok := range m.Provides {
		hasProvides[tok] = true
	}
	for _, req := range []string{"http.invoke", "http.assets", "fdb.tool.provider"} {
		if !hasProvides[req] {
			t.Fatalf("manifest provides missing %q", req)
		}
	}
	if len(m.UISlots) < 2 {
		t.Fatalf("expected >= 2 uiSlots (nav.workspace + view.route), got %d", len(m.UISlots))
	}
}

func TestHTTPPrefixStripping_PatchDraft_AndInputLimit(t *testing.T) {
	plug, err := NewPlugin(Config{
		Now:           fixedNow,
		MaxInputBytes: 256,
		Token:         "super-secret-token",
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// 1. Full /api/v1/ext/routes/ext-ambient-capture prefix on /healthz
	hRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-ambient-capture/healthz",
	})
	if hRes.StatusCode != http.StatusOK {
		t.Fatalf("prefixed /healthz status=%d", hRes.StatusCode)
	}
	var hBody map[string]any
	_ = json.Unmarshal(hRes.Body, &hBody)
	if hBody["schema"] != AppCaptureSchemaName || hBody["storage_mode"] != StorageModeMemory {
		t.Fatalf("unexpected healthz payload: %+v", hBody)
	}

	// 2. Oversized raw_text returns 413 Request Entity Too Large
	pAlice := testMemberPrincipal("alice")
	bigBody, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeEmail,
		RawText:    strings.Repeat("A", 300),
	})
	bigRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pAlice,
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-ambient-capture/ingest",
		Body:      bigBody,
	})
	if bigRes.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized raw_text, got %d", bigRes.StatusCode)
	}

	// 3. Ingest incomplete draft (missing customer & items) -> blocking alerts -> PATCH to fix -> confirm succeeds
	incBody, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeOCRText,
		Owner:      "alice",
		RawText:    "模糊送货单，暂时识别不到客户和商品",
	})
	ingRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pAlice,
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-ambient-capture/ingest",
		Body:      incBody,
	})
	if ingRes.StatusCode != http.StatusCreated {
		t.Fatalf("ingest status=%d body=%s", ingRes.StatusCode, string(ingRes.Body))
	}
	var ingOut IngestOutput
	_ = json.Unmarshal(ingRes.Body, &ingOut)
	if ingOut.Draft.BlockingAlerts < 2 {
		t.Fatalf("expected blocking alerts on incomplete draft, got %d", ingOut.Draft.BlockingAlerts)
	}

	cust := "苏州宏泰精密有限公司"
	phone := "13800138000"
	deliv := "2026-05-30"
	patchBody, _ := json.Marshal(DraftPatch{
		CustomerName: &cust,
		ContactPhone: &phone,
		DeliveryDate: &deliv,
		Items: []LineItem{
			{Name: "精密齿轮", SKU: "GR-10", Quantity: 50, Unit: "套", UnitPriceCents: 20000},
		},
	})
	patchRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pAlice,
		Method:    http.MethodPatch,
		Path:      "/api/v1/ext/routes/ext-ambient-capture/drafts/" + ingOut.Draft.ID,
		Body:      patchBody,
	})
	if patchRes.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /drafts/{id} status=%d body=%s", patchRes.StatusCode, string(patchRes.Body))
	}
	var patched OrderDraft
	_ = json.Unmarshal(patchRes.Body, &patched)
	if patched.BlockingAlerts != 0 || patched.TotalCents != 1000000 || patched.CustomerName != cust {
		t.Fatalf("expected clean patched draft with total 1000000, got blocking=%d total=%d cust=%q", patched.BlockingAlerts, patched.TotalCents, patched.CustomerName)
	}

	// Confirm patched draft succeeds
	confRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pAlice,
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-ambient-capture/drafts/" + ingOut.Draft.ID + "/confirm",
		Body:      json.RawMessage(`{"confirmed_by":"alice"}`),
	})
	if confRes.StatusCode != http.StatusOK {
		t.Fatalf("confirm after PATCH expected 200, got %d: %s", confRes.StatusCode, string(confRes.Body))
	}

	// PATCH on an already confirmed draft MUST fail with 409 Conflict
	patchAgain := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pAlice,
		Method:    http.MethodPatch,
		Path:      "/api/v1/ext/routes/ext-ambient-capture/drafts/" + ingOut.Draft.ID,
		Body:      patchBody,
	})
	if patchAgain.StatusCode != http.StatusConflict {
		t.Fatalf("PATCH on confirmed draft expected 409 Conflict, got %d", patchAgain.StatusCode)
	}

	// Secret scrubbing verification (token + postgres DSN)
	scrubbed := scrubSecrets("dial postgres://user:pass@127.0.0.1:5432/db failed with super-secret-token", "super-secret-token", "postgres://user:pass@127.0.0.1:5432/db")
	if strings.Contains(scrubbed, "pass@") || strings.Contains(scrubbed, "super-secret-token") {
		t.Fatalf("scrubSecrets failed to redact secrets: %q", scrubbed)
	}
}
