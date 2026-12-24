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

func TestNotionConnector_RecursiveBlocks_Pagination_Tombstones_And_Health(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ntn_valid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/users/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "user", "id": "bot_1"})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":               "page_101",
						"object":           "page",
						"url":              "https://www.notion.so/page_101",
						"last_edited_time": "2026-12-20T09:00:00Z",
						"shared_emails":    []string{"alice@acme.io"},
						"properties": map[string]any{
							"Name": map[string]any{
								"type":  "title",
								"title": []map[string]any{{"plain_text": "Product Architecture"}},
							},
						},
					},
					{
						"id":       "page_archived",
						"object":   "page",
						"archived": true,
					},
				},
				"next_cursor": "cur_notion_2",
				"has_more":    true,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/page_101/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "blk_h1", "type": "heading_1", "heading_1": map[string]any{"rich_text": []map[string]any{{"plain_text": "Overview"}}}},
					{"id": "blk_parent", "type": "bulleted_list_item", "has_children": true, "bulleted_list_item": map[string]any{"rich_text": []map[string]any{{"plain_text": "Core Pillars"}}}},
					{"id": "blk_file", "type": "file", "file": map[string]any{"name": "diagram.png", "external": map[string]any{"url": "https://api.notion.com/files/diagram.png"}}},
				},
				"has_more": false,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/blk_parent/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "blk_child", "type": "paragraph", "paragraph": map[string]any{"rich_text": []map[string]any{{"plain_text": "Recursive nested content"}}}},
				},
				"has_more": false,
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
	if err := extsdk.ValidateConnectorManifest(conn.ManifestV2()); err != nil {
		t.Fatalf("ValidateConnectorManifest: %v", err)
	}

	ctx := context.Background()

	// 1. Health probe ok vs reauth_required.
	badArgs, _ := json.Marshal(extsdk.ConnectorHealthProbeInput{Secrets: map[string]string{"integration_token": "bad"}})
	badInv, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorHealthProbe, Arguments: badArgs})
	rawBad, _ := conn.Dispatch(ctx, wireclient.MethodToolInvoke, badInv)
	var tr extsdk.ToolResult
	_ = json.Unmarshal(rawBad, &tr)
	var probe extsdk.ConnectorHealthProbeOutput
	_ = json.Unmarshal(tr.Data, &probe)
	if !probe.ReauthRequired {
		t.Fatalf("expected reauth_required on 401, got %+v", probe)
	}

	// 2. Sync delta recursively renders child blocks + attachments + tombstones.
	deltaArgs, _ := json.Marshal(extsdk.ConnectorSyncDeltaInput{
		BindingID: "b_notion",
		SpaceSlug: "product",
		RootRef:   "workspace",
		Secrets:   map[string]string{"integration_token": "ntn_valid"},
	})
	deltaInv, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorSyncDelta, Arguments: deltaArgs})
	rawDelta, rpcErr := conn.Dispatch(ctx, wireclient.MethodToolInvoke, deltaInv)
	if rpcErr != nil {
		t.Fatalf("sync_delta rpcErr: %v", rpcErr)
	}
	tr = extsdk.ToolResult{}
	_ = json.Unmarshal(rawDelta, &tr)
	var deltaOut extsdk.ConnectorSyncDeltaOutput
	_ = json.Unmarshal(tr.Data, &deltaOut)
	if len(deltaOut.Items) != 1 || len(deltaOut.DeletedExternalIDs) != 1 || deltaOut.NextCursor != "cur_notion_2" {
		t.Fatalf("unexpected notion sync_delta: %+v", deltaOut)
	}
	md := deltaOut.Items[0].ContentMarkdown
	if !strings.Contains(md, "# Overview") || !strings.Contains(md, "Recursive nested content") {
		t.Fatalf("expected recursive Markdown rendering, got %q", md)
	}
	if len(deltaOut.Items[0].Attachments) != 1 || deltaOut.Items[0].Attachments[0].Filename != "diagram.png" {
		t.Fatalf("expected AttachmentRef for diagram.png, got %+v", deltaOut.Items[0].Attachments)
	}

	// 3. Resolve ACL maps email principals cleanly.
	aclArgs, _ := json.Marshal(extsdk.ConnectorResolveACLInput{
		BindingID:          "b_notion",
		SpaceSlug:          "product",
		ExternalPrincipals: deltaOut.Items[0].ACLPrincipals,
	})
	aclInv, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorResolveACL, Arguments: aclArgs})
	rawACL, _ := conn.Dispatch(ctx, wireclient.MethodToolInvoke, aclInv)
	tr = extsdk.ToolResult{}
	_ = json.Unmarshal(rawACL, &tr)
	var aclOut extsdk.ConnectorResolveACLOutput
	_ = json.Unmarshal(tr.Data, &aclOut)
	if len(aclOut.Mappings) != 1 || aclOut.Mappings[0].Email != "alice@acme.io" {
		t.Fatalf("unexpected notion resolve_acl: %+v", aclOut)
	}
}
