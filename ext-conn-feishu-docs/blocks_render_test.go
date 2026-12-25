package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func boolPtr(v bool) *bool { return &v }

func TestFeishuDocs_FullBlockTreePaginationAndDirectives(t *testing.T) {
	var blocksRequests atomic.Int32

	// Page 1 of /blocks
	page1Blocks := []map[string]any{
		{
			"block_id":   "blk_page",
			"parent_id":  "",
			"block_type": feishuBlockPage,
			"children": []string{
				"blk_h2", "blk_h8", "blk_p1",
				"blk_b1", "blk_o1", "blk_o2",
				"blk_todo1", "blk_todo2",
				"blk_code", "blk_quote", "blk_callout",
				"blk_grid", "blk_fold_h3", "blk_toggle",
				"blk_table", "blk_div", "blk_img", "blk_file", "blk_bitable",
			},
			"page": map[string]any{
				"elements": []map[string]any{{"text_run": map[string]any{"content": "2026 Q4 Architecture Spec"}}},
			},
		},
		{
			"block_id":   "blk_h2",
			"parent_id":  "blk_page",
			"block_type": feishuBlockHeading2,
			"heading2": map[string]any{
				"elements": []map[string]any{{"text_run": map[string]any{"content": "Overview"}}},
			},
		},
		{
			"block_id":   "blk_h8",
			"parent_id":  "blk_page",
			"block_type": feishuBlockHeading8,
			"heading8": map[string]any{
				"elements": []map[string]any{{"text_run": map[string]any{"content": "Deep Subheading"}}},
			},
		},
		{
			"block_id":   "blk_p1",
			"parent_id":  "blk_page",
			"block_type": feishuBlockText,
			"text": map[string]any{
				"elements": []map[string]any{
					{"text_run": map[string]any{"content": "Supports "}},
					{"text_run": map[string]any{"content": "bold", "text_element_style": map[string]any{"bold": true}}},
					{"text_run": map[string]any{"content": ", "}},
					{"text_run": map[string]any{"content": "italic", "text_element_style": map[string]any{"italic": true}}},
					{"text_run": map[string]any{"content": ", "}},
					{"text_run": map[string]any{"content": "strike", "text_element_style": map[string]any{"strikethrough": true}}},
					{"text_run": map[string]any{"content": ", "}},
					{"text_run": map[string]any{"content": "go test", "text_element_style": map[string]any{"inline_code": true}}},
					{"text_run": map[string]any{"content": ", "}},
					{"text_run": map[string]any{"content": "FDBase", "text_element_style": map[string]any{"link": map[string]any{"url": "https%3A%2F%2Ffdbase.dev%2Fdocs%3Ftoken%3Dsecret123%26v%3D2"}}}},
					{"text_run": map[string]any{"content": ", "}},
					{"text_run": map[string]any{"content": "xss", "text_element_style": map[string]any{"link": map[string]any{"url": "javascript:alert(1)"}}}},
					{"text_run": map[string]any{"content": ", and "}},
					{"equation": map[string]any{"content": "E=mc^2"}},
				},
			},
		},
		{
			"block_id":   "blk_b1",
			"parent_id":  "blk_page",
			"block_type": feishuBlockBullet,
			"children":   []string{"blk_b1_sub"},
			"bullet":     map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Top bullet"}}}},
		},
		{
			"block_id":   "blk_b1_sub",
			"parent_id":  "blk_b1",
			"block_type": feishuBlockBullet,
			"bullet":     map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Nested bullet"}}}},
		},
		{
			"block_id":   "blk_o1",
			"parent_id":  "blk_page",
			"block_type": feishuBlockOrdered,
			"ordered":    map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Step one"}}}},
		},
		{
			"block_id":   "blk_o2",
			"parent_id":  "blk_page",
			"block_type": feishuBlockOrdered,
			"ordered":    map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Step two"}}}},
		},
		{
			"block_id":   "blk_todo1",
			"parent_id":  "blk_page",
			"block_type": feishuBlockTodo,
			"todo":       map[string]any{"style": map[string]any{"done": true}, "elements": []map[string]any{{"text_run": map[string]any{"content": "Ship blocks API"}}}},
		},
		{
			"block_id":   "blk_todo2",
			"parent_id":  "blk_page",
			"block_type": feishuBlockTodo,
			"todo":       map[string]any{"style": map[string]any{"done": false}, "elements": []map[string]any{{"text_run": map[string]any{"content": "Verify conformance"}}}},
		},
		{
			"block_id":   "blk_code",
			"parent_id":  "blk_page",
			"block_type": feishuBlockCode,
			"code": map[string]any{
				"style":    map[string]any{"language": 22},
				"elements": []map[string]any{{"text_run": map[string]any{"content": "package main\nfunc main() {}"}}},
			},
		},
		{
			"block_id":   "blk_quote",
			"parent_id":  "blk_page",
			"block_type": feishuBlockQuote,
			"quote":      map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Zero lock-in open standards."}}}},
		},
	}

	// Page 2 of /blocks (tests multi-page block tree reconstruction)
	page2Blocks := []map[string]any{
		{
			"block_id":   "blk_callout",
			"parent_id":  "blk_page",
			"block_type": feishuBlockCallout,
			"children":   []string{"blk_callout_p"},
			"callout":    map[string]any{"background_color": 3, "emoji_id": "bulb"},
		},
		{
			"block_id":   "blk_callout_p",
			"parent_id":  "blk_callout",
			"block_type": feishuBlockText,
			"text":       map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Discount > 15% requires director sign-off."}}}},
		},
		{
			"block_id":   "blk_grid",
			"parent_id":  "blk_page",
			"block_type": feishuBlockGrid,
			"children":   []string{"blk_col1", "blk_col2"},
			"grid":       map[string]any{"column_size": 2},
		},
		{
			"block_id":    "blk_col1",
			"parent_id":   "blk_grid",
			"block_type":  feishuBlockGridColumn,
			"children":    []string{"blk_col1_p"},
			"grid_column": map[string]any{"width_ratio": 60},
		},
		{
			"block_id":   "blk_col1_p",
			"parent_id":  "blk_col1",
			"block_type": feishuBlockText,
			"text":       map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Left column body"}}}},
		},
		{
			"block_id":    "blk_col2",
			"parent_id":   "blk_grid",
			"block_type":  feishuBlockGridColumn,
			"children":    []string{"blk_col2_p"},
			"grid_column": map[string]any{"width_ratio": 40},
		},
		{
			"block_id":   "blk_col2_p",
			"parent_id":  "blk_col2",
			"block_type": feishuBlockText,
			"text":       map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Right column body"}}}},
		},
		{
			"block_id":   "blk_fold_h3",
			"parent_id":  "blk_page",
			"block_type": feishuBlockHeading3,
			"children":   []string{"blk_fold_body"},
			"heading3": map[string]any{
				"style":    map[string]any{"folded": true},
				"elements": []map[string]any{{"text_run": map[string]any{"content": "Folded Details"}}},
			},
		},
		{
			"block_id":   "blk_fold_body",
			"parent_id":  "blk_fold_h3",
			"block_type": feishuBlockText,
			"text":       map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Hidden inside fold."}}}},
		},
		{
			"block_id":   "blk_toggle",
			"parent_id":  "blk_page",
			"block_type": feishuBlockToggle,
			"children":   []string{"blk_toggle_p"},
			"toggle":     map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "FAQ Toggle"}}}},
		},
		{
			"block_id":   "blk_toggle_p",
			"parent_id":  "blk_toggle",
			"block_type": feishuBlockText,
			"text":       map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Toggle answer content."}}}},
		},
		{
			"block_id":   "blk_table",
			"parent_id":  "blk_page",
			"block_type": feishuBlockTable,
			"table": map[string]any{
				"cells": []string{"tc_00", "tc_01", "tc_10", "tc_11"},
				"property": map[string]any{
					"row_size":    2,
					"column_size": 2,
					"header_row":  true,
				},
			},
		},
		{"block_id": "tc_00", "parent_id": "blk_table", "block_type": feishuBlockTableCell, "children": []string{"tc_00_p"}},
		{"block_id": "tc_00_p", "parent_id": "tc_00", "block_type": feishuBlockText, "text": map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Metric"}}}}},
		{"block_id": "tc_01", "parent_id": "blk_table", "block_type": feishuBlockTableCell, "children": []string{"tc_01_p"}},
		{"block_id": "tc_01_p", "parent_id": "tc_01", "block_type": feishuBlockText, "text": map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Target | SLA"}}}}},
		{"block_id": "tc_10", "parent_id": "blk_table", "block_type": feishuBlockTableCell, "children": []string{"tc_10_p"}},
		{"block_id": "tc_10_p", "parent_id": "tc_10", "block_type": feishuBlockText, "text": map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "Latency"}}}}},
		{"block_id": "tc_11", "parent_id": "blk_table", "block_type": feishuBlockTableCell, "children": []string{"tc_11_p"}},
		{"block_id": "tc_11_p", "parent_id": "tc_11", "block_type": feishuBlockText, "text": map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": "< 100ms"}}}}},
		{"block_id": "blk_div", "parent_id": "blk_page", "block_type": feishuBlockDivider},
		{
			"block_id":   "blk_img",
			"parent_id":  "blk_page",
			"block_type": feishuBlockImage,
			"image":      map[string]any{"token": "img_tok_99", "width": 1200, "height": 640, "name": "../arch.png", "caption": map[string]any{"content": "System Diagram"}},
		},
		{
			"block_id":   "blk_file",
			"parent_id":  "blk_page",
			"block_type": feishuBlockFile,
			"file":       map[string]any{"token": "file_tok_77", "name": "../../spec.pdf", "mime_type": "application/pdf", "size": 2048},
		},
		{
			"block_id":   "blk_bitable",
			"parent_id":  "blk_page",
			"block_type": feishuBlockBitable,
			"bitable":    map[string]any{"token": "bascnXYZ123", "title": "Q4 KPIs"},
		},
	}

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-feishu-blocks", "expire": 3600})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/open-apis/wiki/v2/spaces/sp_rich/nodes"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"node_token": "nd_rich", "obj_token": "docx_rich", "obj_type": "docx", "title": "2026 Q4 Architecture Spec", "rev": "v9"},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/docx/v1/documents/docx_rich/blocks":
			blocksRequests.Add(1)
			if r.URL.Query().Get("page_size") != "500" {
				t.Errorf("expected page_size=500, got %q", r.URL.Query().Get("page_size"))
			}
			pt := r.URL.Query().Get("page_token")
			if pt == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"items": page1Blocks, "page_token": "blk_pt_2", "has_more": true},
				})
				return
			}
			if pt == "blk_pt_2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"items": page2Blocks, "has_more": false},
				})
				return
			}
			http.Error(w, "unexpected page_token", http.StatusBadRequest)
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/docx/v1/documents/docx_rich/raw_content":
			t.Errorf("raw_content must not be called when /blocks succeeds")
			http.Error(w, "unexpected raw_content call", http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/drive/v1/permissions/docx_rich/members":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []map[string]any{}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b_rich",
		SpaceSlug: "engineering",
		RootRef:   "sp_rich",
		Config:    map[string]any{"app_id": "cli_rich"},
		Secrets:   map[string]string{"app_secret": "sec_rich"},
	})
	if err != nil {
		t.Fatalf("syncDelta failed: %v", err)
	}
	if blocksRequests.Load() != 2 {
		t.Fatalf("expected 2 paginated /blocks requests, got %d", blocksRequests.Load())
	}
	if len(out.Items) != 1 {
		t.Fatalf("expected 1 doc item, got %d", len(out.Items))
	}
	item := out.Items[0]
	md := item.ContentMarkdown

	wants := []string{
		"# 2026 Q4 Architecture Spec",
		"## Overview",
		"###### Deep Subheading",
		"**bold**, *italic*, ~~strike~~, `go test`, [FDBase](https://fdbase.dev/docs?v=2), xss, and $E=mc^2$",
		"- Top bullet\n  - Nested bullet",
		"1. Step one\n2. Step two",
		"- [x] Ship blocks API\n- [ ] Verify conformance",
		"```go\npackage main\nfunc main() {}\n```",
		"> Zero lock-in open standards.",
		":::callout{tone=\"warning\" icon=\"bulb\"}\nDiscount > 15% requires director sign-off.\n:::",
		":::columns{ratios=\"60,40\"}\n::::column\nLeft column body\n::::\n::::column\nRight column body\n::::\n:::",
		":::toggle{summary=\"Folded Details\" open=\"false\"}\nHidden inside fold.\n:::",
		":::toggle{summary=\"FAQ Toggle\" open=\"false\"}\nToggle answer content.\n:::",
		"| Metric | Target \\| SLA |\n| --- | --- |\n| Latency | < 100ms |",
		"---",
		"![System Diagram](feishu-media://img_tok_99)",
		"[----spec.pdf](feishu-media://file_tok_77)",
		":::embed{uri=\"fdb://engineering/ext:ext-conn-feishu-docs/bitable/bascnXYZ123\"}\n> [Feishu Bitable: Q4 KPIs]\n:::",
	}
	for _, want := range wants {
		if !strings.Contains(md, want) {
			t.Errorf("rendered markdown missing expected fragment:\n--- WANT ---\n%s\n--- GOT ---\n%s", want, md)
		}
	}
	if strings.Contains(md, "javascript:") || strings.Contains(md, "secret123") {
		t.Fatalf("rendered markdown leaked unsafe URL or secret query param: %q", md)
	}
	if item.Metadata["render_mode"] != "blocks" {
		t.Fatalf("expected render_mode=blocks, got %v", item.Metadata["render_mode"])
	}
	if _, hasFallback := item.Metadata["fallback"]; hasFallback {
		t.Fatalf("did not expect fallback metadata when /blocks succeeded")
	}
	assets, ok := item.Metadata["assets"].([]feishuAssetMeta)
	if !ok || len(assets) != 2 {
		t.Fatalf("expected 2 asset metadata entries (image + file), got %#v", item.Metadata["assets"])
	}
	if len(item.Attachments) != 2 {
		t.Fatalf("expected 2 sanitized attachment refs from blocks, got %+v", item.Attachments)
	}
	for _, att := range item.Attachments {
		if strings.Contains(att.Filename, "..") || strings.Contains(att.Filename, "/") {
			t.Fatalf("attachment filename not sanitized: %q", att.Filename)
		}
	}
}

func TestFeishuDocs_BlocksFallbackToRawContentOnUnsupportedError(t *testing.T) {
	cases := []struct {
		name       string
		blocksResp func(w http.ResponseWriter)
	}{
		{
			name: "feishu_permission_code_99991672",
			blocksResp: func(w http.ResponseWriter) {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991672, "msg": "docx:document.block:readonly scope missing"})
			},
		},
		{
			name: "http_403_forbidden",
			blocksResp: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991668, "msg": "no permission"})
			},
		},
		{
			name: "http_404_legacy_doc",
			blocksResp: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusNotFound)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-fb"})
				case strings.HasPrefix(r.URL.Path, "/open-apis/wiki/v2/spaces/sp_fb/nodes"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{"items": []map[string]any{{"node_token": "n1", "obj_token": "doc_fb", "title": "Legacy Doc"}}},
					})
				case r.URL.Path == "/open-apis/docx/v1/documents/doc_fb/blocks":
					tc.blocksResp(w)
				case r.URL.Path == "/open-apis/docx/v1/documents/doc_fb/raw_content":
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"content": "Legacy plain content"}})
				case r.URL.Path == "/open-apis/drive/v1/permissions/doc_fb/members":
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []map[string]any{}}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer mockAPI.Close()

			conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true})
			if err != nil {
				t.Fatalf("NewConnector: %v", err)
			}
			defer conn.Close()

			out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
				BindingID: "b_fb",
				SpaceSlug: "ops",
				RootRef:   "sp_fb",
				Config:    map[string]any{"app_id": "cli_fb"},
				Secrets:   map[string]string{"app_secret": "sec_fb"},
			})
			if err != nil {
				t.Fatalf("expected graceful fallback, got error: %v", err)
			}
			if len(out.Items) != 1 || out.Items[0].ContentMarkdown != "Legacy plain content" {
				t.Fatalf("unexpected fallback output: %+v", out.Items)
			}
			if out.Items[0].Metadata["fallback"] != "raw_content" {
				t.Fatalf("expected metadata fallback='raw_content', got %#v", out.Items[0].Metadata)
			}
		})
	}
}

func TestFeishuDocs_BlocksSecurityGuardrails_CyclePaginationCapAndHeaderlessTable(t *testing.T) {
	// 1. Cycle protection & parent_id fallback reconstruction
	cyclicBlocks := []feishuDocBlock{
		{
			BlockID:   "p",
			BlockType: feishuBlockPage,
			Children:  []string{"a"},
			Page:      &feishuTextBlock{Elements: []feishuTextElement{{TextRun: &feishuTextRun{Content: "Cycle Test"}}}},
		},
		{
			BlockID:   "a",
			ParentID:  "p",
			BlockType: feishuBlockBullet,
			Children:  []string{"b"},
			Bullet:    &feishuTextBlock{Elements: []feishuTextElement{{TextRun: &feishuTextRun{Content: "Node A"}}}},
		},
		{
			BlockID:   "b",
			ParentID:  "a",
			BlockType: feishuBlockBullet,
			Children:  []string{"a"}, // cycle back to a!
			Bullet:    &feishuTextBlock{Elements: []feishuTextElement{{TextRun: &feishuTextRun{Content: "Node B"}}}},
		},
		{
			// Orphan child referenced only via parent_id (not in p.Children)
			BlockID:   "c",
			ParentID:  "p",
			BlockType: feishuBlockTable,
			Table: &feishuTableBlock{
				Cells:    []string{"c1", "c2"},
				Property: feishuTableProperty{RowSize: 1, ColumnSize: 2, HeaderRow: boolPtr(false)},
			},
		},
		{BlockID: "c1", ParentID: "c", BlockType: feishuBlockTableCell, Children: []string{"c1_t"}},
		{BlockID: "c1_t", ParentID: "c1", BlockType: feishuBlockText, Text: &feishuTextBlock{Elements: []feishuTextElement{{TextRun: &feishuTextRun{Content: "Row1Col1"}}}}},
		{BlockID: "c2", ParentID: "c", BlockType: feishuBlockTableCell, Children: []string{"c2_t"}},
		{BlockID: "c2_t", ParentID: "c2", BlockType: feishuBlockText, Text: &feishuTextBlock{Elements: []feishuTextElement{{TextRun: &feishuTextRun{Content: "Row1Col2"}}}}},
	}
	res := renderFeishuBlocks(cyclicBlocks, "eng", "https://open.feishu.cn", false, []string{"open.feishu.cn"})
	if !strings.Contains(res.Markdown, "Node A") || !strings.Contains(res.Markdown, "Node B") {
		t.Fatalf("expected cycle-safe render to preserve nodes A and B, got %q", res.Markdown)
	}
	if !strings.Contains(res.Markdown, "|  |  |\n| --- | --- |\n| Row1Col1 | Row1Col2 |") {
		t.Fatalf("expected headerless table to emit empty header + data row, got %q", res.Markdown)
	}

	// 2. Pagination guardrail stops after maxFeishuBlockPages even if server keeps claiming has_more=true
	var pages atomic.Int32
	infiniteAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-inf"})
		case strings.HasPrefix(r.URL.Path, "/open-apis/wiki/v2/spaces/sp_inf/nodes"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"items": []map[string]any{{"node_token": "n_inf", "obj_token": "doc_inf", "title": "Huge"}}},
			})
		case r.URL.Path == "/open-apis/docx/v1/documents/doc_inf/blocks":
			n := pages.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"block_id": fmt.Sprintf("b_%d", n), "block_type": feishuBlockText, "text": map[string]any{"elements": []map[string]any{{"text_run": map[string]any{"content": fmt.Sprintf("chunk %d", n)}}}}},
					},
					"page_token": fmt.Sprintf("next_%d", n),
					"has_more":   true,
				},
			})
		case r.URL.Path == "/open-apis/drive/v1/permissions/doc_inf/members":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []map[string]any{}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer infiniteAPI.Close()

	conn, err := NewConnector(Config{BaseURL: infiniteAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b_inf",
		SpaceSlug: "eng",
		RootRef:   "sp_inf",
		Config:    map[string]any{"app_id": "cli_inf"},
		Secrets:   map[string]string{"app_secret": "sec_inf"},
	})
	if err != nil {
		t.Fatalf("syncDelta infinite pagination failed: %v", err)
	}
	if int(pages.Load()) != maxFeishuBlockPages {
		t.Fatalf("expected pagination cap at %d pages, got %d", maxFeishuBlockPages, pages.Load())
	}
	if out.Items[0].Metadata["truncated"] != true {
		t.Fatalf("expected metadata truncated=true, got %#v", out.Items[0].Metadata)
	}

	// 3. Reject forbidden link schemes / SSRF URLs in inline links
	for _, bad := range []string{"javascript:alert(1)", "data:text/html,<script>", "http://169.254.169.254/latest", "https://127.0.0.1/admin", "file:///etc/passwd"} {
		if u, ok := sanitizeMarkdownLinkURL(bad); ok {
			t.Errorf("expected sanitizeMarkdownLinkURL(%q) to reject, got %q", bad, u)
		}
	}
}
