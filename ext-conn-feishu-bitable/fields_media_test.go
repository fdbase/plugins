package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func allFeishuFieldFixtures() []map[string]any {
	tr := true
	return []map[string]any{
		{"field_id": "fld_text", "field_name": "Title", "type": 1, "ui_type": "Text", "is_primary": true},
		{"field_id": "fld_num", "field_name": "Qty", "type": 2, "ui_type": "Number", "property": map[string]any{"formatter": "0.00"}},
		{"field_id": "fld_curr", "field_name": "Amount", "type": 2, "ui_type": "Currency", "property": map[string]any{"currency_code": "USD", "formatter": "0.00"}},
		{"field_id": "fld_pct", "field_name": "Margin", "type": 2, "ui_type": "Progress", "property": map[string]any{"formatter": "0.0%"}},
		{"field_id": "fld_rate", "field_name": "Score", "type": 2, "ui_type": "Rating", "property": map[string]any{"rating": map[string]any{"symbol": "star"}}},
		{"field_id": "fld_sel", "field_name": "Stage", "type": 3, "property": map[string]any{"options": []map[string]any{
			{"id": "opt1", "name": "Draft", "color": 0},
			{"id": "opt2", "name": "Won", "color": 3},
		}}},
		{"field_id": "fld_msel", "field_name": "Tags", "type": 4, "property": map[string]any{"options": []map[string]any{
			{"id": "t1", "name": "VIP", "color": 7},
			{"id": "t2", "name": "Urgent", "color": 8},
		}}},
		{"field_id": "fld_date", "field_name": "ShipDate", "type": 5, "property": map[string]any{"date_formatter": "yyyy/MM/dd"}},
		{"field_id": "fld_dt", "field_name": "MeetingAt", "type": 5, "property": map[string]any{"date_formatter": "yyyy/MM/dd HH:mm"}},
		{"field_id": "fld_chk", "field_name": "Approved", "type": 7},
		{"field_id": "fld_user", "field_name": "Owner", "type": 11, "property": map[string]any{"multiple": tr}},
		{"field_id": "fld_phone", "field_name": "Phone", "type": 13},
		{"field_id": "fld_url", "field_name": "Website", "type": 15},
		{"field_id": "fld_att", "field_name": "Contract", "type": 17},
		{"field_id": "fld_slink", "field_name": "Customer", "type": 18, "property": map[string]any{"table_id": "tbl_cust", "table_name": "Customers", "multiple": false}},
		{"field_id": "fld_lookup", "field_name": "CustTier", "type": 19},
		{"field_id": "fld_formula", "field_name": "TotalCalc", "type": 20, "property": map[string]any{"formula_expression": "[Qty]*[Amount]"}},
		{"field_id": "fld_dlink", "field_name": "Shipments", "type": 21, "property": map[string]any{"table_id": "tbl_ship", "table_name": "Shipments", "back_field_id": "fld_order_ref", "multiple": true}},
		{"field_id": "fld_loc", "field_name": "Port", "type": 22},
		{"field_id": "fld_chat", "field_name": "DealRoom", "type": 23},
		{"field_id": "fld_ctime", "field_name": "CreatedAt", "type": 1001},
		{"field_id": "fld_mtime", "field_name": "UpdatedAt", "type": 1002},
		{"field_id": "fld_cby", "field_name": "CreatedBy", "type": 1003},
		{"field_id": "fld_mby", "field_name": "UpdatedBy", "type": 1004},
		{"field_id": "fld_auto", "field_name": "SeqNo", "type": 1005},
	}
}

func TestFeishuBitable_URLParsing_And_WikiDiscoverSchema(t *testing.T) {
	// 1. URL parsing test cases.
	refBase, err := ParseFeishuBitableURL("https://acme.feishu.cn/base/bascnAbc123?table=tblOrder1&view=vewGrid", false)
	if err != nil || refBase.Kind != "base" || refBase.AppToken != "bascnAbc123" || refBase.TableID != "tblOrder1" || refBase.ViewID != "vewGrid" {
		t.Fatalf("unexpected base URL parse: %+v err=%v", refBase, err)
	}
	refWiki, err := ParseFeishuBitableURL("https://acme.larksuite.com/wiki/wikcnNode99?table=tblOrder1", false)
	if err != nil || refWiki.Kind != "wiki" || refWiki.NodeToken != "wikcnNode99" || refWiki.TableID != "tblOrder1" {
		t.Fatalf("unexpected wiki URL parse: %+v err=%v", refWiki, err)
	}
	for _, bad := range []string{
		"http://acme.feishu.cn/base/bascn1",
		"https://evil.example.com/base/bascn1",
		"https://user:pass@acme.feishu.cn/base/bascn1",
		"https://acme.feishu.cn/docx/doxcn1",
		"javascript:alert(1)",
	} {
		if _, err := ParseFeishuBitableURL(bad, false); err == nil {
			t.Errorf("expected ParseFeishuBitableURL(%q) to fail", bad)
		}
	}

	// 2. Full Wiki node resolution -> discover_schema via wire RPC AND tool.invoke.
	var wikiResolved atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-schema", "expire": 7200})
		case r.URL.Path == "/open-apis/wiki/v2/spaces/get_node":
			if r.URL.Query().Get("token") != "wikcnNode99" {
				http.Error(w, "wrong node token", http.StatusBadRequest)
				return
			}
			wikiResolved.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"node": map[string]any{
						"node_token": "wikcnNode99",
						"obj_token":  "bascnResolved88",
						"obj_type":   "bitable",
						"title":      "Trade Orders Base",
					},
				},
			})
		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnResolved88/tables":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"table_id": "tblOrder1", "name": "Orders", "revision": 42},
					},
				},
			})
		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnResolved88/tables/tblOrder1/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": allFeishuFieldFixtures(),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true, MetaQPS: 1000})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	rpcParams, _ := json.Marshal(ConnectorDiscoverSchemaParams{
		Request: DiscoverSchemaRequest{
			ConnectorID: "conn_feishu_1",
			SpaceSlug:   "trade",
			SourceURL:   "https://acme.feishu.cn/wiki/wikcnNode99?table=tblOrder1",
			Config:      map[string]any{"app_id": "cli_1"},
			Secrets:     map[string]string{"app_secret": "sec_1"},
		},
	})
	rawRes, rpcErr := conn.Dispatch(context.Background(), MethodConnectorDiscoverSchema, rpcParams)
	if rpcErr != nil {
		t.Fatalf("discover_schema RPC failed: %v", rpcErr)
	}
	var out DiscoverSchemaResponse
	if err := json.Unmarshal(rawRes, &out); err != nil {
		t.Fatalf("unmarshal DiscoverSchemaResponse: %v", err)
	}
	if wikiResolved.Load() != 1 {
		t.Fatalf("expected wiki get_node called once, got %d", wikiResolved.Load())
	}
	if out.SourceSystem != "feishu_bitable" || out.SourceAppID != "bascnResolved88" || len(out.Tables) != 1 {
		t.Fatalf("unexpected discover_schema response: %+v", out)
	}

	tbl := out.Tables[0]
	if tbl.Name != "Orders" || tbl.PrimaryKeyField != "fld_text" || tbl.CursorField != "fld_mtime" {
		t.Fatalf("unexpected table metadata: name=%q pk=%q cursor=%q", tbl.Name, tbl.PrimaryKeyField, tbl.CursorField)
	}
	if len(tbl.Fields) != 25 {
		t.Fatalf("expected 25 fields, got %d", len(tbl.Fields))
	}

	byKey := make(map[string]FieldSchemaDescriptor, len(tbl.Fields))
	for _, f := range tbl.Fields {
		byKey[f.Key] = f
	}
	wantTypes := map[string]string{
		"fld_text":    "text",
		"fld_num":     "number",
		"fld_curr":    "currency",
		"fld_pct":     "percent",
		"fld_rate":    "rating",
		"fld_sel":     "select",
		"fld_msel":    "multi_select",
		"fld_date":    "date",
		"fld_dt":      "datetime",
		"fld_chk":     "checkbox",
		"fld_user":    "user",
		"fld_phone":   "phone",
		"fld_url":     "url",
		"fld_att":     "attachment",
		"fld_slink":   "link",
		"fld_lookup":  "lookup",
		"fld_formula": "formula",
		"fld_dlink":   "link",
		"fld_loc":     "text",
		"fld_chat":    "json",
		"fld_ctime":   "created_time",
		"fld_mtime":   "updated_time",
		"fld_cby":     "created_by",
		"fld_mby":     "updated_by",
		"fld_auto":    "auto_number",
	}
	for k, wt := range wantTypes {
		if byKey[k].Type != wt {
			t.Errorf("field %s: type=%q want %q", k, byKey[k].Type, wt)
		}
	}
	if byKey["fld_curr"].CurrencyCode != "USD" || byKey["fld_curr"].Precision != 2 {
		t.Errorf("currency metadata mismatch: %+v", byKey["fld_curr"])
	}
	if len(byKey["fld_sel"].Options) != 2 || byKey["fld_sel"].Options[0].Color == "" {
		t.Errorf("select options/colors missing: %+v", byKey["fld_sel"].Options)
	}
	if byKey["fld_slink"].Relation == nil || byKey["fld_slink"].Relation.Bidirectional || byKey["fld_slink"].Relation.TargetTableID != "tbl_cust" {
		t.Errorf("single link relation mismatch: %+v", byKey["fld_slink"].Relation)
	}
	if byKey["fld_dlink"].Relation == nil || !byKey["fld_dlink"].Relation.Bidirectional || byKey["fld_dlink"].Relation.TargetFieldKey != "fld_order_ref" {
		t.Errorf("duplex link relation mismatch: %+v", byKey["fld_dlink"].Relation)
	}
	// Verify all read-only types (19, 20, 1001..1005) have ReadOnly=true.
	for _, roKey := range []string{"fld_lookup", "fld_formula", "fld_ctime", "fld_mtime", "fld_cby", "fld_mby", "fld_auto"} {
		if !byKey[roKey].ReadOnly {
			t.Errorf("expected field %s to have ReadOnly=true", roKey)
		}
	}

	// Verify tool.invoke path for connector.discover_schema also succeeds.
	toolArgs, _ := json.Marshal(DiscoverSchemaRequest{
		ConnectorID: "conn_feishu_1",
		SpaceSlug:   "trade",
		SourceURL:   "https://acme.feishu.cn/base/bascnResolved88?table=tblOrder1",
		Config:      map[string]any{"app_id": "cli_1"},
		Secrets:     map[string]string{"app_secret": "sec_1"},
	})
	invRaw, _ := json.Marshal(extsdk.ToolInvocation{ToolName: MethodConnectorDiscoverSchema, Arguments: toolArgs})
	resToolRaw, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodToolInvoke, invRaw)
	if rpcErr != nil {
		t.Fatalf("tool.invoke discover_schema failed: %v", rpcErr)
	}
	var tr extsdk.ToolResult
	_ = json.Unmarshal(resToolRaw, &tr)
	if tr.IsError || len(tr.Data) == 0 {
		t.Fatalf("expected non-error tool result, got %+v", tr)
	}
}

func TestFeishuBitable_AllFieldCodecs_Bidirectional_And_ReadOnlyStripping(t *testing.T) {
	// Build schemaByName from all 25 fixture fields.
	schemaByName := make(map[string]FieldSchemaDescriptor)
	for i, raw := range allFeishuFieldFixtures() {
		b, _ := json.Marshal(raw)
		var f feishuBitableField
		_ = json.Unmarshal(b, &f)
		fd := mapFeishuField(f, i)
		schemaByName[fd.Name] = fd
	}

	rawRecord := map[string]any{
		"Title": []any{
			map[string]any{"type": "text", "text": "PO-2026 "},
			map[string]any{"type": "mention", "name": "Acme"},
		},
		"Qty":       float64(10),
		"Amount":    float64(2500.5),
		"Margin":    0.35,
		"Score":     float64(5),
		"Stage":     "Won",
		"Tags":      []any{"VIP", "Urgent"},
		"ShipDate":  int64(1766635200000), // 2025-12-25T04:00:00Z
		"MeetingAt": int64(1766638800500), // 2025-12-25T05:00:00.500Z
		"Approved":  true,
		"Owner": []any{
			map[string]any{"id": "on_union_alice", "name": "Alice", "email": "alice@example.com"},
		},
		"Phone":   "+86-13800138000",
		"Website": map[string]any{"text": "Acme Portal", "link": "https://acme.example.com/po"},
		"Contract": []any{
			map[string]any{
				"file_token": "boxcnContract1",
				"name":       "../signed.pdf",
				"type":       "application/pdf",
				"size":       float64(2048),
				"tmp_url":    "https://internal-api-drive-stream.feishu.cn/expired-2h-token",
				"extra":      `{"bitablePerm":{"tableId":"tblOrder1"}}`,
			},
		},
		"Customer": []any{
			map[string]any{"record_ids": []any{"recCust1"}, "text_arr": []any{"Acme"}},
		},
		"CustTier":  map[string]any{"value": []any{"Enterprise"}},
		"TotalCalc": map[string]any{"value": []any{float64(25005)}},
		"Shipments": []any{"recShip1", "recShip2"},
		"Port":      map[string]any{"location": "121.4737,31.2304", "full_address": "Shanghai"},
		"DealRoom":  []any{map[string]any{"id": "oc_chat_1", "name": "Deal #1"}},
		"CreatedAt": int64(1766600000000),
		"UpdatedAt": int64(1766640000000),
		"CreatedBy": []any{map[string]any{"id": "on_union_bob", "name": "Bob"}},
		"UpdatedBy": []any{map[string]any{"id": "on_union_alice", "name": "Alice"}},
		"SeqNo":     "ORD-00042",
	}

	norm, atts := NormalizeRecordFields(rawRecord, schemaByName, NormalizeFieldOptions{
		UserIdentityMap: map[string]string{"on_union_alice": "usr_fdb_alice"},
		LinkRecordMap:   map[string]string{"recCust1": "fdb_cust_1", "recShip1": "fdb_ship_1"},
	})

	if norm["Title"] != "PO-2026 Acme" {
		t.Fatalf("Title flattened = %v", norm["Title"])
	}
	if norm["ShipDate"] != "2025-12-25T04:00:00Z" {
		t.Fatalf("ShipDate = %v", norm["ShipDate"])
	}
	if norm["MeetingAt"] != "2025-12-25T05:00:00.500Z" {
		t.Fatalf("MeetingAt = %v", norm["MeetingAt"])
	}
	if norm["Approved"] != true || norm["Port"] != "121.4737,31.2304" {
		t.Fatalf("Approved/Port mismatch: %v / %v", norm["Approved"], norm["Port"])
	}
	owners, _ := norm["Owner"].([]map[string]any)
	if len(owners) != 1 || owners[0]["union_id"] != "on_union_alice" || owners[0]["user_id"] != "usr_fdb_alice" {
		t.Fatalf("Owner mapping mismatch: %+v", norm["Owner"])
	}
	// Ensure tmp_url is NEVER persisted in normalized output.
	normJSON, _ := json.Marshal(norm)
	if strings.Contains(string(normJSON), "tmp_url") || strings.Contains(string(normJSON), "expired-2h-token") {
		t.Fatalf("normalized record leaked expiring tmp_url: %s", string(normJSON))
	}
	if len(atts) != 1 || atts[0].FileToken != "boxcnContract1" || strings.Contains(atts[0].Name, "..") || !strings.Contains(atts[0].Extra, "bitablePerm") {
		t.Fatalf("attachment extraction mismatch: %+v", atts)
	}

	// Reverse serialization for writeback: MUST strip all 7 read-only fields (19, 20, 1001..1005).
	wbPayload, stripped, err := SerializeFieldsForWriteback(norm, schemaByName, WritebackFieldOptions{
		ReverseUserIdentityMap: map[string]string{"usr_fdb_alice": "on_union_alice"},
		ReverseLinkRecordMap:   map[string]string{"fdb_cust_1": "recCust1", "fdb_ship_1": "recShip1"},
		UploadedAttachments:    map[string][]string{"Contract": {"boxcnNewUpload99"}},
	})
	if err != nil {
		t.Fatalf("SerializeFieldsForWriteback: %v", err)
	}
	wantStripped := []string{"CreatedAt", "CreatedBy", "CustTier", "SeqNo", "TotalCalc", "UpdatedAt", "UpdatedBy"}
	if len(stripped) != len(wantStripped) {
		t.Fatalf("stripped = %v, want %v", stripped, wantStripped)
	}
	for _, ro := range wantStripped {
		if _, exists := wbPayload[ro]; exists {
			t.Fatalf("read-only field %q leaked into writeback payload!", ro)
		}
	}
	if wbPayload["ShipDate"] != int64(1766635200000) {
		t.Fatalf("ShipDate reverse ms = %#v, want 1766635200000", wbPayload["ShipDate"])
	}
	wbOwners, _ := wbPayload["Owner"].([]map[string]string)
	if len(wbOwners) != 1 || wbOwners[0]["id"] != "on_union_alice" {
		t.Fatalf("Owner reverse = %#v", wbPayload["Owner"])
	}
	wbCust, _ := wbPayload["Customer"].([]string)
	if len(wbCust) != 1 || wbCust[0] != "recCust1" {
		t.Fatalf("Customer link reverse = %#v", wbPayload["Customer"])
	}
	wbAtts, _ := wbPayload["Contract"].([]map[string]string)
	if len(wbAtts) != 1 || wbAtts[0]["file_token"] != "boxcnNewUpload99" {
		t.Fatalf("Contract attachment reverse = %#v", wbPayload["Contract"])
	}

	// Verify Type 18/21 Feishu OpenAPI `link_record_ids` format (map + object array + legacy record_ids).
	linkTests := []struct {
		name string
		raw  any
		want []string
	}{
		{
			name: "map link_record_ids",
			raw:  map[string]any{"link_record_ids": []any{"recCust1", "recCust2"}},
			want: []string{"recCust1", "recCust2"},
		},
		{
			name: "array of objects with link_record_ids",
			raw: []any{
				map[string]any{"link_record_ids": []any{"recCust1"}, "text": "Acme"},
				map[string]any{"link_record_ids": []any{"recCust2"}, "text": "Beta"},
			},
			want: []string{"recCust1", "recCust2"},
		},
		{
			name: "legacy record_ids",
			raw:  []any{map[string]any{"record_ids": []any{"recCust1"}}},
			want: []string{"recCust1"},
		},
	}
	for _, tc := range linkTests {
		got := extractLinkRecordIDs(tc.raw)
		if len(got) != len(tc.want) {
			t.Fatalf("%s: extractLinkRecordIDs = %v, want %v", tc.name, got, tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("%s: extractLinkRecordIDs[%d] = %q, want %q", tc.name, i, got[i], tc.want[i])
			}
		}
	}

	// Verify NormalizeRecordFields parses Feishu Type 18/21 {"link_record_ids": [...]} via LinkRecordMap.
	normLinkRec, _ := NormalizeRecordFields(map[string]any{
		"Customer":  map[string]any{"link_record_ids": []any{"recCust1"}},
		"Shipments": []any{map[string]any{"link_record_ids": []any{"recShip1", "recShip2"}}},
	}, schemaByName, NormalizeFieldOptions{
		LinkRecordMap: map[string]string{"recCust1": "fdb_cust_1", "recShip1": "fdb_ship_1"},
	})
	gotCust, _ := normLinkRec["Customer"].([]string)
	if len(gotCust) != 1 || gotCust[0] != "fdb_cust_1" {
		t.Fatalf("Type 18 link_record_ids normalization failed: %#v", normLinkRec["Customer"])
	}
	gotShip, _ := normLinkRec["Shipments"].([]string)
	if len(gotShip) != 2 || gotShip[0] != "fdb_ship_1" || gotShip[1] != "recShip2" {
		t.Fatalf("Type 21 link_record_ids normalization failed: %#v", normLinkRec["Shipments"])
	}
}

func TestFeishuBitable_MediaDownload_ConcurrencyCap_Extra_Quota_And_UploadAll(t *testing.T) {
	var (
		inFlight       atomic.Int32
		maxInFlight    atomic.Int32
		downloadCalls  atomic.Int32
		seenExtraParam atomic.Int32
		uploadChecked  atomic.Bool
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/open-apis/drive/v1/medias/") && strings.HasSuffix(r.URL.Path, "/download"):
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			downloadCalls.Add(1)

			if r.URL.Query().Get("extra") == `{"bitablePerm":{"tableId":"tbl1"}}` {
				seenExtraParam.Add(1)
			}
			time.Sleep(25 * time.Millisecond)

			if strings.Contains(r.URL.Path, "tok_stream_over") {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(make([]byte, 4096)) // exceeds 2048 quota
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("ETag", `"etag-v1"`)
			_, _ = w.Write([]byte("PDF-CONTENT-OK"))

		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/drive/v1/medias/upload_all":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			fname := r.FormValue("file_name")
			if r.FormValue("parent_type") != "bitable_file" || r.FormValue("parent_node") != "bascnApp1" ||
				strings.Contains(fname, "..") || strings.Contains(fname, "/") || !strings.HasSuffix(fname, "invoice.pdf") {
				http.Error(w, "invalid upload_all form fields: "+fname, http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "missing file part", http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(f)
			_ = f.Close()
			if string(data) != "SIGNED-PDF-BYTES" {
				http.Error(w, "unexpected file body", http.StatusBadRequest)
				return
			}
			uploadChecked.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"file_token": "boxcnUploaded777"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		MediaQPS:        1000,
		MediaSink: func(_ context.Context, meta MediaSinkMeta, body io.Reader) (string, error) {
			if _, err := io.Copy(io.Discard, body); err != nil {
				return "", err
			}
			return "fdb://" + meta.SpaceSlug + "/vfs/file/" + meta.FileToken, nil
		},
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	items := make([]FeishuAttachmentItem, 0, 12)
	for i := 0; i < 10; i++ {
		items = append(items, FeishuAttachmentItem{
			FieldName: "Contract",
			FileToken: "tok_ok_" + string(rune('a'+i)),
			Name:      "doc.pdf",
			MimeType:  "application/pdf",
			SizeBytes: 14,
			Extra:     `{"bitablePerm":{"tableId":"tbl1"}}`,
		})
	}
	// Pre-flight oversized item + streaming oversized item.
	items = append(items,
		FeishuAttachmentItem{FieldName: "Contract", FileToken: "tok_preflight_over", Name: "huge.zip", SizeBytes: 9999},
		FeishuAttachmentItem{FieldName: "Contract", FileToken: "tok_stream_over", Name: "sneaky.bin", SizeBytes: 0},
	)

	results, warnings, err := conn.DownloadMediaBatch(context.Background(), "trade", mockAPI.URL, "t-media", items, 2048)
	if err != nil {
		t.Fatalf("DownloadMediaBatch: %v", err)
	}
	if maxInFlight.Load() > maxConcurrentMediaDownloads {
		t.Fatalf("concurrency exceeded cap: maxInFlight=%d > %d", maxInFlight.Load(), maxConcurrentMediaDownloads)
	}
	if seenExtraParam.Load() != 10 {
		t.Fatalf("expected extra param forwarded on 10 downloads, got %d", seenExtraParam.Load())
	}
	if len(warnings) != 2 {
		t.Fatalf("expected 2 quota_exceeded warnings, got %+v", warnings)
	}
	for _, w := range warnings {
		if w.Reason != "quota_exceeded" {
			t.Errorf("unexpected warning reason: %+v", w)
		}
	}
	if results[0].VFSURI != "fdb://trade/vfs/file/tok_ok_a" || results[0].SHA256 == "" {
		t.Fatalf("unexpected media result[0]: %+v", results[0])
	}

	// Second call on tok_ok_a must hit dedupe cache without additional HTTP request.
	callsBefore := downloadCalls.Load()
	res2, _, err := conn.DownloadMediaBatch(context.Background(), "trade", mockAPI.URL, "t-media", items[:1], 2048)
	if err != nil || !res2[0].DedupeHit || downloadCalls.Load() != callsBefore {
		t.Fatalf("expected dedupe cache hit, got res=%+v calls=%d->%d err=%v", res2, callsBefore, downloadCalls.Load(), err)
	}

	// Stage-1 upload_all verification.
	fileTok, err := conn.UploadMedia(context.Background(), mockAPI.URL, "t-media", "bascnApp1", "../invoice.pdf", "application/pdf", []byte("SIGNED-PDF-BYTES"), 2048)
	if err != nil || fileTok != "boxcnUploaded777" || !uploadChecked.Load() {
		t.Fatalf("UploadMedia failed: tok=%q checked=%v err=%v", fileTok, uploadChecked.Load(), err)
	}
}

func TestFeishuBitable_HostVFSMediaSink_CrossSpaceIsolation_And_UnconfiguredGuard(t *testing.T) {
	var (
		vfsUploads atomic.Int32
		lastToken  atomic.Value
		lastSpace  atomic.Value
		lastBody   atomic.Value
	)
	mockVFS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "expected PUT", http.StatusMethodNotAllowed)
			return
		}
		data, _ := io.ReadAll(r.Body)
		vfsUploads.Add(1)
		lastToken.Store(r.Header.Get("X-FDBase-Plugin-Token"))
		lastSpace.Store(r.Header.Get("X-FDBase-Space-Slug"))
		lastBody.Store(string(data))
		sp := r.Header.Get("X-FDBase-Space-Slug")
		ftok := r.Header.Get("X-FDBase-File-Token")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rel_path": "attachments/" + ftok + ".pdf",
			"sha256":   "abcd1234",
			"vfs_uri":  "fdb://" + sp + "/vfs/file/persisted_" + sp + "_" + ftok,
		})
	}))
	defer mockVFS.Close()

	mockFeishu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("REAL-ATTACHMENT-BYTES"))
	}))
	defer mockFeishu.Close()

	// 1. Real HostVFSMediaSink wired via VFSEndpoint streams bytes and isolates dedup by spaceSlug.
	conn, err := NewConnector(Config{
		BaseURL:         mockFeishu.URL,
		VFSEndpoint:     mockVFS.URL + "/api/v1/ext/vfs-stream/tkt_write_1",
		Token:           "plug_tok_123",
		AllowCustomBase: true,
		MediaQPS:        1000,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	item := []FeishuAttachmentItem{
		{FieldName: "Contract", FileToken: "tok_shared", Name: "contract.pdf", MimeType: "application/pdf", SizeBytes: 21},
	}
	resA, warnsA, err := conn.DownloadMediaBatch(context.Background(), "space-alpha", mockFeishu.URL, "t-1", item, 4096)
	if err != nil || len(warnsA) != 0 || len(resA) != 1 {
		t.Fatalf("space-alpha download failed: res=%+v warns=%+v err=%v", resA, warnsA, err)
	}
	if resA[0].VFSURI != "fdb://space-alpha/vfs/file/persisted_space-alpha_tok_shared" {
		t.Fatalf("unexpected space-alpha VFSURI: %q", resA[0].VFSURI)
	}
	if lastToken.Load() != "plug_tok_123" || lastBody.Load() != "REAL-ATTACHMENT-BYTES" {
		t.Fatalf("host VFS did not receive expected token/bytes: tok=%v body=%v", lastToken.Load(), lastBody.Load())
	}

	// Same file_token in a DIFFERENT space MUST NOT reuse space-alpha's VFS URI!
	resB, warnsB, err := conn.DownloadMediaBatch(context.Background(), "space-beta", mockFeishu.URL, "t-1", item, 4096)
	if err != nil || len(warnsB) != 0 || len(resB) != 1 {
		t.Fatalf("space-beta download failed: res=%+v warns=%+v err=%v", resB, warnsB, err)
	}
	if resB[0].DedupeHit {
		t.Fatalf("cross-space dedupe hit MUST NOT occur across space-alpha and space-beta")
	}
	if resB[0].VFSURI != "fdb://space-beta/vfs/file/persisted_space-beta_tok_shared" {
		t.Fatalf("cross-space URI bleed detected: got %q", resB[0].VFSURI)
	}
	if vfsUploads.Load() != 2 {
		t.Fatalf("expected 2 separate VFS uploads for 2 spaces, got %d", vfsUploads.Load())
	}

	// 2. Unconfigured HostVFSMediaSink returns explicit ErrMediaSinkUnconfigured without fabricating URI.
	unconfSink := NewHostVFSMediaSink(HostVFSSinkConfig{})
	if uri, sErr := unconfSink(context.Background(), MediaSinkMeta{SpaceSlug: "trade", FileToken: "tok_1"}, strings.NewReader("abc")); sErr == nil || uri != "" {
		t.Fatalf("expected unconfigured host VFS sink error and empty URI, got uri=%q err=%v", uri, sErr)
	}

	// 3. Nil MediaSink degrades with media_sink_unconfigured warning and NEVER fabricates fdb:// URI.
	nilSinkConn, err := NewConnector(Config{BaseURL: mockFeishu.URL, AllowCustomBase: true, MediaQPS: 1000})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer nilSinkConn.Close()
	resNil, warnsNil, err := nilSinkConn.DownloadMediaBatch(context.Background(), "trade", mockFeishu.URL, "t-1", item, 4096)
	if err != nil {
		t.Fatalf("unexpected error on degraded nil sink: %v", err)
	}
	if !resNil[0].Skipped || resNil[0].VFSURI != "" {
		t.Fatalf("nil MediaSink must degrade with Skipped=true and empty VFSURI, got %+v", resNil[0])
	}
	if len(warnsNil) != 1 || warnsNil[0].Reason != "media_sink_unconfigured" {
		t.Fatalf("expected media_sink_unconfigured warning, got %+v", warnsNil)
	}
}
