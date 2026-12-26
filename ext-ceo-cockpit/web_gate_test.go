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

	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestWebStaticAssetsServing_AndSecurityAndToneUIGates(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	// 1. Serving /apps/ext-ceo-cockpit/* via http.invoke with correct MIME & Cache-Control
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-ceo-cockpit", "text/html", "no-cache"},
		{"/apps/ext-ceo-cockpit/index.html", "text/html", "no-cache"},
		{"/apps/ext-ceo-cockpit/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-ceo-cockpit/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-ceo-cockpit/app.js", "text/javascript", "public, max-age=300"},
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
		"/apps/ext-ceo-cockpit/../main.go",
		"/apps/ext-ceo-cockpit/..\\main.go",
		"/apps/ext-ceo-cockpit/sub/index.html",
		"/apps/ext-ceo-cockpit/not-found.js",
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
		Path:   "/apps/ext-ceo-cockpit/index.html",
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
	t.Logf("ext-ceo-cockpit/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Automated Tone UI v1.3 + sandboxed iframe security static checks across all web/* files
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	externalURLRe := regexp.MustCompile(`https?://`)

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
			t.Fatalf("web/%s contains forbidden external URL %q", e.Name(), m)
		}
		if strings.HasSuffix(e.Name(), ".js") && directFetchRe.MatchString(text) {
			t.Fatalf("web/%s contains forbidden direct fetch() call; must use MessageChannel api_proxy", e.Name())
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
			start := strings.Index(text, `class="ck-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing ck-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("Quick Entry L0 form has %d controls (max 4 allowed)", controls)
			}
			for _, jargon := range []string{"HMAC", "JSON", "Ontology", "OSP", "PSP", "HITL", "Sidecar", "Schema", "bps"} {
				if strings.Contains(text, jargon) {
					t.Fatalf("web/index.html contains forbidden technical jargon %q", jargon)
				}
			}
		}
	}
}

func TestMigrationsSQL_IdempotentIsolatedNoFloatMoney(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("expected at least 1 embedded SQL migration")
	}

	var combined strings.Builder
	for _, m := range migrations {
		upper := strings.ToUpper(m.SQL)
		if strings.Contains(strings.ToLower(m.SQL), "public.") {
			t.Fatalf("migration %s must not reference public.", m.Name)
		}
		for _, forbiddenType := range []string{"FLOAT", "DOUBLE PRECISION", "REAL", "NUMERIC"} {
			re := regexp.MustCompile(`\b` + forbiddenType + `\b`)
			if re.MatchString(upper) {
				t.Fatalf("migration %s must not use floating/numeric money type %s (use BIGINT integer cents)", m.Name, forbiddenType)
			}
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
	for _, tbl := range AppCockpitTableNames {
		if !strings.Contains(allSQL, tbl) {
			t.Fatalf("migrations missing expected table %q", tbl)
		}
	}
	if err := appstorekit.AuditRLSMigrations(AppCockpitSchemaName, migrations, AppCockpitTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}
}

func TestL2HTTPRoutes_PrefixStripping_BriefSnapshots_AndTransparentFrameRewrite(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	// 1. Full /api/v1/ext/routes/ext-ceo-cockpit/* prefix is stripped cleanly
	rHealth := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-ceo-cockpit/healthz",
	})
	if rHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET prefixed healthz status=%d", rHealth.StatusCode)
	}
	var hMap map[string]any
	if err := json.Unmarshal(rHealth.Body, &hMap); err != nil {
		t.Fatalf("unmarshal healthz: %v", err)
	}
	if hMap["schema"] != AppCockpitSchemaName || hMap["storage_mode"] != "memory" {
		t.Fatalf("unexpected healthz L2 metadata: %+v", hMap)
	}

	// 2. Empty briefs list -> count 0
	rEmpty := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-ceo-cockpit/briefs",
	})
	if rEmpty.StatusCode != http.StatusOK {
		t.Fatalf("GET /briefs status=%d", rEmpty.StatusCode)
	}

	// 3. Create morning brief, then list via /briefs and fetch via /briefs/{id}
	briefBody := json.RawMessage(`{
		"as_of_date": "2026-12-25",
		"company_name": "测试工贸",
		"orders": [
			{"order_id": "SO-L2-1", "customer_id": "C1", "customer_name": "客户甲", "gross_revenue": "50000.00", "procurement_cost": "30000.00"}
		]
	}`)
	rGen := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/v1/ext/routes/ext-ceo-cockpit/morning-brief",
		Body:   briefBody,
	})
	if rGen.StatusCode != http.StatusOK {
		t.Fatalf("POST /morning-brief status=%d body=%s", rGen.StatusCode, string(rGen.Body))
	}

	rList := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/briefs",
		Query:  "limit=10",
	})
	if rList.StatusCode != http.StatusOK {
		t.Fatalf("GET /briefs status=%d", rList.StatusCode)
	}
	var listPayload struct {
		Count  int            `json:"count"`
		Briefs []BriefSummary `json:"briefs"`
	}
	if err := json.Unmarshal(rList.Body, &listPayload); err != nil {
		t.Fatalf("unmarshal /briefs: %v", err)
	}
	if listPayload.Count != 1 || len(listPayload.Briefs) != 1 {
		t.Fatalf("expected 1 brief snapshot, got %+v", listPayload)
	}

	rSnap := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/briefs/" + listPayload.Briefs[0].ID,
	})
	if rSnap.StatusCode != http.StatusOK {
		t.Fatalf("GET /briefs/{id} status=%d", rSnap.StatusCode)
	}
	var snap MorningBriefResult
	if err := json.Unmarshal(rSnap.Body, &snap); err != nil {
		t.Fatalf("unmarshal /briefs/{id}: %v", err)
	}
	if snap.CompanyName != "测试工贸" {
		t.Fatalf("unexpected snapshot company_name %q", snap.CompanyName)
	}

	rMiss := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/briefs/brf-does-not-exist",
	})
	if rMiss.StatusCode != http.StatusNotFound {
		t.Fatalf("GET missing brief expected 404, got %d", rMiss.StatusCode)
	}

	// 4. Transparent HTTP frame rewrite for text and base64 wire v2 static assets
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

	// 5. Invalid DatabaseURL scrubs DSN credentials cleanly
	secretDSN := "postgres://user:super-secret-pass@127.0.0.1:1/bad"
	if _, err := NewPlugin(Config{DatabaseURL: secretDSN}); err == nil {
		t.Fatal("expected error for unreachable DatabaseURL")
	} else if strings.Contains(err.Error(), "super-secret-pass") {
		t.Fatalf("DatabaseURL password leaked in error: %v", err)
	}
}
