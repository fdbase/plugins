package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func newTestPlugin(t *testing.T) *Plugin {
	t.Helper()
	fixedNow := func() time.Time { return time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC) }
	p, err := NewPlugin(Config{
		Slug:        DefaultPluginSlug,
		Version:     DefaultPluginVersion,
		MaxElements: DefaultMaxElements,
		SVGPadding:  DefaultSVGPadding,
		Now:         fixedNow,
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	return p
}

func testPrincipal() extsdk.Principal {
	return extsdk.Principal{
		UserID: "usr_tester",
		Role:   "editor",
		Scopes: []string{"space:read", "space:write"},
	}
}

func invokeTool(t *testing.T, p *Plugin, name string, payload any) (*extsdk.ToolResult, error) {
	t.Helper()
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal tool args: %v", err)
		}
		raw = b
	}
	return p.executeTool(context.Background(), extsdk.ToolInvocation{
		ToolName:  name,
		Arguments: raw,
		Principal: testPrincipal(),
	})
}

func viewerPrincipal() extsdk.Principal {
	return extsdk.Principal{
		UserID: "usr_viewer",
		Role:   "viewer",
		Scopes: []string{"space:read"},
	}
}

func invokeWireHTTPWithPrincipal(t *testing.T, p *Plugin, principal extsdk.Principal, method, path, query string, body any) wireclient.HTTPInvokeResult {
	t.Helper()
	var raw json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal http body: %v", err)
		}
		raw = b
	}
	res, err := p.handleWireHTTP(context.Background(), wireclient.HTTPInvokeParams{
		Principal: principal,
		Method:    method,
		Path:      path,
		Query:     query,
		Body:      raw,
	})
	if err != nil {
		t.Fatalf("handleWireHTTP(%s %s) unexpected err: %v", method, path, err)
	}
	return res
}

func invokeWireHTTP(t *testing.T, p *Plugin, method, path, query string, body any) wireclient.HTTPInvokeResult {
	return invokeWireHTTPWithPrincipal(t, p, testPrincipal(), method, path, query, body)
}

func TestFrameAnchorURIContract_ParityVectors(t *testing.T) {
	// Positive parity vector: uri-04-whiteboard-frame
	uri, err := FrameAnchorURI("design", "boards/arch.fdbboard.json", "frm_core_01")
	if err != nil {
		t.Fatalf("FrameAnchorURI unexpected error: %v", err)
	}
	want := "fdb://design/vfs/file/boards/arch.fdbboard.json#frame:frm_core_01"
	if uri != want {
		t.Fatalf("FrameAnchorURI got %q, want %q", uri, want)
	}

	space, relPath, frameID, err := ParseFrameAnchorURI(uri)
	if err != nil {
		t.Fatalf("ParseFrameAnchorURI failed: %v", err)
	}
	if space != "design" || relPath != "boards/arch.fdbboard.json" || frameID != "frm_core_01" {
		t.Fatalf("ParseFrameAnchorURI mismatch: space=%q rel=%q frame=%q", space, relPath, frameID)
	}

	// Negative parity vectors (traversal, percent-encoding, colon escape, double hash, empty anchor, wrong scheme)
	badURIs := []string{
		"fdb://eng/vfs/file/a/../secret.fdbboard.json#frame:f1",
		"fdb://eng/vfs/file/%2e%2e/secret.fdbboard.json#frame:f1",
		"fdb://eng/vfs/file/safe:..:escape#frame:f1",
		"fdb://eng/vfs/file/boards/a.fdbboard.json#frame:f1#extra",
		"fdb://eng/vfs/file/boards/a.fdbboard.json#frame:",
		"https://example.com/vfs/file/a.fdbboard.json#frame:f1",
		"fdb://eng/vfs/file/boards/a.fdbboard.json#block:b1",
	}
	for _, raw := range badURIs {
		if _, _, _, err := ParseFrameAnchorURI(raw); err == nil {
			t.Errorf("ParseFrameAnchorURI(%q) expected error, got nil", raw)
		}
	}

	// Negative FrameAnchorURI builder arguments
	if _, err := FrameAnchorURI("INVALID_SPACE", "boards/a.fdbboard.json", "f1"); err == nil {
		t.Error("expected error for uppercase space")
	}
	if _, err := FrameAnchorURI("eng", "../escape.fdbboard.json", "f1"); err == nil {
		t.Error("expected error for traversal relPath")
	}
	if _, err := FrameAnchorURI("eng", "boards/a.fdbboard.json", "bad#frame"); err == nil {
		t.Error("expected error for '#' in frameID")
	}
}

func TestBoardModels_ValidationPositiveAndNegative(t *testing.T) {
	// Valid Excalidraw with all 8 element types + fdb:// link
	ex := &ExcalidrawDoc{
		Type:    ExcalidrawType,
		Version: 2,
		Elements: []ExcalidrawElement{
			{ID: "f1", Type: "frame", Name: "Core", X: 0, Y: 0, Width: 400, Height: 300, Opacity: 100},
			{ID: "r1", Type: "rectangle", X: 20, Y: 40, Width: 120, Height: 60, FrameID: "f1", Link: "fdb://eng/vfs/file/docs/arch.md#block:b1", Opacity: 100},
			{ID: "d1", Type: "diamond", X: 180, Y: 40, Width: 100, Height: 80, Opacity: 100},
			{ID: "e1", Type: "ellipse", X: 300, Y: 40, Width: 80, Height: 60, Opacity: 100},
			{ID: "a1", Type: "arrow", X: 140, Y: 70, Width: 40, Height: 0, Points: [][2]float64{{0, 0}, {40, 0}}, Opacity: 100},
			{ID: "l1", Type: "line", X: 280, Y: 70, Width: 20, Height: 0, Points: [][2]float64{{0, 0}, {20, 0}}, Opacity: 100},
			{ID: "t1", Type: "text", X: 30, Y: 60, Width: 100, Height: 24, Text: "Gateway", Opacity: 100},
			{ID: "p1", Type: "freedraw", X: 20, Y: 150, Width: 60, Height: 20, Points: [][2]float64{{0, 0}, {30, 10}, {60, 0}}, Opacity: 100},
		},
	}
	NormalizeExcalidraw(ex)
	if err := ValidateExcalidraw(ex, DefaultMaxElements); err != nil {
		t.Fatalf("valid Excalidraw failed: %v", err)
	}

	// Negative Excalidraw cases
	badEx := []struct {
		name string
		doc  *ExcalidrawDoc
	}{
		{"wrong_type", &ExcalidrawDoc{Type: "tldraw", Version: 2}},
		{"unsupported_el", &ExcalidrawDoc{Type: "excalidraw", Version: 2, Elements: []ExcalidrawElement{{ID: "x1", Type: "iframe", Opacity: 100}}}},
		{"dup_id", &ExcalidrawDoc{Type: "excalidraw", Version: 2, Elements: []ExcalidrawElement{{ID: "dup", Type: "rectangle", Opacity: 100}, {ID: "dup", Type: "ellipse", Opacity: 100}}}},
		{"js_link", &ExcalidrawDoc{Type: "excalidraw", Version: 2, Elements: []ExcalidrawElement{{ID: "x1", Type: "rectangle", Link: "javascript:alert(1)", Opacity: 100}}}},
		{"traversal_fdb_link", &ExcalidrawDoc{Type: "excalidraw", Version: 2, Elements: []ExcalidrawElement{{ID: "x1", Type: "rectangle", Link: "fdb://eng/vfs/file/../../etc/passwd", Opacity: 100}}}},
		{"nan_coord", &ExcalidrawDoc{Type: "excalidraw", Version: 2, Elements: []ExcalidrawElement{{ID: "x1", Type: "rectangle", X: math.NaN(), Opacity: 100}}}},
	}
	for _, tc := range badEx {
		if err := ValidateExcalidraw(tc.doc, DefaultMaxElements); err == nil {
			t.Errorf("Excalidraw negative case %s expected error, got nil", tc.name)
		}
	}

	// Valid SpatialBoard + negative cases
	sp := &SpatialBoard{
		Schema:   SpatialBoardSchema,
		Space:    "eng",
		RelPath:  "boards/map.fdbboard.json",
		Viewport: SpatialViewport{X: 0, Y: 0, Zoom: 1},
		Frames:   []SpatialFrame{{ID: "frm1", Title: "Core", X: 0, Y: 0, W: 400, H: 300}},
		Nodes: []SpatialNode{
			{ID: "n1", Kind: "doc_ref", Title: "Spec", X: 20, Y: 50, W: 240, H: 90, FrameID: "frm1", TargetURI: "fdb://eng/vfs/file/docs/spec.md#block:b1"},
			{ID: "n2", Kind: "entity", Title: "Service", X: 300, Y: 50, W: 200, H: 90},
		},
		Edges: []SpatialEdge{{ID: "e1", From: "n1", To: "n2", Label: "describes", Style: "solid", ArrowEnd: true}},
	}
	if err := ValidateSpatialBoard(sp, DefaultMaxElements); err != nil {
		t.Fatalf("valid SpatialBoard failed: %v", err)
	}

	badSp := []struct {
		name string
		b    *SpatialBoard
	}{
		{"wrong_schema", &SpatialBoard{Schema: "fdb.board/v99", Viewport: SpatialViewport{Zoom: 1}}},
		{"zero_zoom", &SpatialBoard{Schema: SpatialBoardSchema, Viewport: SpatialViewport{Zoom: 0}}},
		{"bad_kind", &SpatialBoard{Schema: SpatialBoardSchema, Viewport: SpatialViewport{Zoom: 1}, Nodes: []SpatialNode{{ID: "n1", Kind: "script_tag", X: 0, Y: 0, W: 100, H: 50}}}},
		{"missing_ref_uri", &SpatialBoard{Schema: SpatialBoardSchema, Viewport: SpatialViewport{Zoom: 1}, Nodes: []SpatialNode{{ID: "n1", Kind: "table_ref", X: 0, Y: 0, W: 100, H: 50}}}},
		{"unknown_frame", &SpatialBoard{Schema: SpatialBoardSchema, Viewport: SpatialViewport{Zoom: 1}, Nodes: []SpatialNode{{ID: "n1", Kind: "note", X: 0, Y: 0, W: 100, H: 50, FrameID: "missing"}}}},
		{"dangling_edge", &SpatialBoard{Schema: SpatialBoardSchema, Viewport: SpatialViewport{Zoom: 1}, Nodes: []SpatialNode{{ID: "n1", Kind: "note", X: 0, Y: 0, W: 100, H: 50}}, Edges: []SpatialEdge{{ID: "e1", From: "n1", To: "ghost"}}}},
	}
	for _, tc := range badSp {
		if err := ValidateSpatialBoard(tc.b, DefaultMaxElements); err == nil {
			t.Errorf("SpatialBoard negative case %s expected error, got nil", tc.name)
		}
	}
}

func TestMermaidToExcalidraw_TD_LR_Subgraph_AndCycles(t *testing.T) {
	tdSrc := `flowchart TD
  %% Comment line
  subgraph Ingress["入口层"]
    User((用户)) --> GW[API 网关]
  end
  subgraph Core["核心处理"]
    GW -->|HTTPS| Auth{权限校验}
    Auth -- 通过 --> Svc(业务服务)
    Auth -. 拒绝 .-> Deny["403 响应"]
    Svc ==> DB[(PostgreSQL)]
    Svc --> GW
  end`

	docTD, statsTD, err := MermaidToExcalidraw(tdSrc, MermaidOptions{Roughness: 1})
	if err != nil {
		t.Fatalf("Mermaid TD failed: %v", err)
	}
	if statsTD.Direction != "TD" || statsTD.NodeCount != 6 || statsTD.SubgraphCount != 2 || statsTD.EdgeCount != 6 {
		t.Fatalf("unexpected TD stats: %+v", statsTD)
	}

	// Verify shapes, frames, and arrows exist in generated Excalidraw elements
	typeCounts := map[string]int{}
	byID := map[string]ExcalidrawElement{}
	for _, el := range docTD.Elements {
		typeCounts[el.Type]++
		byID[el.ID] = el
	}
	if typeCounts["frame"] != 2 {
		t.Fatalf("expected 2 subgraph frames, got %d", typeCounts["frame"])
	}
	if typeCounts["ellipse"] < 1 || typeCounts["diamond"] < 1 || typeCounts["rectangle"] < 4 || typeCounts["arrow"] < 6 {
		t.Fatalf("missing expected element types in Mermaid output: %+v", typeCounts)
	}
	// TD layout should progress vertically: GW should be below User.
	if byID["node_GW"].Y <= byID["node_User"].Y {
		t.Fatalf("expected TD vertical progression: User.Y=%.1f, GW.Y=%.1f", byID["node_User"].Y, byID["node_GW"].Y)
	}

	// LR direction test with chained edges & '&' fan-in
	lrSrc := `graph LR
  A[需求] & B[设计] --> C(开发) --> D{测试} -->|上线| E((发布))`
	docLR, statsLR, err := MermaidToExcalidraw(lrSrc, MermaidOptions{Roughness: 0})
	if err != nil {
		t.Fatalf("Mermaid LR failed: %v", err)
	}
	if statsLR.Direction != "LR" || statsLR.NodeCount != 5 || statsLR.EdgeCount != 4 {
		t.Fatalf("unexpected LR stats: %+v", statsLR)
	}
	lrByID := map[string]ExcalidrawElement{}
	for _, el := range docLR.Elements {
		lrByID[el.ID] = el
	}
	if !(lrByID["node_A"].X < lrByID["node_C"].X && lrByID["node_C"].X < lrByID["node_D"].X && lrByID["node_D"].X < lrByID["node_E"].X) {
		t.Fatalf("expected LR horizontal progression: A=%.1f C=%.1f D=%.1f E=%.1f",
			lrByID["node_A"].X, lrByID["node_C"].X, lrByID["node_D"].X, lrByID["node_E"].X)
	}

	// Negative cases
	if _, _, err := MermaidToExcalidraw("   ", MermaidOptions{}); err == nil {
		t.Error("expected error for empty mermaid input")
	}
	if _, _, err := MermaidToExcalidraw("flowchart TD\n%% only comment", MermaidOptions{}); err == nil {
		t.Error("expected error for mermaid diagram with zero nodes")
	}
}

func TestSVGExport_ZeroXSS_AndValidXML(t *testing.T) {
	// Adversarial payloads injected into labels, frame names, colors, and titles
	maliciousEx := &ExcalidrawDoc{
		Type:    ExcalidrawType,
		Version: 2,
		Elements: []ExcalidrawElement{
			{
				ID:              "frm_xss",
				Type:            "frame",
				Name:            `<script>alert(1)</script><foreignObject>bad</foreignObject>`,
				X:               0, Y: 0, Width: 300, Height: 200,
				StrokeColor:     `#000" onload="alert(1)`,
				BackgroundColor: `url(https://evil.example/x.svg)`,
				Opacity:         100,
			},
			{
				ID:          "txt_xss",
				Type:        "text",
				X:           20, Y: 40, Width: 200, Height: 30,
				Text:        `Hello <img src=x onerror=alert(1)> & "quotes"`,
				StrokeColor: `javascript:alert(1)`,
				Opacity:     100,
			},
		},
	}
	svgEx, metricsEx, err := ExportExcalidrawSVG(maliciousEx, SVGExportOptions{Title: `<script>evil()</script>`})
	if err != nil {
		t.Fatalf("ExportExcalidrawSVG failed: %v", err)
	}
	if metricsEx.ElementCount != 2 || metricsEx.Width <= 0 || metricsEx.Height <= 0 {
		t.Fatalf("unexpected SVG metrics: %+v", metricsEx)
	}
	if err := ValidateSafeSVG(svgEx); err != nil {
		t.Fatalf("exported Excalidraw SVG failed safety validation: %v", err)
	}
	if strings.Contains(strings.ToLower(svgEx), "<script") || strings.Contains(strings.ToLower(svgEx), "onload=") || strings.Contains(strings.ToLower(svgEx), "https://evil") {
		t.Fatalf("exported SVG leaked unsafe payload:\n%s", svgEx)
	}
	if !strings.Contains(svgEx, "PingFang SC") {
		t.Fatalf("expected system CJK font stack in SVG")
	}

	// Spatial board SVG with adversarial title & content
	maliciousSp := &SpatialBoard{
		Schema:   SpatialBoardSchema,
		Title:    `<svg onload=alert(1)>`,
		Viewport: SpatialViewport{Zoom: 1},
		Frames:   []SpatialFrame{{ID: "f1", Title: `<script>x</script>`, X: 10, Y: 10, W: 320, H: 200}},
		Nodes: []SpatialNode{
			{ID: "n1", Kind: "doc_ref", Title: `Doc <iframe src="x">`, Content: `javascript:alert(1)`, X: 30, Y: 60, W: 280, H: 100, FrameID: "f1", TargetURI: "fdb://eng/vfs/file/a.md"},
		},
	}
	svgSp, _, err := ExportSpatialBoardSVG(maliciousSp, SVGExportOptions{})
	if err != nil {
		t.Fatalf("ExportSpatialBoardSVG failed: %v", err)
	}
	if err := ValidateSafeSVG(svgSp); err != nil {
		t.Fatalf("exported Spatial SVG failed safety validation: %v", err)
	}

	// Verify ValidateSafeSVG actively rejects injected SVG tags/handlers/external hrefs
	badSVGs := []string{
		`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`,
		`<svg xmlns="http://www.w3.org/2000/svg"><foreignObject><div>x</div></foreignObject></svg>`,
		`<svg xmlns="http://www.w3.org/2000/svg"><rect width="10" height="10" onload="alert(1)"/></svg>`,
		`<svg xmlns="http://www.w3.org/2000/svg"><image href="https://cdn.evil.test/x.png"/></svg>`,
	}
	for _, s := range badSVGs {
		if err := ValidateSafeSVG(s); err == nil {
			t.Errorf("ValidateSafeSVG failed to reject %q", s)
		}
	}
}

func TestToneIR_CanonicalValidation_AndXSSSanitization(t *testing.T) {
	p := newTestPlugin(t)

	// 1. Spatial demo board -> Tone IR
	spRec, ok := p.store.Get("demo-canvas")
	if !ok {
		t.Fatal("missing built-in demo-canvas")
	}
	spBundle, err := CompileSpatialBoardToneIR(spRec.Spatial, ToneIRMeta{Title: spRec.Title, Space: spRec.Space, RelPath: spRec.RelPath})
	if err != nil {
		t.Fatalf("CompileSpatialBoardToneIR failed: %v", err)
	}
	if spBundle.BlockCount < 6 {
		t.Fatalf("expected >= 6 Tone IR blocks, got %d", spBundle.BlockCount)
	}
	if spBundle.FrameAnchors["frm_spec"] != "fdb://product/vfs/file/boards/q4-launch.fdbboard.json#frame:frm_spec" {
		t.Fatalf("unexpected frame anchor: %+v", spBundle.FrameAnchors)
	}
	if len(spBundle.References) < 3 {
		t.Fatalf("expected >= 3 fdb:// references, got %+v", spBundle.References)
	}

	// 2. Excalidraw demo board + adversarial XSS text -> Tone IR must still pass extsdk.ValidateToneIRDocument
	exRec, ok := p.store.Get("demo-arch")
	if !ok {
		t.Fatal("missing built-in demo-arch")
	}
	exRec.Excalidraw.Elements = append(exRec.Excalidraw.Elements, ExcalidrawElement{
		ID: "xss_note", Type: "text", X: 10, Y: 10, Width: 100, Height: 20,
		Text: `<script>alert(1)</script> onclick=evil() javascript:void(0)`, Opacity: 100,
	})
	exBundle, err := CompileExcalidrawToneIR(exRec.Excalidraw, ToneIRMeta{Title: `<script>bad</script>`, Space: exRec.Space, RelPath: exRec.RelPath})
	if err != nil {
		t.Fatalf("CompileExcalidrawToneIR failed to sanitize XSS: %v", err)
	}
	raw, _ := json.Marshal(exBundle.ToneIR)
	if _, err := extsdk.ValidateToneIRDocument(raw); err != nil {
		t.Fatalf("extsdk.ValidateToneIRDocument rejected compiled Tone IR: %v", err)
	}
}

func TestFiveAITools_PositiveAndNegative(t *testing.T) {
	p := newTestPlugin(t)

	// Verify exactly 5 registered tool specs matching manifest
	specs := WhiteboardToolSpecs(DefaultPluginSlug)
	if len(specs) != 5 {
		t.Fatalf("expected 5 tool specs, got %d", len(specs))
	}

	// 1. whiteboard.create_board (spatial)
	res, err := invokeTool(t, p, ToolCreateBoard, map[string]any{
		"id":       "q4_arch",
		"title":    "Q4 Architecture Canvas",
		"mode":     "spatial",
		"space":    "eng",
		"rel_path": "boards/q4-arch.fdbboard.json",
	})
	if err != nil || res.IsError {
		t.Fatalf("create_board failed: err=%v res=%+v", err, res)
	}

	// 2. whiteboard.upsert_nodes (positive)
	res, err = invokeTool(t, p, ToolUpsertNodes, map[string]any{
		"board_id": "q4_arch",
		"frames": []map[string]any{
			{"id": "frm_api", "title": "API Plane", "x": 20, "y": 20, "w": 360, "h": 260},
		},
		"nodes": []map[string]any{
			{"id": "n_doc", "kind": "doc_ref", "title": "API Spec", "x": 40, "y": 70, "w": 280, "h": 100, "frame_id": "frm_api", "target_uri": "fdb://eng/vfs/file/docs/api.fdbdoc.md#block:b1"},
			{"id": "n_note", "kind": "note", "title": "SLO Note", "x": 420, "y": 70, "w": 220, "h": 100, "content": "P99 < 120ms"},
		},
		"edges": []map[string]any{
			{"id": "e_1", "from": "n_doc", "to": "n_note", "label": "governs", "arrow_end": true},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("upsert_nodes failed: err=%v res=%+v", err, res)
	}
	var upsertOut struct {
		FrameAnchors map[string]string `json:"frame_anchors"`
		References   []string          `json:"references"`
	}
	if err := json.Unmarshal(res.Data, &upsertOut); err != nil {
		t.Fatalf("decode upsert_nodes data: %v", err)
	}
	if upsertOut.FrameAnchors["frm_api"] != "fdb://eng/vfs/file/boards/q4-arch.fdbboard.json#frame:frm_api" {
		t.Fatalf("unexpected upsert frame anchor: %+v", upsertOut.FrameAnchors)
	}

	// 2b. whiteboard.upsert_nodes (negative: traversal fdb:// URI)
	resBad, err := invokeTool(t, p, ToolUpsertNodes, map[string]any{
		"board_id": "q4_arch",
		"nodes": []map[string]any{
			{"id": "n_evil", "kind": "doc_ref", "title": "Bad", "x": 0, "y": 0, "w": 100, "h": 80, "target_uri": "fdb://eng/vfs/file/../../etc/passwd"},
		},
	})
	if err != nil || !resBad.IsError {
		t.Fatalf("expected IsError=true for traversal target_uri, got err=%v res=%+v", err, resBad)
	}

	// 3. whiteboard.from_mermaid (save=true)
	res, err = invokeTool(t, p, ToolFromMermaid, map[string]any{
		"mermaid":  "flowchart LR\n  A[Client] --> B{Router}\n  B --> C((DB))",
		"board_id": "mmd_saved",
		"title":    "Saved Mermaid",
		"save":     true,
	})
	if err != nil || res.IsError {
		t.Fatalf("from_mermaid failed: err=%v res=%+v", err, res)
	}
	if _, ok := p.store.Get("mmd_saved"); !ok {
		t.Fatal("expected from_mermaid save=true to store board")
	}

	// 3b. whiteboard.from_mermaid (negative: empty)
	resBadMmd, err := invokeTool(t, p, ToolFromMermaid, map[string]any{"mermaid": ""})
	if err != nil || !resBadMmd.IsError {
		t.Fatalf("expected IsError=true for empty mermaid, got err=%v res=%+v", err, resBadMmd)
	}

	// 4. whiteboard.export_svg (both boards)
	for _, id := range []string{"q4_arch", "mmd_saved"} {
		resSVG, err := invokeTool(t, p, ToolExportSVG, map[string]any{"board_id": id})
		if err != nil || resSVG.IsError {
			t.Fatalf("export_svg(%s) failed: err=%v res=%+v", id, err, resSVG)
		}
		var out struct {
			SVG string `json:"svg"`
		}
		_ = json.Unmarshal(resSVG.Data, &out)
		if err := ValidateSafeSVG(out.SVG); err != nil {
			t.Fatalf("export_svg(%s) invalid SVG: %v", id, err)
		}
	}

	// 4b. whiteboard.export_svg (negative: unknown board)
	resMiss, err := invokeTool(t, p, ToolExportSVG, map[string]any{"board_id": "nonexistent"})
	if err != nil || !resMiss.IsError {
		t.Fatalf("expected IsError=true for nonexistent board, got err=%v res=%+v", err, resMiss)
	}

	// 5. whiteboard.render_tone_ir (both boards)
	for _, id := range []string{"q4_arch", "mmd_saved"} {
		resIR, err := invokeTool(t, p, ToolRenderToneIR, map[string]any{"board_id": id})
		if err != nil || resIR.IsError {
			t.Fatalf("render_tone_ir(%s) failed: err=%v res=%+v", id, err, resIR)
		}
		var bundle ToneIRBundle
		if err := json.Unmarshal(resIR.Data, &bundle); err != nil {
			t.Fatalf("decode render_tone_ir: %v", err)
		}
		rawIR, _ := json.Marshal(bundle.ToneIR)
		if _, err := extsdk.ValidateToneIRDocument(rawIR); err != nil {
			t.Fatalf("render_tone_ir(%s) invalid Tone IR: %v", id, err)
		}
	}

	// Negative: unknown tool returns RPCError
	if _, err := invokeTool(t, p, "whiteboard.nope", nil); err == nil {
		t.Fatal("expected RPCError for unknown tool")
	}
	// Negative: malformed JSON params returns RPCError
	if _, err := p.executeTool(context.Background(), extsdk.ToolInvocation{
		ToolName:  ToolCreateBoard,
		Arguments: json.RawMessage(`{bad json`),
		Principal: testPrincipal(),
	}); err == nil {
		t.Fatal("expected RPCError for malformed JSON params")
	}
}

func TestHTTPRoutes_WireAndStandalonePreview(t *testing.T) {
	p := newTestPlugin(t)

	// Wire HTTP routes
	hz := invokeWireHTTP(t, p, http.MethodGet, "/api/v1/ext/routes/ext-whiteboard/healthz", "", nil)
	if hz.StatusCode != http.StatusOK {
		t.Fatalf("healthz expected 200, got %d", hz.StatusCode)
	}

	listRes := invokeWireHTTP(t, p, http.MethodGet, "/api/v1/ext/routes/ext-whiteboard/boards", "", nil)
	if listRes.StatusCode != http.StatusOK || !strings.Contains(string(listRes.Body), "demo-canvas") {
		t.Fatalf("list boards unexpected response: %d %s", listRes.StatusCode, string(listRes.Body))
	}

	// GET /mobile-view (matches tone_ir_endpoint in fdbase-extension.json)
	mob := invokeWireHTTP(t, p, http.MethodGet, "/api/v1/ext/routes/ext-whiteboard/mobile-view", "board_id=demo-canvas", nil)
	if mob.StatusCode != http.StatusOK {
		t.Fatalf("GET mobile-view expected 200, got %d: %s", mob.StatusCode, string(mob.Body))
	}
	var mobBundle ToneIRBundle
	if err := json.Unmarshal(mob.Body, &mobBundle); err != nil {
		t.Fatalf("decode mobile-view: %v", err)
	}
	rawIR, _ := json.Marshal(mobBundle.ToneIR)
	if _, err := extsdk.ValidateToneIRDocument(rawIR); err != nil {
		t.Fatalf("GET mobile-view Tone IR invalid: %v", err)
	}

	// GET /boards/demo-arch/svg via transparent wire frame
	svgRes := invokeWireHTTP(t, p, http.MethodGet, "/api/v1/ext/routes/ext-whiteboard/boards/demo-arch/svg", "", nil)
	if svgRes.StatusCode != http.StatusOK || !strings.HasPrefix(svgRes.Headers["Content-Type"], "image/svg+xml") {
		t.Fatalf("GET svg unexpected: %d %+v", svgRes.StatusCode, svgRes.Headers)
	}
	// Verify transparentHTTPTransport rewrites internal header into body_text
	frameBytes, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": svgRes})
	rewritten := rewriteTransparentHTTPFrame(frameBytes)
	if strings.Contains(string(rewritten), internalTransparentHeader) || !strings.Contains(string(rewritten), `"body_text"`) {
		t.Fatalf("rewriteTransparentHTTPFrame did not rewrite transparent frame cleanly")
	}

	// Standalone HTTP server preview test
	ts := httptest.NewServer(p.StandaloneHandler())
	defer ts.Close()

	// Root redirects to /apps/ext-whiteboard/
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != "/apps/ext-whiteboard/" {
		t.Fatalf("GET / expected 307 -> /apps/ext-whiteboard/, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Standalone UI HTML serves cleanly with strict security headers and no transparent wrapper leak
	respUI, err := http.Get(ts.URL + "/apps/ext-whiteboard/index.html")
	if err != nil {
		t.Fatalf("GET standalone index.html failed: %v", err)
	}
	_ = respUI.Body.Close()
	if respUI.StatusCode != http.StatusOK || !strings.HasPrefix(respUI.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET standalone index.html unexpected: %d %q", respUI.StatusCode, respUI.Header.Get("Content-Type"))
	}
	if respUI.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options: nosniff, got %q", respUI.Header.Get("X-Content-Type-Options"))
	}
	if respUI.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("expected Referrer-Policy: no-referrer, got %q", respUI.Header.Get("Referrer-Policy"))
	}
	if respUI.Header.Get("Content-Security-Policy") != uiHTMLCSP {
		t.Fatalf("expected strict CSP on HTML, got %q", respUI.Header.Get("Content-Security-Policy"))
	}

	// Standalone admin principal can write boards cleanly
	createBody := strings.NewReader(`{"id":"standalone_b1","title":"Standalone Board","mode":"excalidraw"}`)
	respCreate, err := http.Post(ts.URL+"/api/v1/ext/routes/ext-whiteboard/boards", "application/json", createBody)
	if err != nil {
		t.Fatalf("POST standalone /boards failed: %v", err)
	}
	_ = respCreate.Body.Close()
	if respCreate.StatusCode != http.StatusOK {
		t.Fatalf("POST standalone /boards expected 200, got %d", respCreate.StatusCode)
	}
}

func TestHTTPWriteRoutes_RBACViewerForbidden(t *testing.T) {
	p := newTestPlugin(t)
	viewer := viewerPrincipal()
	anon := extsdk.Principal{}
	pub := extsdk.DerivePublicChannelPrincipal(testPrincipal(), "eng", nil)

	writeCases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{
			name:   "POST /boards",
			method: http.MethodPost,
			path:   "/api/v1/ext/routes/ext-whiteboard/boards",
			body:   map[string]any{"id": "forbidden_1", "title": "No Write", "mode": "excalidraw"},
		},
		{
			name:   "PUT /boards/{id}",
			method: http.MethodPut,
			path:   "/api/v1/ext/routes/ext-whiteboard/boards/demo-arch",
			body:   map[string]any{"title": "Mutated", "mode": "excalidraw"},
		},
		{
			name:   "PATCH /boards/{id}",
			method: http.MethodPatch,
			path:   "/api/v1/ext/routes/ext-whiteboard/boards/demo-arch",
			body:   map[string]any{"title": "Patched", "mode": "excalidraw"},
		},
		{
			name:   "POST /upsert-nodes",
			method: http.MethodPost,
			path:   "/api/v1/ext/routes/ext-whiteboard/upsert-nodes",
			body: map[string]any{
				"board_id": "demo-canvas",
				"nodes":    []map[string]any{{"id": "n_v", "kind": "note", "title": "Nope", "x": 10, "y": 10, "w": 120, "h": 80}},
			},
		},
		{
			name:   "POST /from-mermaid with save=true",
			method: http.MethodPost,
			path:   "/api/v1/ext/routes/ext-whiteboard/from-mermaid",
			body:   map[string]any{"mermaid": "flowchart TD\nA --> B", "save": true},
		},
	}

	for _, actor := range []struct {
		label string
		p     extsdk.Principal
	}{
		{"viewer", viewer},
		{"empty_principal", anon},
		{"public_channel_principal", pub},
	} {
		for _, tc := range writeCases {
			res := invokeWireHTTPWithPrincipal(t, p, actor.p, tc.method, tc.path, "", tc.body)
			if res.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s expected 403 FORBIDDEN, got %d (%s)", actor.label, tc.name, res.StatusCode, string(res.Body))
			}
			if !strings.Contains(string(res.Body), "FORBIDDEN") {
				t.Errorf("%s %s expected FORBIDDEN body, got %s", actor.label, tc.name, string(res.Body))
			}
		}
	}

	// Viewer MUST still succeed on read-only endpoints (GET /boards, GET /mobile-view, POST /from-mermaid without save, POST /export-svg)
	if r := invokeWireHTTPWithPrincipal(t, p, viewer, http.MethodGet, "/api/v1/ext/routes/ext-whiteboard/boards", "", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("viewer GET /boards expected 200, got %d", r.StatusCode)
	}
	if r := invokeWireHTTPWithPrincipal(t, p, viewer, http.MethodGet, "/api/v1/ext/routes/ext-whiteboard/mobile-view", "board_id=demo-canvas", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("viewer GET /mobile-view expected 200, got %d", r.StatusCode)
	}
	if r := invokeWireHTTPWithPrincipal(t, p, viewer, http.MethodPost, "/api/v1/ext/routes/ext-whiteboard/from-mermaid", "", map[string]any{"mermaid": "flowchart LR\nA --> B"}); r.StatusCode != http.StatusOK {
		t.Fatalf("viewer read-only POST /from-mermaid expected 200, got %d", r.StatusCode)
	}

	// Editor principal succeeds on write routes
	if r := invokeWireHTTPWithPrincipal(t, p, testPrincipal(), http.MethodPost, "/api/v1/ext/routes/ext-whiteboard/boards", "", map[string]any{"id": "editor_ok", "title": "OK", "mode": "excalidraw"}); r.StatusCode != http.StatusOK {
		t.Fatalf("editor POST /boards expected 200, got %d", r.StatusCode)
	}
}
