package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func TestFeishuBitable_PersistentState_RestartAntiLoopAndIdempotency(t *testing.T) {
	var (
		mu             sync.Mutex
		now            = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		createCalls    atomic.Int32
		updateCalls    atomic.Int32
		storedRecField = map[string]any{"Title": "Persisted Deal", "Amount": float64(500)}
	)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok_secret_persist_999", "expire": 7200})
		case "/open-apis/bitable/v1/apps/bascnPersist/tables/tblDeals/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1, "is_primary": true},
						{"field_id": "fld_amt", "field_name": "Amount", "type": 2},
						{"field_id": "fld_mtime", "field_name": "UpdatedAt", "type": 1002},
					},
				},
			})
		case "/open-apis/bitable/v1/apps/bascnPersist/tables/tblDeals/records/batch_create":
			createCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"records": []map[string]any{
						{"record_id": "rec_persist_1", "fields": storedRecField},
					},
				},
			})
		case "/open-apis/bitable/v1/apps/bascnPersist/tables/tblDeals/records/batch_update":
			updateCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"records": []map[string]any{
						{"record_id": "rec_persist_1", "fields": storedRecField},
					},
				},
			})
		case "/open-apis/bitable/v1/apps/bascnPersist/tables/tblDeals/records/batch_get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"records": []map[string]any{
						{
							"record_id": "rec_persist_1",
							"fields": map[string]any{
								"Title":     "Persisted Deal",
								"Amount":    float64(500),
								"UpdatedAt": int64(1766664005000),
							},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	stateDir := t.TempDir()
	newConn := func() *Connector {
		t.Helper()
		c, err := NewConnector(Config{
			BaseURL:         mockAPI.URL,
			AllowCustomBase: true,
			StateDir:        stateDir,
			AntiLoopTTL:     30 * time.Second,
			IdemTTL:         2 * time.Hour,
			DataQPS:         1000,
			MetaQPS:         1000,
			NowFunc:         nowFn,
		})
		if err != nil {
			t.Fatalf("NewConnector: %v", err)
		}
		return c
	}

	// 1. Instance #1 performs writeback and exits (simulated restart).
	conn1 := newConn()
	wbReq := extsdk.WritebackRequest{
		RequestID:  "req_persist_wb_1",
		ApprovalID: "apr_persist_1",
		ConnectorID: "conn_feishu_persist",
		SpaceSlug:  "trade",
		Operation:  "create",
		Payload: map[string]any{
			"app_token": "bascnPersist",
			"table_id":  "tblDeals",
			"config":    map[string]any{"app_id": "cli_persist"},
			"records": []map[string]any{
				{"fields": map[string]any{"Title": "Persisted Deal", "Amount": float64(500)}},
			},
		},
		Secrets: map[string]string{"app_secret": "sec_ultra_secret_value"},
	}
	wbResp1, err := conn1.handleWriteback(context.Background(), extsdk.Principal{UserID: "usr_1"}, wbReq)
	if err != nil {
		t.Fatalf("writeback #1 failed: %v", err)
	}
	if wbResp1.Status != extsdk.WritebackStatusSucceeded {
		t.Fatalf("expected succeeded writeback, got %+v", wbResp1)
	}
	if createCalls.Load() != 1 {
		t.Fatalf("expected 1 batch_create call, got %d", createCalls.Load())
	}
	conn1.Close()

	// Verify atomic snapshot file exists, has no leftover temp files, and leaks zero secrets.
	snapPath := filepath.Join(stateDir, stateSnapshotFilename)
	rawSnap, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("expected state snapshot at %s: %v", snapPath, err)
	}
	if strings.Contains(string(rawSnap), "sec_ultra_secret_value") || strings.Contains(string(rawSnap), "tok_secret_persist_999") {
		t.Fatalf("persisted state snapshot must never contain secrets")
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatalf("readdir stateDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("unexpected leftover temp file %q in stateDir", e.Name())
		}
	}

	// 2. Advance 15s (still within 30s anti-loop window) and boot brand new Instance #2.
	advance(15 * time.Second)
	conn2 := newConn()
	defer conn2.Close()

	// 2a. Idempotent replay of the exact same RequestID after restart must NOT call Feishu again.
	wbResp2, err := conn2.handleWriteback(context.Background(), extsdk.Principal{UserID: "usr_1"}, wbReq)
	if err != nil {
		t.Fatalf("replayed writeback after restart failed: %v", err)
	}
	if wbResp2.Status != extsdk.WritebackStatusSucceeded || wbResp2.ExternalRef != wbResp1.ExternalRef {
		t.Fatalf("replayed writeback mismatch: got %+v want %+v", wbResp2, wbResp1)
	}
	if createCalls.Load() != 1 {
		t.Fatalf("replayed writeback after restart must not duplicate batch_create (calls=%d)", createCalls.Load())
	}

	// 2b. Echoed CDC event within 30s after restart must still be suppressed by persisted antiLoopCache.
	cdcRaw := json.RawMessage(`{
		"schema":"2.0",
		"header":{"event_id":"evt_echo_1","event_type":"drive.file.bitable_record_changed_v1"},
		"event":{
			"file_type":"bitable",
			"file_token":"bascnPersist",
			"table_id":"tblDeals",
			"action_list":[{"record_id":"rec_persist_1","action":"record_edited"}]
		}
	}`)
	cdcOut1, err := conn2.ProcessRecordChangedEvent(context.Background(), ProcessCDCEventInput{
		SpaceSlug: "trade",
		Config:    map[string]any{"app_id": "cli_persist"},
		Secrets:   map[string]string{"app_secret": "sec_ultra_secret_value"},
		Event:     cdcRaw,
	})
	if err != nil {
		t.Fatalf("ProcessRecordChangedEvent after restart failed: %v", err)
	}
	if cdcOut1.SuppressedCount != 1 || len(cdcOut1.UpsertedRecords) != 0 {
		t.Fatalf("expected 30s anti-loop suppression after restart, got suppressed=%d upserted=%d", cdcOut1.SuppressedCount, len(cdcOut1.UpsertedRecords))
	}

	// 3. Advance +20s (total 35s > 30s anti-loop TTL) and boot Instance #3 -> expired anti-loop entry pruned on load.
	advance(20 * time.Second)
	conn3 := newConn()
	defer conn3.Close()

	cdcOut2, err := conn3.ProcessRecordChangedEvent(context.Background(), ProcessCDCEventInput{
		SpaceSlug: "trade",
		Config:    map[string]any{"app_id": "cli_persist"},
		Secrets:   map[string]string{"app_secret": "sec_ultra_secret_value"},
		Event:     cdcRaw,
	})
	if err != nil {
		t.Fatalf("ProcessRecordChangedEvent after TTL expiry failed: %v", err)
	}
	if cdcOut2.SuppressedCount != 0 || len(cdcOut2.UpsertedRecords) != 1 {
		t.Fatalf("expected expired anti-loop entry to be pruned after restart, got suppressed=%d upserted=%d", cdcOut2.SuppressedCount, len(cdcOut2.UpsertedRecords))
	}

	// 4. Advance past IdemTTL (2h) and boot Instance #4 -> expired idemCache entry pruned on load.
	advance(3 * time.Hour)
	conn4 := newConn()
	defer conn4.Close()
	if _, ok := conn4.lookupIdemWriteback("req_persist_wb_1"); ok {
		t.Fatalf("expected expired idemCache entry to be pruned on startup load")
	}
}

func TestFeishuBitable_PersistentState_PartialBatchRecordIdemSurvivesRestart(t *testing.T) {
	var (
		batchCalls atomic.Int32
		totalRows  atomic.Int32
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-partial", "expire": 7200})
		case "/open-apis/bitable/v1/apps/bascnPart/tables/tblBulk/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1, "is_primary": true},
					},
				},
			})
		case "/open-apis/bitable/v1/apps/bascnPart/tables/tblBulk/records/batch_create":
			call := batchCalls.Add(1)
			var body struct {
				Records []map[string]any `json:"records"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			// Fail chunk #2 on the first attempt so chunk #1 (500 rows) is committed while chunk #2 fails.
			if call == 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 1254999, "msg": "transient upstream error"})
				return
			}
			totalRows.Add(int32(len(body.Records)))
			out := make([]map[string]any, len(body.Records))
			for i, rec := range body.Records {
				out[i] = map[string]any{
					"record_id": fmt.Sprintf("rec_c%d_%d", call, i),
					"fields":    rec["fields"],
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"records": out},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	stateDir := t.TempDir()
	records := make([]map[string]any, 505)
	for i := range records {
		records[i] = map[string]any{"fields": map[string]any{"Title": fmt.Sprintf("Row-%03d", i)}}
	}
	req := extsdk.WritebackRequest{
		RequestID:   "req_partial_restart",
		ApprovalID:  "apr_partial",
		ConnectorID: "conn_part",
		SpaceSlug:   "ops",
		Operation:   "batch_create",
		Payload: map[string]any{
			"app_token": "bascnPart",
			"table_id":  "tblBulk",
			"config":    map[string]any{"app_id": "cli_part"},
			"records":   records,
		},
		Secrets: map[string]string{"app_secret": "sec_part"},
	}

	// Attempt 1 on conn1: chunk 1 (500 rows) commits & persists, chunk 2 (5 rows) fails.
	conn1, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		StateDir:        stateDir,
		DataQPS:         1000,
		MetaQPS:         1000,
	})
	if err != nil {
		t.Fatalf("NewConnector #1: %v", err)
	}
	res1, err := conn1.handleWriteback(context.Background(), extsdk.Principal{}, req)
	if err != nil {
		t.Fatalf("attempt 1 error: %v", err)
	}
	if res1.Status != extsdk.WritebackStatusFailed || !res1.Retryable {
		t.Fatalf("expected retryable failure on chunk 2, got %+v", res1)
	}
	conn1.Close()

	// Simulated restart into conn2: retry same RequestID must skip the 500 committed rows and only create the remaining 5!
	conn2, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		StateDir:        stateDir,
		DataQPS:         1000,
		MetaQPS:         1000,
	})
	if err != nil {
		t.Fatalf("NewConnector #2: %v", err)
	}
	defer conn2.Close()

	res2, err := conn2.handleWriteback(context.Background(), extsdk.Principal{}, req)
	if err != nil {
		t.Fatalf("attempt 2 error: %v", err)
	}
	if res2.Status != extsdk.WritebackStatusSucceeded {
		t.Fatalf("expected succeeded retry after restart, got %+v", res2)
	}
	if totalRows.Load() != 505 {
		t.Fatalf("expected exactly 505 total created rows across restart (no duplicates), got %d", totalRows.Load())
	}
}

func TestFeishuBitable_PersistentState_CorruptFileRecoveryAndConcurrentRace(t *testing.T) {
	stateDir := t.TempDir()
	snapPath := filepath.Join(stateDir, stateSnapshotFilename)
	if err := os.WriteFile(snapPath, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatalf("write corrupt snapshot: %v", err)
	}

	conn, err := NewConnector(Config{
		StateDir:    stateDir,
		AntiLoopTTL: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewConnector should recover gracefully from corrupt snapshot: %v", err)
	}
	defer conn.Close()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				rid := fmt.Sprintf("rec_%d_%d", id, i)
				h := fmt.Sprintf("hash_%d_%d", id, i)
				conn.loopGuard.Record(rid, h)
				_ = conn.loopGuard.IsSuppressed(rid, h)
				conn.recordCommittedWrite(fmt.Sprintf("k_%d_%d", id, i), committedWriteRecord{
					RecordID:     rid,
					AntiLoopHash: h,
				})
				_, _ = conn.lookupCommittedWrite(fmt.Sprintf("k_%d_%d", id, i))
			}
		}(g)
	}
	wg.Wait()

	// Snapshot must now be valid healed JSON.
	raw, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("read healed snapshot: %v", err)
	}
	var snap connectorStateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("healed snapshot invalid JSON: %v", err)
	}
	if len(snap.AntiLoopEntries) == 0 || len(snap.RecordIdemCache) == 0 {
		t.Fatalf("expected non-empty healed snapshot entries, got anti_loop=%d record_idem=%d", len(snap.AntiLoopEntries), len(snap.RecordIdemCache))
	}
}
