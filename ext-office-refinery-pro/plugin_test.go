package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func invokeRefineryTool(t *testing.T, plug *Plugin, toolName string, args map[string]any) *extsdk.ToolResult {
	t.Helper()
	argBytes, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	params, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: argBytes,
	})
	if err != nil {
		t.Fatalf("marshal invocation: %v", err)
	}
	raw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolInvoke, params)
	if rpcErr != nil {
		t.Fatalf("tool %s rpc error: %v", toolName, rpcErr)
	}
	var res extsdk.ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal tool %s result: %v", toolName, err)
	}
	return &res
}

func TestManifestComplianceAndTools(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m := plug.ManifestV2()
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m.License != "Apache-2.0" || m.Slug != "ext-office-refinery-pro" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		t.Fatalf("expected zero egressDomains, got %v", m.Permissions.EgressDomains)
	}

	rawList, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list: %v", rpcErr)
	}
	var tools []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &tools); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(tools) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(tools))
	}
	want := map[string]bool{
		ToolParseDocument: false,
		ToolVerifyNumbers: false,
		ToolHealth:        false,
	}
	for _, spec := range tools {
		if err := spec.Validate(); err != nil {
			t.Fatalf("invalid tool spec %s: %v", spec.Name, err)
		}
		if !spec.ReadOnly || spec.RiskLevel != extsdk.RiskL0 {
			t.Fatalf("tool %s must be ReadOnly L0, got %+v", spec.Name, spec)
		}
		want[spec.Name] = true
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("missing expected tool %q", name)
		}
	}
}

func TestXbergAndDocling_EndToEndParsing_DocIRv2_AndRoutingFallback(t *testing.T) {
	xbergCalls := 0
	xbergSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.URL.Path == "/extract" && r.Method == http.MethodPost {
			xbergCalls++
			if got := r.Header.Get("Authorization"); got != "Bearer xberg-secret-1" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{
				"markdown": "# Procurement Contract\n\nEffective date: 2026-03-05.\n\nAccording to 第12条, total price is ¥120,000 with a 15% advance payment.\n\n| Item | Amount |\n| --- | --- |\n| License | ¥120,000 |",
				"text": "Procurement Contract. Effective date: 2026年03月05日. 第十二条 金额 RMB 120,000.00，预付款 15.0%。",
				"page_count": 3,
				"metadata": {"ocr": true}
			}]`))
			return
		}
		http.NotFound(w, r)
	}))
	defer xbergSrv.Close()

	doclingCalls := 0
	doclingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.URL.Path == "/v1/convert/file" && r.Method == http.MethodPost {
			doclingCalls++
			if got := r.Header.Get("Authorization"); got != "Bearer docling-secret-2" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "success",
				"document": {
					"filename": "financial-q4.pdf",
					"md_content": "# Q4 Financial Table\n\n| Division | Revenue | Margin |\n| --- | --- | --- |\n| Cloud | ¥3,120万元 | 78.2% |\n| Services | ¥1,150万元 | 41.5% |",
					"text_content": "Q4 Financial Table Cloud 3120万元 78.2% Services 1150万元 41.5%",
					"json_content": {"pages": {"1": {}, "2": {}}}
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer doclingSrv.Close()

	plug, err := NewPlugin(Config{
		DefaultEngine:   EngineAuto,
		XbergURL:        xbergSrv.URL,
		XbergAPIToken:   "xberg-secret-1",
		DoclingURL:      doclingSrv.URL,
		DoclingAPIToken: "docling-secret-2",
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. Health tool checks both engines healthy.
	healthRes := invokeRefineryTool(t, plug, ToolHealth, map[string]any{})
	if healthRes.IsError {
		t.Fatalf("health tool error: %s", healthRes.Content)
	}
	var hRep HealthReport
	if err := json.Unmarshal(healthRes.Data, &hRep); err != nil {
		t.Fatalf("unmarshal health report: %v", err)
	}
	if !hRep.Healthy || len(hRep.Engines) != 2 || !hRep.Engines[0].Healthy || !hRep.Engines[1].Healthy {
		t.Fatalf("expected both xberg and docling healthy, got %+v", hRep)
	}

	// 2. General PDF under auto -> routes to Xberg, produces fdb.docir/v2 + .fdbdoc.md + numeric_integrity PASS.
	samplePDF := []byte("%PDF-1.4\n%fake-pdf-payload\n%%EOF\n")
	xRes := invokeRefineryTool(t, plug, ToolParseDocument, map[string]any{
		"filename":       "scanned-contract.pdf",
		"content_base64": base64.StdEncoding.EncodeToString(samplePDF),
		"enable_ocr":     true,
		"reference_text": "2026年03月05日 第十二条 RMB 120,000.00 预付款 15.0% License ¥120,000",
	})
	if xRes.IsError {
		t.Fatalf("xberg parse failed: %s", xRes.Content)
	}
	var xOut ParsedDocumentResult
	if err := json.Unmarshal(xRes.Data, &xOut); err != nil {
		t.Fatalf("unmarshal xberg output: %v", err)
	}
	if xOut.Engine != EngineXberg || xOut.PageCount != 3 || xOut.TableCount != 1 {
		t.Fatalf("unexpected xberg output metadata: %+v", xOut)
	}
	if xOut.DocIR == nil || xOut.DocIR.Schema != "fdb.docir/v2" || xOut.DocIR.Modality != "document" {
		t.Fatalf("invalid fdb.docir/v2 envelope: %+v", xOut.DocIR)
	}
	if !strings.Contains(xOut.FDBDocMarkdown, "<!-- #blk_") || !strings.Contains(xOut.FDBDocMarkdown, "schema: fdb.docir/v2") {
		t.Fatalf("invalid .fdbdoc.md output:\n%s", xOut.FDBDocMarkdown)
	}
	if !xOut.NumericIntegrity.Passed {
		t.Fatalf("expected ADR-0007 numeric integrity PASS, got %+v", xOut.NumericIntegrity)
	}

	// 3. prefer_tables=true under auto -> routes to Docling TableFormer!
	dRes := invokeRefineryTool(t, plug, ToolParseDocument, map[string]any{
		"filename":       "financial-q4.pdf",
		"content_base64": base64.StdEncoding.EncodeToString(samplePDF),
		"prefer_tables":  true,
	})
	if dRes.IsError {
		t.Fatalf("docling parse failed: %s", dRes.Content)
	}
	var dOut ParsedDocumentResult
	if err := json.Unmarshal(dRes.Data, &dOut); err != nil {
		t.Fatalf("unmarshal docling output: %v", err)
	}
	if dOut.Engine != EngineDocling || dOut.PageCount != 2 || dOut.TableCount != 1 {
		t.Fatalf("unexpected docling output: %+v", dOut)
	}
	if !dOut.NumericIntegrity.Passed {
		t.Fatalf("expected docling numeric integrity PASS, got %+v", dOut.NumericIntegrity)
	}
	if xbergCalls != 1 || doclingCalls != 1 {
		t.Fatalf("expected 1 xberg call and 1 docling call, got xberg=%d docling=%d", xbergCalls, doclingCalls)
	}

	// 4. Fallback: when Xberg returns HTTP 500 under engine=auto, transparently falls back to Docling!
	brokenXberg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "engine overloaded", http.StatusInternalServerError)
	}))
	defer brokenXberg.Close()

	fbPlug, err := NewPlugin(Config{
		DefaultEngine:   EngineAuto,
		XbergURL:        brokenXberg.URL,
		DoclingURL:      doclingSrv.URL,
		DoclingAPIToken: "docling-secret-2",
	})
	if err != nil {
		t.Fatalf("NewPlugin(fallback): %v", err)
	}
	defer fbPlug.Close()

	fbRes := invokeRefineryTool(t, fbPlug, ToolParseDocument, map[string]any{
		"filename":       "fallback.pdf",
		"content_base64": base64.StdEncoding.EncodeToString(samplePDF),
	})
	if fbRes.IsError {
		t.Fatalf("expected fallback to docling to succeed, got error: %s", fbRes.Content)
	}
	var fbOut ParsedDocumentResult
	_ = json.Unmarshal(fbRes.Data, &fbOut)
	if fbOut.Engine != EngineDocling || !fbOut.FallbackUsed {
		t.Fatalf("expected docling with fallback_used=true, got %+v", fbOut)
	}
}

func TestSSRF_SizeLimits_AndRedirectRejection(t *testing.T) {
	hosts := parseHostAllowlist("")

	blockedURLs := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://8.8.8.8:8000",
		"https://evil.example.com/extract",
		"file:///etc/passwd",
		"http://user:pass@127.0.0.1:8000",
		"http://127.0.0.1:8000/../../etc/passwd",
	}
	for _, raw := range blockedURLs {
		if _, err := validateSidecarURL(raw, "xberg_url", hosts); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("expected ErrSSRFBlocked for %q, got %v", raw, err)
		}
		if _, err := NewPlugin(Config{XbergURL: raw}); err == nil {
			t.Errorf("NewPlugin must reject unsafe sidecar URL %q", raw)
		}
	}

	// Allowed internal URLs
	for _, okURL := range []string{
		"http://xberg:8000",
		"http://docling:5001",
		"http://127.0.0.1:18080",
		"http://10.0.0.5:8000",
		"http://172.18.0.4:5001",
		"http://192.168.1.20:8000",
	} {
		if _, err := validateSidecarURL(okURL, "xberg_url", hosts); err != nil {
			t.Errorf("expected internal URL %q to be allowed, got %v", okURL, err)
		}
	}

	// Redirect server must be blocked by CheckRedirect!
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/secret", http.StatusFound)
	}))
	defer redirectSrv.Close()

	// Oversized response server must be rejected by max_response_bytes!
	bigRespSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"content":"` + strings.Repeat("A", 4096) + `"}`))
	}))
	defer bigRespSrv.Close()

	plugRedir, err := NewPlugin(Config{XbergURL: redirectSrv.URL, MaxFileBytes: 1024})
	if err != nil {
		t.Fatalf("NewPlugin(redirect): %v", err)
	}
	defer plugRedir.Close()

	r1 := invokeRefineryTool(t, plugRedir, ToolParseDocument, map[string]any{
		"filename":       "doc.pdf",
		"content_base64": base64.StdEncoding.EncodeToString([]byte("%PDF-1.4")),
	})
	if !r1.IsError || !strings.Contains(r1.Content, "redirect") {
		t.Fatalf("expected redirect rejection, got %+v", r1)
	}

	// Oversized input payload rejected before calling sidecar!
	rBigInput := invokeRefineryTool(t, plugRedir, ToolParseDocument, map[string]any{
		"filename":       "huge.pdf",
		"content_base64": base64.StdEncoding.EncodeToString(make([]byte, 2048)),
	})
	if !rBigInput.IsError || !strings.Contains(rBigInput.Content, "exceeds max") {
		t.Fatalf("expected oversized input rejection, got %+v", rBigInput)
	}

	// SSRF via vfs_stream_url targeting cloud metadata rejected!
	rSSRFVFS := invokeRefineryTool(t, plugRedir, ToolParseDocument, map[string]any{
		"filename":       "doc.pdf",
		"vfs_stream_url": "http://169.254.169.254/latest/meta-data/iam",
	})
	if !rSSRFVFS.IsError || !strings.Contains(rSSRFVFS.Content, "SSRF") {
		t.Fatalf("expected SSRF rejection on vfs_stream_url, got %+v", rSSRFVFS)
	}

	// Oversized sidecar response rejected!
	plugBigResp, err := NewPlugin(Config{XbergURL: bigRespSrv.URL, MaxResponseBytes: 512})
	if err != nil {
		t.Fatalf("NewPlugin(bigResp): %v", err)
	}
	defer plugBigResp.Close()

	rBigResp := invokeRefineryTool(t, plugBigResp, ToolParseDocument, map[string]any{
		"filename":       "doc.pdf",
		"content_base64": base64.StdEncoding.EncodeToString([]byte("%PDF-1.4")),
	})
	if !rBigResp.IsError || !strings.Contains(rBigResp.Content, "exceeds max") {
		t.Fatalf("expected oversized sidecar response rejection, got %+v", rBigResp)
	}
}

func TestADR0007_NumericZeroTamperingGuard(t *testing.T) {
	t.Run("benign_format_normalization_passes", func(t *testing.T) {
		raw := "合同签订日期：2026年03月05日。依据第十二条及 Article 4.2，合同总金额为 RMB 120,000.00，折扣上限为 15.0%，二期款 50万元。"
		refined := "合同签订日期：2026-03-05。依据第12条及 §4.2，合同总金额为 ¥120000，折扣上限为 15%，二期款 500,000元。"
		rep := VerifyNumericIntegrity(raw, refined)
		if !rep.Passed || len(rep.MissingNumbers) != 0 || len(rep.AddedNumbers) != 0 {
			t.Fatalf("expected benign format normalization to PASS, got %+v", rep)
		}
		if rep.MatchedCount < 5 {
			t.Fatalf("expected >=5 matched critical numbers, got %+v", rep)
		}
	})

	t.Run("monetary_digit_tampering_caught", func(t *testing.T) {
		raw := "本项目合同总价为 ¥120,000，首付款 30%，交付日期 2026-06-30，详见第8条。"
		tampered := "本项目合同总价为 ¥12,000，首付款 30%，交付日期 2026-06-30，详见第8条。"
		rep := VerifyNumericIntegrity(raw, tampered)
		if rep.Passed {
			t.Fatalf("expected 10x monetary tampering to FAIL, got %+v", rep)
		}
		if len(rep.MissingNumbers) != 1 || rep.MissingNumbers[0].Canonical != "amount:CNY:120000" {
			t.Fatalf("expected missing amount:CNY:120000, got %+v", rep.MissingNumbers)
		}
		if len(rep.AddedNumbers) != 1 || rep.AddedNumbers[0].Canonical != "amount:CNY:12000" {
			t.Fatalf("expected added amount:CNY:12000, got %+v", rep.AddedNumbers)
		}
	})

	t.Run("hallucinated_percentage_and_dropped_clause_caught", func(t *testing.T) {
		raw := "依据第3.2条，违约金为 5%。生效日期 2026-01-15。"
		tampered := "违约金为 5%，额外滞纳金 2.5%。生效日期 2026-01-16。"
		rep := VerifyNumericIntegrity(raw, tampered)
		if rep.Passed {
			t.Fatalf("expected missing clause + date drift + added percent to FAIL, got %+v", rep)
		}
		if len(rep.MissingNumbers) < 2 || len(rep.AddedNumbers) < 2 {
			t.Fatalf("expected >=2 missing and >=2 added tokens, got %+v", rep)
		}
	})

	t.Run("tool_and_wire_http_verify_numbers", func(t *testing.T) {
		plug, err := NewPlugin(Config{})
		if err != nil {
			t.Fatalf("NewPlugin: %v", err)
		}
		defer plug.Close()

		res := invokeRefineryTool(t, plug, ToolVerifyNumbers, map[string]any{
			"source_text":  "报价 ¥50,000，税率 6%",
			"refined_text": "报价 ¥50,000，税率 13%",
		})
		if res.IsError {
			t.Fatalf("verify_numbers tool error: %s", res.Content)
		}
		var out struct {
			NumericIntegrity NumericIntegrityReport `json:"numeric_integrity"`
		}
		if err := json.Unmarshal(res.Data, &out); err != nil {
			t.Fatalf("unmarshal verify_numbers: %v", err)
		}
		if out.NumericIntegrity.Passed || len(out.NumericIntegrity.MissingNumbers) != 1 || len(out.NumericIntegrity.AddedNumbers) != 1 {
			t.Fatalf("unexpected verify_numbers output: %+v", out.NumericIntegrity)
		}

		// Wire HTTP /verify-numbers route
		httpRes, err := plug.handleWireHTTP(context.Background(), wireclient.HTTPInvokeParams{
			Method: http.MethodPost,
			Path:   "/api/v1/ext/routes/ext-office-refinery-pro/verify-numbers",
			Body:   []byte(`{"source_text":"金额 $1,000.00 日期 2026-12-25","refined_text":"金额 USD 1000 日期 2026年12月25日"}`),
		})
		if err != nil || httpRes.StatusCode != http.StatusOK || !strings.Contains(string(httpRes.Body), `"passed":true`) {
			t.Fatalf("Wire HTTP /verify-numbers failed: status=%d err=%v body=%s", httpRes.StatusCode, err, string(httpRes.Body))
		}
	})
}
