package main

import (
	"io/fs"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestWebStaticAssetsServing_AndSecurityAndToneUIGates(t *testing.T) {
	p, _ := newTestPlugin(t)
	admin := adminPrincipal()

	// 1. Serving /apps/ext-pm/index.html, styles.css, rpc.js, app.js via http.invoke
	for _, tc := range []struct {
		path string
		mime string
	}{
		{"/apps/ext-pm", "text/html"},
		{"/apps/ext-pm/index.html", "text/html"},
		{"/apps/ext-pm/styles.css", "text/css"},
		{"/apps/ext-pm/rpc.js", "text/javascript"},
		{"/apps/ext-pm/app.js", "text/javascript"},
	} {
		res := invokeHTTP(t, p, admin, http.MethodGet, tc.path, "", nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", tc.path, res.StatusCode)
		}
		if !strings.HasPrefix(res.Headers["Content-Type"], tc.mime) {
			t.Fatalf("GET %s expected Content-Type %s*, got %q", tc.path, tc.mime, res.Headers["Content-Type"])
		}
	}

	// Path traversal MUST fail closed with 404
	trav := invokeHTTP(t, p, admin, http.MethodGet, "/apps/ext-pm/../main.go", "", nil)
	if trav.StatusCode != http.StatusNotFound {
		t.Fatalf("traversal expected 404, got %d", trav.StatusCode)
	}

	// 2. Total gzip size budget STRICTLY <= 35 KB
	infos, totalGzip, err := MeasureEmbeddedWebAssets()
	if err != nil {
		t.Fatalf("MeasureEmbeddedWebAssets: %v", err)
	}
	if len(infos) < 4 {
		t.Fatalf("expected >= 4 embedded web assets, got %d", len(infos))
	}
	if totalGzip > MaxWebAssetsGzipBytes {
		t.Fatalf("embedded web assets gzip size %d exceeds %d byte budget (35 KB)", totalGzip, MaxWebAssetsGzipBytes)
	}
	t.Logf("ext-pm/web total gzip size: %d bytes (%.2f KB / 35 KB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Automated Tone UI v1.3 + Sandboxed iframe security static checks across all ext-pm/web/* files
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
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

		// Zero transition-all anywhere
		if strings.Contains(text, "transition-all") {
			t.Fatalf("web/%s contains forbidden 'transition-all'", e.Name())
		}
		// Zero document.cookie anywhere
		if strings.Contains(text, "document.cookie") {
			t.Fatalf("web/%s contains forbidden 'document.cookie'", e.Name())
		}
		// Zero direct fetch() calls (must route 100% through MessageChannel api_proxy)
		if strings.HasSuffix(e.Name(), ".js") && directFetchRe.MatchString(text) {
			t.Fatalf("web/%s contains forbidden direct fetch() call; must use MessageChannel api_proxy", e.Name())
		}
		// CSS-specific Tone UI gates: zero #hex color literals, all font-size >= 12px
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
		// HTML L0 progressive disclosure check: New Item modal L0 section has <= 4 form controls
		if e.Name() == "index.html" {
			start := strings.Index(text, `class="pm-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing pm-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("New Work Item L0 form has %d controls (max 4 allowed)", controls)
			}
		}
	}
}
