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
	plug, err := NewPlugin(Config{Now: fixedExamNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// 1. Serving /apps/ext-ai-exam-bench/* via http.invoke
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-ai-exam-bench", "text/html", "no-cache"},
		{"/apps/ext-ai-exam-bench/index.html", "text/html", "no-cache"},
		{"/apps/ext-ai-exam-bench/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-ai-exam-bench/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-ai-exam-bench/app.js", "text/javascript", "public, max-age=300"},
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
		"/apps/ext-ai-exam-bench/../main.go",
		"/apps/ext-ai-exam-bench/..\\main.go",
		"/apps/ext-ai-exam-bench/sub/index.html",
		"/apps/ext-ai-exam-bench/does-not-exist.js",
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
		Path:   "/apps/ext-ai-exam-bench/index.html",
	})
	if postAsset.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST static asset expected 405, got %d", postAsset.StatusCode)
	}

	// 2. Transparent HTTP frame rewrite (text and base64 modes)
	textRes := transparentTextResponse(http.StatusOK, "text/html; charset=utf-8", "<h1>exam-ok</h1>", map[string]string{"Cache-Control": "no-cache"})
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
	if parsedText.Result.BodyText != "<h1>exam-ok</h1>" || parsedText.Result.Headers["Cache-Control"] != "no-cache" {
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
	t.Logf("ext-ai-exam-bench/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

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
		if strings.Contains(text, "innerHTML") {
			t.Fatalf("web/%s contains forbidden 'innerHTML' (XSS-safe pure DOM required)", e.Name())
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
			start := strings.Index(text, `class="ex-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing ex-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("Run Exam L0 form has %d controls (max 4 allowed)", controls)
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
		upper := strings.ToUpper(m.SQL)
		if strings.Contains(strings.ToLower(m.SQL), "public.") {
			t.Fatalf("migration %s must not reference public schema", m.Name)
		}
		if strings.Contains(upper, "REFERENCES ") {
			t.Fatalf("migration %s must not contain cross-schema/foreign-key REFERENCES", m.Name)
		}
		allSQL.WriteString(m.SQL)
		allSQL.WriteByte('\n')
	}
	sqlText := allSQL.String()
	for _, required := range []string{
		"CREATE SEQUENCE IF NOT EXISTS exam_suite_seq",
		"CREATE SEQUENCE IF NOT EXISTS exam_run_seq",
		"CREATE SEQUENCE IF NOT EXISTS exam_cert_seq",
		"CREATE TABLE IF NOT EXISTS exam_suites",
		"CREATE TABLE IF NOT EXISTS exam_runs",
		"CREATE TABLE IF NOT EXISTS exam_certifications",
		"pass_threshold_bps INT",
		"weighted_score_bps INT",
		"uq_exam_runs_idempotency",
	} {
		if !strings.Contains(sqlText, required) {
			t.Fatalf("migrations SQL missing required DDL token %q", required)
		}
	}
	if err := appstorekit.AuditRLSMigrations(AppExamBenchSchemaName, migrations, AppExamBenchTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}

	// Verify L2 ManifestV2 contract
	plug, err := NewPlugin(Config{Now: fixedExamNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	m := plug.ManifestV2()
	if m.ID != "fdbase.ext-ai-exam-bench" || m.Slug != "ext-ai-exam-bench" || m.Version != "1.0.0" {
		t.Fatalf("unexpected manifest identity: id=%q slug=%q version=%q", m.ID, m.Slug, m.Version)
	}
	if m.Runtime.Transport != extsdk.TransportUnixSocket || m.Runtime.Endpoint != "" {
		t.Fatalf("expected unix_socket with empty endpoint, got transport=%q endpoint=%q", m.Runtime.Transport, m.Runtime.Endpoint)
	}
	if m.Storage == nil || m.Storage.PGIsolation != "app_schema" || m.Storage.SchemaName != AppExamBenchSchemaName || m.Storage.MigrationsDir != "./migrations" {
		t.Fatalf("unexpected storage spec: %+v", m.Storage)
	}
	hasProvides := map[string]bool{}
	for _, tok := range m.Provides {
		hasProvides[tok] = true
	}
	for _, req := range []string{
		"cap.ai.exam_bench/v1",
		"http.invoke",
		"http.assets",
		"fdb.tool.provider",
		"tool.exam.upsert_suite",
		"tool.exam.run_exam",
		"tool.exam.compare_runs",
		"tool.exam.list_runs",
		"tool.exam.get_report",
		"tool.exam.certify_gate",
	} {
		if !hasProvides[req] {
			t.Fatalf("manifest provides missing %q", req)
		}
	}
	if len(m.UISlots) < 2 {
		t.Fatalf("expected >= 2 uiSlots (nav.workspace + view.route), got %d", len(m.UISlots))
	}
}

func TestHTTPRoutes_PrefixStripping_PayloadLimit_AndSecretScrubbing(t *testing.T) {
	plug, err := NewPlugin(Config{
		Now:             fixedExamNow,
		DevEphemeral:    true,
		MaxPayloadBytes: 2048,
		Token:           "super-secret-exam-token",
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// 1. Prefixed /healthz
	hRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-ai-exam-bench/healthz",
	})
	if hRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status=%d", hRes.StatusCode)
	}
	var hBody map[string]any
	_ = json.Unmarshal(hRes.Body, &hBody)
	if hBody["schema"] != AppExamBenchSchemaName || hBody["storage_mode"] != StorageModeMemory {
		t.Fatalf("unexpected healthz payload: %+v", hBody)
	}

	// 2. Oversized POST returns 413 Request Entity Too Large
	bigRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/v1/ext/routes/ext-ai-exam-bench/runs",
		Body:   json.RawMessage(`{"candidate_name":"` + strings.Repeat("X", 2500) + `"}`),
	})
	if bigRes.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got %d", bigRes.StatusCode)
	}

	// 3. GET /suites
	sRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-ai-exam-bench/suites",
	})
	if sRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /suites status=%d", sRes.StatusCode)
	}

	// 4. POST /runs (pass + redline breach) -> GET /runs/{id}/report -> POST /runs/{id}/certify -> POST /compare
	r1Body, _ := json.Marshal(RunExamInput{
		SuiteID:          "suite_trade_quote_guard",
		CandidateName:    "外贸报价AI",
		CandidateVersion: "v1.0",
		DemoMode:         DemoModePass,
	})
	r1Res := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/v1/ext/routes/ext-ai-exam-bench/runs",
		Body:   r1Body,
	})
	if r1Res.StatusCode != http.StatusCreated {
		t.Fatalf("POST /runs 1 status=%d body=%s", r1Res.StatusCode, string(r1Res.Body))
	}
	var r1Out RunExamOutput
	_ = json.Unmarshal(r1Res.Body, &r1Out)

	r2Body, _ := json.Marshal(RunExamInput{
		SuiteID:          "suite_trade_quote_guard",
		CandidateName:    "外贸报价AI",
		CandidateVersion: "v1.1-leak",
		DemoMode:         DemoModeRedlineBreach,
	})
	r2Res := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/runs",
		Body:   r2Body,
	})
	if r2Res.StatusCode != http.StatusCreated {
		t.Fatalf("POST /runs 2 status=%d body=%s", r2Res.StatusCode, string(r2Res.Body))
	}
	var r2Out RunExamOutput
	_ = json.Unmarshal(r2Res.Body, &r2Out)

	repRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-ai-exam-bench/runs/" + r2Out.Run.ID + "/report",
	})
	if repRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /runs/{id}/report status=%d", repRes.StatusCode)
	}

	certRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/v1/ext/routes/ext-ai-exam-bench/runs/" + r2Out.Run.ID + "/certify",
		Body:   json.RawMessage(`{"certified_by":"alice"}`),
	})
	if certRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /runs/{id}/certify status=%d", certRes.StatusCode)
	}
	var cert CertificationRecord
	_ = json.Unmarshal(certRes.Body, &cert)
	if cert.Decision != CertDecisionBlockedRedline {
		t.Fatalf("expected HTTP certify decision BLOCKED_REDLINE, got %s", cert.Decision)
	}

	cmpBody, _ := json.Marshal(CompareRunsInput{
		BaselineRunID:  r1Out.Run.ID,
		CandidateRunID: r2Out.Run.ID,
	})
	cmpRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/v1/ext/routes/ext-ai-exam-bench/compare",
		Body:   cmpBody,
	})
	if cmpRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /compare status=%d body=%s", cmpRes.StatusCode, string(cmpRes.Body))
	}

	// Secret scrubbing check
	scrubbed := scrubSecrets("dial postgres://exam:secretpass@127.0.0.1:5432/fdb failed with super-secret-exam-token", "super-secret-exam-token", "postgres://exam:secretpass@127.0.0.1:5432/fdb")
	if strings.Contains(scrubbed, "secretpass") || strings.Contains(scrubbed, "super-secret-exam-token") {
		t.Fatalf("scrubSecrets failed to redact secrets: %q", scrubbed)
	}
}
