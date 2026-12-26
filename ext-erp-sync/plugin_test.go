package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"github.com/fdbase/plugins/internal/appstorekit"
)

func testERPTenantCtx() context.Context {
	return appstorekit.WithTenant(context.Background(), appstorekit.TenantScope{
		OrgID:   "org_erp_demo",
		SpaceID: "finance",
	})
}

func testAdminPrincipal(userID string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      "org_erp_demo",
		Role:       extsdk.RoleAdmin,
		SpaceSlug:  "finance",
		SpaceRoles: map[string]string{"finance": "admin"},
	}
}

func invokeWireTool(t *testing.T, p *Plugin, principal extsdk.Principal, toolName string, args map[string]any) map[string]any {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal tool args: %v", err)
	}
	params, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Principal: principal,
		Arguments: rawArgs,
	})
	if err != nil {
		t.Fatalf("marshal tool params: %v", err)
	}
	raw, rpcErr := p.Dispatch(context.Background(), wireclient.MethodToolInvoke, params)
	if rpcErr != nil {
		t.Fatalf("tool %s RPC error: code=%d msg=%s", toolName, rpcErr.Code, rpcErr.Message)
	}
	var res extsdk.ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool %s returned error: %s", toolName, res.Content)
	}
	var out map[string]any
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatalf("unmarshal tool data map: %v", err)
	}
	return out
}

func TestKingdeeK3Cloud_MockHTTP_IncrementalSyncAndCentMath(t *testing.T) {
	var loginCalls atomic.Int32
	var queryCalls atomic.Int32
	var batchNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "LoginByAppSecret"):
			loginCalls.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["appSecret"] != "kd_super_secret_999" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"LoginResultType": 1,
				"KDSVCSessionId":  "sess_kd_001",
			})
		case strings.Contains(r.URL.Path, "ExecuteBillQuery"):
			queryCalls.Add(1)
			var req struct {
				Data struct {
					FormId       string `json:"FormId"`
					FieldKeys    string `json:"FieldKeys"`
					FilterString string `json:"FilterString"`
				} `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Data.FormId != "SAL_SaleOrder" {
				t.Errorf("expected FormId SAL_SaleOrder, got %q", req.Data.FormId)
			}
			keys := strings.Split(req.Data.FieldKeys, ",")
			buildRow := func(vals map[string]any) []any {
				row := make([]any, len(keys))
				for i, k := range keys {
					row[i] = vals[k]
				}
				return row
			}
			var matrix [][]any
			if batchNum.Load() == 0 {
				matrix = [][]any{
					buildRow(map[string]any{
						"FID": "1001", "FBillNo": "SO-2026-001", "FCustId.FName": "华东制造集团",
						"FDocumentStatus": "C", "FSettleCurrId": "CNY", "FBillAllAmount": "12,345.67",
						"FQty": 50, "FDate": "2026-12-20", "FModifyDate": "2026-12-20T10:00:00Z",
					}),
					buildRow(map[string]any{
						"FID": "1002", "FBillNo": "SO-2026-002", "FCustId.FName": "星河精密科技",
						"FDocumentStatus": "C", "FSettleCurrId": "CNY", "FBillAllAmount": "88.1",
						"FQty": 10, "FDate": "2026-12-21", "FModifyDate": "2026-12-21T12:00:00Z",
					}),
				}
			} else {
				// Second run returns 1 older (skipped by cursor), 1 unchanged, 1 updated, 1 new.
				matrix = [][]any{
					buildRow(map[string]any{
						"FID": "1001", "FBillNo": "SO-2026-001", "FCustId.FName": "华东制造集团",
						"FDocumentStatus": "C", "FSettleCurrId": "CNY", "FBillAllAmount": "12,345.67",
						"FQty": 50, "FDate": "2026-12-20", "FModifyDate": "2026-12-20T10:00:00Z",
					}),
					buildRow(map[string]any{
						"FID": "1002", "FBillNo": "SO-2026-002", "FCustId.FName": "星河精密科技",
						"FDocumentStatus": "C", "FSettleCurrId": "CNY", "FBillAllAmount": "99.95",
						"FQty": 12, "FDate": "2026-12-21", "FModifyDate": "2026-12-22T08:00:00Z",
					}),
					buildRow(map[string]any{
						"FID": "1003", "FBillNo": "SO-2026-003", "FCustId.FName": "长三角供应链",
						"FDocumentStatus": "C", "FSettleCurrId": "CNY", "FBillAllAmount": "-50.25",
						"FQty": 1, "FDate": "2026-12-22", "FModifyDate": "2026-12-22T09:30:00Z",
					}),
				}
			}
			_ = json.NewEncoder(w).Encode(matrix)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug, err := NewPlugin(Config{
		DevEphemeral:    true,
		SecurityOptions: URLSecurityOptions{AllowTestLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	admin := testAdminPrincipal("usr_admin")

	// 1. Upsert Kingdee connection via wire tool (secret must never echo!)
	connOut := invokeWireTool(t, plug, admin, ToolERPUpsertConnection, map[string]any{
		"name":           "华东金蝶云星空",
		"adapter_kind":   AdapterKingdeeK3Cloud,
		"endpoint_url":   srv.URL,
		"account_id":     "acct_2026",
		"username":       "erp_sync_bot",
		"app_key":        "kd_app_01",
		"app_secret":     "kd_super_secret_999",
		"default_entity": EntityOrders,
	})
	rawConnJSON, _ := json.Marshal(connOut)
	if strings.Contains(string(rawConnJSON), "kd_super_secret_999") {
		t.Fatalf("SECRET LEAK: app_secret leaked in upsert_connection output")
	}
	connID := fmt.Sprint(connOut["connection_id"])
	if connOut["has_secret"] != true || connOut["secret_mask"] != "****_999" {
		t.Fatalf("expected masked secret metadata, got has_secret=%v mask=%v", connOut["has_secret"], connOut["secret_mask"])
	}

	// 2. Test connection
	testOut := invokeWireTool(t, plug, admin, ToolERPTestConnection, map[string]any{
		"connection_id": connID,
	})
	if testOut["ok"] != true {
		t.Fatalf("expected Kingdee test_connection OK, got %+v", testOut)
	}

	// 3. Mandatory dry-run preview -> ZERO mutation proof
	dryOut := invokeWireTool(t, plug, admin, ToolERPSyncRun, map[string]any{
		"connection_id": connID,
		"entity_type":   EntityOrders,
		"dry_run":       true,
	})
	if dryOut["dry_run"] != true || dryOut["created_count"] != float64(2) {
		t.Fatalf("unexpected dry-run report: %+v", dryOut)
	}
	recsAfterDry, _ := plug.Store().ListRecords(testERPTenantCtx(), ListRecordsFilter{ConnectionID: connID})
	if len(recsAfterDry) != 0 {
		t.Fatalf("DRY-RUN VIOLATION: expected 0 persisted records after dry_run, got %d", len(recsAfterDry))
	}
	curAfterDry, _ := plug.Store().GetCursor(testERPTenantCtx(), connID, EntityOrders)
	if curAfterDry != nil {
		t.Fatalf("DRY-RUN VIOLATION: cursor mutated during dry_run: %+v", curAfterDry)
	}

	// 4. Commit first batch
	commit1 := invokeWireTool(t, plug, admin, ToolERPSyncRun, map[string]any{
		"connection_id": connID,
		"entity_type":   EntityOrders,
		"dry_run":       false,
	})
	if commit1["created_count"] != float64(2) || commit1["cursor_after"] != "2026-12-21T12:00:00Z" {
		t.Fatalf("unexpected commit1 report: %+v", commit1)
	}
	recon1 := commit1["reconciliation"].(map[string]any)
	// 12345.67 + 88.10 = 12433.77 -> 1243377 cents
	if int64(recon1["source_amount_cents"].(float64)) != 1243377 {
		t.Fatalf("expected exact integer cents 1243377, got %v", recon1["source_amount_cents"])
	}

	// 5. Incremental second batch: cursor skips 1001, updates 1002, creates 1003
	batchNum.Store(1)
	commit2 := invokeWireTool(t, plug, admin, ToolERPSyncRun, map[string]any{
		"connection_id": connID,
		"entity_type":   EntityOrders,
		"dry_run":       false,
	})
	if commit2["created_count"] != float64(1) || commit2["updated_count"] != float64(1) || commit2["cursor_after"] != "2026-12-22T09:30:00Z" {
		t.Fatalf("unexpected incremental commit2: %+v", commit2)
	}

	// Verify negative cent math & updated record
	recs, _ := plug.Store().ListRecords(testERPTenantCtx(), ListRecordsFilter{ConnectionID: connID})
	if len(recs) != 3 {
		t.Fatalf("expected 3 total records, got %d", len(recs))
	}
	byExt := map[string]SyncedRecord{}
	for _, r := range recs {
		byExt[r.ExternalID] = r
	}
	if byExt["1001"].AmountCents != 1234567 || byExt["1002"].AmountCents != 9995 || byExt["1003"].AmountCents != -5025 {
		t.Fatalf("exact integer cent mismatch: 1001=%d 1002=%d 1003=%d", byExt["1001"].AmountCents, byExt["1002"].AmountCents, byExt["1003"].AmountCents)
	}
	if byExt["1002"].Version != 2 {
		t.Fatalf("expected updated record version=2, got %d", byExt["1002"].Version)
	}
	if loginCalls.Load() < 3 || queryCalls.Load() < 3 {
		t.Fatalf("expected real HTTP calls to mock Kingdee server, got login=%d query=%d", loginCalls.Load(), queryCalls.Load())
	}
}

func TestYonyouYonSuite_HMACAuthAndSync(t *testing.T) {
	const appKey = "yy_app_key_01"
	const appSecret = "yy_hmac_secret_abc"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "getAccessToken"):
			q := r.URL.Query()
			ts := q.Get("timestamp")
			gotSig := q.Get("signature")
			mac := hmac.New(sha256.New, []byte(appSecret))
			mac.Write([]byte("appKey" + appKey + "timestamp" + ts))
			wantSig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
			if gotSig != wantSig {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "00000",
				"data": map[string]any{"access_token": "yy_live_tok_777"},
			})
		case strings.Contains(r.URL.Path, "/digitalModel/receivable/list"):
			if r.URL.Query().Get("access_token") != "yy_live_tok_777" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "200",
				"data": map[string]any{
					"recordList": []map[string]any{
						{
							"id":           "AR-901",
							"code":         "YS-AR-20261201",
							"customerName": "宁波星核装备有限公司",
							"verifyState":  "unverified",
							"oriCurrency":  "CNY",
							"oriSum":       "45600.50",
							"vouchdate":    "2026-12-01",
							"pubts":        "2026-12-15 18:00:00",
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug, err := NewPlugin(Config{
		DevEphemeral:    true,
		SecurityOptions: URLSecurityOptions{AllowTestLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	conn, err := plug.Engine().UpsertConnection(testERPTenantCtx(), UpsertConnectionInput{
		Name:          "用友 YonSuite 财务应收",
		AdapterKind:   AdapterYonyouYonSuite,
		EndpointURL:   srv.URL,
		AppKey:        appKey,
		AppSecret:     appSecret,
		DefaultEntity: EntityReceivables,
	})
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	testRes, err := plug.Engine().TestConnection(testERPTenantCtx(), conn.ConnectionID)
	if err != nil || !testRes.OK {
		t.Fatalf("Yonyou TestConnection failed: err=%v res=%+v", err, testRes)
	}

	rep, err := plug.Engine().RunSync(testERPTenantCtx(), SyncRunInput{
		ConnectionID: conn.ConnectionID,
		EntityType:   EntityReceivables,
		DryRun:       false,
	})
	if err != nil {
		t.Fatalf("Yonyou RunSync failed: %v", err)
	}
	if rep.CreatedCount != 1 || rep.Reconciliation.SourceAmountCents != 4560050 {
		t.Fatalf("unexpected Yonyou sync report: %+v", rep)
	}

	// Re-running with ResetCursor=true and identical data -> unchanged = 1
	rep2, err := plug.Engine().RunSync(testERPTenantCtx(), SyncRunInput{
		ConnectionID: conn.ConnectionID,
		EntityType:   EntityReceivables,
		DryRun:       false,
		ResetCursor:  true,
	})
	if err != nil {
		t.Fatalf("Yonyou RunSync2 failed: %v", err)
	}
	if rep2.UnchangedCount != 1 || rep2.CreatedCount != 0 || rep2.UpdatedCount != 0 {
		t.Fatalf("expected idempotent unchanged=1, got %+v", rep2)
	}
}

func TestConflictDetectionAndResolution_NeverClobbers(t *testing.T) {
	plug, err := NewPlugin(Config{DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	ctx := testERPTenantCtx()
	conn, err := plug.Engine().UpsertConnection(ctx, UpsertConnectionInput{
		Name:          "CSV 增量对账桥",
		AdapterKind:   AdapterMySQLCSVBridge,
		DefaultEntity: EntityInvoices,
	})
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	csvBatch1 := "\uFEFFexternal_id,code,name,currency,amount,quantity,updated_at\n" +
		"INV-01,FP-001,华南客户A,CNY,1000.00,5,2026-12-20T10:00:00Z\n" +
		"INV-02,FP-002,华北客户B,CNY,2500.50,2,2026-12-20T11:00:00Z\n" +
		",FP-BAD,缺少ID行,CNY,100.00,1,2026-12-20T11:30:00Z\n"

	rep1, err := plug.Engine().RunSync(ctx, SyncRunInput{
		ConnectionID: conn.ConnectionID,
		EntityType:   EntityInvoices,
		DryRun:       false,
		CSVData:      csvBatch1,
	})
	if err != nil {
		t.Fatalf("batch1 sync: %v", err)
	}
	if rep1.CreatedCount != 2 || rep1.ErrorCount != 1 || rep1.Status != SyncStatusPartial {
		t.Fatalf("expected 2 created + 1 error row, got %+v", rep1)
	}

	// Simulate local manual edit on INV-01 -> local_modified = true
	rec1, err := plug.Store().GetRecordByExternalID(ctx, conn.ConnectionID, EntityInvoices, "INV-01")
	if err != nil || rec1 == nil {
		t.Fatalf("lookup INV-01 failed")
	}
	localAmt := int64(105000)
	_, err = plug.Store().MarkRecordLocalModified(ctx, rec1.RecordID, map[string]any{"name": "华南客户A（财务已复核）"}, &localAmt, time.Now())
	if err != nil {
		t.Fatalf("MarkRecordLocalModified: %v", err)
	}

	// Incoming batch changes INV-01 (conflict due to local_modified) and replays stale INV-02 (conflict due to timestamp rollback)
	csvBatch2 := "external_id,code,name,currency,amount,quantity,updated_at\n" +
		"INV-01,FP-001,华南客户A（ERP改价）,CNY,1200.00,5,2026-12-21T10:00:00Z\n" +
		"INV-02,FP-002,华北客户B旧版,CNY,2400.00,2,2026-12-19T09:00:00Z\n"

	rep2, err := plug.Engine().RunSync(ctx, SyncRunInput{
		ConnectionID: conn.ConnectionID,
		EntityType:   EntityInvoices,
		DryRun:       false,
		ResetCursor:  true,
		CSVData:      csvBatch2,
	})
	if err != nil {
		t.Fatalf("batch2 sync: %v", err)
	}
	if rep2.ConflictCount != 2 || rep2.UpdatedCount != 0 {
		t.Fatalf("expected 2 conflicts and 0 silent overwrites, got %+v", rep2)
	}

	// Verify local values were NOT clobbered!
	rec1After, _ := plug.Store().GetRecordByID(ctx, rec1.RecordID)
	if rec1After.ConflictState != ConflictPending || rec1After.AmountCents != 105000 || rec1After.ConflictAmountCents != 120000 {
		t.Fatalf("expected preserved local amount 105000 and conflict_amount 120000, got %+v", rec1After)
	}

	// Resolve INV-01 with keep_source
	resolved1, err := plug.Engine().ResolveConflict(ctx, ResolveConflictInput{
		RecordID:   rec1.RecordID,
		Resolution: ResolutionKeepSource,
		ResolvedBy: "usr_cfo",
	})
	if err != nil {
		t.Fatalf("ResolveConflict keep_source: %v", err)
	}
	if resolved1.ConflictState != ConflictNone || resolved1.AmountCents != 120000 || resolved1.Name != "华南客户A（ERP改价）" {
		t.Fatalf("unexpected keep_source result: %+v", resolved1)
	}

	// Resolve INV-02 with keep_local
	rec2, _ := plug.Store().GetRecordByExternalID(ctx, conn.ConnectionID, EntityInvoices, "INV-02")
	resolved2, err := plug.Engine().ResolveConflict(ctx, ResolveConflictInput{
		RecordID:   rec2.RecordID,
		Resolution: ResolutionKeepLocal,
		ResolvedBy: "usr_cfo",
	})
	if err != nil {
		t.Fatalf("ResolveConflict keep_local: %v", err)
	}
	if resolved2.ConflictState != ConflictNone || resolved2.AmountCents != 250050 {
		t.Fatalf("unexpected keep_local result: %+v", resolved2)
	}
}

func TestSecurityRedlines_SSRF_SQLInjection_AndSecretScrubbing(t *testing.T) {
	plug, err := NewPlugin(Config{DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := testERPTenantCtx()

	// 1. SSRF & Cloud Metadata Blocker
	ssrfCases := []struct {
		name string
		kind string
		url  string
	}{
		{"aws_metadata", AdapterKingdeeK3Cloud, "http://169.254.169.254/latest/meta-data"},
		{"aws_ipv6_metadata", AdapterKingdeeK3Cloud, "http://[fd00:ec2::254]/latest/meta-data"},
		{"gcp_metadata", AdapterYonyouYonSuite, "https://metadata.google.internal/computeMetadata/v1/"},
		{"alibaba_metadata", AdapterKingdeeK3Cloud, "http://100.100.100.200/latest/meta-data"},
		{"file_scheme", AdapterKingdeeK3Cloud, "file:///etc/passwd"},
		{"non_https_kingdee", AdapterKingdeeK3Cloud, "http://api.kingdee.com"},
		{"non_https_yonyou", AdapterYonyouYonSuite, "http://open.yonyoucloud.com"},
		{"raw_ip_public_erp", AdapterKingdeeK3Cloud, "https://8.8.8.8/api"},
		{"localhost_erp", AdapterYonyouYonSuite, "https://localhost:8443/api"},
	}
	for _, tc := range ssrfCases {
		t.Run("ssrf_"+tc.name, func(t *testing.T) {
			_, err := plug.Engine().UpsertConnection(ctx, UpsertConnectionInput{
				Name:        tc.name,
				AdapterKind: tc.kind,
				EndpointURL: tc.url,
			})
			if err == nil || !errors.Is(err, ErrSecurityBlocked) {
				t.Fatalf("expected ErrSecurityBlocked for %s (%s), got %v", tc.name, tc.url, err)
			}
		})
	}

	// 2. PostgreSQL DSN SSRF blocker (including localhost, *.localhost, multi-host, and libpq ?host=/?hostaddr= overrides)
	for _, badDSN := range []string{
		"postgres://ro:secret@169.254.169.254:5432/erp",
		"postgresql://ro:secret@metadata.google.internal:5432/erp",
		"postgres://ro:secret@127.0.0.1:5432/erp",
		"postgres://ro:secret@localhost:5432/erp",
		"postgres://ro:secret@db.localhost:5432/erp",
		"postgres://ro:secret@safe.corp.example:5432/erp?host=169.254.169.254",
		"postgres://ro:secret@safe.corp.example:5432/erp?host=/var/run/postgresql",
		"postgres://ro:secret@safe.corp.example:5432/erp?host=localhost",
		"postgres://ro:secret@safe.corp.example:5432/erp?hostaddr=169.254.169.254",
		"postgres://ro:secret@safe.corp.example:5432/erp?hostaddr=127.0.0.1",
		"postgres://ro:secret@safe.corp.example:5432,169.254.169.254:5432/erp",
		"postgres://ro:secret@safe.corp.example:5432,[fd00:ec2::254]:5432/erp",
		"postgres://ro:secret@safe.corp.example:5432/erp?sslkey=/etc/shadow",
		"file:///var/lib/postgresql",
	} {
		if _, err := plug.Engine().UpsertConnection(ctx, UpsertConnectionInput{
			Name:             "bad-pg",
			AdapterKind:      AdapterPostgresReadOnly,
			DSN:              badDSN,
			SourceViewOrForm: "v_erp_orders",
		}); err == nil || !errors.Is(err, ErrSecurityBlocked) {
			t.Fatalf("expected ErrSecurityBlocked for DSN %q, got %v", badDSN, err)
		}
	}

	// 3. Read-only SQL injection / DDL/DML guard
	badSQLIdents := []string{
		"v_orders; DROP TABLE users",
		"v_orders -- comment",
		"v_orders /* block */",
		"DELETE",
		"INSERT",
		"UPDATE",
		"TRUNCATE",
		"ALTER",
		"v_orders UNION SELECT 1",
		"123_starts_with_digit",
		"a.b.c",
	}
	for _, bad := range badSQLIdents {
		if _, err := plug.Engine().UpsertConnection(ctx, UpsertConnectionInput{
			Name:             "sql-inject-test",
			AdapterKind:      AdapterPostgresReadOnly,
			DSN:              "postgres://ro_user:SafePass123@pg-ro.corp.example:5432/erp?sslmode=require",
			SourceViewOrForm: bad,
		}); err == nil || !errors.Is(err, ErrSQLUnsafe) {
			t.Fatalf("expected ErrSQLUnsafe for view %q, got %v", bad, err)
		}
	}

	// Valid read-only Postgres connection passes validation and never leaks DSN!
	pgConn, err := plug.Engine().UpsertConnection(ctx, UpsertConnectionInput{
		Name:             "ERP 只读报表库",
		AdapterKind:      AdapterPostgresReadOnly,
		DatabaseLabel:    "erp_readonly_prod",
		DSN:              "postgres://ro_user:UltraSecretPgPass!88@pg-ro.corp.example:5432/erp?sslmode=require",
		SourceViewOrForm: "analytics.v_erp_orders",
		CursorField:      "updated_at",
		FieldMapping:     map[string]string{"amount": "total_amount", "name": "customer_name"},
	})
	if err != nil {
		t.Fatalf("valid postgres_readonly connection failed: %v", err)
	}
	b, _ := json.Marshal(pgConn)
	if strings.Contains(string(b), "UltraSecretPgPass!88") || strings.Contains(string(b), "pg-ro.corp.example") {
		t.Fatalf("SECRET LEAK: DSN leaked into connection JSON: %s", string(b))
	}

	// 4. ScrubSecrets & prefixed secret keys (access_token, refresh_token, client_secret, kdservice-sessionid)
	leakedErr := "Post \"https://open.yonyoucloud.com/list?access_token=yy_live_tok_98765&refresh_token=ref_abc_555\": connect failed: postgres://admin:TopSecret99@db.internal:5432/app client_secret=cli_sec_444 kdservice-sessionid=sess_kd_999 token=tok_live_12345 Bearer eyJhbGciOiJIUzI1NiJ9"
	scrubbed := ScrubSecrets(leakedErr, "TopSecret99")
	for _, forbidden := range []string{"TopSecret99", "yy_live_tok_98765", "ref_abc_555", "cli_sec_444", "sess_kd_999", "tok_live_12345", "eyJhbGciOiJIUzI1NiJ9"} {
		if strings.Contains(scrubbed, forbidden) {
			t.Fatalf("ScrubSecrets failed to redact %q: %s", forbidden, scrubbed)
		}
	}

	// 5. End-to-end proof: live Yonyou access_token NEVER leaks when FetchBatch hits a transport error
	const liveTok = "yy_dynamic_live_secret_token_XYZ999"
	abortSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "getAccessToken") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "00000",
				"data": map[string]any{"access_token": liveTok},
			})
			return
		}
		// Force transport-level error so net/http returns *url.Error embedding full request URL with ?access_token=...
		hj, ok := w.(http.Hijacker)
		if ok {
			if c, _, err := hj.Hijack(); err == nil {
				_ = c.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer abortSrv.Close()

	plugLoopback, err := NewPlugin(Config{
		DevEphemeral:    true,
		SecurityOptions: URLSecurityOptions{AllowTestLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewPlugin loopback: %v", err)
	}
	defer plugLoopback.Close()

	yyConn, err := plugLoopback.Engine().UpsertConnection(ctx, UpsertConnectionInput{
		Name:          "用友失败脱敏回归",
		AdapterKind:   AdapterYonyouYonSuite,
		EndpointURL:   abortSrv.URL,
		AppKey:        "yy_key",
		AppSecret:     "yy_secret_xyz",
		DefaultEntity: EntityOrders,
	})
	if err != nil {
		t.Fatalf("UpsertConnection yonyou: %v", err)
	}
	_, syncErr := plugLoopback.Engine().RunSync(ctx, SyncRunInput{
		ConnectionID: yyConn.ConnectionID,
		EntityType:   EntityOrders,
		DryRun:       true,
	})
	if syncErr == nil {
		t.Fatalf("expected transport error on hijacked Yonyou list endpoint")
	}
	if strings.Contains(syncErr.Error(), liveTok) || strings.Contains(syncErr.Error(), "yy_secret_xyz") {
		t.Fatalf("SECRET LEAK: dynamic Yonyou access_token leaked in sync error: %s", syncErr.Error())
	}
}

func TestConcurrency_RaceSafety(t *testing.T) {
	plug, err := NewPlugin(Config{DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	ctx := testERPTenantCtx()
	conn, err := plug.Engine().UpsertConnection(ctx, UpsertConnectionInput{
		Name:          "并发压测通道",
		AdapterKind:   AdapterStructuredPayload,
		DefaultEntity: EntityProducts,
	})
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				_, err := plug.Engine().RunSync(ctx, SyncRunInput{
					ConnectionID: conn.ConnectionID,
					EntityType:   EntityProducts,
					DryRun:       i%2 == 0,
					Rows: []map[string]any{
						{
							"external_id": fmt.Sprintf("SKU-%d-%d", worker, i),
							"code":        fmt.Sprintf("P-%d-%d", worker, i),
							"name":        fmt.Sprintf("工业组件 %d-%d", worker, i),
							"currency":    "CNY",
							"amount":      "199.90",
							"quantity":    10,
							"updated_at":  fmt.Sprintf("2026-12-25T10:%02d:%02dZ", worker, i),
						},
					},
				})
				if err != nil {
					t.Errorf("concurrent RunSync failed: %v", err)
				}
				_, _ = plug.Store().ListRecords(ctx, ListRecordsFilter{ConnectionID: conn.ConnectionID})
				_, _ = plug.Store().Summary(ctx)
			}
		}(g)
	}
	wg.Wait()

	recs, err := plug.Store().ListRecords(ctx, ListRecordsFilter{ConnectionID: conn.ConnectionID})
	if err != nil || len(recs) == 0 {
		t.Fatalf("expected synced records after concurrent run, err=%v count=%d", err, len(recs))
	}
}

func TestAllSixWireToolsAndHealthDispatch(t *testing.T) {
	plug, err := NewPlugin(Config{DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. tool.list returns all 6 registered tools
	rawList, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolList, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatalf("tool.list RPC error: %+v", rpcErr)
	}
	var listResp []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &listResp); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(listResp) != 6 {
		t.Fatalf("expected 6 tools from tool.list, got %d", len(listResp))
	}

	// 2. plugin.health reports schema & storage_mode
	rawHealth, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodPluginHealth, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatalf("plugin.health RPC error: %+v", rpcErr)
	}
	var health extsdk.HealthStatus
	if err := json.Unmarshal(rawHealth, &health); err != nil {
		t.Fatalf("unmarshal plugin.health: %v", err)
	}
	if !health.Healthy || health.Details["schema"] != AppERPSyncSchemaName {
		t.Fatalf("unexpected plugin.health: %+v", health)
	}

	// 3. Exercise all 6 tools end-to-end via tool.invoke
	admin := testAdminPrincipal("usr_wire_admin")
	connOut := invokeWireTool(t, plug, admin, ToolERPUpsertConnection, map[string]any{
		"name":           "Wire 演练数据源",
		"adapter_kind":   AdapterStructuredPayload,
		"default_entity": EntityInventory,
	})
	connID := fmt.Sprint(connOut["connection_id"])

	listConns := invokeWireTool(t, plug, admin, ToolERPListConnections, map[string]any{})
	if listConns["count"] != float64(1) {
		t.Fatalf("expected 1 connection, got %+v", listConns)
	}

	testOut := invokeWireTool(t, plug, admin, ToolERPTestConnection, map[string]any{"connection_id": connID})
	if testOut["ok"] != true {
		t.Fatalf("expected test_connection OK, got %+v", testOut)
	}

	_ = invokeWireTool(t, plug, admin, ToolERPSyncRun, map[string]any{
		"connection_id": connID,
		"entity_type":   EntityInventory,
		"dry_run":       false,
		"rows": []map[string]any{
			{"external_id": "STK-1", "code": "MAT-01", "name": "伺服电机", "amount": "1500.00", "quantity": 20, "updated_at": "2026-12-25T09:00:00Z"},
		},
	})

	// Flag conflict using flag_all_updates policy, list conflicted records, and resolve via erp.resolve_conflict tool
	_ = invokeWireTool(t, plug, admin, ToolERPSyncRun, map[string]any{
		"connection_id":   connID,
		"entity_type":     EntityInventory,
		"dry_run":         false,
		"conflict_policy": "flag_all_updates",
		"rows": []map[string]any{
			{"external_id": "STK-1", "code": "MAT-01", "name": "伺服电机", "amount": "1650.00", "quantity": 22, "updated_at": "2026-12-25T10:00:00Z"},
		},
	})

	recsOut := invokeWireTool(t, plug, admin, ToolERPListRecords, map[string]any{
		"connection_id":  connID,
		"conflict_state": ConflictPending,
	})
	if recsOut["count"] != float64(1) {
		t.Fatalf("expected 1 conflicted record, got %+v", recsOut)
	}
	recsArr := recsOut["records"].([]any)
	recID := fmt.Sprint(recsArr[0].(map[string]any)["record_id"])

	resOut := invokeWireTool(t, plug, admin, ToolERPResolveConflict, map[string]any{
		"record_id":  recID,
		"resolution": ResolutionSkip,
		"note":       "等待盘点复核",
	})
	if resOut["conflict_state"] != ConflictNone || resOut["resolution"] != ResolutionSkip {
		t.Fatalf("unexpected resolve_conflict tool output: %+v", resOut)
	}
	if _, hasPayload := resOut["conflict_payload"]; hasPayload {
		t.Fatalf("expected conflict_payload cleared on ResolutionSkip: %+v", resOut)
	}
	if _, hasSHA := resOut["conflict_sha256"]; hasSHA {
		t.Fatalf("expected conflict_sha256 cleared on ResolutionSkip: %+v", resOut)
	}
}

