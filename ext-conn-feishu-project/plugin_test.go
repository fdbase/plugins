package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func signFeishuWebhook(timestamp, nonce, encryptKey string, rawBody []byte) string {
	h := sha256.New()
	h.Write([]byte(timestamp))
	h.Write([]byte(nonce))
	h.Write([]byte(encryptKey))
	h.Write(rawBody)
	return hex.EncodeToString(h.Sum(nil))
}

func mustDispatch[T any](t *testing.T, conn *Connector, method string, params any) T {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	outRaw, rpcErr := conn.Dispatch(context.Background(), method, raw)
	if rpcErr != nil {
		t.Fatalf("dispatch %s failed: code=%d msg=%s", method, rpcErr.Code, rpcErr.Message)
	}
	var out T
	if err := json.Unmarshal(outRaw, &out); err != nil {
		t.Fatalf("unmarshal %s response: %v (raw=%s)", method, err, string(outRaw))
	}
	return out
}

func TestFeishuProjectManifestValidation(t *testing.T) {
	conn, err := NewConnector(Config{AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector failed: %v", err)
	}
	defer conn.Close()

	m := conn.ManifestV2()
	if !m.HasCapability(capDataConnectorV1) {
		t.Fatalf("expected capability %s", capDataConnectorV1)
	}
	if m.Slug != "ext-conn-feishu-project" {
		t.Fatalf("unexpected slug %q", m.Slug)
	}
	props, _ := m.ConfigSchema["properties"].(map[string]any)
	for _, secretKey := range []string{"plugin_secret", "webhook_encrypt_key", "webhook_verification_token"} {
		def, _ := props[secretKey].(map[string]any)
		if def == nil || def["x-secret"] != true {
			t.Fatalf("expected %s to declare x-secret: true", secretKey)
		}
	}
}

func TestFeishuProjectTokenExchangeCacheRefreshAndSyncBatch(t *testing.T) {
	var tokenCalls atomic.Int32
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open_api/authen/plugin_token":
			n := tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": 0, "msg": "success"},
				"data": map[string]any{
					"token":       "p-tok-" + strconv.Itoa(int(n)),
					"expire_time": 120, // refreshes at +60s
				},
			})
		case "/open_api/proj_alpha/work_item/filter":
			if !strings.HasPrefix(r.Header.Get("X-PLUGIN-TOKEN"), "p-tok-") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			pageNum := int(body["page_num"].(float64))
			if pageNum == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"err_code": 0,
					"data": []map[string]any{
						{
							"id":                 900001,
							"name":               "实现统一看板同步",
							"work_item_type_key": "story",
							"project_key":        "proj_alpha",
							"work_item_status":   map[string]any{"state_key": "node_dev", "state_name": "开发中"},
							"current_nodes":      []map[string]any{{"id": "n1", "state_key": "node_dev", "name": "开发中", "owners": []string{"uk_alice"}}},
							"fields": []map[string]any{
								{"field_key": "priority", "field_value": map[string]any{"label": "P0"}},
								{"field_key": "description", "field_value": "打通飞书项目双向能力"},
								{"field_key": "field_biz_line", "field_value": "enterprise_pm"},
							},
							"created_by": "uk_pm",
							"created_at": 1798174800000,
							"updated_at": 1798175400000,
						},
					},
					"pagination": map[string]any{"page_num": 1, "page_size": 1, "total": 2},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"err_code": 0,
				"data": []map[string]any{
					{
						"id":                 900002,
						"name":               "修复验收阶段阻塞缺陷",
						"work_item_type_key": "issue",
						"project_key":        "proj_alpha",
						"work_item_status":   map[string]any{"state_key": "node_qa", "state_name": "测试验收中"},
						"fields": []map[string]any{
							{"field_key": "priority", "field_value": "高"},
							{"field_key": "owner", "field_value": "ou_unmapped_123"},
						},
						"updated_at": 1798176000000,
					},
				},
				"pagination": map[string]any{"page_num": 2, "page_size": 1, "total": 2},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{
		BaseURL:         srv.URL,
		AllowCustomBase: true,
		NowFunc:         getNow,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	cfg := map[string]any{
		"plugin_id":   "MII_TEST_01",
		"project_key": "proj_alpha",
		"user_key":    "uk_bot",
		"identity_map": map[string]any{
			"uk_alice": "usr-alice-fdb",
		},
	}
	secrets := map[string]string{"plugin_secret": "meego_secret_abc123456"}

	// Page 1: exchanges plugin_token once.
	resp1 := mustDispatch[extsdk.SyncBatchResponse](t, conn, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			BatchSize:   1,
			Config:      cfg,
			Secrets:     secrets,
		},
	})
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected 1 plugin_token call, got %d", tokenCalls.Load())
	}
	if !resp1.HasMore || len(resp1.Records) != 1 {
		t.Fatalf("expected page 1 with HasMore=true, got %+v", resp1)
	}
	r1 := resp1.Records[0]
	if err := r1.Validate(); err != nil {
		t.Fatalf("record lineage validation failed: %v", err)
	}
	if r1.SourcePK != "900001" || r1.Lineage.SourceSystem != "feishu_project" || r1.Lineage.SourceChecksum == "" || r1.Lineage.SourceETag == "" {
		t.Fatalf("unexpected lineage: %+v", r1.Lineage)
	}
	if r1.Data["status_category"] != "in_progress" || r1.Data["priority"] != "P0" || r1.Data["assignee_id"] != "usr-alice-fdb" {
		t.Fatalf("unexpected canonical mapping: %+v", r1.Data)
	}
	cf, _ := r1.Data["custom_fields"].(map[string]any)
	if cf == nil || cf["field_biz_line"] != "enterprise_pm" {
		t.Fatalf("expected custom_fields to preserve field_biz_line, got %+v", r1.Data["custom_fields"])
	}

	// Page 2 immediately: MUST reuse cached plugin_token (still 1 exchange call).
	resp2 := mustDispatch[extsdk.SyncBatchResponse](t, conn, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      resp1.NextCursor,
			BatchSize:   1,
			Config:      cfg,
			Secrets:     secrets,
		},
	})
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected cached plugin_token reuse (1 call), got %d", tokenCalls.Load())
	}
	if resp2.HasMore || len(resp2.Records) != 1 {
		t.Fatalf("expected final page, got %+v", resp2)
	}
	r2 := resp2.Records[0]
	if r2.Data["status_category"] != "in_review" || r2.Data["priority"] != "P1" || r2.Data["assignee_id"] != "ext:feishu_project:ou_unmapped_123" {
		t.Fatalf("unexpected page 2 mapping: %+v", r2.Data)
	}

	// Advance clock past refresh skew (70s > 120s-60s) -> triggers proactive plugin_token refresh!
	clockMu.Lock()
	curNow = curNow.Add(70 * time.Second)
	clockMu.Unlock()

	_ = mustDispatch[extsdk.SyncBatchResponse](t, conn, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			BatchSize:   1,
			Config:      cfg,
			Secrets:     secrets,
		},
	})
	if tokenCalls.Load() != 2 {
		t.Fatalf("expected proactive token refresh before expiry (2 calls), got %d", tokenCalls.Load())
	}
}

func TestFeishuProjectWebhookSignatureReplayAndOriginTag(t *testing.T) {
	fixedNow := time.Date(2026, 12, 25, 6, 0, 0, 0, time.UTC)
	conn, err := NewConnector(Config{
		BaseURL:         "https://project.feishu.cn",
		AllowCustomBase: true,
		NowFunc:         func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	encryptKey := "feishu_encrypt_key_secret_99"
	verifyToken := "feishu_verify_tok_secret_88"
	ts := strconv.FormatInt(fixedNow.Unix(), 10)
	nonce := "nonce-abc-1"

	payload := []byte(`{
		"header": {"event_id": "evt-1", "event_type": "work_item.node.changed", "token": "feishu_verify_tok_secret_88"},
		"event": {
			"project_key": "proj_alpha",
			"work_item_type_key": "story",
			"work_item": {
				"id": 900010,
				"name": "发布上线",
				"work_item_type_key": "story",
				"project_key": "proj_alpha",
				"work_item_status": {"state_key": "done", "state_name": "已完成"},
				"updated_at": 1798178400000
			}
		}
	}`)

	// 1. Valid SHA-256 signature + fresh timestamp + verification token -> accepted.
	okResp := mustDispatch[extsdk.IngestWebhookResponse](t, conn, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			Headers: map[string]string{
				"X-Lark-Request-Timestamp": ts,
				"X-Lark-Request-Nonce":     nonce,
				"X-Lark-Signature":         signFeishuWebhook(ts, nonce, encryptKey, payload),
			},
			RawBody: payload,
			Secrets: map[string]string{
				"webhook_encrypt_key":        encryptKey,
				"webhook_verification_token": verifyToken,
			},
		},
	})
	if !okResp.Verified || okResp.Rejected || okResp.Ignored || len(okResp.Records) != 1 {
		t.Fatalf("expected verified webhook with 1 record, got %+v", okResp)
	}
	if okResp.Records[0].SourcePK != "900010" || okResp.Records[0].Data["status_category"] != "done" {
		t.Fatalf("unexpected webhook record: %+v", okResp.Records[0])
	}

	// 2. Forged signature -> hard rejected.
	forgedResp := mustDispatch[extsdk.IngestWebhookResponse](t, conn, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			Headers: map[string]string{
				"X-Lark-Request-Timestamp": ts,
				"X-Lark-Request-Nonce":     nonce,
				"X-Lark-Signature":         strings.Repeat("00", 32),
			},
			RawBody: payload,
			Secrets: map[string]string{"webhook_encrypt_key": encryptKey},
		},
	})
	if forgedResp.Verified || !forgedResp.Rejected {
		t.Fatalf("forged signature must be rejected, got %+v", forgedResp)
	}

	// 3. Replayed timestamp (> 300s old) -> hard rejected even with valid signature.
	oldTS := strconv.FormatInt(fixedNow.Add(-10*time.Minute).Unix(), 10)
	replayResp := mustDispatch[extsdk.IngestWebhookResponse](t, conn, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			Headers: map[string]string{
				"X-Lark-Request-Timestamp": oldTS,
				"X-Lark-Request-Nonce":     nonce,
				"X-Lark-Signature":         signFeishuWebhook(oldTS, nonce, encryptKey, payload),
			},
			RawBody: payload,
			Secrets: map[string]string{"webhook_encrypt_key": encryptKey},
		},
	})
	if replayResp.Verified || !replayResp.Rejected {
		t.Fatalf("replayed timestamp outside ±300s must be rejected, got %+v", replayResp)
	}

	// 4. TTL anti-loop guard suppresses recent FDBase writeback comment echo (no permanent origin tag).
	conn.recordFeishuCommentWriteback("c-99", 900010, "已审批通过")
	echoPayload := []byte(`{
		"header": {"event_id": "evt-echo", "event_type": "work_item.comment.created", "token": "feishu_verify_tok_secret_88"},
		"event": {
			"project_key": "proj_alpha",
			"work_item_type_key": "story",
			"work_item_id": 900010,
			"comment": {"id": "c-99", "content": "已审批通过"}
		}
	}`)
	echoResp := mustDispatch[extsdk.IngestWebhookResponse](t, conn, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			Headers: map[string]string{
				"X-Lark-Request-Timestamp": ts,
				"X-Lark-Request-Nonce":     nonce,
				"X-Lark-Signature":         signFeishuWebhook(ts, nonce, encryptKey, echoPayload),
			},
			RawBody: echoPayload,
			Secrets: map[string]string{
				"webhook_encrypt_key":        encryptKey,
				"webhook_verification_token": verifyToken,
			},
		},
	})
	if !echoResp.Verified || !echoResp.Ignored || len(echoResp.Records) != 0 {
		t.Fatalf("expected recent writeback comment echo suppressed, got %+v", echoResp)
	}
}

func TestFeishuProjectWritebackNodeTransitionGuardAndComment(t *testing.T) {
	var stateChangeCalls atomic.Int32
	var curState atomic.Value
	curState.Store("state_dev")
	var curStateName atomic.Value
	curStateName.Store("开发中")
	var curUpdated atomic.Int64
	curUpdated.Store(1798175000000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open_api/authen/plugin_token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": 0},
				"data":  map[string]any{"token": "p-tok-wb", "expire_time": 3600},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/create":
			_ = json.NewEncoder(w).Encode(map[string]any{"err_code": 0, "data": 900001})

		case r.Method == http.MethodPut && r.URL.Path == "/open_api/proj_alpha/work_item/story/900001":
			curUpdated.Store(1798176500000)
			_ = json.NewEncoder(w).Encode(map[string]any{"err_code": 0})

		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/story/query":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"err_code": 0,
				"data": []map[string]any{
					{
						"id":                 900001,
						"name":               "实现统一看板同步",
						"work_item_type_key": "story",
						"project_key":        "proj_alpha",
						"work_item_status":   map[string]any{"state_key": curState.Load().(string), "state_name": curStateName.Load().(string)},
						"updated_at":         curUpdated.Load(),
					},
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/story/900001/workflow/query":
			// Legal edge: state_dev -> state_qa ONLY. Direct jump state_dev -> state_done is ILLEGAL!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"err_code": 0,
				"data": map[string]any{
					"workflow_nodes": []map[string]any{
						{"id": "n_dev", "state_key": "state_dev", "name": "开发中", "status": 2},
						{"id": "n_qa", "state_key": "state_qa", "name": "测试中", "status": 1},
						{"id": "n_done", "state_key": "state_done", "name": "已完成", "status": 1},
					},
					"connections": []map[string]any{
						{"source_state_key": "state_dev", "target_state_key": "state_qa", "transition_id": 501},
						{"source_state_key": "state_qa", "target_state_key": "state_done", "transition_id": 502},
					},
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/workflow/story/900001/node/state_change":
			stateChangeCalls.Add(1)
			curState.Store("state_qa")
			curStateName.Store("测试中")
			curUpdated.Store(1798175900000)
			_ = json.NewEncoder(w).Encode(map[string]any{"err_code": 0})

		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/story/900001/comment/create":
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if strings.Contains(reqBody["content"].(string), "fdbase-origin") {
				t.Errorf("comment content must not be polluted with permanent origin tag: %q", reqBody["content"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"err_code": 0, "data": "cmt-fp-77"})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{
		BaseURL:         srv.URL,
		PluginID:        "MII_TEST_01",
		ProjectKey:      "proj_alpha",
		UserKey:         "uk_bot",
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	secrets := map[string]string{"plugin_secret": "meego_secret_wb_999"}

	// 1. Illegal jump (state_dev -> done directly) -> HARD REJECTED, 0 state_change calls!
	illegalResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-illegal",
			ApprovalID:  "appr-fp-illegal",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "transition_node",
			Payload: map[string]any{
				"source_pk":              "900001",
				"work_item_type_key":     "story",
				"target_status_category": "done",
			},
			Secrets: secrets,
		},
	})
	if illegalResp.Status != extsdk.WritebackStatusFailed || illegalResp.ErrorCode != "INVALID_NODE_TRANSITION" {
		t.Fatalf("expected INVALID_NODE_TRANSITION, got %+v", illegalResp)
	}
	if stateChangeCalls.Load() != 0 {
		t.Fatalf("expected 0 state_change calls for illegal jump, got %d", stateChangeCalls.Load())
	}

	// 2. Legal transition (state_dev -> in_review / state_qa) -> probed & executed, returns new ETag!
	legalResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-legal",
			ApprovalID:  "appr-fp-legal",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "transition_node",
			OriginTag:   "fdb-wb-fp-tr1",
			Payload: map[string]any{
				"source_pk":              "900001",
				"work_item_type_key":     "story",
				"target_status_category": "in_review",
			},
			Secrets: secrets,
		},
	})
	if legalResp.Status != extsdk.WritebackStatusSucceeded || legalResp.NewETag == "" {
		t.Fatalf("expected legal node transition succeeded with NewETag, got %+v", legalResp)
	}
	if stateChangeCalls.Load() != 1 {
		t.Fatalf("expected 1 state_change call, got %d", stateChangeCalls.Load())
	}

	// 3. Add comment cleanly without permanent origin tag pollution.
	cmtResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-cmt",
			ApprovalID:  "appr-fp-cmt",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "add_comment",
			OriginTag:   "fdb-wb-fp-c1",
			Payload: map[string]any{
				"source_pk":          "900001",
				"work_item_type_key": "story",
				"content":            "提测检查通过",
			},
			Secrets: secrets,
		},
	})
	if cmtResp.Status != extsdk.WritebackStatusSucceeded || cmtResp.ExternalRef != "cmt-fp-77" {
		t.Fatalf("expected add_comment succeeded, got %+v", cmtResp)
	}

	// 4. create_work_item, stale ETag check, and update_work_item.
	createResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-create",
			ApprovalID:  "appr-fp-create",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "create_work_item",
			OriginTag:   "fdb-wb-fp-cr1",
			Payload:     map[string]any{"work_item_type_key": "story", "title": "新建需求", "priority": "P1"},
			Secrets:     secrets,
		},
	})
	if createResp.Status != extsdk.WritebackStatusSucceeded || createResp.ExternalRef != "900001" || createResp.NewETag == "" {
		t.Fatalf("expected create_work_item succeeded, got %+v", createResp)
	}

	staleUpd := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-stale",
			ApprovalID:  "appr-fp-stale",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "update_work_item",
			IfMatchETag: "fp-wrong-etag",
			Payload:     map[string]any{"source_pk": "900001", "work_item_type_key": "story", "title": "冲突更新"},
			Secrets:     secrets,
		},
	})
	if staleUpd.Status != extsdk.WritebackStatusFailed || staleUpd.ErrorCode != "CONFLICT_STALE_ETAG" {
		t.Fatalf("expected CONFLICT_STALE_ETAG, got %+v", staleUpd)
	}

	okUpd := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-upd",
			ApprovalID:  "appr-fp-upd",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "update_work_item",
			IfMatchETag: createResp.NewETag,
			OriginTag:   "fdb-wb-fp-u1",
			Payload:     map[string]any{"source_pk": "900001", "work_item_type_key": "story", "title": "更新标题", "priority": "P0"},
			Secrets:     secrets,
		},
	})
	if okUpd.Status != extsdk.WritebackStatusSucceeded || okUpd.NewETag == "" || okUpd.NewETag == createResp.NewETag {
		t.Fatalf("expected update_work_item succeeded with fresh ETag, got %+v", okUpd)
	}
}

func TestFeishuProjectSSRFAndZeroSecretLeakage(t *testing.T) {
	dialer := &net.Dialer{Timeout: time.Second}
	safeDial := safeDialContext(dialer, false)

	for _, target := range []string{
		"169.254.169.254:80",
		"127.0.0.1:8080",
		"10.0.0.8:443",
		"192.168.1.1:443",
		"[fd00:ec2::254]:80",
		"metadata.google.internal:80",
		"localhost:8080",
	} {
		if _, err := safeDial(context.Background(), "tcp", target); err == nil {
			t.Fatalf("expected safeDialContext to block %s", target)
		}
	}

	egress := []string{"project.feishu.cn", "open.feishu.cn", "open.larksuite.com"}
	if _, err := validateBaseURL("https://project.feishu.cn", false, egress, "api_base_url"); err != nil {
		t.Fatalf("expected official domain to pass: %v", err)
	}
	if _, err := validateBaseURL("http://project.feishu.cn", false, egress, "api_base_url"); err == nil {
		t.Fatal("expected plaintext http to be rejected")
	}
	if _, err := validateBaseURL("https://evil.example.com", false, egress, "api_base_url"); err == nil {
		t.Fatal("expected out-of-egress domain to be rejected")
	}

	// Secret scrubbing verification on upstream failure.
	secretVal := "meego_super_secret_do_not_leak_987654"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("invalid plugin_secret=" + secretVal + " X-PLUGIN-TOKEN: " + secretVal))
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{
		BaseURL:         srv.URL,
		PluginID:        "MII_TEST_01",
		ProjectKey:      "proj_alpha",
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	raw, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Secrets:     map[string]string{"plugin_secret": secretVal},
		},
	})
	_, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, raw)
	if rpcErr == nil {
		t.Fatal("expected error from 401 upstream")
	}
	if strings.Contains(rpcErr.Message, secretVal) {
		t.Fatalf("plugin_secret leaked into RPC error message: %s", rpcErr.Message)
	}
}

func TestFeishuProjectProxyAwareNoDeadlock(t *testing.T) {
	var proxied atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"err_code":0,"data":[]}`)
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	hc := newHardenedHTTPClient(false, []string{"project.feishu.cn"}, nil)
	req, _ := http.NewRequest(http.MethodGet, "http://project.feishu.cn/open_api/proj/work_item/filter", nil)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("expected outbound request via loopback proxy to succeed without deadlock, got: %v", err)
	}
	_ = resp.Body.Close()
	if proxied.Load() != 1 {
		t.Fatalf("expected 1 proxied request, got %d", proxied.Load())
	}

	badReq, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	if badResp, err := hc.Do(badReq); err == nil {
		_ = badResp.Body.Close()
		t.Fatalf("expected cloud metadata SSRF target to be blocked")
	}
	if proxied.Load() != 1 {
		t.Fatalf("forbidden SSRF target must never hit proxy")
	}
}

func TestFeishuProjectSyncBatch_LookbackAndPinnedMultiPageCursor(t *testing.T) {
	var seenStarts []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open_api/authen/plugin_token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": 0},
				"data":  map[string]any{"token": "p-tok-lb", "expire_time": 3600},
			})
		case "/open_api/proj_alpha/work_item/filter":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if ua, ok := body["updated_at"].(map[string]any); ok {
				if st, ok := ua["start"].(float64); ok {
					seenStarts = append(seenStarts, int64(st))
				}
			}
			pageNum := int(body["page_num"].(float64))
			if pageNum == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"err_code":   0,
					"data":       []map[string]any{{"id": 1, "name": "Newer", "work_item_type_key": "story", "project_key": "proj_alpha", "updated_at": int64(1798176000000)}},
					"pagination": map[string]any{"page_num": 1, "page_size": 1, "total": 2},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"err_code":   0,
				"data":       []map[string]any{{"id": 2, "name": "Older", "work_item_type_key": "story", "project_key": "proj_alpha", "updated_at": int64(1798175500000)}},
				"pagination": map[string]any{"page_num": 2, "page_size": 1, "total": 2},
			})
		}
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{BaseURL: srv.URL, PluginID: "MII_1", ProjectKey: "proj_alpha", AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	baseTS := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	expectedLookbackMS := baseTS.UnixMilli() - 5000

	r1 := mustDispatch[extsdk.SyncBatchResponse](t, conn, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-fp-lb",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      &extsdk.SyncCursor{Column: "updated_at", Value: baseTS.Format(time.RFC3339)},
			BatchSize:   1,
			Secrets:     map[string]string{"plugin_secret": "sec"},
		},
	})
	if !r1.HasMore || r1.NextCursor.Value != baseTS.Format(time.RFC3339) {
		t.Fatalf("expected page 1 pinned cursor value, got %+v", r1.NextCursor)
	}

	r2 := mustDispatch[extsdk.SyncBatchResponse](t, conn, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-fp-lb",
			SpaceSlug:   "eng",
			SourceTable: "feishu_project.work_items",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      r1.NextCursor,
			BatchSize:   1,
			Secrets:     map[string]string{"plugin_secret": "sec"},
		},
	})
	if r2.HasMore || r2.NextCursor.OpaqueToken != "" {
		t.Fatalf("expected final page with empty OpaqueToken, got %+v", r2.NextCursor)
	}
	// Max across page 1 (1798176000000) and page 2 (1798175500000) MUST be page 1's max!
	wantMax := time.UnixMilli(1798176000000).UTC().Format(time.RFC3339)
	if r2.NextCursor.Value != wantMax {
		t.Fatalf("expected global max cursor %q, got %q", wantMax, r2.NextCursor.Value)
	}
	if len(seenStarts) != 2 || seenStarts[0] != expectedLookbackMS || seenStarts[1] != expectedLookbackMS {
		t.Fatalf("expected 5s lookback %d pinned on both pages, got %v", expectedLookbackMS, seenStarts)
	}
}

func TestFeishuProjectAntiLoopGuard_BodyFieldOnlyHumanEditAndTTL(t *testing.T) {
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	var curStateKey atomic.Value
	curStateKey.Store("state_dev")
	var curStateName atomic.Value
	curStateName.Store("开发中")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open_api/authen/plugin_token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": 0},
				"data":  map[string]any{"token": "p-tok-loop", "expire_time": 3600},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/create":
			_ = json.NewEncoder(w).Encode(map[string]any{"err_code": 0, "data": 910001})
		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/story/query":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"err_code": 0,
				"data": []map[string]any{
					{
						"id":                 910001,
						"name":               "双向回环测试需求",
						"work_item_type_key": "story",
						"project_key":        "proj_alpha",
						"work_item_status":   map[string]any{"state_key": curStateKey.Load().(string), "state_name": curStateName.Load().(string)},
						"fields": []map[string]any{
							{"field_key": "description", "field_value": "干净正文"},
							{"field_key": "priority", "field_value": map[string]any{"label": "P1"}},
						},
						"updated_at": int64(1798178000000),
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/story/910001/workflow/query":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"err_code": 0,
				"data": map[string]any{
					"workflow_nodes": []map[string]any{
						{"id": "n_dev", "state_key": "state_dev", "name": "开发中", "status": 2},
						{"id": "n_qa", "state_key": "state_qa", "name": "测试中", "status": 1},
					},
					"connections": []map[string]any{
						{"source_state_key": "state_dev", "target_state_key": "state_qa", "transition_id": 601},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/workflow/story/910001/node/state_change":
			curStateKey.Store("state_qa")
			curStateName.Store("测试中")
			_ = json.NewEncoder(w).Encode(map[string]any{"err_code": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{
		BaseURL:         srv.URL,
		PluginID:        "MII_LOOP",
		ProjectKey:      "proj_alpha",
		AllowCustomBase: true,
		NowFunc:         getNow,
		AntiLoopTTL:     30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	encryptKey := "feishu_loop_key"
	sendWebhook := func(stateKey, stateName, desc string) extsdk.IngestWebhookResponse {
		t.Helper()
		ts := strconv.FormatInt(getNow().Unix(), 10)
		nonce := "n-1"
		rawBody, _ := json.Marshal(map[string]any{
			"header": map[string]any{"event_id": "evt-loop", "event_type": "work_item.updated"},
			"event": map[string]any{
				"project_key":        "proj_alpha",
				"work_item_type_key": "story",
				"work_item": map[string]any{
					"id":                 910001,
					"name":               "双向回环测试需求",
					"work_item_type_key": "story",
					"project_key":        "proj_alpha",
					"work_item_status":   map[string]any{"state_key": stateKey, "state_name": stateName},
					"fields": []map[string]any{
						{"field_key": "description", "field_value": desc},
						{"field_key": "priority", "field_value": "P1"},
					},
					"updated_at": int64(1798178001000),
				},
			},
		})
		return mustDispatch[extsdk.IngestWebhookResponse](t, conn, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
			Request: extsdk.IngestWebhookRequest{
				ConnectorID: "conn-fp-1",
				SpaceSlug:   "eng",
				SourceTable: "feishu_project.work_items",
				Headers: map[string]string{
					"X-Lark-Request-Timestamp": ts,
					"X-Lark-Request-Nonce":     nonce,
					"X-Lark-Signature":         signFeishuWebhook(ts, nonce, encryptKey, rawBody),
				},
				RawBody: rawBody,
				Secrets: map[string]string{"webhook_encrypt_key": encryptKey},
			},
		})
	}

	// 1. Writeback create_work_item -> matching echo suppressed within TTL.
	_ = mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-loop-1",
			ApprovalID:  "appr-fp-loop-1",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "create_work_item",
			Payload:     map[string]any{"work_item_type_key": "story", "title": "双向回环测试需求", "description": "干净正文", "priority": "P1"},
			Secrets:     map[string]string{"plugin_secret": "sec"},
		},
	})

	echo1 := sendWebhook("state_dev", "开发中", "干净正文")
	if !echo1.Verified || !echo1.Ignored || len(echo1.Records) != 0 {
		t.Fatalf("expected create_work_item echo suppressed, got %+v", echo1)
	}

	// 2. Subsequent human edit on the SAME work item MUST NOT be blackholed!
	humanEdit := sendWebhook("state_dev", "开发中", "人类修改了正文")
	if !humanEdit.Verified || humanEdit.Ignored || len(humanEdit.Records) != 1 {
		t.Fatalf("human edit on FDBase-created work item must NOT be blackholed, got %+v", humanEdit)
	}

	// 3. Field-only writeback (transition_node, no body change) -> field-only echo MUST be suppressed!
	_ = mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-loop-2",
			ApprovalID:  "appr-fp-loop-2",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "transition_node",
			Payload:     map[string]any{"source_pk": "910001", "work_item_type_key": "story", "target_status_category": "in_review"},
			Secrets:     map[string]string{"plugin_secret": "sec"},
		},
	})

	fieldEcho := sendWebhook("state_qa", "测试中", "干净正文")
	if !fieldEcho.Verified || !fieldEcho.Ignored || len(fieldEcho.Records) != 0 {
		t.Fatalf("expected field-only transition echo suppressed, got %+v", fieldEcho)
	}

	// 4. Advance clock past 30s TTL -> webhook is no longer suppressed.
	clockMu.Lock()
	curNow = curNow.Add(35 * time.Second)
	clockMu.Unlock()

	afterTTL := sendWebhook("state_qa", "测试中", "干净正文")
	if !afterTTL.Verified || afterTTL.Ignored || len(afterTTL.Records) != 1 {
		t.Fatalf("expected webhook after TTL expiry to be ingested, got %+v", afterTTL)
	}
}

func TestFeishuProjectWriteback_ApprovalIDAndIdempotency(t *testing.T) {
	var createCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open_api/authen/plugin_token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": 0},
				"data":  map[string]any{"token": "p-tok-idem", "expire_time": 3600},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/create":
			createCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"err_code": 0, "data": 920001})
		case r.Method == http.MethodPost && r.URL.Path == "/open_api/proj_alpha/work_item/story/query":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"err_code": 0,
				"data":     []map[string]any{{"id": 920001, "name": "Idem FP", "work_item_type_key": "story", "project_key": "proj_alpha", "updated_at": int64(1798179000000)}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{BaseURL: srv.URL, PluginID: "MII_IDEM", ProjectKey: "proj_alpha", AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// 1. Missing ApprovalID rejected with 0 upstream calls.
	noAppr := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-no-appr",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "create_work_item",
			Payload:     map[string]any{"work_item_type_key": "story", "title": "Blocked"},
			Secrets:     map[string]string{"plugin_secret": "sec"},
		},
	})
	if noAppr.Status != extsdk.WritebackStatusFailed || noAppr.ErrorCode != "APPROVAL_REQUIRED" || createCalls.Load() != 0 {
		t.Fatalf("expected APPROVAL_REQUIRED with 0 calls, got %+v calls=%d", noAppr, createCalls.Load())
	}

	// 2. Duplicate idempotency key returns cached result without calling upstream twice.
	r1 := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-idem-1",
			ApprovalID:  "appr-fp-idem-1",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "create_work_item",
			Payload:     map[string]any{"work_item_type_key": "story", "title": "Idem FP", "idempotency_key": "idem-fp-1"},
			Secrets:     map[string]string{"plugin_secret": "sec"},
		},
	})
	if r1.Status != extsdk.WritebackStatusSucceeded || createCalls.Load() != 1 {
		t.Fatalf("expected first call succeeded with 1 POST, got %+v calls=%d", r1, createCalls.Load())
	}

	r2 := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-fp-idem-1-retry",
			ApprovalID:  "appr-fp-idem-1",
			ConnectorID: "conn-fp-1",
			SpaceSlug:   "eng",
			Operation:   "create_work_item",
			Payload:     map[string]any{"work_item_type_key": "story", "title": "Idem FP", "idempotency_key": "idem-fp-1"},
			Secrets:     map[string]string{"plugin_secret": "sec"},
		},
	})
	if r2.Status != extsdk.WritebackStatusSucceeded || r2.ExternalRef != r1.ExternalRef || createCalls.Load() != 1 {
		t.Fatalf("expected cached response with 1 total POST, got %+v calls=%d", r2, createCalls.Load())
	}
}
