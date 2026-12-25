package ui

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// G-UX-08 & G-SEC-05 (UI): Verifies static serving, traversal rejection, <= 35 KB gzip budget,
// Tone UI v1.3 compliance, zero-script inner iframe sandbox, L0 <= 4 form controls, and S0 zero jargon.
func TestEmbeddedUI_Serving_SizeBudget_Security_AndHCIGuardrails(t *testing.T) {
	// 1. Serving /apps/ext-mail-archive/* via ServeAssetHTTP.
	for _, tc := range []struct {
		path string
		mime string
	}{
		{"/apps/ext-mail-archive", "text/html"},
		{"/apps/ext-mail-archive/index.html", "text/html"},
		{"/apps/ext-mail-archive/styles.css", "text/css"},
		{"/apps/ext-mail-archive/rpc.js", "text/javascript"},
		{"/apps/ext-mail-archive/app.js", "text/javascript"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		ServeAssetHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", tc.path, rec.Code)
		}
		if !strings.HasPrefix(rec.Header().Get("Content-Type"), tc.mime) {
			t.Fatalf("GET %s expected Content-Type %s*, got %q", tc.path, tc.mime, rec.Header().Get("Content-Type"))
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s missing X-Content-Type-Options: nosniff", tc.path)
		}
	}

	// Path traversal MUST fail closed with 404.
	for _, badPath := range []string{
		"/apps/ext-mail-archive/../embed.go",
		"/apps/ext-mail-archive/..\\embed.go",
		"/apps/ext-mail-archive/assets/index.html",
	} {
		if _, _, ok := ReadAsset(badPath); ok {
			t.Fatalf("ReadAsset(%q) MUST fail closed", badPath)
		}
	}

	// 2. Hard <= 35 KB gzip budget across all embedded assets.
	infos, totalGzip, err := MeasureAssets()
	if err != nil {
		t.Fatalf("MeasureAssets: %v", err)
	}
	if len(infos) < 4 {
		t.Fatalf("expected >= 4 embedded UI assets, got %d", len(infos))
	}
	if totalGzip > MaxAssetsGzipBytes {
		t.Fatalf("embedded UI gzip size %d exceeds %d byte budget (35 KB)", totalGzip, MaxAssetsGzipBytes)
	}
	t.Logf("ext-mail-archive/ui total gzip size: %d bytes (%.2f KB / 35 KB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 3. Static Tone UI v1.3, sandboxed iframe, and HCI L0 zero-jargon checks.
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	l2BlockRe := regexp.MustCompile(`(?s)<details[^>]*class="[^"]*l2-disclosure[^"]*"[^>]*>.*?</details>`)
	innerIframeRe := regexp.MustCompile(`<iframe[^>]*id="mail-body-frame"[^>]*>`)

	entries, err := fs.ReadDir(embeddedAssetsFS, "assets")
	if err != nil {
		t.Fatalf("read assets dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedAssetsFS, "assets/"+e.Name())
		if err != nil {
			t.Fatalf("read assets/%s: %v", e.Name(), err)
		}
		text := string(raw)

		if strings.Contains(text, "transition-all") {
			t.Fatalf("assets/%s contains forbidden 'transition-all'", e.Name())
		}
		if strings.Contains(text, "document.cookie") {
			t.Fatalf("assets/%s contains forbidden 'document.cookie'", e.Name())
		}
		if strings.Contains(text, "allow-same-origin") {
			t.Fatalf("assets/%s contains forbidden 'allow-same-origin'", e.Name())
		}
		if strings.HasSuffix(e.Name(), ".js") && directFetchRe.MatchString(text) {
			t.Fatalf("assets/%s contains forbidden direct fetch(); must route 100%% via api_proxy", e.Name())
		}

		if strings.HasSuffix(e.Name(), ".css") {
			if m := hexColorRe.FindString(text); m != "" {
				t.Fatalf("assets/%s contains forbidden hardcoded hex color %q", e.Name(), m)
			}
			if strings.Contains(text, "border-left: 3px") || strings.Contains(text, "border-left:3px") {
				t.Fatalf("assets/%s contains forbidden border-left: 3px", e.Name())
			}
			if strings.Contains(text, "infinite") {
				t.Fatalf("assets/%s contains forbidden idle infinite animation", e.Name())
			}
			for _, m := range fontSizeRe.FindAllStringSubmatch(text, -1) {
				px, _ := strconv.Atoi(m[1])
				if px < 12 {
					t.Fatalf("assets/%s has font-size %dpx < 12px minimum", e.Name(), px)
				}
			}
		}

		if e.Name() == "index.html" {
			// Verify inner mail body iframe is strictly zero-script and zero-same-origin.
			iframeTag := innerIframeRe.FindString(text)
			if iframeTag == "" {
				t.Fatalf("index.html missing inner mail-body-frame iframe")
			}
			if strings.Contains(iframeTag, "allow-scripts") || strings.Contains(iframeTag, "allow-same-origin") {
				t.Fatalf("inner mail-body-frame MUST NOT have allow-scripts or allow-same-origin: %s", iframeTag)
			}

			// Verify L0 mailbox connect wizard has <= 4 controls before L2 disclosure.
			start := strings.Index(text, `class="mail-l0-fields"`)
			if start < 0 {
				t.Fatalf("index.html missing mail-l0-fields marker")
			}
			end := strings.Index(text[start:], `class="l2-disclosure"`)
			if end <= 0 {
				t.Fatalf("index.html missing l2-disclosure after mail-l0-fields")
			}
			l0Block := text[start : start+end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("Mailbox L0 setup wizard has %d controls (max 4 allowed)", controls)
			}

			// Verify S0 L0 visible HTML (excluding <details class="l2-disclosure">) has ZERO banned jargon.
			l0VisibleHTML := l2BlockRe.ReplaceAllString(text, "")
			bannedL0Terms := []string{
				"IMAP", "SMTP", "UIDVALIDITY", "CONDSTORE", "QRESYNC",
				"RFC 5322", "MIME", "XOAUTH2", "DKIM", "DMARC", "SPF",
				"Message-ID", "In-Reply-To", "S3 CAS", "SHA-256", "TSVECTOR",
				"JWZ", "Sidecar", "HTTP 4", "HTTP 5",
			}
			for _, term := range bannedL0Terms {
				if strings.Contains(l0VisibleHTML, term) {
					t.Fatalf("L0 visible HTML contains banned technical jargon %q (must stay inside l2-disclosure)", term)
				}
			}
		}
	}
}
