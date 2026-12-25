package main

import (
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestWebStaticAssetsServing_AndSecurityAndToneUIGates(t *testing.T) {
	// 1. Embedded static assets served under /apps/ext-tencent-meeting/*
	for _, tc := range []struct {
		path string
		mime string
	}{
		{"/apps/ext-tencent-meeting", "text/html"},
		{"/apps/ext-tencent-meeting/index.html", "text/html"},
		{"/apps/ext-tencent-meeting/style.css", "text/css"},
		{"/apps/ext-tencent-meeting/app.js", "text/javascript"},
	} {
		data, ct, ok := ReadEmbeddedWebAsset(tc.path)
		if !ok {
			t.Fatalf("ReadEmbeddedWebAsset(%q) expected found, got not found", tc.path)
		}
		if len(data) == 0 {
			t.Fatalf("ReadEmbeddedWebAsset(%q) returned empty payload", tc.path)
		}
		if !strings.HasPrefix(ct, tc.mime) {
			t.Fatalf("ReadEmbeddedWebAsset(%q) expected MIME %s*, got %q", tc.path, tc.mime, ct)
		}
	}

	// Path traversal and missing assets MUST fail closed.
	for _, badPath := range []string{
		"/apps/ext-tencent-meeting/../main.go",
		"/apps/ext-tencent-meeting/..\\main.go",
		"/apps/ext-tencent-meeting/sub/index.html",
		"/apps/ext-tencent-meeting/does-not-exist.js",
		"/apps/ext-tencent-meeting/%00index.html",
	} {
		if _, _, ok := ReadEmbeddedWebAsset(badPath); ok {
			t.Fatalf("ReadEmbeddedWebAsset(%q) MUST fail closed, but succeeded", badPath)
		}
	}

	// 2. Total gzip size budget STRICTLY <= 35 KiB.
	infos, totalGzip, err := MeasureEmbeddedWebAssets()
	if err != nil {
		t.Fatalf("MeasureEmbeddedWebAssets: %v", err)
	}
	if len(infos) < 3 {
		t.Fatalf("expected >= 3 embedded web assets (index.html, style.css, app.js), got %d", len(infos))
	}
	if totalGzip > MaxWebAssetsGzipBytes {
		t.Fatalf("embedded web assets gzip size %d exceeds %d byte budget (35 KiB)", totalGzip, MaxWebAssetsGzipBytes)
	}
	t.Logf("ext-tencent-meeting/web total gzip size: %d bytes (%.2f KiB / 35.00 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Tone UI v1.3 + L2 sandboxed iframe security static gates across all web/* files.
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	heavyWeightRe := regexp.MustCompile(`font-weight:\s*(700|800|900|bold)\b`)
	externalURLRe := regexp.MustCompile(`https?://`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	xhrRe := regexp.MustCompile(`\bXMLHttpRequest\b`)
	jsURIRe := regexp.MustCompile(`(?i)javascript:`)
	inlineHandlerRe := regexp.MustCompile(`(?i)\bon[a-z]+\s*=`)
	scriptTagRe := regexp.MustCompile(`(?i)<script\b[^>]*>`)
	alertConfirmRe := regexp.MustCompile(`\b(alert|confirm|prompt)\s*\(`)

	entries, err := fs.ReadDir(embeddedWebFS, "web")
	if err != nil {
		t.Fatalf("read embedded web dir: %v", err)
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
		if directFetchRe.MatchString(text) {
			t.Fatalf("web/%s contains forbidden fetch() call; must route 100%% via MessageChannel api_proxy", e.Name())
		}
		if xhrRe.MatchString(text) {
			t.Fatalf("web/%s contains forbidden XMLHttpRequest", e.Name())
		}
		if jsURIRe.MatchString(text) {
			t.Fatalf("web/%s contains forbidden javascript: URI", e.Name())
		}
		if m := externalURLRe.FindString(text); m != "" {
			t.Fatalf("web/%s contains forbidden external URL %q (offline invariant)", e.Name(), m)
		}

		if strings.HasSuffix(e.Name(), ".css") {
			if m := hexColorRe.FindString(text); m != "" {
				t.Fatalf("web/%s contains forbidden hardcoded hex color %q; use var(--tone-*) tokens", e.Name(), m)
			}
			for _, m := range fontSizeRe.FindAllStringSubmatch(text, -1) {
				px, _ := strconv.Atoi(m[1])
				if px < 12 {
					t.Fatalf("web/%s has font-size %dpx < 12px Tone UI minimum", e.Name(), px)
				}
			}
			if m := heavyWeightRe.FindString(text); m != "" {
				t.Fatalf("web/%s contains forbidden heavy font-weight %q (Tone UI permits 400/500/600 only)", e.Name(), m)
			}
			if !strings.Contains(text, "--tone-bg") || !strings.Contains(text, `html[data-theme="dark"]`) {
				t.Fatalf("web/%s must bind --tone-* tokens with light/dark theme support", e.Name())
			}
		}

		if strings.HasSuffix(e.Name(), ".js") {
			if m := alertConfirmRe.FindString(text); m != "" {
				t.Fatalf("web/%s contains forbidden native dialog %q (Tone UI P1-10)", e.Name(), m)
			}
			for _, required := range []string{
				"fdbase.shell.rpc",
				"fdbase:rpc-init",
				"api_proxy",
				"get_theme_state",
				"theme_state_changed",
				"/api/v1/ext/routes/ext-tencent-meeting",
				"/config",
				"/meetings",
				"/ingest/file",
				"/ingest/upload/init",
				"/ingest/upload/chunk",
				"/ingest/upload/complete",
				"/ingest/share-url",
				"/sync/trigger",
				"/sync/status",
				"/companion/userscript.js",
			} {
				if !strings.Contains(text, required) {
					t.Fatalf("web/%s missing required RPC/API contract token %q", e.Name(), required)
				}
			}
		}

		if e.Name() == "index.html" {
			if m := inlineHandlerRe.FindString(text); m != "" {
				t.Fatalf("web/index.html contains forbidden inline event handler %q", m)
			}
			for _, tag := range scriptTagRe.FindAllString(text, -1) {
				if !strings.Contains(strings.ToLower(tag), "src=") {
					t.Fatalf("web/index.html contains forbidden inline <script> tag: %s", tag)
				}
			}
			for _, required := range []string{
				`id="panel-import"`,
				`id="panel-companion"`,
				`id="panel-sync"`,
				`id="consent-ack"`,
				`id="consent-mode"`,
				`id="retention-policy"`,
				`class="tm-disclosure l2-disclosure"`,
				"500246",
				`type="password"`,
			} {
				if !strings.Contains(text, required) {
					t.Fatalf("web/index.html missing required UI structure marker %q", required)
				}
			}
			// Verify L0 consent/import block before progressive disclosure stays concise (<= 4 controls).
			start := strings.Index(text, `class="tm-l0-fields"`)
			end := strings.Index(text, `class="tm-disclosure l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing tm-l0-fields or l2-disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("Import L0 block has %d controls (max 4 allowed)", controls)
			}
		}
	}
}
