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

func newTestSheetPlugin(t *testing.T) *Plugin {
	t.Helper()
	p, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func invokeSheetTool(t *testing.T, p *Plugin, name string, input map[string]any) (extsdk.ToolResult, map[string]any) {
	t.Helper()
	argsBytes, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal tool args: %v", err)
	}
	params, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  name,
		Arguments: argsBytes,
		Principal: extsdk.Principal{UserID: "usr_admin", Role: extsdk.RoleAdmin, SpaceSlug: "finance"},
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

func invokeSheetHTTP(t *testing.T, p *Plugin, pr extsdk.Principal, method, path, query string, body any) wireclient.HTTPInvokeResult {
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
	p := newTestSheetPlugin(t)

	// Verify tool.list returns exactly 5 tools.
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

	// 1. sheet.create_workbook
	createRes, createData := invokeSheetTool(t, p, ToolCreateWorkbook, map[string]any{
		"id":   "wb_budget",
		"name": "2026 Budget Model",
		"sheets": []map[string]any{
			{
				"name":       "Budget",
				"headers":    []string{"Item", "Amount", "Active"},
				"freeze_row": 1,
				"rows": [][]any{
					{"Compute", 12000, true},
					{"Storage", 4500, true},
					{"Total", "=SUM(B2:B3)", false},
				},
			},
		},
	})
	if createRes.IsError {
		t.Fatalf("sheet.create_workbook failed: %s", createRes.Content)
	}
	if createData["workbook_id"] != "wb_budget" {
		t.Fatalf("unexpected workbook_id: %v", createData["workbook_id"])
	}

	// 2. sheet.export_xlsx
	expRes, expData := invokeSheetTool(t, p, ToolExportXLSX, map[string]any{
		"workbook_id": "wb_budget",
		"filename":    "budget-2026",
	})
	if expRes.IsError {
		t.Fatalf("sheet.export_xlsx failed: %s", expRes.Content)
	}
	b64, _ := expData["content_base64"].(string)
	rawXLSX, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode exported xlsx base64: %v", err)
	}
	sum := sha256.Sum256(rawXLSX)
	if expData["sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("exported xlsx sha256 mismatch")
	}

	// 3. sheet.import_xlsx
	impRes, impData := invokeSheetTool(t, p, ToolImportXLSX, map[string]any{
		"content_base64":    b64,
		"filename":          "budget-2026.xlsx",
		"evaluate_formulas": true,
	})
	if impRes.IsError {
		t.Fatalf("sheet.import_xlsx failed: %s", impRes.Content)
	}
	if cnt, _ := impData["sheet_count"].(float64); int(cnt) != 1 {
		t.Fatalf("expected 1 imported sheet, got %v", impData["sheet_count"])
	}
	badImp, _ := invokeSheetTool(t, p, ToolImportXLSX, map[string]any{
		"content_base64": "not-valid-base64!!!",
	})
	if !badImp.IsError {
		t.Fatalf("expected error on invalid base64 import")
	}

	// 4. sheet.promote_to_table
	promRes, promData := invokeSheetTool(t, p, ToolPromoteToTable, map[string]any{
		"workbook_id": "wb_budget",
		"sheet_name":  "Budget",
		"range":       "A1:C3",
		"table_name":  "Budget Items",
	})
	if promRes.IsError {
		t.Fatalf("sheet.promote_to_table failed: %s", promRes.Content)
	}
	if rc, _ := promData["row_count"].(float64); int(rc) != 2 {
		t.Fatalf("expected 2 promoted rows, got %v", promData["row_count"])
	}

	// 5. sheet.render_tone_ir (including XSS neutralization + extsdk.ValidateToneIRDocument)
	evilWB := DefaultSampleWorkbook()
	evilWB.Name = `<script>alert(1)</script>Q4 Model`
	evilWB.Sheets["sheet_rev"].GetCell(2, 0).V = `javascript:alert(2) <svg onload=alert(3)> Clean Line`
	irRes, irData := invokeSheetTool(t, p, ToolRenderToneIR, map[string]any{
		"workbook": evilWB,
	})
	if irRes.IsError {
		t.Fatalf("sheet.render_tone_ir failed: %s", irRes.Content)
	}
	irBytes, _ := json.Marshal(irData["tone_ir"])
	irJSON := string(irBytes)
	if !strings.Contains(irJSON, `"schema_version":"tone.blocks/v1"`) {
		t.Fatalf("expected tone.blocks/v1 schema_version")
	}
	for _, forbidden := range []string{"<script", "javascript:", "<svg", "onload="} {
		if strings.Contains(strings.ToLower(irJSON), forbidden) {
			t.Fatalf("Tone IR leaked unsafe XSS payload %q: %s", forbidden, irJSON)
		}
	}
	if blockCnt, err := extsdk.ValidateToneIRDocument(irBytes); err != nil || blockCnt < 3 {
		t.Fatalf("extsdk.ValidateToneIRDocument failed (count=%d): %v", blockCnt, err)
	}
}

func TestPlugin_HTTPAssetsRBACSecurityAndUIGates(t *testing.T) {
	p := newTestSheetPlugin(t)
	admin := extsdk.Principal{UserID: "usr_admin", Role: extsdk.RoleAdmin, SpaceSlug: "finance"}
	viewer := extsdk.Principal{UserID: "usr_viewer", Role: extsdk.RoleViewer, SpaceSlug: "finance"}

	// 1. Embedded static UI assets served with strict security headers.
	for _, tc := range []struct {
		path string
		mime string
	}{
		{"/apps/ext-sheet", "text/html"},
		{"/apps/ext-sheet/index.html", "text/html"},
		{"/apps/ext-sheet/styles.css", "text/css"},
		{"/apps/ext-sheet/rpc.js", "text/javascript"},
		{"/apps/ext-sheet/formula.js", "text/javascript"},
		{"/apps/ext-sheet/adapter.js", "text/javascript"},
		{"/apps/ext-sheet/app.js", "text/javascript"},
	} {
		res := invokeSheetHTTP(t, p, viewer, http.MethodGet, tc.path, "", nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", tc.path, res.StatusCode)
		}
		if !strings.HasPrefix(res.Headers["Content-Type"], tc.mime) {
			t.Fatalf("GET %s expected Content-Type %s*, got %q", tc.path, tc.mime, res.Headers["Content-Type"])
		}
		if res.Headers["X-Content-Type-Options"] != "nosniff" {
			t.Fatalf("GET %s missing nosniff header", tc.path)
		}
		if res.Headers["Referrer-Policy"] != "no-referrer" {
			t.Fatalf("GET %s missing Referrer-Policy header", tc.path)
		}
		if strings.HasPrefix(tc.mime, "text/html") && !strings.Contains(res.Headers["Content-Security-Policy"], "object-src 'none'") {
			t.Fatalf("GET %s missing strict CSP header", tc.path)
		}
	}

	// Path traversal fails closed with 404.
	for _, badPath := range []string{"/apps/ext-sheet/../main.go", "/apps/ext-sheet/..\\plugin.go", "/apps/ext-sheet/nonexistent.js"} {
		res := invokeSheetHTTP(t, p, viewer, http.MethodGet, badPath, "", nil)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, res.StatusCode)
		}
	}

	// 2. Fail-closed RBAC: viewer gets 403 on every write endpoint.
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/ext/routes/ext-sheet/workbooks", DefaultSampleWorkbook()},
		{http.MethodPut, "/api/v1/ext/routes/ext-sheet/workbooks/demo", DefaultSampleWorkbook()},
		{http.MethodPost, "/api/v1/ext/routes/ext-sheet/import/xlsx", map[string]any{"content_base64": ""}},
		{http.MethodPost, "/api/v1/ext/routes/ext-sheet/promote-to-table", map[string]any{"workbook_id": "default", "range": "A2:G5"}},
		{http.MethodPost, "/api/v1/ext/routes/ext-sheet/table-snapshots", map[string]any{"table": "orders", "rows": []any{}}},
	} {
		res := invokeSheetHTTP(t, p, viewer, tc.method, tc.path, "", tc.body)
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for viewer %s %s, got %d", tc.method, tc.path, res.StatusCode)
		}
	}

	// Admin writes succeed; mobile-view returns validated Tone IR.
	adminPut := invokeSheetHTTP(t, p, admin, http.MethodPut, "/api/v1/ext/routes/ext-sheet/workbooks/demo", "", DefaultSampleWorkbook())
	if adminPut.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for admin put, got %d: %s", adminPut.StatusCode, string(adminPut.Body))
	}
	mobileRes := invokeSheetHTTP(t, p, viewer, http.MethodGet, "/api/v1/ext/routes/ext-sheet/mobile-view", "workbook_id=default", nil)
	if mobileRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from mobile-view, got %d", mobileRes.StatusCode)
	}
	if _, err := extsdk.ValidateToneIRDocument(mobileRes.Body); err != nil {
		t.Fatalf("mobile-view Tone IR failed extsdk.ValidateToneIRDocument: %v", err)
	}

	// 3. StandaloneHandler smoke check.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/apps/ext-sheet/index.html", nil)
	p.StandaloneHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "FDBase Freeform Spreadsheet") {
		t.Fatalf("standalone handler unexpected response: %d", rec.Code)
	}

	// 4. Embedded UI total gzip budget strictly < 35 KiB.
	infos, totalGzip, err := MeasureEmbeddedUIAssets()
	if err != nil {
		t.Fatalf("MeasureEmbeddedUIAssets: %v", err)
	}
	if len(infos) < 6 {
		t.Fatalf("expected >= 6 embedded UI files, got %d", len(infos))
	}
	if totalGzip >= MaxUIAssetsGzipBytes {
		t.Fatalf("embedded UI gzip size %d bytes must be strictly < %d bytes (35 KiB)", totalGzip, MaxUIAssetsGzipBytes)
	}
	t.Logf("ext-sheet/ui total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 5. Tone UI v1.3 + Sandboxed iframe security static checks across all ext-sheet/ui/* files.
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	innerHTMLRe := regexp.MustCompile(`\binnerHTML\b`)
	extURLRe := regexp.MustCompile(`https?://`)

	entries, err := fs.ReadDir(embeddedUIFS, "ui")
	if err != nil {
		t.Fatalf("read ui dir: %v", err)
	}
	foundAdapterContract := false
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedUIFS, "ui/"+e.Name())
		if err != nil {
			t.Fatalf("read ui/%s: %v", e.Name(), err)
		}
		text := string(raw)
		if strings.Contains(text, "UniverCoreMountAdapter") {
			foundAdapterContract = true
		}
		if strings.Contains(text, "transition-all") {
			t.Fatalf("ui/%s contains forbidden 'transition-all'", e.Name())
		}
		if strings.Contains(text, "document.cookie") {
			t.Fatalf("ui/%s contains forbidden 'document.cookie'", e.Name())
		}
		if strings.Contains(text, "allow-same-origin") {
			t.Fatalf("ui/%s must not reference allow-same-origin", e.Name())
		}
		if innerHTMLRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden innerHTML usage", e.Name())
		}
		if strings.HasSuffix(e.Name(), ".js") && directFetchRe.MatchString(text) {
			t.Fatalf("ui/%s contains forbidden direct fetch() call", e.Name())
		}
		if extURLRe.MatchString(text) {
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
	if !foundAdapterContract {
		t.Fatalf("expected UniverCoreMountAdapter interface in ext-sheet/ui")
	}
}
