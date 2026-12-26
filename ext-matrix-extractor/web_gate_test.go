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
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestWebStaticAssetsServing_AndSecurityAndToneUIGates(t *testing.T) {
	fixedNow := func() time.Time { return time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC) }
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// 1. Serving /apps/ext-matrix-extractor/* via http.invoke with correct MIME & Cache-Control
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-matrix-extractor", "text/html", "no-cache"},
		{"/apps/ext-matrix-extractor/index.html", "text/html", "no-cache"},
		{"/apps/ext-matrix-extractor/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-matrix-extractor/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-matrix-extractor/app.js", "text/javascript", "public, max-age=300"},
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
			t.Fatalf("GET %s expected transparent text marker, got %q", tc.path, res.Headers[internalTransparentHeader])
		}
	}

	// Path traversal MUST fail closed with 404
	for _, badPath := range []string{
		"/apps/ext-matrix-extractor/../main.go",
		"/apps/ext-matrix-extractor/..\\main.go",
		"/apps/ext-matrix-extractor/sub/index.html",
		"/apps/ext-matrix-extractor/does-not-exist.js",
	} {
		trav := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method: http.MethodGet,
			Path:   badPath,
		})
		if trav.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, trav.StatusCode)
		}
	}

	// Non-GET/HEAD on static assets MUST return 405
	postAsset := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/apps/ext-matrix-extractor/index.html",
	})
	if postAsset.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST static asset expected 405, got %d", postAsset.StatusCode)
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
	t.Logf("ext-matrix-extractor/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Automated Tone UI v1.3 + sandboxed iframe security static checks across all web/* files
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	externalURLRe := regexp.MustCompile(`https?://`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	unsafeDOMRe := regexp.MustCompile(`\b(?:innerHTML|outerHTML|insertAdjacentHTML|document\.write)\b`)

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
		if strings.HasSuffix(e.Name(), ".js") && unsafeDOMRe.MatchString(text) {
			t.Fatalf("web/%s contains unsafe HTML sink; must use textContent/DOM APIs", e.Name())
		}
		if e.Name() == "app.js" && directFetchRe.MatchString(text) {
			t.Fatalf("web/app.js contains forbidden direct fetch() call; must route via rpc.js")
		}
		if e.Name() == "rpc.js" && !strings.Contains(text, "api_proxy") {
			t.Fatalf("web/rpc.js must support host MessageChannel api_proxy")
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
			start := strings.Index(text, `class="mx-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing mx-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("New Matrix L0 form has %d controls (max 4 allowed)", controls)
			}
			for _, jargon := range []string{"HMAC", "JSON", "Ontology", "OSP", "PSP", "HITL", "Sidecar", "Schema", "BBox", "MediaSet", "Regex", "Z-Score"} {
				if strings.Contains(text, jargon) {
					t.Fatalf("web/index.html contains forbidden technical jargon %q", jargon)
				}
			}
		}
	}
}

func TestMigrationsSQL_IdempotentIsolated(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) < 2 {
		t.Fatalf("expected >= 2 embedded SQL migrations, got %d", len(migrations))
	}
	if err := appstorekit.AuditRLSMigrations(AppMatrixSchemaName, migrations, AppMatrixTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}

	crossSchemaFKRe := regexp.MustCompile(`(?i)REFERENCES\s+[a-z0-9_]+\.[a-z0-9_]+`)
	var combined strings.Builder
	for _, m := range migrations {
		upper := strings.ToUpper(m.SQL)
		if strings.Contains(strings.ToLower(m.SQL), "public.") {
			t.Fatalf("migration %s must not reference public.", m.Name)
		}
		if match := crossSchemaFKRe.FindString(m.SQL); match != "" {
			t.Fatalf("migration %s must not contain cross-schema foreign key %q", m.Name, match)
		}
		if strings.Contains(upper, "CREATE TABLE ") && !strings.Contains(upper, "CREATE TABLE IF NOT EXISTS") {
			t.Fatalf("migration %s has non-idempotent CREATE TABLE", m.Name)
		}
		if strings.Contains(upper, "CREATE INDEX ") && !strings.Contains(upper, "CREATE INDEX IF NOT EXISTS") {
			t.Fatalf("migration %s has non-idempotent CREATE INDEX", m.Name)
		}
		combined.WriteString(m.SQL)
		combined.WriteByte('\n')
	}

	allSQL := combined.String()
	for _, tbl := range AppMatrixTableNames {
		if !strings.Contains(allSQL, tbl) {
			t.Fatalf("migrations missing expected table %q", tbl)
		}
	}
}

func TestL2HTTPRoutes_PrefixStripping_CreatePatchCell_AndTransparentFrameRewrite(t *testing.T) {
	fixedNow := func() time.Time { return time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC) }
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// 1. Full /api/v1/ext/routes/ext-matrix-extractor/* prefix is stripped cleanly
	rHealth := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-matrix-extractor/healthz",
	})
	if rHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET prefixed healthz status=%d", rHealth.StatusCode)
	}
	var hMap map[string]any
	if err := json.Unmarshal(rHealth.Body, &hMap); err != nil {
		t.Fatalf("unmarshal healthz: %v", err)
	}
	if hMap["schema"] != AppMatrixSchemaName || hMap["storage_mode"] != "memory" {
		t.Fatalf("unexpected healthz L2 metadata: %+v", hMap)
	}

	// 2. POST /api/v1/ext/routes/ext-matrix-extractor/matrices creates & extracts matrix
	createBody, _ := json.Marshal(CreateAndExtractInput{
		MatrixID:  "mtx_l2_http",
		Name:      "L2 工作台批量合同核对",
		AutoAudit: true,
		Columns: []ColumnSpec{
			{Key: "supplier", Title: "供应商", Type: "party_b"},
			{Key: "amount", Title: "含税总价", Type: "amount"},
			{Key: "payment", Title: "付款账期", Type: "payment_term"},
		},
		Documents: []DocumentInput{
			{DocID: "d1", Filename: "报价A.pdf", Content: "乙方：星海精密\n含税总价：¥100,000.00\n付款周期：月结30天"},
			{DocID: "d2", Filename: "报价B.pdf", Content: "乙方：宏远机电\n含税总价：¥180,000.00\n付款周期：月结90天"},
		},
	})
	member := testMatrixMemberPrincipal("usr_l2", "org_demo", "sp_procurement")
	rCreate := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-matrix-extractor/matrices",
		Body:      createBody,
		Principal: member,
	})
	if rCreate.StatusCode != http.StatusCreated {
		t.Fatalf("POST /matrices expected 201, got %d body=%s", rCreate.StatusCode, string(rCreate.Body))
	}
	var created MatrixTask
	if err := json.Unmarshal(rCreate.Body, &created); err != nil {
		t.Fatalf("unmarshal created matrix: %v", err)
	}
	if created.MatrixID != "mtx_l2_http" || created.LastAudit == nil || created.LastAudit.Summary.HighRiskCount != 1 {
		t.Fatalf("unexpected created matrix: %+v", created)
	}

	// 3. PATCH /api/v1/ext/routes/ext-matrix-extractor/matrices/{id}/cells updates a cell
	patchBody, _ := json.Marshal(UpdateCellInput{
		DocID:            "d2",
		ColumnKey:        "payment",
		Value:            "月结45天",
		NormalizedNumber: floatPtr(45),
		EditNote:         "商务谈判降为月结45天",
		EditedBy:         "法务复核",
	})
	rPatch := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPatch,
		Path:      "/api/v1/ext/routes/ext-matrix-extractor/matrices/mtx_l2_http/cells",
		Body:      patchBody,
		Principal: member,
	})
	if rPatch.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /matrices/{id}/cells expected 200, got %d body=%s", rPatch.StatusCode, string(rPatch.Body))
	}
	var updated CellValue
	if err := json.Unmarshal(rPatch.Body, &updated); err != nil {
		t.Fatalf("unmarshal patched cell: %v", err)
	}
	if !updated.ManuallyEdited || updated.Value != "月结45天" || updated.EditNote != "商务谈判降为月结45天" {
		t.Fatalf("unexpected patched cell: %+v", updated)
	}

	// Re-audit via prefixed POST /matrices/{id}/audit confirms high-risk finding cleared
	rAudit := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-matrix-extractor/matrices/mtx_l2_http/audit",
		Body:      json.RawMessage(`{"include_default_rules":true}`),
		Principal: member,
	})
	if rAudit.StatusCode != http.StatusOK {
		t.Fatalf("POST /audit status=%d body=%s", rAudit.StatusCode, string(rAudit.Body))
	}
	var report AuditReport
	if err := json.Unmarshal(rAudit.Body, &report); err != nil {
		t.Fatalf("unmarshal audit: %v", err)
	}
	if report.Summary.HighRiskCount != 0 {
		t.Fatalf("expected 0 high risk findings after payment term correction, got %+v", report.Summary)
	}

	// 4. Prefixed export route works for markdown
	rExp := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-matrix-extractor/matrices/mtx_l2_http/export",
		Query:     "format=markdown",
		Principal: member,
	})
	if rExp.StatusCode != http.StatusOK {
		t.Fatalf("GET /export status=%d body=%s", rExp.StatusCode, string(rExp.Body))
	}

	// 5. Transparent HTTP frame rewrite for text and base64 wire v2 static assets
	textRes := transparentTextResponse(http.StatusOK, "text/html; charset=utf-8", "<h1>ok</h1>", map[string]string{"Cache-Control": "no-cache"})
	frameBytes, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": textRes})
	rewritten := rewriteTransparentHTTPFrame(frameBytes)
	if strings.Contains(string(rewritten), internalTransparentHeader) {
		t.Fatalf("internal transparent header leaked into wire frame: %s", string(rewritten))
	}
	var decodedText struct {
		Result struct {
			StatusCode int               `json:"status_code"`
			Headers    map[string]string `json:"headers"`
			BodyText   string            `json:"body_text"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewritten, &decodedText); err != nil {
		t.Fatalf("unmarshal rewritten text frame: %v", err)
	}
	if decodedText.Result.BodyText != "<h1>ok</h1>" || decodedText.Result.Headers["Cache-Control"] != "no-cache" {
		t.Fatalf("unexpected rewritten text frame: %+v", decodedText.Result)
	}

	binRes := transparentBytesResponse(http.StatusOK, "application/octet-stream", []byte{1, 2, 3}, nil)
	binFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": binRes})
	rewrittenBin := rewriteTransparentHTTPFrame(binFrame)
	var decodedBin struct {
		Result struct {
			BodyBase64 string `json:"body_base64"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewrittenBin, &decodedBin); err != nil {
		t.Fatalf("unmarshal rewritten binary frame: %v", err)
	}
	if decodedBin.Result.BodyBase64 != "AQID" {
		t.Fatalf("expected AQID base64, got %q", decodedBin.Result.BodyBase64)
	}

	// 6. Invalid DatabaseURL scrubs DSN credentials cleanly
	secretDSN := "postgres://user:super-secret-pass@127.0.0.1:1/bad"
	if _, err := NewPlugin(Config{DatabaseURL: secretDSN}); err == nil {
		t.Fatal("expected error for unreachable DatabaseURL")
	} else if strings.Contains(err.Error(), "super-secret-pass") {
		t.Fatalf("DatabaseURL password leaked in error: %v", err)
	}
}
