package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func TestM365Connector_ManifestCompliance(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	m := conn.ManifestV2()
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		t.Fatalf("ValidateConnectorManifest: %v", err)
	}
	if m.Slug != "ext-conn-m365" || m.License != "Apache-2.0" {
		t.Fatalf("unexpected manifest identity: slug=%q license=%q", m.Slug, m.License)
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("expected bilingual i18n, got name=%v desc=%v", m.Name, m.Description)
	}
	wantDomains := map[string]bool{
		"graph.microsoft.com":       true,
		"login.microsoftonline.com": true,
	}
	if len(m.Permissions.EgressDomains) != len(wantDomains) {
		t.Fatalf("unexpected egressDomains: %v", m.Permissions.EgressDomains)
	}
	for _, dom := range m.Permissions.EgressDomains {
		if !wantDomains[dom] {
			t.Fatalf("unexpected egressDomain %q", dom)
		}
	}
}

func TestM365Connector_OAuth_DeltaPagination_ACLMirror_And_ScrubSecrets(t *testing.T) {
	var (
		tokenCalls   atomic.Int32
		force401Once atomic.Bool
	)

	var mockAPI *httptest.Server
	mockAPI = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tenant-corp/oauth2/v2.0/token":
			_ = r.ParseForm()
			if r.Form.Get("client_secret") == "bad-secret-value" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_client",
					"error_description": "AADSTS7000215 invalid client_secret bad-secret-value Cookie: fpc=xyz",
				})
				return
			}
			n := tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token_type":   "Bearer",
				"expires_in":   3600,
				"access_token": "m365-token-" + string(rune('0'+n)),
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/drv_main":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "drv_main", "name": "Documents"})

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/sites/site_eng/drive":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "drv_main"})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1.0/drives/drv_main/root"):
			if force401Once.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken","message":"Bearer token expired"}}`))
				return
			}
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer m365-token-") {
				http.Error(w, "missing bearer", http.StatusUnauthorized)
				return
			}
			page := r.URL.Query().Get("page")
			if page == "2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"value": []map[string]any{
						{
							"id":                   "item_md_2",
							"name":                 "runbook.md",
							"size":                 42,
							"eTag":                 `"etag-2"`,
							"webUrl":               "https://contoso.sharepoint.com/sites/eng/runbook.md?access_token=should_strip",
							"lastModifiedDateTime": "2026-12-24T09:00:00Z",
							"file": map[string]any{
								"mimeType": "text/markdown",
							},
							"parentReference": map[string]any{
								"driveId": "drv_main",
								"path":    "/drives/drv_main/root:/Engineering",
							},
						},
					},
					"@odata.deltaLink": mockAPI.URL + "/v1.0/drives/drv_main/root/delta?token=delta_final_99",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":     "folder_1",
						"name":   "Engineering",
						"folder": map[string]any{"childCount": 2},
					},
					{
						"id":                   "item_docx_1",
						"name":                 "Architecture.docx",
						"size":                 20480,
						"eTag":                 `"etag-1"`,
						"webUrl":               "https://contoso.sharepoint.com/sites/eng/Architecture.docx",
						"lastModifiedDateTime": "2026-12-23T08:00:00Z",
						"file": map[string]any{
							"mimeType": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
							"hashes":   map[string]any{"sha256Hash": "AABBCCDD"},
						},
						"parentReference": map[string]any{
							"driveId": "drv_main",
							"path":    "/drives/drv_main/root:/Engineering/Specs",
						},
					},
					{
						"id":      "item_deleted_9",
						"name":    "OldDraft.docx",
						"deleted": map[string]any{"state": "deleted"},
					},
				},
				"@odata.nextLink": mockAPI.URL + "/v1.0/drives/drv_main/root/delta?page=2",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/drv_main/items/item_docx_1/permissions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":    "perm_1",
						"roles": []string{"read"},
						"grantedToV2": map[string]any{
							"user": map[string]any{
								"id":          "aad-u-alice",
								"displayName": "Alice",
								"email":       "Alice@Contoso.com",
							},
						},
					},
					{
						"id":    "perm_2",
						"roles": []string{"write"},
						"grantedToV2": map[string]any{
							"group": map[string]any{
								"id":          "aad-g-eng",
								"displayName": "Engineering",
							},
						},
					},
					{
						"id":    "perm_3",
						"roles": []string{"read"},
						"link": map[string]any{
							"scope": "organization",
							"type":  "view",
						},
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/drv_main/items/item_md_2/permissions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id": "perm_md_1",
						"grantedToIdentitiesV2": []map[string]any{
							{
								"user": map[string]any{"id": "aad-u-bob", "email": "bob@contoso.com"},
							},
						},
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/drv_main/items/item_md_2/content":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Incident Runbook\n\nFollow SRE checklist."))

		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		GraphBaseURL:    mockAPI.URL,
		AuthBaseURL:     mockAPI.URL,
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	ctx := context.Background()
	validCfg := map[string]any{
		"tenant_id": "tenant-corp",
		"client_id": "client-123",
		"site_id":   "site_eng",
		"root_path": "/Engineering",
		"sync_acl":  true,
	}
	validSecrets := map[string]string{
		"client_secret": "real-client-secret-xyz",
	}

	// 1. Health probe with invalid secret -> reauth_required + scrubbed message.
	badProbeArgs, _ := json.Marshal(extsdk.ConnectorHealthProbeInput{
		Config:  map[string]any{"tenant_id": "tenant-corp", "client_id": "client-123"},
		Secrets: map[string]string{"client_secret": "bad-secret-value"},
	})
	badProbeInv, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorHealthProbe, Arguments: badProbeArgs})
	rawBad, rpcErr := conn.Dispatch(ctx, wireclient.MethodToolInvoke, badProbeInv)
	if rpcErr != nil {
		t.Fatalf("dispatch bad probe: %v", rpcErr)
	}
	var badToolRes extsdk.ToolResult
	_ = json.Unmarshal(rawBad, &badToolRes)
	var badProbeOut extsdk.ConnectorHealthProbeOutput
	_ = json.Unmarshal(badToolRes.Data, &badProbeOut)
	if badProbeOut.OK || !badProbeOut.ReauthRequired || badProbeOut.Status != extsdk.ConnectorStatusReauthRequired {
		t.Fatalf("expected reauth_required probe output, got %+v", badProbeOut)
	}
	if strings.Contains(badProbeOut.Message, "bad-secret-value") || strings.Contains(badProbeOut.Message, "fpc=xyz") {
		t.Fatalf("secret leaked in health probe message: %q", badProbeOut.Message)
	}

	// 2. Health probe with valid secret -> ready.
	okProbeOut := conn.probeHealth(ctx, extsdk.ConnectorHealthProbeInput{
		Config: map[string]any{
			"tenant_id": "tenant-corp",
			"client_id": "client-123",
			"drive_id":  "drv_main",
		},
		Secrets: validSecrets,
	})
	if !okProbeOut.OK || okProbeOut.Status != extsdk.ConnectorStatusReady {
		t.Fatalf("expected ready probe output, got %+v", okProbeOut)
	}

	// 3. Sync Delta Page 1 (uses site_id -> drv_main, caches token, returns @odata.nextLink + AttachmentRef + ACLs + deleted tombstone).
	deltaPage1, err := conn.syncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
		RootRef: "site_eng",
		Limit:   50,
		Config:  validCfg,
		Secrets: validSecrets,
	})
	if err != nil {
		t.Fatalf("syncDelta page 1: %v", err)
	}
	if !deltaPage1.HasMore || !strings.Contains(deltaPage1.NextCursor, "page=2") {
		t.Fatalf("expected HasMore=true with nextLink cursor, got hasMore=%v cursor=%q", deltaPage1.HasMore, deltaPage1.NextCursor)
	}
	if len(deltaPage1.DeletedExternalIDs) != 1 || deltaPage1.DeletedExternalIDs[0] != "item_deleted_9" {
		t.Fatalf("expected deleted tombstone item_deleted_9, got %v", deltaPage1.DeletedExternalIDs)
	}
	if len(deltaPage1.Items) != 1 {
		t.Fatalf("expected 1 file item (folder skipped), got %d", len(deltaPage1.Items))
	}
	doc1 := deltaPage1.Items[0]
	if doc1.ExternalID != "item_docx_1" || doc1.RelPath != "Engineering/Specs/Architecture.docx" {
		t.Fatalf("unexpected doc1 metadata: %+v", doc1)
	}
	if doc1.ContentMarkdown != "" {
		t.Fatalf("binary docx must not embed base64 or inline content, got %q", doc1.ContentMarkdown)
	}
	if len(doc1.Attachments) != 1 || !strings.HasSuffix(doc1.Attachments[0].StreamURL, "/v1.0/drives/drv_main/items/item_docx_1/content") {
		t.Fatalf("expected zero-base64 AttachmentRef stream URL, got %+v", doc1.Attachments)
	}
	aclSet := make(map[string]bool)
	for _, p := range doc1.ACLPrincipals {
		aclSet[p] = true
	}
	for _, want := range []string{"ext_user:m365:aad-u-alice", "email:alice@contoso.com", "ext_dept:m365:aad-g-eng", "org:tenant-corp"} {
		if !aclSet[want] {
			t.Fatalf("missing mirrored ACL principal %q in %v", want, doc1.ACLPrincipals)
		}
	}

	// 4. Sync Delta Page 2 with forced 401 once -> auto-refreshes OAuth token and returns @odata.deltaLink.
	force401Once.Store(true)
	deltaPage2, err := conn.syncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
		RootRef: "site_eng",
		Cursor:  deltaPage1.NextCursor,
		Config:  validCfg,
		Secrets: validSecrets,
	})
	if err != nil {
		t.Fatalf("syncDelta page 2: %v", err)
	}
	if deltaPage2.HasMore || !strings.Contains(deltaPage2.NextCursor, "delta_final_99") {
		t.Fatalf("expected HasMore=false with persisted deltaLink, got hasMore=%v cursor=%q", deltaPage2.HasMore, deltaPage2.NextCursor)
	}
	if len(deltaPage2.Items) != 1 || !strings.Contains(deltaPage2.Items[0].ContentMarkdown, "Incident Runbook") {
		t.Fatalf("expected inline markdown text on page 2, got %+v", deltaPage2.Items)
	}
	if strings.Contains(deltaPage2.Items[0].ExternalURL, "access_token") {
		t.Fatalf("expected access_token stripped from ExternalURL, got %q", deltaPage2.Items[0].ExternalURL)
	}
	if tokenCalls.Load() < 2 {
		t.Fatalf("expected OAuth token refresh on 401, got %d token calls", tokenCalls.Load())
	}

	// 5. Reject tampered off-host cursor (SSRF prevention).
	if _, err := conn.syncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
		RootRef: "site_eng",
		Cursor:  "http://169.254.169.254/latest/meta-data/",
		Config:  validCfg,
		Secrets: validSecrets,
	}); err == nil {
		t.Fatalf("expected SSRF tampered cursor to be rejected")
	}

	// 6. Verify connector.resolve_acl mapping.
	aclOut := conn.resolveACL(extsdk.ConnectorResolveACLInput{
		Config: validCfg,
		ExternalPrincipals: []string{
			"ext_user:m365:aad-u-alice",
			"ext_dept:m365:aad-g-eng",
			"email:alice@contoso.com",
			"org:tenant-corp",
		},
	})
	if len(aclOut.Mappings) != 4 {
		t.Fatalf("expected 4 ACL mappings, got %+v", aclOut.Mappings)
	}
	if aclOut.Mappings[0].Provider != "m365" || aclOut.Mappings[0].TenantKey != "tenant-corp" || aclOut.Mappings[1].SubjectType != "department" || aclOut.Mappings[3].SubjectType != "department" {
		t.Fatalf("unexpected ACL mappings: %+v", aclOut.Mappings)
	}
	for i, m := range aclOut.Mappings {
		if err := m.Validate(); err != nil {
			t.Fatalf("ACL mapping %d failed Validate(): %v (%+v)", i, err, m)
		}
	}

	// 7. Concurrent syncDelta calls under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, sErr := conn.syncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
				RootRef: "site_eng",
				Config:  validCfg,
				Secrets: validSecrets,
			}); sErr != nil {
				t.Errorf("concurrent syncDelta failed: %v", sErr)
			}
		}()
	}
	wg.Wait()
}

func TestM365Connector_SecurityGuards(t *testing.T) {
	if !isBlockedIP(netip.MustParseAddr("169.254.169.254")) || !isBlockedIP(netip.MustParseAddr("127.0.0.1")) {
		t.Fatalf("expected metadata and loopback IPs to be blocked")
	}
	if _, err := validateBaseURL("https://evil.example.com", false, []string{"graph.microsoft.com"}, "graph"); err == nil {
		t.Fatalf("expected host outside egressDomains to be rejected")
	}
	clean := scrubSecrets("Bearer tok_xyz client_secret=sec_abc https://u:p@graph.microsoft.com/v1?access_token=qq", "sec_abc", "tok_xyz")
	if strings.Contains(clean, "sec_abc") || strings.Contains(clean, "tok_xyz") || strings.Contains(clean, "u:p@") || strings.Contains(clean, "=qq") {
		t.Fatalf("scrubSecrets leaked credentials: %q", clean)
	}
}
