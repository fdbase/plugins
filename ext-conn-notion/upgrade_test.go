package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func TestNotionConnector_FullBlockTreeDirectivesAndTables(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ntn_rich" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":               "pg_rich",
						"object":           "page",
						"url":              "https://www.notion.so/pg_rich",
						"last_edited_time": "2026-12-25T08:00:00Z",
						"title":            []map[string]any{{"plain_text": "Rich Blocks Page"}},
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/pg_rich/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":   "b_para",
						"type": "paragraph",
						"paragraph": map[string]any{
							"rich_text": []map[string]any{
								{"type": "text", "plain_text": "Formula "},
								{"type": "equation", "equation": map[string]any{"expression": "a^2+b^2=c^2"}},
								{"type": "text", "plain_text": " and "},
								{"type": "text", "plain_text": "bold link", "href": "https://fdbase.dev/docs?token=leak&p=1", "annotations": map[string]any{"bold": true}},
								{"type": "text", "plain_text": " + "},
								{"type": "text", "plain_text": "evil", "href": "javascript:alert(1)"},
							},
						},
					},
					{"id": "b_num1", "type": "numbered_list_item", "numbered_list_item": map[string]any{"rich_text": []map[string]any{{"plain_text": "First step"}}}},
					{"id": "b_num2", "type": "numbered_list_item", "numbered_list_item": map[string]any{"rich_text": []map[string]any{{"plain_text": "Second step"}}}},
					{"id": "b_todo1", "type": "to_do", "to_do": map[string]any{"checked": true, "rich_text": []map[string]any{{"plain_text": "Done item"}}}},
					{"id": "b_todo2", "type": "to_do", "to_do": map[string]any{"checked": false, "rich_text": []map[string]any{{"plain_text": "Open item"}}}},
					{"id": "b_toggle", "type": "toggle", "has_children": true, "toggle": map[string]any{"rich_text": []map[string]any{{"plain_text": "Expand SLA Details"}}}},
					{"id": "b_callout", "type": "callout", "has_children": true, "callout": map[string]any{"color": "yellow_background", "icon": map[string]any{"type": "emoji", "emoji": "warning"}, "rich_text": []map[string]any{{"plain_text": "Verify margins before quoting."}}}},
					{"id": "b_quote", "type": "quote", "quote": map[string]any{"rich_text": []map[string]any{{"plain_text": "Simplicity is reliability."}}}},
					{"id": "b_code", "type": "code", "code": map[string]any{"language": "go", "rich_text": []map[string]any{{"plain_text": "fmt.Println(\"ok\")"}}}},
					{"id": "b_eq", "type": "equation", "equation": map[string]any{"expression": "\\sum_{i=1}^{n} x_i"}},
					{"id": "b_table", "type": "table", "has_children": true, "table": map[string]any{"table_width": 2, "has_column_header": true}},
					{"id": "b_cols", "type": "column_list", "has_children": true},
					{"id": "b_db", "type": "child_database", "child_database": map[string]any{"title": "Q4 Deals"}},
					{"id": "b_bm", "type": "bookmark", "bookmark": map[string]any{"url": "https://fdbase.dev/spec", "caption": []map[string]any{{"plain_text": "FDBase Spec"}}}},
					{"id": "b_emb", "type": "embed", "embed": map[string]any{"url": "https://fdbase.dev/embed-view"}},
					{"id": "b_lp", "type": "link_preview", "link_preview": map[string]any{"url": "https://github.com/fdbase/fdbase"}},
					{"id": "b_bad_bm", "type": "bookmark", "bookmark": map[string]any{"url": "http://169.254.169.254/latest/meta-data"}},
					{"id": "b_div", "type": "divider"},
					{"id": "b_img", "type": "image", "image": map[string]any{"name": "arch.png", "caption": []map[string]any{{"plain_text": "Architecture"}}, "file": map[string]any{"url": "https://prod-files-secure.s3.us-west-2.amazonaws.com/ws/arch.png?X-Amz-Signature=sig999&v=3"}}},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/b_toggle/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "b_toggle_p", "type": "paragraph", "paragraph": map[string]any{"rich_text": []map[string]any{{"plain_text": "P95 < 120ms"}}}},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/b_callout/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "b_callout_li", "type": "bulleted_list_item", "bulleted_list_item": map[string]any{"rich_text": []map[string]any{{"plain_text": "Escalate >15% discount"}}}},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/b_table/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "tr_1", "type": "table_row", "table_row": map[string]any{"cells": [][]map[string]any{{{"plain_text": "Feature"}}, {{"plain_text": "Status | Notes"}}}}},
					{"id": "tr_2", "type": "table_row", "table_row": map[string]any{"cells": [][]map[string]any{{{"plain_text": "ZIP Import"}}, {{"plain_text": "Ready"}}}}},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/b_cols/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "col_1", "type": "column", "has_children": true},
					{"id": "col_2", "type": "column", "has_children": true},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/col_1/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "col_1_p", "type": "paragraph", "paragraph": map[string]any{"rich_text": []map[string]any{{"plain_text": "Left column text"}}}},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/col_2/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "col_2_p", "type": "paragraph", "paragraph": map[string]any{"rich_text": []map[string]any{{"plain_text": "Right column text"}}}},
				},
			})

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
		SpaceSlug: "product",
		RootRef:   "ws",
		Secrets:   map[string]string{"integration_token": "ntn_rich"},
	})
	if err != nil {
		t.Fatalf("syncDelta failed: %v", err)
	}
	if len(out.Items) != 1 {
		t.Fatalf("expected 1 page, got %d", len(out.Items))
	}
	md := out.Items[0].ContentMarkdown
	wants := []string{
		"Formula $a^2+b^2=c^2$ and [**bold link**](https://fdbase.dev/docs?p=1) + evil",
		"1. First step\n2. Second step",
		"- [x] Done item\n- [ ] Open item",
		":::toggle{summary=\"Expand SLA Details\" open=\"false\"}\nP95 < 120ms\n:::",
		":::callout{tone=\"warning\" icon=\"warning\"}\nVerify margins before quoting.\n\n- Escalate >15% discount\n:::",
		"> Simplicity is reliability.",
		"```go\nfmt.Println(\"ok\")\n```",
		"$$\n\\sum_{i=1}^{n} x_i\n$$",
		"| Feature | Status \\| Notes |\n| --- | --- |\n| ZIP Import | Ready |",
		":::columns\n::::column\nLeft column text\n::::\n::::column\nRight column text\n::::\n:::",
		":::embed{uri=\"fdb://product/ext:ext-conn-notion/database/b_db\"}\n> [Notion Database: Q4 Deals]\n:::",
		"[FDBase Spec](https://fdbase.dev/spec)",
		"[Embed: https://fdbase.dev/embed-view](https://fdbase.dev/embed-view)",
		"[Link: https://github.com/fdbase/fdbase](https://github.com/fdbase/fdbase)",
		"---",
		"![Architecture](https://prod-files-secure.s3.us-west-2.amazonaws.com/ws/arch.png?v=3)",
	}
	for _, want := range wants {
		if !strings.Contains(md, want) {
			t.Errorf("notion markdown missing fragment:\n--- WANT ---\n%s\n--- GOT ---\n%s", want, md)
		}
	}
	if strings.Contains(md, "javascript:") || strings.Contains(md, "169.254.169.254") || strings.Contains(md, "sig999") || strings.Contains(md, "leak") {
		t.Fatalf("notion markdown leaked unsafe URL or secret: %q", md)
	}
	if len(out.Items[0].Attachments) != 1 || !strings.Contains(out.Items[0].Attachments[0].StreamURL, "X-Amz-Signature=sig999") {
		t.Fatalf("expected 1 image attachment preserving S3 presigned signature, got %+v", out.Items[0].Attachments)
	}
}

func buildTestZip(t *testing.T, entries []struct {
	name    string
	content []byte
	mode    os.FileMode
	method  uint16
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:   e.name,
			Method: e.method,
		}
		if hdr.Method == 0 {
			hdr.Method = zip.Deflate
		}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("create zip entry %q: %v", e.name, err)
		}
		if _, err := w.Write(e.content); err != nil {
			t.Fatalf("write zip entry %q: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestNotionImportZip_EndToEnd_HexStrip_CJKLinks_Collisions_And_CSVTables(t *testing.T) {
	// Nested inner ZIP (simulating Notion Export-xxx.zip -> Part-1.zip)
	innerZip := buildTestZip(t, []struct {
		name    string
		content []byte
		mode    os.FileMode
		method  uint16
	}{
		{
			name: "产品空间 11112222333344445555666677778888/Product Spec a1b2c3d4e5f678901234567890abcdef.md",
			content: []byte("# Product Spec\n\n" +
				"See [中文设计稿](%E4%B8%AD%E6%96%87%E8%AE%BE%E8%AE%A1%E7%A8%BF%20bbbbccccddddeeeeffff000011112222.md#section-1).\n" +
				"Duplicate ref: [Notes B](Meeting%20Notes%2022222222222222222222222222222222.md).\n" +
				"Diagram: ![架构图](Product%20Spec%20a1b2c3d4e5f678901234567890abcdef/%E6%9E%B6%E6%9E%84%E5%9B%BE.png).\n" +
				"Unsafe: [bad](javascript:alert(1)).\n" +
				"Code stays untouched: `[keep](%E4%B8%AD%E6%96%87%E8%AE%BE%E8%AE%A1%E7%A8%BF%20bbbbccccddddeeeeffff000011112222.md)`.\n"),
		},
		{
			name:    "产品空间 11112222333344445555666677778888/中文设计稿 bbbbccccddddeeeeffff000011112222.md",
			content: []byte("# 中文设计稿\n\n返回 [Product Spec](Product%20Spec%20a1b2c3d4e5f678901234567890abcdef.md).\n"),
		},
		{
			name:    "产品空间 11112222333344445555666677778888/Meeting Notes 11111111111111111111111111111111.md",
			content: []byte("# Meeting Notes 1\n"),
		},
		{
			name:    "产品空间 11112222333344445555666677778888/Meeting Notes 22222222222222222222222222222222.md",
			content: []byte("# Meeting Notes 2\n"),
		},
		{
			name:    "产品空间 11112222333344445555666677778888/Product Spec a1b2c3d4e5f678901234567890abcdef/架构图.png",
			content: []byte("\x89PNG\r\n\x1a\nfake-png-bytes"),
		},
		{
			name: "产品空间 11112222333344445555666677778888/Deals ffffeeeebbbbcccc1111222233334444.csv",
			content: append([]byte{0xEF, 0xBB, 0xBF}, []byte(
				"Deal Name,Amount,Close Rate,Done,Close Date,Owner Email,Stage,Tags,Website\n"+
					"Acme Renewal,\"$12,500\",85%,true,2026-12-30,alice@acme.io,Won,\"SaaS, Enterprise\",https://acme.io\n"+
					"Beta Expansion,\"$8,000\",60%,false,2026-12-31,bob@beta.io,Negotiation,\"SaaS, Cloud\",https://beta.io\n"+
					"Gamma Pilot,\"$3,200\",40%,false,2027-01-15,carol@gamma.io,Won,\"Cloud, AI\",https://gamma.io\n"+
					"Delta Upsell,\"$5,000\",75%,true,2027-01-20,dave@delta.io,Negotiation,\"Enterprise, AI\",https://delta.io\n",
			)...),
		},
		{
			name:    "产品空间 11112222333344445555666677778888/Deals ffffeeeebbbbcccc1111222233334444/Acme Renewal 00001111222233334444555566667777.md",
			content: []byte("# Acme Renewal\n\nCustomer renewal notes.\n"),
		},
	})

	outerZip := buildTestZip(t, []struct {
		name    string
		content []byte
		mode    os.FileMode
		method  uint16
	}{
		{name: "Export-2026-Part-1.zip", content: innerZip, method: zip.Store},
		{name: "__MACOSX/._junk", content: []byte("junk")},
	})

	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// Invoke via wire v2 tool.invoke RPC to verify tool registration end-to-end.
	args, _ := json.Marshal(NotionImportZipInput{
		ZipBase64: base64.StdEncoding.EncodeToString(outerZip),
		SpaceSlug: "product",
	})
	inv, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  ToolNotionImportZip,
		Arguments: args,
	})
	rawRes, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodToolInvoke, inv)
	if rpcErr != nil {
		t.Fatalf("tool.invoke notion.import_zip rpcErr: %v", rpcErr)
	}
	var tr extsdk.ToolResult
	_ = json.Unmarshal(rawRes, &tr)
	if tr.IsError {
		t.Fatalf("notion.import_zip returned tool error: %s", tr.Content)
	}
	var out NotionImportZipOutput
	if err := json.Unmarshal(tr.Data, &out); err != nil {
		t.Fatalf("unmarshal NotionImportZipOutput: %v", err)
	}

	if out.Stats.NestedZipsUnpacked != 1 {
		t.Fatalf("expected 1 nested zip unpacked, got %d", out.Stats.NestedZipsUnpacked)
	}
	if out.Stats.DocumentsCount != 5 || out.Stats.AssetsCount != 1 || out.Stats.TablesCount != 1 {
		t.Fatalf("unexpected import stats: %+v", out.Stats)
	}

	docsByClean := make(map[string]NotionImportedDoc, len(out.Documents))
	for _, d := range out.Documents {
		docsByClean[d.CleanPath] = d
	}

	// Verify 32-hex ID stripping and collision disambiguation
	spec, ok := docsByClean["产品空间/Product Spec.md"]
	if !ok {
		t.Fatalf("missing cleaned Product Spec doc; pathMap=%+v", out.PathMap)
	}
	if spec.NotionID != "a1b2c3d4e5f678901234567890abcdef" {
		t.Fatalf("expected notion_id preserved, got %q", spec.NotionID)
	}
	if _, ok := docsByClean["产品空间/Meeting Notes.md"]; !ok {
		t.Fatalf("expected first Meeting Notes.md")
	}
	if _, ok := docsByClean["产品空间/Meeting Notes-2.md"]; !ok {
		t.Fatalf("expected disambiguated Meeting Notes-2.md")
	}

	// Verify CJK URL-encoded link rewrite, disambiguated target rewrite, asset rewrite, unsafe link block, and code span preservation
	for _, want := range []string{
		"[中文设计稿](中文设计稿.md#section-1)",
		"[Notes B](Meeting%20Notes-2.md)",
		"![架构图](Product%20Spec/架构图.png)",
		"[bad](#unsafe-link-blocked)",
		"`[keep](%E4%B8%AD%E6%96%87%E8%AE%BE%E8%AE%A1%E7%A8%BF%20bbbbccccddddeeeeffff000011112222.md)`",
	} {
		if !strings.Contains(spec.ContentMarkdown, want) {
			t.Errorf("Product Spec missing rewritten fragment %q in:\n%s", want, spec.ContentMarkdown)
		}
	}

	// Verify backlinks manifest
	cjkBacklinks := out.Backlinks["产品空间/中文设计稿.md"]
	if len(cjkBacklinks) != 1 || cjkBacklinks[0] != "产品空间/Product Spec.md" {
		t.Fatalf("unexpected backlinks for 中文设计稿.md: %+v", out.Backlinks)
	}
	specBacklinks := out.Backlinks["产品空间/Product Spec.md"]
	if len(specBacklinks) != 1 || specBacklinks[0] != "产品空间/中文设计稿.md" {
		t.Fatalf("unexpected backlinks for Product Spec.md: %+v", out.Backlinks)
	}

	// Verify CSV database table_imports schema inference & companion linked pages
	if len(out.TableImports) != 1 {
		t.Fatalf("expected 1 CSV table import, got %d", len(out.TableImports))
	}
	tbl := out.TableImports[0]
	if tbl.Name != "Deals" || tbl.RowCount != 4 || tbl.CompanionDir != "产品空间/Deals" {
		t.Fatalf("unexpected table import header: %+v", tbl)
	}
	if len(tbl.LinkedPages) != 1 || tbl.LinkedPages[0] != "产品空间/Deals/Acme Renewal.md" {
		t.Fatalf("expected companion linked page for Deals table, got %+v", tbl.LinkedPages)
	}

	colTypes := make(map[string]string, len(tbl.Columns))
	for _, c := range tbl.Columns {
		colTypes[c.Name] = c.InferredType
	}
	expectedTypes := map[string]string{
		"Deal Name":   "text",
		"Amount":      "currency",
		"Close Rate":  "percent",
		"Done":        "boolean",
		"Close Date":  "date",
		"Owner Email": "email",
		"Stage":       "select",
		"Tags":        "multi_select",
		"Website":     "url",
	}
	for col, wantType := range expectedTypes {
		if got := colTypes[col]; got != wantType {
			t.Errorf("CSV column %q inferred type = %q, want %q", col, got, wantType)
		}
	}
}

func TestNotionImportZip_SecurityRejectsZipSlipSymlinkAndZipBomb(t *testing.T) {
	// 1. Zip-Slip relative traversal (..)
	slipZip := buildTestZip(t, []struct {
		name    string
		content []byte
		mode    os.FileMode
		method  uint16
	}{
		{name: "../../etc/passwd", content: []byte("root:x:0:0")},
	})
	if _, err := importNotionZipBytes(slipZip, NotionZipLimits{}); err == nil || !strings.Contains(err.Error(), "zip-slip") {
		t.Fatalf("expected zip-slip rejection, got %v", err)
	}

	// 2. Absolute path
	absZip := buildTestZip(t, []struct {
		name    string
		content []byte
		mode    os.FileMode
		method  uint16
	}{
		{name: "/etc/shadow", content: []byte("nope")},
	})
	if _, err := importNotionZipBytes(absZip, NotionZipLimits{}); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("expected absolute path rejection, got %v", err)
	}

	// 3. Symlink entry
	symZip := buildTestZip(t, []struct {
		name    string
		content []byte
		mode    os.FileMode
		method  uint16
	}{
		{name: "link.md", content: []byte("/etc/passwd"), mode: os.ModeSymlink | 0o777},
	})
	if _, err := importNotionZipBytes(symZip, NotionZipLimits{}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}

	// 4. High compression ratio Zip-Bomb (highly compressible zeros)
	bombData := bytes.Repeat([]byte("A"), 512*1024) // 512 KiB of 'A' compresses to < 600 bytes (> 800x ratio)
	bombZip := buildTestZip(t, []struct {
		name    string
		content []byte
		mode    os.FileMode
		method  uint16
	}{
		{name: "bomb.md", content: bombData, method: zip.Deflate},
	})
	if _, err := importNotionZipBytes(bombZip, NotionZipLimits{}); err == nil || !strings.Contains(err.Error(), "compression ratio") {
		t.Fatalf("expected compression ratio zip-bomb rejection, got %v", err)
	}

	// 5. Total uncompressed byte cap exceeded
	capZip := buildTestZip(t, []struct {
		name    string
		content []byte
		mode    os.FileMode
		method  uint16
	}{
		{name: "a.md", content: bytes.Repeat([]byte("x"), 2048), method: zip.Store},
		{name: "b.md", content: bytes.Repeat([]byte("y"), 2048), method: zip.Store},
	})
	if _, err := importNotionZipBytes(capZip, NotionZipLimits{MaxTotalUncompressedBytes: 3000}); err == nil {
		t.Fatalf("expected total uncompressed byte cap rejection")
	}
}
