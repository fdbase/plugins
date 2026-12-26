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
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	// 1. Serving /apps/ext-scenario-sandbox/* via http.invoke with correct MIME & Cache-Control
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-scenario-sandbox", "text/html", "no-cache"},
		{"/apps/ext-scenario-sandbox/index.html", "text/html", "no-cache"},
		{"/apps/ext-scenario-sandbox/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-scenario-sandbox/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-scenario-sandbox/app.js", "text/javascript", "public, max-age=300"},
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
		"/apps/ext-scenario-sandbox/../main.go",
		"/apps/ext-scenario-sandbox/..\\main.go",
		"/apps/ext-scenario-sandbox/sub/index.html",
		"/apps/ext-scenario-sandbox/not-found.js",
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
		Path:   "/apps/ext-scenario-sandbox/index.html",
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
	t.Logf("ext-scenario-sandbox/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Automated Tone UI v1.3 + sandboxed iframe security static gates across all web/* files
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
		if strings.Contains(text, "innerHTML") {
			t.Fatalf("web/%s contains forbidden 'innerHTML' (must use XSS-safe DOM builders)", e.Name())
		}
		if m := externalURLRe.FindString(text); m != "" {
			t.Fatalf("web/%s contains forbidden external URL %q", e.Name(), m)
		}
		if e.Name() == "app.js" && directFetchRe.MatchString(text) {
			t.Fatalf("web/app.js contains forbidden direct fetch() call; must route via rpc.js api_proxy")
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
			start := strings.Index(text, `class="sb-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing sb-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("New Baseline L0 form has %d controls (max 4 allowed)", controls)
			}
			for _, jargon := range []string{"HMAC", "JSON", "Ontology", "OSP", "PSP", "HITL", "Sidecar", "Schema", "bps"} {
				if strings.Contains(text, jargon) {
					t.Fatalf("web/index.html contains forbidden technical jargon %q", jargon)
				}
			}
		}
	}
}

func TestMigrationsSQL_IdempotentIsolatedNoFloatMoney_AndL2Manifest(t *testing.T) {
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
	for _, tbl := range AppSandboxTableNames {
		if !strings.Contains(allSQL, tbl) {
			t.Fatalf("migrations missing expected table %q", tbl)
		}
	}
	if err := appstorekit.AuditRLSMigrations(AppSandboxSchemaName, migrations, AppSandboxTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}

	// Verify L2 ManifestV2 contract
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	m := plug.ManifestV2()
	if m.ID != "fdbase.ext-scenario-sandbox" || m.Slug != "ext-scenario-sandbox" || m.Version != "1.0.0" {
		t.Fatalf("unexpected manifest identity: id=%q slug=%q version=%q", m.ID, m.Slug, m.Version)
	}
	if m.Runtime.Transport != extsdk.TransportUnixSocket || m.Runtime.Endpoint != "" {
		t.Fatalf("expected unix_socket with empty endpoint, got transport=%q endpoint=%q", m.Runtime.Transport, m.Runtime.Endpoint)
	}
	if m.Storage == nil || m.Storage.PGIsolation != "app_schema" || m.Storage.SchemaName != AppSandboxSchemaName || m.Storage.MigrationsDir != "./migrations" {
		t.Fatalf("unexpected storage spec: %+v", m.Storage)
	}
	hasProvides := map[string]bool{}
	for _, tok := range m.Provides {
		hasProvides[tok] = true
	}
	for _, req := range []string{
		"cap.scenario.sandbox/v1",
		"http.invoke",
		"http.assets",
		"fdb.tool.provider",
		"tool.sandbox.create_baseline",
		"tool.sandbox.simulate",
		"tool.sandbox.compare_scenarios",
		"tool.sandbox.cashflow_stress",
		"tool.sandbox.sensitivity_grid",
		"tool.sandbox.export_brief",
	} {
		if !hasProvides[req] {
			t.Fatalf("manifest provides missing %q", req)
		}
	}
	if len(m.UISlots) < 2 {
		t.Fatalf("expected >= 2 uiSlots, got %d", len(m.UISlots))
	}
}

func TestL2HTTPRoutes_Healthz_TransparentFrameRewrite_AndSecretScrubbing(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	// 1. Prefixed /healthz reports L2 schema & storage_mode
	rHealth := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-scenario-sandbox/healthz",
	})
	if rHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET prefixed healthz status=%d", rHealth.StatusCode)
	}
	var hMap map[string]any
	if err := json.Unmarshal(rHealth.Body, &hMap); err != nil {
		t.Fatalf("unmarshal healthz: %v", err)
	}
	if hMap["schema"] != AppSandboxSchemaName || hMap["storage_mode"] != StorageModeMemory {
		t.Fatalf("unexpected healthz L2 metadata: %+v", hMap)
	}

	// 2. Transparent HTTP frame rewrite for text and base64 wire v2 static assets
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
	if !strings.Contains(string(rewrittenBin), `"body_base64":"AQID"`) {
		t.Fatalf("unexpected rewritten binary frame: %s", string(rewrittenBin))
	}

	// 3. Invalid DatabaseURL scrubs DSN credentials cleanly
	secretDSN := "postgres://user:super-secret-pass@127.0.0.1:1/bad"
	if _, err := NewPlugin(Config{DatabaseURL: secretDSN}); err == nil {
		t.Fatal("expected error for unreachable DatabaseURL")
	} else if strings.Contains(err.Error(), "super-secret-pass") {
		t.Fatalf("DatabaseURL password leaked in error: %v", err)
	}
}
