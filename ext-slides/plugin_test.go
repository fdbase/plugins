package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func newTestSlidesPlugin(t *testing.T) *Plugin {
	t.Helper()
	p, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func invokeSlidesTool(t *testing.T, p *Plugin, name string, input map[string]any) (extsdk.ToolResult, map[string]any) {
	t.Helper()
	argsBytes, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal tool args: %v", err)
	}
	params, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  name,
		Arguments: argsBytes,
		Principal: extsdk.Principal{UserID: "usr_admin", Role: extsdk.RoleAdmin, SpaceSlug: "eng"},
	})
	if err != nil {
		t.Fatalf("marshal tool params: %v", err)
	}
	resRaw, rpcErr := p.Client().Dispatch(context.Background(), wireclient.MethodToolInvoke, params)
	if rpcErr != nil {
		t.Fatalf("tool.invoke %s rpc error: %v", name, rpcErr)
	}
	var out extsdk.ToolResult
	if err := json.Unmarshal(resRaw, &out); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	var data map[string]any
	if len(out.Data) > 0 {
		_ = json.Unmarshal(out.Data, &data)
	}
	return out, data
}

func invokeSlidesHTTP(t *testing.T, p *Plugin, pr extsdk.Principal, method, path, query string, body any) wireclient.HTTPInvokeResult {
	t.Helper()
	var rawBody json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal http body: %v", err)
		}
		rawBody = b
	}
	params, err := json.Marshal(wireclient.HTTPInvokeParams{
		Principal: pr,
		Method:    method,
		Path:      path,
		Query:     query,
		Body:      rawBody,
	})
	if err != nil {
		t.Fatalf("marshal http params: %v", err)
	}
	resRaw, rpcErr := p.Client().Dispatch(context.Background(), wireclient.MethodHTTPInvoke, params)
	if rpcErr != nil {
		t.Fatalf("http.invoke %s %s rpc error: %v", method, path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(resRaw, &out); err != nil {
		t.Fatalf("unmarshal http result: %v", err)
	}
	return out
}

func TestPlugin_AllFiveAgentToolsAndNegativeInputs(t *testing.T) {
	p := newTestSlidesPlugin(t)

	// Verify tool.list returns all 5 tools.
	listRaw, rpcErr := p.Client().Dispatch(context.Background(), wireclient.MethodToolList, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatalf("tool.list failed: %v", rpcErr)
	}
	var listRes []extsdk.ToolSpec
	if err := json.Unmarshal(listRaw, &listRes); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(listRes) != 5 {
		t.Fatalf("expected 5 registered tools, got %d", len(listRes))
	}

	// 1. slides.create_deck
	createRes, _ := invokeSlidesTool(t, p, ToolCreateDeck, map[string]any{
		"id":           "deck_q4",
		"title":        "Q4 Launch Review",
		"aspect_ratio": "16:9",
		"theme":        map[string]any{"preset": "paper", "accentColor": "#2563EB"},
		"slides": []map[string]any{
			{"id": "s1", "layout": "cover", "title": "Q4 Launch Review", "slots": map[string]any{"subtitle": "Executive Summary"}},
			{"id": "s2", "layout": "metric-strip", "title": "Metrics", "slots": map[string]any{
				"metrics": []map[string]any{{"label": "Users", "value": "12,400", "delta": "+32%"}},
			}, "speakerNotes": "Call out strong organic adoption."},
		},
	})
	if createRes.IsError {
		t.Fatalf("slides.create_deck failed: %s", createRes.Content)
	}

	// 2. slides.patch_card (add + reorder + negative)
	patchRes, patchData := invokeSlidesTool(t, p, ToolPatchCard, map[string]any{
		"deck_id": "deck_q4",
		"op":      "add",
		"card": map[string]any{
			"id":     "s3",
			"layout": "quote",
			"title":  "Voice of Customer",
			"slots":  map[string]any{"quote": map[string]any{"text": "Fast and crisp.", "author": "CTO"}},
		},
	})
	if patchRes.IsError {
		t.Fatalf("slides.patch_card add failed: %s", patchRes.Content)
	}
	if cnt, _ := patchData["slide_count"].(float64); int(cnt) != 3 {
		t.Fatalf("expected 3 slides after patch, got %v", patchData["slide_count"])
	}

	badPatch, _ := invokeSlidesTool(t, p, ToolPatchCard, map[string]any{
		"deck_id": "deck_q4",
		"op":      "delete",
		"card_id": "does_not_exist",
	})
	if !badPatch.IsError {
		t.Fatalf("expected patch_card failure for nonexistent card_id")
	}

	// 3. slides.convert_markdown (to_markdown -> from_markdown)
	toMD, toMDData := invokeSlidesTool(t, p, ToolConvertMarkdown, map[string]any{
		"direction": "to_markdown",
		"deck_id":   "deck_q4",
	})
	if toMD.IsError {
		t.Fatalf("convert to_markdown failed: %s", toMD.Content)
	}
	mdStr, _ := toMDData["markdown"].(string)
	if !strings.Contains(mdStr, "Q4 Launch Review") || !strings.Contains(mdStr, "---") {
		t.Fatalf("unexpected converted markdown: %s", mdStr)
	}

	fromMD, _ := invokeSlidesTool(t, p, ToolConvertMarkdown, map[string]any{
		"direction": "from_markdown",
		"markdown":  mdStr,
	})
	if fromMD.IsError {
		t.Fatalf("convert from_markdown failed: %s", fromMD.Content)
	}

	badDir, _ := invokeSlidesTool(t, p, ToolConvertMarkdown, map[string]any{
		"direction": "invalid_dir",
	})
	if !badDir.IsError {
		t.Fatalf("expected failure for invalid convert direction")
	}

	// 4. slides.export_pptx
	pptxRes, pptxData := invokeSlidesTool(t, p, ToolExportPPTX, map[string]any{
		"deck_id":  "deck_q4",
		"filename": "q4-review",
	})
	if pptxRes.IsError {
		t.Fatalf("slides.export_pptx failed: %s", pptxRes.Content)
	}
	b64, _ := pptxData["content_base64"].(string)
	rawPPTX, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode pptx base64: %v", err)
	}
	sum := sha256.Sum256(rawPPTX)
	if pptxData["sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("exported pptx sha256 mismatch")
	}
	entries := readZipEntries(t, rawPPTX)
	if _, ok := entries["ppt/slides/slide3.xml"]; !ok {
		t.Fatalf("expected slide3.xml in exported pptx")
	}

	// 5. slides.render_tone_ir (including XSS neutralization)
	evilDeck := allNineLayoutsDeck()
	evilDeck.Slides[0].Title = `<script>alert(1)</script>Safe Title`
	evilDeck.Slides[0].SpeakerNotes = `javascript:alert(2) <svg onload=alert(3)> Clean note`
	irRes, irData := invokeSlidesTool(t, p, ToolRenderToneIR, map[string]any{
		"deck": evilDeck,
	})
	if irRes.IsError {
		t.Fatalf("slides.render_tone_ir failed: %s", irRes.Content)
	}
	irBytes, _ := json.Marshal(irData["tone_ir"])
	irJSON := string(irBytes)
	if !strings.Contains(irJSON, `"schema_version":"tone.blocks/v1"`) {
		t.Fatalf("expected tone.blocks/v1 schema_version in Tone IR")
	}
	for _, forbidden := range []string{"<script", "javascript:", "<svg", "onload="} {
		if strings.Contains(strings.ToLower(irJSON), forbidden) {
			t.Fatalf("Tone IR output contains unsafe XSS payload %q: %s", forbidden, irJSON)
		}
	}

	// Validate every emitted Tone IR node type is strictly in FDBase canonical 14 block types.
	allowedTypes := map[string]bool{
		"AppPage": true, "SplitMasterDetail": true, "TabsContainer": true, "PropertyDrawer": true,
		"MetricStrip": true, "ChartBlock": true, "DataGridBlock": true, "KanbanBlock": true,
		"FilterBarBlock": true, "FormBlock": true, "DiffReviewBlock": true,
		"ApprovalActionCard": true, "ExportDocButton": true, "RunAgentButton": true,
	}
	var doc ToneIRDocument
	if err := json.Unmarshal(irBytes, &doc); err != nil {
		t.Fatalf("unmarshal ToneIRDocument: %v", err)
	}
	if !allowedTypes[doc.Root.Type] {
		t.Fatalf("invalid root Tone IR type %q", doc.Root.Type)
	}
	for _, blk := range doc.Blocks {
		if !allowedTypes[blk.Type] {
			t.Fatalf("invalid Tone IR block type %q", blk.Type)
		}
	}
}

func TestPlugin_HTTPAssetsSecurityAndToneUIGates(t *testing.T) {
	p := newTestSlidesPlugin(t)
	admin := extsdk.Principal{UserID: "usr_admin", Role: extsdk.RoleAdmin, SpaceSlug: "eng"}
	viewer := extsdk.Principal{UserID: "usr_viewer", Role: extsdk.RoleViewer, SpaceSlug: "eng"}

	// 1. Embedded static UI assets served with security headers
	for _, tc := range []struct {
		path string
		mime string
	}{
		{"/apps/ext-slides", "text/html"},
		{"/apps/ext-slides/index.html", "text/html"},
		{"/apps/ext-slides/styles.css", "text/css"},
		{"/apps/ext-slides/rpc.js", "text/javascript"},
		{"/apps/ext-slides/codec.js", "text/javascript"},
		{"/apps/ext-slides/app.js", "text/javascript"},
	} {
		res := invokeSlidesHTTP(t, p, viewer, http.MethodGet, tc.path, "", nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", tc.path, res.StatusCode)
		}
		if !strings.HasPrefix(res.Headers["Content-Type"], tc.mime) {
			t.Fatalf("GET %s expected Content-Type %s*, got %q", tc.path, tc.mime, res.Headers["Content-Type"])
		}
		if res.Headers["X-Content-Type-Options"] != "nosniff" {
			t.Fatalf("GET %s missing nosniff header", tc.path)
		}
		if strings.HasPrefix(tc.mime, "text/html") && !strings.Contains(res.Headers["Content-Security-Policy"], "object-src 'none'") {
			t.Fatalf("GET %s missing strict CSP header", tc.path)
		}
	}

	// Path traversal fails closed with 404
	for _, badPath := range []string{"/apps/ext-slides/../main.go", "/apps/ext-slides/..\\plugin.go", "/apps/ext-slides/nonexistent.js"} {
		res := invokeSlidesHTTP(t, p, viewer, http.MethodGet, badPath, "", nil)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, res.StatusCode)
		}
	}

	// 2. REST API RBAC & mobile-view Tone IR endpoint
	viewerWrite := invokeSlidesHTTP(t, p, viewer, http.MethodPost, "/api/v1/ext/routes/ext-slides/decks", "", DefaultSampleDeck())
	if viewerWrite.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer write, got %d", viewerWrite.StatusCode)
	}
	adminWrite := invokeSlidesHTTP(t, p, admin, http.MethodPut, "/api/v1/ext/routes/ext-slides/decks/demo", "", DefaultSampleDeck())
	if adminWrite.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for admin put, got %d", adminWrite.StatusCode)
	}
	mobileRes := invokeSlidesHTTP(t, p, viewer, http.MethodGet, "/api/v1/ext/routes/ext-slides/mobile-view", "deck_id=default", nil)
	if mobileRes.StatusCode != http.StatusOK || !strings.Contains(string(mobileRes.Body), `"tone.blocks/v1"`) {
		t.Fatalf("expected 200 Tone IR from mobile-view, got %d %s", mobileRes.StatusCode, string(mobileRes.Body))
	}

	// 3. Standalone HTTP server handler smoke check
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/apps/ext-slides/index.html", nil)
	p.StandaloneHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "FDBase AI Slides Studio") {
		t.Fatalf("standalone handler unexpected response: %d", rec.Code)
	}

	// 4. Embedded UI total gzip budget strictly < 30 KiB
	infos, totalGzip, err := MeasureEmbeddedUIAssets()
	if err != nil {
		t.Fatalf("MeasureEmbeddedUIAssets: %v", err)
	}
	if len(infos) < 5 {
		t.Fatalf("expected >= 5 embedded UI files, got %d", len(infos))
	}
	if totalGzip >= MaxUIAssetsGzipBytes {
		t.Fatalf("embedded UI gzip size %d bytes must be strictly < %d bytes (30 KiB)", totalGzip, MaxUIAssetsGzipBytes)
	}
	t.Logf("ext-slides/ui total gzip size: %d bytes (%.2f KiB / 30 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 5. Tone UI v1.3 + Sandboxed iframe security static checks across all ext-slides/ui/* files
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	extURLRe := regexp.MustCompile(`https?://`)

	entries, err := fs.ReadDir(embeddedUIFS, "ui")
	if err != nil {
		t.Fatalf("read ui dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedUIFS, "ui/"+e.Name())
		if err != nil {
			t.Fatalf("read ui/%s: %v", e.Name(), err)
		}
		text := string(raw)

		if strings.Contains(text, "transition-all") {
			t.Fatalf("ui/%s contains forbidden 'transition-all'", e.Name())
		}
		if strings.Contains(text, "document.cookie") {
			t.Fatalf("ui/%s contains forbidden 'document.cookie'", e.Name())
		}
		if strings.Contains(text, "allow-same-origin") {
			t.Fatalf("ui/%s must not depend on allow-same-origin", e.Name())
		}
		if strings.HasSuffix(e.Name(), ".js") && directFetchRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden direct fetch() call; must route via MessageChannel api_proxy", e.Name())
		}
		if (strings.HasSuffix(e.Name(), ".html") || strings.HasSuffix(e.Name(), ".css")) && extURLRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden external http(s) URL (must be 100%% offline)", e.Name())
		}
		if strings.HasSuffix(e.Name(), ".css") {
			if m := hexColorRe.FindString(text); m != "" {
				t.Fatalf("ui/%s contains forbidden hardcoded hex color %q", e.Name(), m)
			}
			for _, m := range fontSizeRe.FindAllStringSubmatch(text, -1) {
				px, _ := strconv.Atoi(m[1])
				if px < 12 {
					t.Fatalf("ui/%s has font-size %dpx < 12px minimum", e.Name(), px)
				}
			}
		}
	}
}
