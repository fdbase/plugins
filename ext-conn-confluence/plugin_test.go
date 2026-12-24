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

func TestConfluenceConnector_CQL_XHTMLToMarkdown_Restrictions_And_Health(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") && r.Header.Get("Authorization") != "Bearer dc-pat-ok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") == "Bearer dc-bad" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/user/current":
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "known", "accountId": "acc_1"})

		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/content/search":
			cql := r.URL.Query().Get("cql")
			if !strings.Contains(cql, `space = "ENG"`) {
				t.Errorf("expected CQL space filter, got %q", cql)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":     "98765",
						"type":   "page",
						"status": "current",
						"title":  "Incident Runbook",
						"_links": map[string]any{"webui": "/spaces/ENG/pages/98765"},
						"version": map[string]any{
							"number": 7,
							"when":   "2026-12-21T14:30:00Z",
						},
						"body": map[string]any{
							"storage": map[string]any{
								"value": `<h1>Incident Runbook</h1><p>Always check <strong>alerts</strong> first.</p><ac:structured-macro ac:name="code"><ac:plain-text-body><![CDATA[kubectl get pods]]></ac:plain-text-body></ac:structured-macro>`,
							},
						},
						"restrictions": map[string]any{
							"read": map[string]any{
								"restrictions": map[string]any{
									"user":  map[string]any{"results": []map[string]any{{"accountId": "acc_alice", "email": "alice@corp.io"}}},
									"group": map[string]any{"results": []map[string]any{{"id": "grp_1", "name": "sre-team"}}},
								},
							},
						},
						"children": map[string]any{
							"attachment": map[string]any{
								"results": []map[string]any{
									{
										"id":         "att_1",
										"title":      "topology.pdf",
										"metadata":   map[string]any{"mediaType": "application/pdf"},
										"extensions": map[string]any{"fileSize": 4096},
										"_links":     map[string]any{"download": "/download/attachments/98765/topology.pdf"},
									},
								},
							},
						},
					},
					{
						"id":     "99999",
						"type":   "page",
						"status": "trashed",
						"title":  "Old Runbook",
					},
				},
				"size":  2,
				"limit": 50,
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

	// 1. Health probe with DC invalid token -> reauth_required.
	probeArgs, _ := json.Marshal(extsdk.ConnectorHealthProbeInput{
		Config:  map[string]any{"deployment_mode": "datacenter"},
		Secrets: map[string]string{"api_token": "dc-bad"},
	})
	invProbe, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorHealthProbe, Arguments: probeArgs})
	rawProbe, _ := conn.Dispatch(ctx, wireclient.MethodToolInvoke, invProbe)
	var tr extsdk.ToolResult
	_ = json.Unmarshal(rawProbe, &tr)
	var probeOut extsdk.ConnectorHealthProbeOutput
	_ = json.Unmarshal(tr.Data, &probeOut)
	if !probeOut.ReauthRequired {
		t.Fatalf("expected reauth_required on 401, got %+v", probeOut)
	}

	// 2. Sync delta with CQL cursor, XHTML->Markdown, restrictions ACL, attachments & tombstone.
	deltaArgs, _ := json.Marshal(extsdk.ConnectorSyncDeltaInput{
		BindingID: "b_conf",
		SpaceSlug: "engineering",
		RootRef:   "ENG",
		Cursor:    "2026-12-01 00:00",
		Config:    map[string]any{"deployment_mode": "cloud", "auth_email": "bot@corp.io"},
		Secrets:   map[string]string{"api_token": "cloud-tok-ok"},
	})
	invDelta, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorSyncDelta, Arguments: deltaArgs})
	rawDelta, rpcErr := conn.Dispatch(ctx, wireclient.MethodToolInvoke, invDelta)
	if rpcErr != nil {
		t.Fatalf("sync_delta rpcErr: %v", rpcErr)
	}
	tr = extsdk.ToolResult{}
	_ = json.Unmarshal(rawDelta, &tr)
	var deltaOut extsdk.ConnectorSyncDeltaOutput
	_ = json.Unmarshal(tr.Data, &deltaOut)
	if len(deltaOut.Items) != 1 || len(deltaOut.DeletedExternalIDs) != 1 || deltaOut.NextCursor != "2026-12-21 14:30" {
		t.Fatalf("unexpected confluence sync_delta: %+v", deltaOut)
	}
	md := deltaOut.Items[0].ContentMarkdown
	if !strings.Contains(md, "# Incident Runbook") || !strings.Contains(md, "**alerts**") || !strings.Contains(md, "kubectl get pods") {
		t.Fatalf("XHTML->Markdown conversion unexpected: %q", md)
	}
	if len(deltaOut.Items[0].Attachments) != 1 || deltaOut.Items[0].Attachments[0].Filename != "topology.pdf" {
		t.Fatalf("expected AttachmentRef topology.pdf, got %+v", deltaOut.Items[0].Attachments)
	}
	if len(deltaOut.Items[0].ACLPrincipals) != 3 {
		t.Fatalf("expected 3 restriction ACL principals (email + user + group), got %v", deltaOut.Items[0].ACLPrincipals)
	}

	// 3. Resolve ACL maps user + group restrictions.
	aclArgs, _ := json.Marshal(extsdk.ConnectorResolveACLInput{
		BindingID:          "b_conf",
		SpaceSlug:          "engineering",
		ExternalPrincipals: deltaOut.Items[0].ACLPrincipals,
	})
	invACL, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorResolveACL, Arguments: aclArgs})
	rawACL, _ := conn.Dispatch(ctx, wireclient.MethodToolInvoke, invACL)
	tr = extsdk.ToolResult{}
	_ = json.Unmarshal(rawACL, &tr)
	var aclOut extsdk.ConnectorResolveACLOutput
	_ = json.Unmarshal(tr.Data, &aclOut)
	if len(aclOut.Mappings) != 3 {
		t.Fatalf("expected 3 ACL mappings, got %+v", aclOut.Mappings)
	}
}
