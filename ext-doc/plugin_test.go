package main

import (
	"context"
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

func newTestDocPlugin(t *testing.T) *Plugin {
	t.Helper()
	p, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func invokeDocTool(t *testing.T, p *Plugin, name string, input map[string]any) (extsdk.ToolResult, map[string]any) {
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

func invokeDocHTTP(t *testing.T, p *Plugin, pr extsdk.Principal, method, path, query string, body any) wireclient.HTTPInvokeResult {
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
	p := newTestDocPlugin(t)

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

	// 1. doc.read_blocks (blocks + slice + markdown_with_ids + docir_v2 + negative)
	readRes, readData := invokeDocTool(t, p, ToolReadBlocks, map[string]any{
		"doc_id":   "default",
		"space":    "eng",
		"rel_path": "docs/q3.fdbdoc.md",
		"format":   "blocks",
	})
	if readRes.IsError {
		t.Fatalf("doc.read_blocks failed: %s", readRes.Content)
	}
	anchors, _ := readData["anchor_uris"].(map[string]any)
	if anchors["blk_h1_title"] != "fdb://eng/vfs/file/docs/q3.fdbdoc.md#block:blk_h1_title" {
		t.Fatalf("unexpected block anchor URI: %v", anchors["blk_h1_title"])
	}

	sliceRes, sliceData := invokeDocTool(t, p, ToolReadBlocks, map[string]any{
		"doc_id":    "default",
		"block_ids": []string{"blk_h1_title", "blk_emb_roadmap"},
	})
	if sliceRes.IsError || int(sliceData["block_count"].(float64)) != 2 {
		t.Fatalf("block_ids slice failed: %s %v", sliceRes.Content, sliceData)
	}

	mdIDsRes, mdIDsData := invokeDocTool(t, p, ToolReadBlocks, map[string]any{
		"doc_id": "default",
		"format": "markdown_with_ids",
	})
	if mdIDsRes.IsError || !strings.Contains(mdIDsData["markdown"].(string), "<!-- #blk_") {
		t.Fatalf("markdown_with_ids failed: %s", mdIDsRes.Content)
	}

	envRes, envData := invokeDocTool(t, p, ToolReadBlocks, map[string]any{
		"doc_id": "default",
		"format": "docir_v2",
	})
	if envRes.IsError {
		t.Fatalf("docir_v2 read failed: %s", envRes.Content)
	}
	envMap, _ := envData["envelope"].(map[string]any)
	if envMap["schema"] != DocIRSchemaV2 || envMap["modality"] != DocIRModalityDocument {
		t.Fatalf("unexpected docir_v2 envelope: %v", envMap)
	}

	badRead, _ := invokeDocTool(t, p, ToolReadBlocks, map[string]any{
		"doc_id": "nonexistent_doc",
	})
	if !badRead.IsError {
		t.Fatalf("expected error for nonexistent doc_id")
	}
	badPathRead, _ := invokeDocTool(t, p, ToolReadBlocks, map[string]any{
		"doc_id":   "default",
		"rel_path": "../secret.md",
	})
	if !badPathRead.IsError {
		t.Fatalf("expected error for traversal rel_path")
	}

	// 2. doc.patch_blocks (direct patch + optimistic conflict + 3-way auto-merge + 3-way conflict)
	baseMD := DefaultSampleMarkdown()
	patchRes, patchData := invokeDocTool(t, p, ToolPatchBlocks, map[string]any{
		"doc_id":       "default",
		"base_version": 1,
		"ops": []map[string]any{
			{"op": "insert_after", "after_id": "blk_h1_title", "block_id": "blk_ai_summary", "markdown": "AI Agent 精准块级摘要。"},
		},
	})
	if patchRes.IsError {
		t.Fatalf("doc.patch_blocks failed: %s", patchRes.Content)
	}
	if int(patchData["version"].(float64)) != 2 {
		t.Fatalf("expected version 2 after patch, got %v", patchData["version"])
	}

	stalePatch, _ := invokeDocTool(t, p, ToolPatchBlocks, map[string]any{
		"doc_id":       "default",
		"base_version": 1,
		"ops":          []map[string]any{{"op": "set_meta", "title": "Stale"}},
	})
	if !stalePatch.IsError {
		t.Fatalf("expected optimistic lock failure on stale base_version")
	}

	// Three-way auto-merge via base_markdown on a non-overlapping block
	autoMergeRes, autoMergeData := invokeDocTool(t, p, ToolPatchBlocks, map[string]any{
		"doc_id":        "default",
		"base_markdown": baseMD,
		"ops": []map[string]any{
			{"op": "replace_block", "block_id": "blk_h2_embed", "markdown": "## 关联数据与代码示例（并行无冲突更新） <!-- #blk_h2_embed -->"},
		},
	})
	if autoMergeRes.IsError || autoMergeData["has_conflicts"] == true {
		t.Fatalf("expected clean three-way auto-merge, got err=%v data=%v", autoMergeRes.IsError, autoMergeData)
	}

	// Three-way conflict on same block blk_h2_embed
	conflictRes, conflictData := invokeDocTool(t, p, ToolPatchBlocks, map[string]any{
		"doc_id":        "default",
		"base_markdown": baseMD,
		"ops": []map[string]any{
			{"op": "replace_block", "block_id": "blk_h2_embed", "markdown": "## 另一分支同时修改同一标题 <!-- #blk_h2_embed -->"},
		},
	})
	if conflictRes.IsError || conflictData["has_conflicts"] != true {
		t.Fatalf("expected structured merge conflict, got %v %v", conflictRes.Content, conflictData)
	}

	// 3. doc.convert_markdown (to_markdown + from_markdown + negative)
	toMD, toMDData := invokeDocTool(t, p, ToolConvertMarkdown, map[string]any{
		"direction": "to_markdown",
		"doc_id":    "default",
	})
	if toMD.IsError {
		t.Fatalf("to_markdown failed: %s", toMD.Content)
	}
	mdStr, _ := toMDData["markdown"].(string)
	if !strings.Contains(mdStr, ":::callout") || !strings.Contains(mdStr, ":::columns") {
		t.Fatalf("expected directives in converted markdown: %s", mdStr)
	}

	fromMD, _ := invokeDocTool(t, p, ToolConvertMarkdown, map[string]any{
		"direction": "from_markdown",
		"markdown":  mdStr,
	})
	if fromMD.IsError {
		t.Fatalf("from_markdown failed: %s", fromMD.Content)
	}

	badDir, _ := invokeDocTool(t, p, ToolConvertMarkdown, map[string]any{
		"direction": "unknown_dir",
	})
	if !badDir.IsError {
		t.Fatalf("expected error for invalid direction")
	}

	// 4. doc.get_outline
	outRes, outData := invokeDocTool(t, p, ToolGetOutline, map[string]any{
		"doc_id":   "default",
		"space":    "eng",
		"rel_path": "docs/q3.fdbdoc.md",
	})
	if outRes.IsError {
		t.Fatalf("doc.get_outline failed: %s", outRes.Content)
	}
	if int(outData["heading_count"].(float64)) < 4 {
		t.Fatalf("expected >= 4 headings, got %v", outData["heading_count"])
	}

	// 5. doc.render_tone_ir (including strict XSS neutralization + canonical 14 block types)
	evilMD := "---\nfdb_schema: fdb.docir/v2\ndoc_id: doc_xss\ntitle: <script>alert(1)</script>Safe Doc\n---\n\n" +
		"# <svg onload=alert(2)>Heading\n\n" +
		"javascript:alert(3) <iframe src=x></iframe> onclick=alert(4) Clean text.\n\n" +
		"| Col <script> | Val |\n| --- | --- |\n| vbscript:x | data:text/html,boom |\n"

	irRes, irData := invokeDocTool(t, p, ToolRenderToneIR, map[string]any{
		"markdown": evilMD,
	})
	if irRes.IsError {
		t.Fatalf("doc.render_tone_ir failed: %s", irRes.Content)
	}
	irBytes, _ := json.Marshal(irData["tone_ir"])
	irJSON := string(irBytes)
	if !strings.Contains(irJSON, `"schema_version":"tone.blocks/v1"`) {
		t.Fatalf("expected tone.blocks/v1 schema_version")
	}
	for _, forbidden := range []string{"<script", "<svg", "<iframe", "javascript:", "vbscript:", "data:text/html", "onload=", "onclick="} {
		if strings.Contains(strings.ToLower(irJSON), forbidden) {
			t.Fatalf("Tone IR leaked unsafe XSS payload %q: %s", forbidden, irJSON)
		}
	}

	allowedTypes := map[string]bool{
		"AppPage": true, "SplitMasterDetail": true, "TabsContainer": true, "PropertyDrawer": true,
		"MetricStrip": true, "ChartBlock": true, "DataGridBlock": true, "KanbanBlock": true,
		"FilterBarBlock": true, "FormBlock": true, "DiffReviewBlock": true,
		"ApprovalActionCard": true, "ExportDocButton": true, "RunAgentButton": true,
	}
	var irDoc ToneIRDocument
	if err := json.Unmarshal(irBytes, &irDoc); err != nil {
		t.Fatalf("unmarshal ToneIRDocument: %v", err)
	}
	var checkTypes func(n ToneIRNode)
	checkTypes = func(n ToneIRNode) {
		if !allowedTypes[n.Type] {
			t.Fatalf("invalid Tone IR block type %q", n.Type)
		}
		for _, ch := range n.Children {
			checkTypes(ch)
		}
	}
	checkTypes(irDoc.Root)
}

func TestPlugin_HTTPAssetsSecurityAndToneUIGates(t *testing.T) {
	p := newTestDocPlugin(t)
	admin := extsdk.Principal{UserID: "usr_admin", Role: extsdk.RoleAdmin, SpaceSlug: "eng"}
	viewer := extsdk.Principal{UserID: "usr_viewer", Role: extsdk.RoleViewer, SpaceSlug: "eng"}

	// 1. Embedded static UI assets served with strict security headers
	for _, tc := range []struct {
		path string
		mime string
	}{
		{"/apps/ext-doc", "text/html"},
		{"/apps/ext-doc/index.html", "text/html"},
		{"/apps/ext-doc/styles.css", "text/css"},
		{"/apps/ext-doc/rpc.js", "text/javascript"},
		{"/apps/ext-doc/collab.js", "text/javascript"},
		{"/apps/ext-doc/codec.js", "text/javascript"},
		{"/apps/ext-doc/app.js", "text/javascript"},
	} {
		res := invokeDocHTTP(t, p, viewer, http.MethodGet, tc.path, "", nil)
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
	for _, badPath := range []string{"/apps/ext-doc/../main.go", "/apps/ext-doc/..\\plugin.go", "/apps/ext-doc/nonexistent.js"} {
		res := invokeDocHTTP(t, p, viewer, http.MethodGet, badPath, "", nil)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, res.StatusCode)
		}
	}

	// 2. REST API RBAC, Merge endpoint, and Mobile Tone IR endpoint
	viewerWrite := invokeDocHTTP(t, p, viewer, http.MethodPost, "/api/v1/ext/routes/ext-doc/docs", "", map[string]any{
		"markdown": "# Unauthorized\n",
	})
	if viewerWrite.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer write, got %d", viewerWrite.StatusCode)
	}

	adminCreate := invokeDocHTTP(t, p, admin, http.MethodPost, "/api/v1/ext/routes/ext-doc/docs", "", map[string]any{
		"doc_id":   "doc_http_test",
		"space":    "eng",
		"rel_path": "docs/http-test.fdbdoc.md",
		"markdown": "# Hello <!-- #blk_h -->\n\nBody <!-- #blk_p -->\n",
	})
	if adminCreate.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for admin create, got %d %s", adminCreate.StatusCode, string(adminCreate.Body))
	}

	mergeRes := invokeDocHTTP(t, p, admin, http.MethodPost, "/api/v1/ext/routes/ext-doc/merge", "", map[string]any{
		"base_markdown":   "# T <!-- #blk_h -->\n\nA <!-- #blk_a -->\n\nB <!-- #blk_b -->\n",
		"ours_markdown":   "# T <!-- #blk_h -->\n\nA1 <!-- #blk_a -->\n\nB <!-- #blk_b -->\n",
		"theirs_markdown": "# T <!-- #blk_h -->\n\nA <!-- #blk_a -->\n\nB2 <!-- #blk_b -->\n",
	})
	if mergeRes.StatusCode != http.StatusOK || !strings.Contains(string(mergeRes.Body), `"has_conflicts":false`) {
		t.Fatalf("expected conflict-free HTTP merge, got %d %s", mergeRes.StatusCode, string(mergeRes.Body))
	}

	mobileRes := invokeDocHTTP(t, p, viewer, http.MethodGet, "/api/v1/ext/routes/ext-doc/mobile-view", "doc_id=default", nil)
	if mobileRes.StatusCode != http.StatusOK || !strings.Contains(string(mobileRes.Body), `"tone.blocks/v1"`) {
		t.Fatalf("expected 200 Tone IR from mobile-view, got %d %s", mobileRes.StatusCode, string(mobileRes.Body))
	}

	// 3. Standalone HTTP server handler smoke check
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/apps/ext-doc/index.html", nil)
	p.StandaloneHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "FDBase Block Document Studio") {
		t.Fatalf("standalone handler unexpected response: %d", rec.Code)
	}

	// 4. Embedded UI total gzip budget strictly < 35 KiB
	infos, totalGzip, err := MeasureEmbeddedUIAssets()
	if err != nil {
		t.Fatalf("MeasureEmbeddedUIAssets: %v", err)
	}
	if len(infos) < 5 {
		t.Fatalf("expected >= 5 embedded UI files, got %d", len(infos))
	}
	if totalGzip >= MaxUIAssetsGzipBytes {
		t.Fatalf("embedded UI gzip size %d bytes must be strictly < %d bytes (35 KiB)", totalGzip, MaxUIAssetsGzipBytes)
	}
	t.Logf("ext-doc/ui total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 5. Tone UI v1.3 + Sandboxed iframe security static checks across all ext-doc/ui/* files
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	xhrRe := regexp.MustCompile(`\bXMLHttpRequest\b`)
	unsafeDOMRe := regexp.MustCompile(`\b(?:innerHTML|outerHTML|insertAdjacentHTML|eval\s*\(|new\s+Function)\b`)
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
		if extURLRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden external http(s) URL (must be 100%% offline)", e.Name())
		}
		if strings.HasSuffix(e.Name(), ".js") {
			if directFetchRe.MatchString(text) {
				t.Fatalf("ui/%s contains forbidden direct fetch() call; must route via MessageChannel api_proxy", e.Name())
			}
			if xhrRe.MatchString(text) {
				t.Fatalf("ui/%s contains forbidden XMLHttpRequest", e.Name())
			}
			if m := unsafeDOMRe.FindString(text); m != "" {
				t.Fatalf("ui/%s contains forbidden unsafe DOM/eval call %q", e.Name(), m)
			}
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
