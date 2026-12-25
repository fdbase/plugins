package main

import (
	"io/fs"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestUIStaticAssets_SecurityToneUIAndGzipBudgetGate(t *testing.T) {
	p := newTestPlugin(t)

	// 1. Serving /apps/ext-whiteboard/* over http.invoke
	for _, tc := range []struct {
		path string
		mime string
	}{
		{"/apps/ext-whiteboard", "text/html"},
		{"/apps/ext-whiteboard/index.html", "text/html"},
		{"/apps/ext-whiteboard/styles.css", "text/css"},
		{"/apps/ext-whiteboard/rpc.js", "text/javascript"},
		{"/apps/ext-whiteboard/adapter.js", "text/javascript"},
		{"/apps/ext-whiteboard/app.js", "text/javascript"},
	} {
		res := invokeWireHTTP(t, p, http.MethodGet, tc.path, "", nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", tc.path, res.StatusCode)
		}
		if !strings.HasPrefix(res.Headers["Content-Type"], tc.mime) {
			t.Fatalf("GET %s expected Content-Type %s*, got %q", tc.path, tc.mime, res.Headers["Content-Type"])
		}
		if res.Headers["X-Content-Type-Options"] != "nosniff" {
			t.Fatalf("GET %s missing X-Content-Type-Options: nosniff (got %q)", tc.path, res.Headers["X-Content-Type-Options"])
		}
		if res.Headers["Referrer-Policy"] != "no-referrer" {
			t.Fatalf("GET %s missing Referrer-Policy: no-referrer (got %q)", tc.path, res.Headers["Referrer-Policy"])
		}
		if tc.mime == "text/html" {
			if res.Headers["Content-Security-Policy"] != uiHTMLCSP {
				t.Fatalf("GET %s missing strict HTML CSP (got %q)", tc.path, res.Headers["Content-Security-Policy"])
			}
		}
	}

	// Path traversal MUST fail closed with 404
	trav := invokeWireHTTP(t, p, http.MethodGet, "/apps/ext-whiteboard/../main.go", "", nil)
	if trav.StatusCode != http.StatusNotFound {
		t.Fatalf("traversal expected 404, got %d", trav.StatusCode)
	}

	// 2. Total gzip budget STRICTLY < 35 KiB
	infos, totalGzip, err := MeasureEmbeddedUIAssets()
	if err != nil {
		t.Fatalf("MeasureEmbeddedUIAssets: %v", err)
	}
	if len(infos) < 5 {
		t.Fatalf("expected >= 5 embedded UI assets, got %d", len(infos))
	}
	if totalGzip >= MaxUIAssetsGzipBytes {
		t.Fatalf("embedded UI assets gzip size %d bytes must be strictly < %d bytes (35 KiB)", totalGzip, MaxUIAssetsGzipBytes)
	}
	t.Logf("ext-whiteboard/ui total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Strict static security & Tone UI v1.3 checks across all ext-whiteboard/ui/* files
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	xhrRe := regexp.MustCompile(`\bXMLHttpRequest\b`)
	evalRe := regexp.MustCompile(`\beval\s*\(`)
	innerHTMLRe := regexp.MustCompile(`\b(?:innerHTML|outerHTML)\b`)
	externalURLRe := regexp.MustCompile(`https?://[^\s"'<>]+`)

	entries, err := fs.ReadDir(embeddedUIFS, "ui")
	if err != nil {
		t.Fatalf("read ui dir: %v", err)
	}
	combined := strings.Builder{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedUIFS, "ui/"+e.Name())
		if err != nil {
			t.Fatalf("read ui/%s: %v", e.Name(), err)
		}
		text := string(raw)
		combined.WriteString(text)
		combined.WriteByte('\n')

		if strings.Contains(text, "transition-all") {
			t.Fatalf("ui/%s contains forbidden 'transition-all'", e.Name())
		}
		if strings.Contains(text, "document.cookie") {
			t.Fatalf("ui/%s contains forbidden 'document.cookie'", e.Name())
		}
		if strings.Contains(text, "allow-same-origin") {
			t.Fatalf("ui/%s mentions forbidden 'allow-same-origin'", e.Name())
		}
		if directFetchRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden direct fetch() call", e.Name())
		}
		if xhrRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden XMLHttpRequest reference", e.Name())
		}
		if innerHTMLRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden innerHTML/outerHTML usage", e.Name())
		}
		if evalRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden eval() call", e.Name())
		}
		if m := hexColorRe.FindString(text); m != "" {
			t.Fatalf("ui/%s contains forbidden hardcoded hex color %q (must consume --tone-* tokens)", e.Name(), m)
		}
		for _, u := range externalURLRe.FindAllString(text, -1) {
			if u != "http://www.w3.org/2000/svg" {
				t.Fatalf("ui/%s contains forbidden external URL %q", e.Name(), u)
			}
		}
		if strings.HasSuffix(e.Name(), ".css") {
			if !strings.Contains(text, "--tone-") {
				t.Fatalf("ui/%s must consume Tone UI --tone-* variables", e.Name())
			}
			for _, m := range fontSizeRe.FindAllStringSubmatch(text, -1) {
				px, _ := strconv.Atoi(m[1])
				if px < 12 {
					t.Fatalf("ui/%s has font-size %dpx < 12px minimum", e.Name(), px)
				}
			}
		}
	}

	// 4. Verify v2 Excalidraw & XYFlow experience + ExternalCanvasMountAdapter contracts
	allUI := combined.String()
	for _, token := range []string{
		"ExternalCanvasMountAdapter",
		"spatialBoardToXYFlow",
		"xyFlowToSpatialBoard",
		"wb-inspector",
		"rng-roughness",
		"rng-fill-opacity",
		"btn-export-png",
		"toDataURL",
		"wb-minimap",
		"btn-fit-view",
		"wb-quick-palette",
		"wb-port-out",
	} {
		if !strings.Contains(allUI, token) {
			t.Fatalf("ext-whiteboard/ui missing expected v2 contract symbol %q", token)
		}
	}
}

func TestWhiteboardUI_NodeSyntaxAndAdapterUnitTests(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node binary not available in PATH")
	}

	jsFiles, err := filepath.Glob(filepath.Join("ui", "*.js"))
	if err != nil || len(jsFiles) == 0 {
		t.Fatalf("glob ui/*.js failed: %v", err)
	}
	for _, f := range jsFiles {
		cmd := exec.Command(nodeBin, "--check", f)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("node --check %s failed: %v\n%s", f, err, string(out))
		}
	}

	testCmd := exec.Command(nodeBin, "--test", "adapter_test.mjs")
	if out, err := testCmd.CombinedOutput(); err != nil {
		t.Fatalf("node --test adapter_test.mjs failed: %v\n%s", err, string(out))
	}
}
