package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func TestFeishuBitable_ReconcileStats_And_DiscoverSchemaShadowStats(t *testing.T) {
	fixedNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	var authCalls atomic.Int32
	var receivedAppSecret string

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			authCalls.Add(1)
			var body struct {
				AppID     string `json:"app_id"`
				AppSecret string `json:"app_secret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			receivedAppSecret = body.AppSecret
			if body.AppSecret != "vault_secret_top_secret_42" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 10014, "msg": "bad app_secret " + body.AppSecret})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":                0,
				"tenant_access_token": "tok_shadow_secret_abc",
				"expire":              7200,
			})

		case "/open-apis/bitable/v1/apps/bascnShadow/tables":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"table_id": "tblQuotes", "name": "Trade Quotes", "revision": 7},
					},
				},
			})

		case "/open-apis/bitable/v1/apps/bascnShadow/tables/tblQuotes/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Quote Title", "type": 1, "is_primary": true},
						{"field_id": "fld_cust", "field_name": "Customer", "type": 18, "property": map[string]any{"table_id": "tblCust"}},
						{"field_id": "fld_prod", "field_name": "Product", "type": 21, "property": map[string]any{"table_id": "tblProd", "back_field_id": "fld_back"}},
						{"field_id": "fld_margin", "field_name": "Margin Formula", "type": 20, "property": map[string]any{"formula_expression": "({Price}-{Cost})/{Price}"}},
						{"field_id": "fld_lookup", "field_name": "Cust Tier", "type": 19},
						{"field_id": "fld_att", "field_name": "Contract PDF", "type": 17},
					},
				},
			})

		case "/open-apis/bitable/v1/apps/bascnShadow/tables/tblQuotes/records/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"total": 120,
					"items": []map[string]any{
						{
							"record_id": "rec_b",
							"fields": map[string]any{
								"Quote Title": "Quote B",
								"Contract PDF": []any{
									map[string]any{"file_token": "ft_1", "name": "b1.pdf", "type": "application/pdf", "size": float64(128)},
									map[string]any{"file_token": "ft_2", "name": "b2.pdf", "type": "application/pdf", "size": float64(256)},
								},
							},
						},
						{
							"record_id": "rec_a",
							"fields": map[string]any{
								"Quote Title": "Quote A",
								"Contract PDF": []any{
									map[string]any{"file_token": "ft_3", "name": "a1.pdf", "type": "application/pdf", "size": float64(512)},
								},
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

	// 1. connector.discover_schema consumes Vault Secrets, attaches shadow_stats to Tables[0].Metadata["shadow_stats"] AND top-level ShadowStats, and never leaks secrets.
	discParams, _ := json.Marshal(ConnectorDiscoverSchemaParams{
		Request: DiscoverSchemaRequest{
			ConnectorID: "conn_shadow_1",
			SpaceSlug:   "trade",
			SourceURL:   "https://acme.feishu.cn/base/bascnShadow?table=tblQuotes",
			Config:      map[string]any{"app_id": "cli_shadow"},
			Secrets:     map[string]string{"app_secret": "vault_secret_top_secret_42"},
		},
	})
	rawDisc, rpcErr := conn.Dispatch(context.Background(), MethodConnectorDiscoverSchema, discParams)
	if rpcErr != nil {
		t.Fatalf("discover_schema RPC failed: %v", rpcErr)
	}
	if receivedAppSecret != "vault_secret_top_secret_42" {
		t.Fatalf("expected Vault app_secret to be consumed, got %q", receivedAppSecret)
	}
	if strings.Contains(string(rawDisc), "vault_secret_top_secret_42") || strings.Contains(string(rawDisc), "tok_shadow_secret_abc") {
		t.Fatalf("discover_schema response leaked secrets: %s", string(rawDisc))
	}

	var discResp DiscoverSchemaResponse
	if err := json.Unmarshal(rawDisc, &discResp); err != nil {
		t.Fatalf("unmarshal DiscoverSchemaResponse: %v", err)
	}
	if discResp.ShadowStats == nil {
		t.Fatalf("expected top-level shadow_stats in discover_schema response")
	}
	if len(discResp.Tables) != 1 {
		t.Fatalf("expected 1 table, got %d", len(discResp.Tables))
	}
	rawMetaStats, _ := json.Marshal(discResp.Tables[0].Metadata["shadow_stats"])
	var tblStats ShadowStats
	if err := json.Unmarshal(rawMetaStats, &tblStats); err != nil {
		t.Fatalf("unmarshal Tables[0].Metadata.shadow_stats: %v", err)
	}
	if tblStats.RecordCount != 120 ||
		tblStats.FieldCount != 6 ||
		tblStats.RelationFieldCount != 2 ||
		tblStats.FormulaFieldCount != 2 ||
		tblStats.AttachmentCount != 3 ||
		tblStats.SampledRows != 2 ||
		len(tblStats.SampleChecksumSHA256) != 64 ||
		tblStats.SourceAppToken != "bascnShadow" ||
		tblStats.SourceTableID != "tblQuotes" ||
		!tblStats.CollectedAt.Equal(fixedNow) {
		t.Fatalf("unexpected discover_schema shadow_stats: %+v", tblStats)
	}

	// 2. connector.reconcile_stats via direct wire RPC returns isomorphic ShadowStats with identical deterministic checksum.
	recParams, _ := json.Marshal(ConnectorReconcileStatsParams{
		Request: ReconcileStatsRequest{
			ConnectorID: "conn_shadow_1",
			SpaceSlug:   "trade",
			SourceURL:   "https://acme.feishu.cn/base/bascnShadow?table=tblQuotes",
			SampleLimit: 50,
			Config:      map[string]any{"app_id": "cli_shadow"},
			Secrets:     map[string]string{"app_secret": "vault_secret_top_secret_42"},
		},
	})
	rawRec, rpcErr := conn.Dispatch(context.Background(), MethodConnectorReconcileStats, recParams)
	if rpcErr != nil {
		t.Fatalf("reconcile_stats RPC failed: %v", rpcErr)
	}
	if strings.Contains(string(rawRec), "vault_secret_top_secret_42") || strings.Contains(string(rawRec), "tok_shadow_secret_abc") {
		t.Fatalf("reconcile_stats response leaked secrets: %s", string(rawRec))
	}

	// Must unmarshal directly into flat ShadowStats (TakeoverSourceStats contract).
	var flatStats ShadowStats
	if err := json.Unmarshal(rawRec, &flatStats); err != nil {
		t.Fatalf("unmarshal reconcile_stats into ShadowStats: %v", err)
	}
	if flatStats.RecordCount != 120 ||
		flatStats.FieldCount != 6 ||
		flatStats.RelationFieldCount != 2 ||
		flatStats.FormulaFieldCount != 2 ||
		flatStats.AttachmentCount != 3 ||
		flatStats.SampledRows != 2 ||
		flatStats.SampleChecksumSHA256 != tblStats.SampleChecksumSHA256 {
		t.Fatalf("reconcile_stats mismatch: got %+v want %+v", flatStats, tblStats)
	}

	// 3. Also verify tool.invoke path for connector.reconcile_stats.
	toolArgs, _ := json.Marshal(ReconcileStatsRequest{
		SourceTable: "bascnShadow:tblQuotes",
		Config:      map[string]any{"app_id": "cli_shadow"},
		Secrets:     map[string]string{"app_secret": "vault_secret_top_secret_42"},
	})
	invRaw, _ := json.Marshal(extsdk.ToolInvocation{ToolName: MethodConnectorReconcileStats, Arguments: toolArgs})
	rawToolRes, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodToolInvoke, invRaw)
	if rpcErr != nil {
		t.Fatalf("tool.invoke reconcile_stats failed: %v", rpcErr)
	}
	var tr extsdk.ToolResult
	if err := json.Unmarshal(rawToolRes, &tr); err != nil || tr.IsError {
		t.Fatalf("unexpected tool result: %+v err=%v", tr, err)
	}

	// 4. Error path with bad secret must scrub the secret completely from RPC error message.
	badParams, _ := json.Marshal(DiscoverSchemaRequest{
		SourceURL: "https://acme.feishu.cn/base/bascnShadow?table=tblQuotes",
		Config:    map[string]any{"app_id": "cli_shadow"},
		Secrets:   map[string]string{"app_secret": "leaked_wrong_secret_xyz"},
	})
	_, badErr := conn.Dispatch(context.Background(), MethodConnectorDiscoverSchema, badParams)
	if badErr == nil {
		t.Fatalf("expected auth error with wrong app_secret")
	}
	if strings.Contains(badErr.Message, "leaked_wrong_secret_xyz") {
		t.Fatalf("discover_schema error message leaked secret: %q", badErr.Message)
	}
}

func TestFeishuBitable_DiscoverSchemaRequest_ExtsdkV0110SecretsContract(t *testing.T) {
	var req extsdk.DiscoverSchemaRequest = DiscoverSchemaRequest{
		ConnectorID: "conn-feishu-1",
		SpaceSlug:   "trade",
		SourceURL:   "https://acme.feishu.cn/base/bascnShadow?table=tblQuotes",
		Secrets:     map[string]string{"app_secret": "ultra_secret_token_99"},
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("expected valid extsdk.DiscoverSchemaRequest: %v", err)
	}
	sanitized := req.Sanitized()
	if len(sanitized.Secrets) != 0 {
		t.Fatalf("Sanitized() must strip transient Secrets, got %+v", sanitized.Secrets)
	}
	if strings.Contains(req.LogValue().String(), "ultra_secret_token_99") {
		t.Fatalf("LogValue() leaked transient secret: %s", req.LogValue().String())
	}
}
