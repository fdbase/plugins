package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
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

	conn, err := NewConnector(Config{
		BaseURL:           mockAPI.URL,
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

	// Page 1 via wire RPC connector.sync_batch (requesting BatchSize=999 must clamp to 500).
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
				"app_id":     "cli_1",
				"app_secret": "sec_1",
				"app_token":  "bascnSync1",
				"table_id":   "tblOrders",
			},
		},
	})
	raw1, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, p1Params)
	if rpcErr != nil {
		t.Fatalf("sync_batch page 1 failed: %v", rpcErr)
	}
	var out1 extsdk.SyncBatchResponse
	_ = json.Unmarshal(raw1, &out1)
	if !out1.HasMore || out1.NextCursor == nil || out1.NextCursor.OpaqueToken != "pt_page_2" {
		t.Fatalf("expected page 1 cursor pt_page_2, got %+v", out1)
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
	if _, hasWarn := out1.Records[0].Data["_media_warnings"]; !hasWarn {
		t.Fatalf("expected _media_warnings for oversized attachment, got %+v", out1.Records[0].Data)
	}
	if searchPageSz[0] != "500" {
		t.Fatalf("expected records/search page_size clamped to 500, got %q", searchPageSz[0])
	}
	if searchRequests[0]["filter"] == nil {
		t.Fatalf("expected watermark filter in records/search request body")
	}

	// Page 2 resumes from NextCursor and advances watermark to 1766640200000 with empty OpaqueToken.
	p2Params, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn_1",
			SpaceSlug:   "trade",
			SourceTable: "tblOrders",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      out1.NextCursor,
			Config: map[string]any{
				"app_id":     "cli_1",
				"app_secret": "sec_1",
				"app_token":  "bascnSync1",
				"table_id":   "tblOrders",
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
