package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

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

	// 1. Serving /apps/ext-ai-ledger/* via http.invoke with correct MIME & Cache-Control
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-ai-ledger", "text/html", "no-cache"},
		{"/apps/ext-ai-ledger/index.html", "text/html", "no-cache"},
		{"/apps/ext-ai-ledger/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-ai-ledger/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-ai-ledger/app.js", "text/javascript", "public, max-age=300"},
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
		"/apps/ext-ai-ledger/../main.go",
		"/apps/ext-ai-ledger/..\\main.go",
		"/apps/ext-ai-ledger/sub/index.html",
		"/apps/ext-ai-ledger/not-found.js",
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
		Path:   "/apps/ext-ai-ledger/index.html",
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
	t.Logf("ext-ai-ledger/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Automated Tone UI v1.3 + XSS-safe pure DOM + sandboxed iframe security gates
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	externalURLRe := regexp.MustCompile(`https?://`)
	unsafeDOMRe := regexp.MustCompile(`\b(innerHTML|outerHTML|insertAdjacentHTML)\b`)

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
		if strings.HasSuffix(e.Name(), ".js") {
			if m := unsafeDOMRe.FindString(text); m != "" {
				t.Fatalf("web/%s contains forbidden XSS-prone DOM sink %q (must use pure DOM createElement/textContent)", e.Name(), m)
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
			// Verify EVERY modal L0 block has <= 4 controls before its l2-disclosure block
			blocks := strings.Split(text, `class="lg-l0-fields"`)
			if len(blocks) < 3 {
				t.Fatalf("expected >= 2 modals with lg-l0-fields in index.html, found %d", len(blocks)-1)
			}
			for idx := 1; idx < len(blocks); idx++ {
				end := strings.Index(blocks[idx], `class="l2-disclosure"`)
				if end <= 0 {
					t.Fatalf("modal #%d missing l2-disclosure progressive disclosure marker", idx)
				}
				l0Block := blocks[idx][:end]
				controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
				if controls > 4 {
					t.Fatalf("modal #%d L0 form has %d controls (max 4 allowed)", idx, controls)
				}
			}
			for _, jargon := range []string{"HMAC", "JSON", "Ontology", "OSP", "PSP", "HITL", "Sidecar", "Schema", "bps", "micro_units"} {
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
				t.Fatalf("migration %s must not use floating/numeric money type %s (use BIGINT)", m.Name, forbiddenType)
			}
		}
		if strings.Contains(upper, "CREATE TABLE ") && !strings.Contains(upper, "CREATE TABLE IF NOT EXISTS") {
			t.Fatalf("migration %s has non-idempotent CREATE TABLE", m.Name)
		}
		if strings.Contains(upper, "CREATE INDEX ") && !strings.Contains(upper, "CREATE INDEX IF NOT EXISTS") {
			t.Fatalf("migration %s has non-idempotent CREATE INDEX", m.Name)
		}
		if strings.Contains(upper, "CREATE UNIQUE INDEX ") && !strings.Contains(upper, "CREATE UNIQUE INDEX IF NOT EXISTS") {
			t.Fatalf("migration %s has non-idempotent CREATE UNIQUE INDEX", m.Name)
		}
		combined.WriteString(m.SQL)
		combined.WriteByte('\n')
	}

	allSQL := combined.String()
	for _, tbl := range AppLedgerTableNames {
		if !strings.Contains(allSQL, tbl) {
			t.Fatalf("migrations missing expected table %q", tbl)
		}
	}
	if !strings.Contains(allSQL, "WHERE idempotency_key <> ''") {
		t.Fatal("migrations missing partial unique index on idempotency_key")
	}
	if err := appstorekit.AuditRLSMigrations(AppLedgerSchemaName, migrations, AppLedgerTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}
}

func TestNoFloat64InAccountingCode_AndTransparentFrameRewrite_AndSecretScrub(t *testing.T) {
	// 1. Static guard: zero float64 in core accounting & storage source files
	for _, src := range []string{"pricing.go", "ledger.go", "store.go", "store_mem.go", "store_pg.go"} {
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		if strings.Contains(string(raw), "float64") || strings.Contains(string(raw), "float32") {
			t.Fatalf("%s must not use float64/float32 (100%% pure int64/big.Int money accounting)", src)
		}
	}

	// 2. Transparent HTTP frame rewrite (text and base64)
	textRes := transparentTextResponse(http.StatusOK, "text/html; charset=utf-8", "<h1>ledger</h1>", map[string]string{"Cache-Control": "no-cache"})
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
	if decodedText.Result.BodyText != "<h1>ledger</h1>" || decodedText.Result.Headers["Cache-Control"] != "no-cache" {
		t.Fatalf("unexpected rewritten text frame: %+v", decodedText.Result)
	}

	binRes := transparentBytesResponse(http.StatusOK, "application/octet-stream", []byte{1, 2, 3}, nil)
	binFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": binRes})
	rewrittenBin := rewriteTransparentHTTPFrame(binFrame)
	if !strings.Contains(string(rewrittenBin), `"body_base64":"AQID"`) {
		t.Fatalf("unexpected rewritten binary frame: %s", string(rewrittenBin))
	}

	// 3. Invalid DatabaseURL scrubs credentials cleanly
	secretDSN := "postgres://user:super-secret-ledger-pass@127.0.0.1:1/bad"
	if _, err := NewPlugin(Config{DatabaseURL: secretDSN}); err == nil {
		t.Fatal("expected error for unreachable DatabaseURL")
	} else if strings.Contains(err.Error(), "super-secret-ledger-pass") {
		t.Fatalf("DatabaseURL password leaked in error: %v", err)
	}
}
