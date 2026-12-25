package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func TestFeishuBitable_SyncBatch_Watermark_Pagination_Lineage_And_BatchGet100(t *testing.T) {
	var (
		mu             sync.Mutex
		searchRequests []map[string]any
		searchPageSz   []string
		batchGetSizes  []int
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-sync", "expire": 7200})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnSync1/tables/tblOrders/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1, "is_primary": true},
						{"field_id": "fld_amt", "field_name": "Amount", "type": 2, "ui_type": "Currency", "property": map[string]any{"currency_code": "USD"}},
						{"field_id": "fld_att", "field_name": "Contract", "type": 17},
						{"field_id": "fld_mtime", "field_name": "UpdatedAt", "type": 1002},
					},
				},
			})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnSync1/tables/tblOrders/records/search":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			searchRequests = append(searchRequests, body)
			searchPageSz = append(searchPageSz, r.URL.Query().Get("page_size"))
			mu.Unlock()

			pt := r.URL.Query().Get("page_token")
			if pt == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"has_more":   true,
						"page_token": "pt_page_2",
						"items": []map[string]any{
							{
								"record_id":          "rec_1",
								"last_modified_time": int64(1766640100000),
								"fields": map[string]any{
									"Title":     []any{map[string]any{"type": "text", "text": "Order #1"}},
									"Amount":    float64(1200),
									"UpdatedAt": int64(1766640100000),
									"Contract": []any{
										map[string]any{
											"file_token": "tok_small",
											"name":       "po1.pdf",
											"type":       "application/pdf",
											"size":       float64(10),
											"tmp_url":    "https://expired.feishu.cn/tmp",
										},
										map[string]any{
											"file_token": "tok_huge",
											"name":       "huge.pdf",
											"type":       "application/pdf",
											"size":       float64(9999999),
										},
									},
								},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"has_more": false,
					"items": []map[string]any{
						{
							"record_id":          "rec_2",
							"last_modified_time": int64(1766640200000),
							"fields": map[string]any{
								"Title":     "Order #2",
								"Amount":    float64(3400),
								"UpdatedAt": int64(1766640200000),
							},
						},
					},
				},
			})

		case r.URL.Path == "/open-apis/drive/v1/medias/tok_small/download":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("0123456789"))

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnSync1/tables/tblOrders/records/batch_get":
			var body struct {
				RecordIDs []string `json:"record_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			batchGetSizes = append(batchGetSizes, len(body.RecordIDs))
			mu.Unlock()
			recs := make([]map[string]any, 0, len(body.RecordIDs))
			for _, id := range body.RecordIDs {
				recs = append(recs, map[string]any{"record_id": id, "fields": map[string]any{"Title": "Title-" + id}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"records": recs},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	mockVFS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		sp := r.Header.Get("X-FDBase-Space-Slug")
		ftok := r.Header.Get("X-FDBase-File-Token")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"vfs_uri": "fdb://" + sp + "/vfs/file/uploaded_" + ftok,
		})
	}))
	defer mockVFS.Close()

	conn, err := NewConnector(Config{
		BaseURL:           mockAPI.URL,
		VFSEndpoint:       mockVFS.URL + "/api/v1/ext/vfs-stream/tkt_sync",
		Token:             "plug_tok_sync",
		AllowCustomBase:   true,
		DataQPS:           1000,
		MetaQPS:           1000,
		MediaQPS:          1000,
		MaxMediaSizeBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// Page 1 via wire RPC connector.sync_batch (requesting BatchSize=999 must clamp to 500;
	// app_secret passed ONLY in Vault req.Secrets, never in Config).
	p1Params, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn_1",
			SpaceSlug:   "trade",
			SourceTable: "tblOrders",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			BatchSize:   999,
			Cursor: &extsdk.SyncCursor{
				Column: "UpdatedAt",
				Value:  "1766640000000",
			},
			Config: map[string]any{
				"app_id":    "cli_1",
				"app_token": "bascnSync1",
				"table_id":  "tblOrders",
			},
			Secrets: map[string]string{
				"app_secret": "sec_1_vault",
			},
		},
	})
	raw1, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, p1Params)
	if rpcErr != nil {
		t.Fatalf("sync_batch page 1 failed: %v", rpcErr)
	}
	var out1 extsdk.SyncBatchResponse
	_ = json.Unmarshal(raw1, &out1)
	decodedP1 := decodeOpaquePageCursor("")
	if out1.NextCursor != nil {
		decodedP1 = decodeOpaquePageCursor(out1.NextCursor.OpaqueToken)
	}
	if !out1.HasMore || out1.NextCursor == nil || decodedP1.PageToken != "pt_page_2" {
		t.Fatalf("expected page 1 cursor wrapping pt_page_2, got %+v decoded=%+v", out1, decodedP1)
	}
	if len(out1.Records) != 1 {
		t.Fatalf("expected 1 record on page 1, got %d", len(out1.Records))
	}
	if err := out1.Records[0].Validate(); err != nil {
		t.Fatalf("ProjectedRecord.Validate failed: %v", err)
	}
	lin := out1.Records[0].Lineage
	if lin.SourceSystem != "feishu_bitable" || lin.SourceTable != "tblOrders" || lin.SourcePK != "rec_1" || lin.SourceChecksum == "" {
		t.Fatalf("incomplete lineage: %+v", lin)
	}
	rec1JSON, _ := json.Marshal(out1.Records[0].Data)
	if strings.Contains(string(rec1JSON), "tmp_url") {
		t.Fatalf("tmp_url leaked into projected record: %s", string(rec1JSON))
	}
	if !strings.Contains(string(rec1JSON), "fdb://trade/vfs/file/uploaded_tok_small") {
		t.Fatalf("expected real uploaded VFS URI for tok_small, got %s", string(rec1JSON))
	}
	if _, hasWarn := out1.Records[0].Data["_media_warnings"]; !hasWarn {
		t.Fatalf("expected _media_warnings for oversized attachment, got %+v", out1.Records[0].Data)
	}
	if searchPageSz[0] != "500" {
		t.Fatalf("expected records/search page_size clamped to 500, got %q", searchPageSz[0])
	}
	if searchRequests[0]["filter"] == nil || searchRequests[0]["sort"] == nil {
		t.Fatalf("expected watermark filter and deterministic sort in records/search request body, got %+v", searchRequests[0])
	}

	// Page 2 resumes from NextCursor: filter MUST remain identical (snapshot pinned with 5s lookback)
	// and final watermark advances to 1766640200000 with empty OpaqueToken.
	p2Params, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn_1",
			SpaceSlug:   "trade",
			SourceTable: "tblOrders",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      out1.NextCursor,
			Config: map[string]any{
				"app_id":    "cli_1",
				"app_token": "bascnSync1",
				"table_id":  "tblOrders",
			},
			Secrets: map[string]string{
				"app_secret": "sec_1_vault",
			},
		},
	})
	raw2, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, p2Params)
	if rpcErr != nil {
		t.Fatalf("sync_batch page 2 failed: %v", rpcErr)
	}
	var out2 extsdk.SyncBatchResponse
	_ = json.Unmarshal(raw2, &out2)
	if out2.HasMore || out2.NextCursor.OpaqueToken != "" || out2.NextCursor.Value != "1766640200000" {
		t.Fatalf("unexpected page 2 cursor: hasMore=%v cursor=%+v", out2.HasMore, out2.NextCursor)
	}
	f1, _ := json.Marshal(searchRequests[0]["filter"])
	f2, _ := json.Marshal(searchRequests[1]["filter"])
	if string(f1) != string(f2) {
		t.Fatalf("pagination mutated filter mid-snapshot: page1=%s page2=%s", string(f1), string(f2))
	}
	// Verify 5000ms safety lookback window applied: 1766640000000 - 5000 = 1766639995000.
	if !strings.Contains(string(f1), "1766639995000") {
		t.Fatalf("expected 5s lookback overlap (1766639995000) in filter, got %s", string(f1))
	}

	// Verify BatchGetRecords strictly chunks 250 IDs into 100 + 100 + 50.
	ids := make([]string, 250)
	for i := range ids {
		ids[i] = fmt.Sprintf("rec_%03d", i)
	}
	gotRecs, err := conn.BatchGetRecords(context.Background(), mockAPI.URL, "t-sync", "bascnSync1", "tblOrders", ids)
	if err != nil || len(gotRecs) != 250 {
		t.Fatalf("BatchGetRecords 250 failed: len=%d err=%v", len(gotRecs), err)
	}
	if len(batchGetSizes) != 3 || batchGetSizes[0] != 100 || batchGetSizes[1] != 100 || batchGetSizes[2] != 50 {
		t.Fatalf("expected batch_get chunks [100 100 50], got %v", batchGetSizes)
	}
}

func TestFeishuBitable_Writeback_HITLGuard_Conflict_ReadOnlyStrip_Batch500_And_Upload(t *testing.T) {
	var (
		mu              sync.Mutex
		createBatchSz   []int
		updateBatchSz   []int
		leakedReadOnly  bool
		uploadCalls     atomic.Int32
		totalWriteCalls atomic.Int32
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-wb", "expire": 7200})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnWB1/tables/tblOrders/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1},
						{"field_id": "fld_date", "field_name": "ShipDate", "type": 5},
						{"field_id": "fld_att", "field_name": "Contract", "type": 17},
						{"field_id": "fld_formula", "field_name": "TotalCalc", "type": 20},
						{"field_id": "fld_mtime", "field_name": "UpdatedAt", "type": 1002},
						{"field_id": "fld_auto", "field_name": "SeqNo", "type": 1005},
					},
				},
			})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnWB1/tables/tblOrders/records/batch_get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"records": []map[string]any{
						{
							"record_id": "rec_conflict",
							"fields": map[string]any{
								"Title":     "Edited-In-Feishu-By-Human",
								"UpdatedAt": int64(1766649999000),
							},
						},
					},
				},
			})

		case r.URL.Path == "/open-apis/drive/v1/medias/upload_all":
			uploadCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"file_token": "boxcnWBFile1"},
			})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnWB1/tables/tblOrders/records/batch_create":
			totalWriteCalls.Add(1)
			var body struct {
				Records []struct {
					Fields map[string]any `json:"fields"`
				} `json:"records"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createBatchSz = append(createBatchSz, len(body.Records))
			for _, rec := range body.Records {
				if _, ok := rec.Fields["TotalCalc"]; ok {
					leakedReadOnly = true
				}
				if _, ok := rec.Fields["UpdatedAt"]; ok {
					leakedReadOnly = true
				}
				if _, ok := rec.Fields["SeqNo"]; ok {
					leakedReadOnly = true
				}
			}
			mu.Unlock()
			outRecs := make([]map[string]any, len(body.Records))
			for i, rec := range body.Records {
				outRecs[i] = map[string]any{
					"record_id": fmt.Sprintf("rec_new_%d_%d", len(createBatchSz), i),
					"fields":    rec.Fields,
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"records": outRecs}})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnWB1/tables/tblOrders/records/batch_update":
			totalWriteCalls.Add(1)
			var body struct {
				Records []struct {
					RecordID string         `json:"record_id"`
					Fields   map[string]any `json:"fields"`
				} `json:"records"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updateBatchSz = append(updateBatchSz, len(body.Records))
			for _, rec := range body.Records {
				if _, ok := rec.Fields["TotalCalc"]; ok {
					leakedReadOnly = true
				}
			}
			mu.Unlock()
			outRecs := make([]map[string]any, len(body.Records))
			for i, rec := range body.Records {
				outRecs[i] = map[string]any{"record_id": rec.RecordID, "fields": rec.Fields}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"records": outRecs}})

		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		DataQPS:         10000,
		MetaQPS:         10000,
		MediaQPS:        10000,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	baseCfg := map[string]any{
		"app_id":     "cli_wb",
		"app_secret": "sec_wb",
		"app_token":  "bascnWB1",
		"table_id":   "tblOrders",
	}

	// 1. Missing ApprovalID MUST be rejected with zero write calls.
	noApprovalRes, err := conn.handleWriteback(context.Background(), extsdk.Principal{}, extsdk.WritebackRequest{
		RequestID:   "req_no_appr",
		ConnectorID: "conn_1",
		SpaceSlug:   "trade",
		Operation:   "batch_upsert",
		ApprovalID:  "",
		Payload:     map[string]any{"config": baseCfg, "fields": map[string]any{"Title": "Blocked"}},
	})
	if err != nil || noApprovalRes.Status != extsdk.WritebackStatusFailed || noApprovalRes.Retryable || !strings.Contains(noApprovalRes.Message, "approval_id") {
		t.Fatalf("expected missing approval_id rejection, got %+v err=%v", noApprovalRes, err)
	}
	if totalWriteCalls.Load() != 0 {
		t.Fatalf("expected zero upstream write calls when ApprovalID missing")
	}

	// 2. Missing RequestID MUST be rejected with zero write calls.
	noReqIDRes, err := conn.handleWriteback(context.Background(), extsdk.Principal{}, extsdk.WritebackRequest{
		RequestID:   "",
		ConnectorID: "conn_1",
		SpaceSlug:   "trade",
		Operation:   "batch_upsert",
		ApprovalID:  "appr_1",
		Payload:     map[string]any{"config": baseCfg, "fields": map[string]any{"Title": "Blocked"}},
	})
	if err != nil || noReqIDRes.Status != extsdk.WritebackStatusFailed || noReqIDRes.Retryable {
		t.Fatalf("expected missing request_id rejection, got %+v err=%v", noReqIDRes, err)
	}

	// 3. Stale source_checksum MUST trigger conflict detection before mutating Feishu.
	conflictRes, err := conn.handleWriteback(context.Background(), extsdk.Principal{}, extsdk.WritebackRequest{
		RequestID:   "req_conflict",
		ConnectorID: "conn_1",
		SpaceSlug:   "trade",
		Operation:   "batch_update",
		ApprovalID:  "appr_conflict",
		Payload: map[string]any{
			"config":          baseCfg,
			"record_id":       "rec_conflict",
			"source_checksum": "deadbeef_stale_checksum",
			"fields":          map[string]any{"Title": "Stale Overwrite"},
		},
	})
	if err != nil || conflictRes.Status != extsdk.WritebackStatusFailed || !strings.Contains(conflictRes.Message, "conflict detected") {
		t.Fatalf("expected checksum conflict failure, got %+v err=%v", conflictRes, err)
	}
	if totalWriteCalls.Load() != 0 {
		t.Fatalf("conflict must abort before calling batch_update, got %d writes", totalWriteCalls.Load())
	}

	// 4. 1,200 creates + 600 updates + two-stage attachment upload + read-only stripping -> 500/batch.
	records := make([]map[string]any, 0, 1800)
	for i := 0; i < 1200; i++ {
		item := map[string]any{
			"fields": map[string]any{
				"Title":     fmt.Sprintf("NewOrder-%d", i),
				"ShipDate":  "2026-12-25T00:00:00Z",
				"TotalCalc": 99999,             // read-only type 20 -> must be stripped
				"UpdatedAt": int64(1766640000), // read-only type 1002 -> must be stripped
				"SeqNo":     "AUTO-1",          // read-only type 1005 -> must be stripped
			},
		}
		if i == 0 {
			item["fields"].(map[string]any)["Contract"] = []any{}
			item["media_uploads"] = []map[string]any{
				{
					"field_name":     "Contract",
					"filename":       "po.pdf",
					"content_type":   "application/pdf",
					"content_base64": base64.StdEncoding.EncodeToString([]byte("PDF-PAYLOAD")),
				},
			}
		}
		records = append(records, item)
	}
	for i := 0; i < 600; i++ {
		records = append(records, map[string]any{
			"record_id": fmt.Sprintf("rec_upd_%d", i),
			"fields": map[string]any{
				"Title":     fmt.Sprintf("UpdOrder-%d", i),
				"TotalCalc": 12345,
			},
		})
	}

	wbParams, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "req_bulk_1800",
			ConnectorID: "conn_1",
			SpaceSlug:   "trade",
			Operation:   "batch_upsert",
			ApprovalID:  "appr_hitl_ok",
			Payload: map[string]any{
				"config":  baseCfg,
				"records": records,
			},
		},
	})
	rawWB, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, wbParams)
	if rpcErr != nil {
		t.Fatalf("writeback RPC failed: %v", rpcErr)
	}
	var wbOut extsdk.WritebackResponse
	_ = json.Unmarshal(rawWB, &wbOut)
	if wbOut.Status != extsdk.WritebackStatusSucceeded {
		t.Fatalf("expected succeeded writeback, got %+v", wbOut)
	}
	if uploadCalls.Load() != 1 {
		t.Fatalf("expected 1 stage-1 upload_all call, got %d", uploadCalls.Load())
	}
	if leakedReadOnly {
		t.Fatalf("read-only columns leaked into Feishu batch_create/batch_update payload!")
	}
	if len(createBatchSz) != 3 || createBatchSz[0] != 500 || createBatchSz[1] != 500 || createBatchSz[2] != 200 {
		t.Fatalf("expected batch_create sizes [500 500 200], got %v", createBatchSz)
	}
	if len(updateBatchSz) != 2 || updateBatchSz[0] != 500 || updateBatchSz[1] != 100 {
		t.Fatalf("expected batch_update sizes [500 100], got %v", updateBatchSz)
	}

	// 5. Idempotent replay with same RequestID must not re-send to Feishu.
	callsBeforeReplay := totalWriteCalls.Load()
	rawReplay, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, wbParams)
	if rpcErr != nil || totalWriteCalls.Load() != callsBeforeReplay {
		t.Fatalf("expected idempotent replay without upstream writes: rpcErr=%v writes=%d->%d", rpcErr, callsBeforeReplay, totalWriteCalls.Load())
	}
	var replayOut extsdk.WritebackResponse
	_ = json.Unmarshal(rawReplay, &replayOut)
	if replayOut.Status != extsdk.WritebackStatusSucceeded {
		t.Fatalf("unexpected replay status: %+v", replayOut)
	}
}

func TestFeishuBitable_CDCEvent_And_30sAntiLoopSuppression(t *testing.T) {
	var (
		clockMu sync.Mutex
		nowTime = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		nowTime = nowTime.Add(d)
		clockMu.Unlock()
	}

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-cdc", "expire": 7200})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnCDC1/tables/tblOrders/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1},
						{"field_id": "fld_amt", "field_name": "Amount", "type": 2},
						{"field_id": "fld_mtime", "field_name": "UpdatedAt", "type": 1002},
					},
				},
			})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnCDC1/tables/tblOrders/records/batch_update":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"records": []map[string]any{
						{
							"record_id": "rec_echo",
							"fields": map[string]any{
								"Title":     "Approved Quote",
								"Amount":    float64(8800),
								"UpdatedAt": int64(1766650000000),
							},
						},
					},
				},
			})

		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnCDC1/tables/tblOrders/records/batch_get":
			var body struct {
				RecordIDs []string `json:"record_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var recs []map[string]any
			for _, id := range body.RecordIDs {
				switch id {
				case "rec_echo":
					// Feishu echoes back our exact writable fields with a newly bumped UpdatedAt.
					recs = append(recs, map[string]any{
						"record_id": "rec_echo",
						"fields": map[string]any{
							"Title":     []any{map[string]any{"type": "text", "text": "Approved Quote"}},
							"Amount":    float64(8800),
							"UpdatedAt": int64(1766650005000),
						},
					})
				case "rec_human":
					recs = append(recs, map[string]any{
						"record_id": "rec_human",
						"fields": map[string]any{
							"Title":     "Human Edited Quote",
							"Amount":    float64(9900),
							"UpdatedAt": int64(1766650006000),
						},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"records": recs}})

		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		DataQPS:         1000,
		MetaQPS:         1000,
		NowFunc:         nowFn,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	cfg := map[string]any{
		"app_id":     "cli_cdc",
		"app_secret": "sec_cdc",
		"app_token":  "bascnCDC1",
		"table_id":   "tblOrders",
	}

	// Step 1: Write back rec_echo (records 30s anti-loop hash).
	wbOut, err := conn.handleWriteback(context.Background(), extsdk.Principal{}, extsdk.WritebackRequest{
		RequestID:   "req_echo_1",
		ConnectorID: "conn_cdc",
		SpaceSlug:   "trade",
		Operation:   "batch_update",
		ApprovalID:  "appr_cdc_1",
		Payload: map[string]any{
			"config":    cfg,
			"record_id": "rec_echo",
			"fields": map[string]any{
				"Title":  "Approved Quote",
				"Amount": float64(8800),
			},
		},
	})
	if err != nil || wbOut.Status != extsdk.WritebackStatusSucceeded {
		t.Fatalf("writeback failed: %+v err=%v", wbOut, err)
	}

	// Step 2: Receive Feishu bitable_record_changed_v1 5 seconds later -> rec_echo MUST be suppressed.
	advance(5 * time.Second)
	rawEvent := json.RawMessage(`{
		"schema": "2.0",
		"header": {
			"event_id": "evt_001",
			"event_type": "drive.file.bitable_record_changed_v1",
			"tenant_key": "tk_acme"
		},
		"event": {
			"file_type": "bitable",
			"file_token": "bascnCDC1",
			"table_id": "tblOrders",
			"revision": 77,
			"action_list": [
				{"record_id": "rec_echo", "action": "record_edited"},
				{"record_id": "rec_human", "action": "record_edited"},
				{"record_id": "rec_gone", "action": "record_deleted"}
			]
		}
	}`)
	cdcParams, _ := json.Marshal(ProcessCDCEventInput{
		SpaceSlug: "trade",
		Config:    cfg,
		Event:     rawEvent,
	})
	rawCDC, rpcErr := conn.Dispatch(context.Background(), MethodProcessCDCEvt, cdcParams)
	if rpcErr != nil {
		t.Fatalf("process_cdc_event RPC failed: %v", rpcErr)
	}
	var cdcOut ProcessCDCEventOutput
	_ = json.Unmarshal(rawCDC, &cdcOut)

	if cdcOut.SuppressedCount != 1 || len(cdcOut.SuppressedRecordIDs) != 1 || cdcOut.SuppressedRecordIDs[0] != "rec_echo" {
		t.Fatalf("expected rec_echo suppressed within 30s, got %+v", cdcOut)
	}
	if len(cdcOut.UpsertedRecords) != 1 || cdcOut.UpsertedRecords[0].SourcePK != "rec_human" {
		t.Fatalf("expected only rec_human emitted, got %+v", cdcOut.UpsertedRecords)
	}
	if len(cdcOut.DeletedRecordIDs) != 1 || cdcOut.DeletedRecordIDs[0] != "rec_gone" {
		t.Fatalf("expected rec_gone deleted, got %+v", cdcOut.DeletedRecordIDs)
	}

	// Step 3: Advance clock +26s (total +31s > 30s TTL) -> rec_echo is no longer suppressed.
	advance(26 * time.Second)
	rawCDC2, rpcErr := conn.Dispatch(context.Background(), MethodProcessCDCEvt, cdcParams)
	if rpcErr != nil {
		t.Fatalf("process_cdc_event after TTL failed: %v", rpcErr)
	}
	var cdcOut2 ProcessCDCEventOutput
	_ = json.Unmarshal(rawCDC2, &cdcOut2)
	if cdcOut2.SuppressedCount != 0 || len(cdcOut2.UpsertedRecords) != 2 {
		t.Fatalf("expected 0 suppressed & 2 upserted after 30s TTL expiry, got %+v", cdcOut2)
	}
}

func TestFeishuBitable_SyncBatch_WithoutType1002_NeverFabricatesLastModifiedTimeFilter(t *testing.T) {
	var seenFilters atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-no1002", "expire": 7200})
		case "/open-apis/bitable/v1/apps/bascnNo1002/tables/tblSimple/fields":
			// Deliberately NO Type 1002 field!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1, "is_primary": true},
					},
				},
			})
		case "/open-apis/bitable/v1/apps/bascnNo1002/tables/tblSimple/records/search":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["filter"] != nil {
				seenFilters.Add(1)
				// Simulate real Feishu 1254045 FieldNameNotFound error!
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 1254045, "msg": "FieldNameNotFound: last_modified_time"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"has_more": false,
					"items": []map[string]any{
						{"record_id": "rec_old", "last_modified_time": int64(1766600000000), "fields": map[string]any{"Title": "Old"}},
						{"record_id": "rec_new", "last_modified_time": int64(1766640001000), "fields": map[string]any{"Title": "New"}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true, DataQPS: 1000, MetaQPS: 1000})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	out, err := conn.handleSyncBatch(context.Background(), extsdk.Principal{}, extsdk.SyncBatchRequest{
		ConnectorID: "conn_no1002",
		SpaceSlug:   "trade",
		SourceTable: "tblSimple",
		SyncMode:    extsdk.SyncModeIncrementalCursor,
		Cursor: &extsdk.SyncCursor{
			Column: "last_modified_time", // nonexistent column must be ignored!
			Value:  "1766640000000",
		},
		Config:  map[string]any{"app_id": "cli_1", "app_token": "bascnNo1002", "table_id": "tblSimple"},
		Secrets: map[string]string{"app_secret": "sec_1"},
	})
	if err != nil {
		t.Fatalf("sync without Type 1002 field failed: %v", err)
	}
	if seenFilters.Load() != 0 {
		t.Fatalf("must NOT send server-side filter when table has no Type 1002 column")
	}
	if len(out.Records) != 1 || out.Records[0].SourcePK != "rec_new" {
		t.Fatalf("expected client-side watermark filter to emit only rec_new, got %+v", out.Records)
	}
	if out.NextCursor.Column != "" || out.NextCursor.Value != "1766640001000" {
		t.Fatalf("unexpected NextCursor: %+v", out.NextCursor)
	}
}

func TestFeishuBitable_IngestWebhook_SignatureVerification_And_VaultSecrets(t *testing.T) {
	fixedNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-wh", "expire": 7200})
		case "/open-apis/bitable/v1/apps/bascnWH1/tables/tblOrders/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1},
					},
				},
			})
		case "/open-apis/bitable/v1/apps/bascnWH1/tables/tblOrders/records/batch_get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"records": []map[string]any{
						{"record_id": "rec_wh_1", "fields": map[string]any{"Title": "Webhook Updated"}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		DataQPS:         1000,
		MetaQPS:         1000,
		NowFunc:         func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	rawBody := []byte(`{
		"schema": "2.0",
		"header": {
			"event_id": "evt_wh_100",
			"event_type": "drive.file.bitable_record_changed_v1",
			"token": "verify_tok_secret",
			"tenant_key": "tk_acme"
		},
		"event": {
			"file_type": "bitable",
			"file_token": "bascnWH1",
			"table_id": "tblOrders",
			"action_list": [
				{"record_id": "rec_wh_1", "action": "record_edited"},
				{"record_id": "rec_wh_del", "action": "record_deleted"}
			]
		}
	}`)

	tsStr := fmt.Sprintf("%d", fixedNow.Unix())
	nonce := "nonce_xyz"
	encryptKey := "enc_key_super_secret"
	sigHash := sha256.Sum256([]byte(tsStr + nonce + encryptKey + string(rawBody)))
	validSig := hex.EncodeToString(sigHash[:])

	// 1. Fail-closed when no webhook secret configured.
	unconfParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_wh",
			SpaceSlug:   "trade",
			SourceTable: "tblOrders",
			RawBody:     rawBody,
			Config:      map[string]any{"app_id": "cli_wh"},
		},
	})
	rawResp, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, unconfParams)
	if rpcErr != nil {
		t.Fatalf("ingest_webhook RPC failed: %v", rpcErr)
	}
	var resp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawResp, &resp)
	if resp.Verified || !resp.Rejected {
		t.Fatalf("expected fail-closed rejection without webhook secret, got %+v", resp)
	}

	// 2. Reject invalid signature.
	badSigParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_wh",
			SpaceSlug:   "trade",
			SourceTable: "tblOrders",
			Headers: map[string]string{
				"X-Lark-Request-Timestamp": tsStr,
				"X-Lark-Request-Nonce":     nonce,
				"X-Lark-Signature":         strings.Repeat("0", 64),
			},
			RawBody: rawBody,
			Config:  map[string]any{"app_id": "cli_wh"},
			Secrets: map[string]string{
				"app_secret":                 "sec_wh_vault",
				"webhook_encrypt_key":        encryptKey,
				"webhook_verification_token": "verify_tok_secret",
			},
		},
	})
	rawResp, rpcErr = conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, badSigParams)
	if rpcErr != nil {
		t.Fatalf("ingest_webhook bad sig RPC failed: %v", rpcErr)
	}
	resp = extsdk.IngestWebhookResponse{}
	_ = json.Unmarshal(rawResp, &resp)
	if resp.Verified || !resp.Rejected {
		t.Fatalf("expected bad signature rejection, got %+v", resp)
	}

	// 3. Valid SHA-256 signature + valid verification token + Vault req.Secrets emits upsert + delete tombstone.
	goodParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_wh",
			SpaceSlug:   "trade",
			SourceTable: "tblOrders",
			Headers: map[string]string{
				"X-Lark-Request-Timestamp": tsStr,
				"X-Lark-Request-Nonce":     nonce,
				"X-Lark-Signature":         validSig,
			},
			RawBody: rawBody,
			Config:  map[string]any{"app_id": "cli_wh"},
			Secrets: map[string]string{
				"app_secret":                 "sec_wh_vault",
				"webhook_encrypt_key":        encryptKey,
				"webhook_verification_token": "verify_tok_secret",
			},
		},
	})
	rawResp, rpcErr = conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, goodParams)
	if rpcErr != nil {
		t.Fatalf("ingest_webhook valid RPC failed: %v", rpcErr)
	}
	resp = extsdk.IngestWebhookResponse{}
	_ = json.Unmarshal(rawResp, &resp)
	if !resp.Verified || resp.Rejected || resp.EventType != "drive.file.bitable_record_changed_v1" {
		t.Fatalf("expected verified webhook response, got %+v", resp)
	}
	if len(resp.Records) != 2 {
		t.Fatalf("expected 1 upsert + 1 tombstone = 2 records, got %+v", resp.Records)
	}
	if resp.Records[0].SourcePK != "rec_wh_1" || resp.Records[0].Deleted {
		t.Fatalf("unexpected upsert record: %+v", resp.Records[0])
	}
	if resp.Records[1].SourcePK != "rec_wh_del" || !resp.Records[1].Deleted {
		t.Fatalf("expected tombstone for rec_wh_del, got %+v", resp.Records[1])
	}
}

func TestFeishuBitable_Writeback_VaultSecrets_And_PartialBatchRetryIdempotency(t *testing.T) {
	var (
		createCallNum  atomic.Int32
		totalCreated   atomic.Int32
		batchSizesMu   sync.Mutex
		createSizesLog []int
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-wb-retry", "expire": 7200})
		case "/open-apis/bitable/v1/apps/bascnRetry1/tables/tblOrders/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1},
					},
				},
			})
		case "/open-apis/bitable/v1/apps/bascnRetry1/tables/tblOrders/records/batch_create":
			call := createCallNum.Add(1)
			var body struct {
				Records []struct {
					Fields map[string]any `json:"fields"`
				} `json:"records"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			batchSizesMu.Lock()
			createSizesLog = append(createSizesLog, len(body.Records))
			batchSizesMu.Unlock()

			// Fail the 2nd batch (call == 2) with transient HTTP 500 to simulate mid-writeback failure.
			if call == 2 {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "msg": "transient feishu error"})
				return
			}
			outRecs := make([]map[string]any, len(body.Records))
			for i, rec := range body.Records {
				n := totalCreated.Add(1)
				outRecs[i] = map[string]any{
					"record_id": fmt.Sprintf("rec_created_%d", n),
					"fields":    rec.Fields,
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"records": outRecs}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		DataQPS:         10000,
		MetaQPS:         10000,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	records := make([]map[string]any, 700)
	for i := range records {
		records[i] = map[string]any{
			"fields": map[string]any{"Title": fmt.Sprintf("Order-%d", i)},
		}
	}

	req := extsdk.WritebackRequest{
		RequestID:   "req_partial_retry_700",
		ConnectorID: "conn_retry",
		SpaceSlug:   "trade",
		Operation:   "batch_create",
		ApprovalID:  "appr_retry_ok",
		Payload: map[string]any{
			"config": map[string]any{
				"app_id":    "cli_retry",
				"app_token": "bascnRetry1",
				"table_id":  "tblOrders",
			},
			"records": records,
		},
		// Pass app_secret strictly via Vault req.Secrets (not in Payload).
		Secrets: map[string]string{
			"app_secret": "sec_vault_only",
		},
	}

	// Attempt 1: Batch 1 (500) succeeds, Batch 2 (200) fails transiently.
	resp1, err := conn.handleWriteback(context.Background(), extsdk.Principal{}, req)
	if err != nil {
		t.Fatalf("attempt 1 returned unexpected Go error: %v", err)
	}
	if resp1.Status != extsdk.WritebackStatusFailed || !resp1.Retryable {
		t.Fatalf("expected retryable failure on attempt 1, got %+v", resp1)
	}
	if totalCreated.Load() != 500 {
		t.Fatalf("expected 500 rows committed before failure, got %d", totalCreated.Load())
	}

	// Attempt 2 (retry with same RequestID): MUST skip the already-committed 500 rows and create ONLY the remaining 200!
	resp2, err := conn.handleWriteback(context.Background(), extsdk.Principal{}, req)
	if err != nil {
		t.Fatalf("attempt 2 returned unexpected Go error: %v", err)
	}
	if resp2.Status != extsdk.WritebackStatusSucceeded {
		t.Fatalf("expected attempt 2 to succeed, got %+v", resp2)
	}
	if totalCreated.Load() != 700 {
		t.Fatalf("DUPLICATE ROWS DETECTED! expected exactly 700 total created rows across retries, got %d (batch sizes=%v)", totalCreated.Load(), createSizesLog)
	}
	if len(createSizesLog) != 3 || createSizesLog[0] != 500 || createSizesLog[1] != 200 || createSizesLog[2] != 200 {
		t.Fatalf("expected batch sizes [500, 200(fail), 200(retry)], got %v", createSizesLog)
	}
	gotIDs, _ := resp2.Result["record_ids"].([]string)
	if len(gotIDs) != 700 {
		t.Fatalf("expected 700 total record_ids in recovered response, got %d", len(gotIDs))
	}
}
