package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
	"github.com/realchendahuang/fdbase/server/pkg/extsdk/wireclient"
)

func TestFeishuDocsConnector_SyncDelta_ResolveACL_And_HealthProbe(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["app_secret"] == "bad-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 10014, "msg": "invalid app_secret"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-feishu-ok"})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/open-apis/wiki/v2/spaces/wiki_sp_1/nodes"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{
							"node_token": "nd_1",
							"obj_token":  "docx_101",
							"obj_type":   "docx",
							"title":      "Q4 OKR Plan",
							"rev":        "v3",
							"updated_at": "2026-12-20T10:00:00Z",
							"media_files": []map[string]any{
								{"file_token": "med_1", "name": "budget.pdf", "mime_type": "application/pdf", "size_bytes": 1024},
							},
						},
						{
							"node_token": "nd_2",
							"obj_token":  "docx_removed",
							"deleted":    true,
						},
					},
					"page_token": "pt_next_2",
					"has_more":   true,
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/docx/v1/documents/docx_101/raw_content":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"content": "# Q4 OKR Plan\n\nShip v0.9.0 KB connectors."},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/drive/v1/permissions/docx_101/members":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"member_type": "openid", "member_id": "ou_alice"},
						{"member_type": "opendepartmentid", "member_id": "od_eng"},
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
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if err := extsdk.ValidateConnectorManifest(conn.ManifestV2()); err != nil {
		t.Fatalf("ValidateConnectorManifest: %v", err)
	}

	ctx := context.Background()

	// 1. Health probe with invalid secret -> reauth_required.
	probeArgs, _ := json.Marshal(extsdk.ConnectorHealthProbeInput{
		Config:  map[string]any{"app_id": "cli_123"},
		Secrets: map[string]string{"app_secret": "bad-secret"},
	})
	invBad, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorHealthProbe, Arguments: probeArgs})
	rawRes, rpcErr := conn.Dispatch(ctx, wireclient.MethodToolInvoke, invBad)
	if rpcErr != nil {
		t.Fatalf("health_probe rpcErr: %v", rpcErr)
	}
	var toolRes extsdk.ToolResult
	_ = json.Unmarshal(rawRes, &toolRes)
	var probeOut extsdk.ConnectorHealthProbeOutput
	_ = json.Unmarshal(toolRes.Data, &probeOut)
	if !probeOut.ReauthRequired || probeOut.Status != extsdk.ConnectorStatusReauthRequired {
		t.Fatalf("expected reauth_required, got %+v", probeOut)
	}

	// 2. Sync delta -> returns doc + AttachmentRef + ACL principals + tombstone + cursor.
	deltaArgs, _ := json.Marshal(extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "engineering",
		RootRef:   "wiki_sp_1",
		Config:    map[string]any{"app_id": "cli_123", "tenant_key": "tk_1"},
		Secrets:   map[string]string{"app_secret": "good-secret"},
	})
	invDelta, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorSyncDelta, Arguments: deltaArgs})
	rawDelta, rpcErr := conn.Dispatch(ctx, wireclient.MethodToolInvoke, invDelta)
	if rpcErr != nil {
		t.Fatalf("sync_delta rpcErr: %v", rpcErr)
	}
	toolRes = extsdk.ToolResult{}
	_ = json.Unmarshal(rawDelta, &toolRes)
	var deltaOut extsdk.ConnectorSyncDeltaOutput
	_ = json.Unmarshal(toolRes.Data, &deltaOut)
	if len(deltaOut.Items) != 1 || len(deltaOut.DeletedExternalIDs) != 1 || deltaOut.NextCursor != "pt_next_2" || !deltaOut.HasMore {
		t.Fatalf("unexpected feishu sync_delta output: %+v", deltaOut)
	}
	if len(deltaOut.Items[0].Attachments) != 1 || len(deltaOut.Items[0].ACLPrincipals) != 2 {
		t.Fatalf("expected 1 attachment + 2 ACL principals, got %+v", deltaOut.Items[0])
	}

	// 3. Resolve ACL -> maps open_id + open_department_id to Feishu provider & tenant_key.
	aclArgs, _ := json.Marshal(extsdk.ConnectorResolveACLInput{
		BindingID:          "b1",
		SpaceSlug:          "engineering",
		ExternalPrincipals: deltaOut.Items[0].ACLPrincipals,
		Config:             map[string]any{"tenant_key": "tk_1"},
	})
	invACL, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorResolveACL, Arguments: aclArgs})
	rawACL, rpcErr := conn.Dispatch(ctx, wireclient.MethodToolInvoke, invACL)
	if rpcErr != nil {
		t.Fatalf("resolve_acl rpcErr: %v", rpcErr)
	}
	toolRes = extsdk.ToolResult{}
	_ = json.Unmarshal(rawACL, &toolRes)
	var aclOut extsdk.ConnectorResolveACLOutput
	_ = json.Unmarshal(toolRes.Data, &aclOut)
	if len(aclOut.Mappings) != 2 || aclOut.Mappings[0].Provider != "feishu" || aclOut.Mappings[0].TenantKey != "tk_1" {
		t.Fatalf("unexpected feishu resolve_acl output: %+v", aclOut)
	}
}

func TestFeishuConnector_RejectsCrossOriginRedirect(t *testing.T) {
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("cross-origin redirect target must never be reached")
		w.WriteHeader(http.StatusOK)
	}))
	defer evilTarget.Close()

	redirectingAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilTarget.URL+"/steal", http.StatusFound)
	}))
	defer redirectingAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         redirectingAPI.URL,
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	probeArgs, _ := json.Marshal(extsdk.ConnectorHealthProbeInput{
		BindingID: "b-redir",
		SpaceSlug: "eng",
		RootRef:   "7289",
		Config:    map[string]any{"app_id": "cli_test"},
		Secrets:   map[string]string{"app_secret": "sec_test"},
	})
	invProbe, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorHealthProbe, Arguments: probeArgs})
	rawProbe, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodToolInvoke, invProbe)
	if rpcErr != nil {
		t.Fatalf("unexpected rpcErr: %v", rpcErr)
	}
	var toolRes extsdk.ToolResult
	_ = json.Unmarshal(rawProbe, &toolRes)
	var probeOut extsdk.ConnectorHealthProbeOutput
	_ = json.Unmarshal(toolRes.Data, &probeOut)
	if probeOut.OK || !strings.Contains(probeOut.Message, "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect rejection, got %+v", probeOut)
	}
}
