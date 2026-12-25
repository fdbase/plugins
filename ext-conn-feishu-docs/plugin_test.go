package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func TestFeishuDocsConnector_ManifestCompliance(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	m := conn.ManifestV2()
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		t.Fatalf("ValidateConnectorManifest: %v", err)
	}
	if m.Version != "0.8.2" {
		t.Fatalf("expected version 0.8.2, got %q", m.Version)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0 license, got %q", m.License)
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("expected complete bilingual en/zh-CN i18n, got name=%v desc=%v", m.Name, m.Description)
	}
	if len(m.Permissions.EgressDomains) == 0 {
		t.Fatalf("expected non-empty egressDomains")
	}
	for _, dom := range m.Permissions.EgressDomains {
		if strings.Contains(dom, "*") {
			t.Fatalf("feishu egressDomain %q must not use broad wildcards", dom)
		}
	}
}

func TestFeishuDocsConnector_SyncDelta_ResolveACL_And_HealthProbe(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["app_secret"] == "bad-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 10014, "msg": "invalid app_secret bad-secret Cookie: sid=xyz"})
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
								{"file_token": "med_1", "name": "../budget.pdf", "mime_type": "application/pdf", "size_bytes": 1024},
								{"stream_url": "https://user:pass@open.feishu.cn/files/report.pdf?access_token=topsecret&v=2", "name": "report.pdf", "mime_type": "application/pdf", "size_bytes": 512},
								{"stream_url": "http://169.254.169.254/latest/meta-data/", "name": "ssrf.txt"},
								{"stream_url": "data:text/plain;base64,SGVsbG8=", "name": "inline.txt"},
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
	defer conn.Close()

	ctx := context.Background()

	// 1. Health probe with invalid secret -> reauth_required + secret & cookie scrubbed.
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
	if strings.Contains(probeOut.Message, "bad-secret") || strings.Contains(probeOut.Message, "sid=xyz") {
		t.Fatalf("probe message leaked secret/cookie: %q", probeOut.Message)
	}

	// 2. Sync delta -> returns doc + sanitized AttachmentRefs (SSRF & data: filtered, query token scrubbed) + ACL + tombstone + cursor.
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
	if err := deltaOut.Validate(); err != nil {
		t.Fatalf("ConnectorSyncDeltaOutput.Validate failed: %v", err)
	}
	if len(deltaOut.Items) != 1 || len(deltaOut.DeletedExternalIDs) != 1 || deltaOut.NextCursor != "pt_next_2" || !deltaOut.HasMore {
		t.Fatalf("unexpected feishu sync_delta output: %+v", deltaOut)
	}
	if len(deltaOut.Items[0].Attachments) != 2 || len(deltaOut.Items[0].ACLPrincipals) != 2 {
		t.Fatalf("expected 2 safe attachments + 2 ACL principals, got %+v", deltaOut.Items[0])
	}
	if strings.Contains(deltaOut.Items[0].Attachments[0].Filename, "..") {
		t.Fatalf("attachment filename traversal not sanitized: %q", deltaOut.Items[0].Attachments[0].Filename)
	}
	attURL := deltaOut.Items[0].Attachments[1].StreamURL
	if strings.Contains(attURL, "topsecret") || strings.Contains(attURL, "user:pass") || !strings.Contains(attURL, "v=2") {
		t.Fatalf("attachment URL credentials not scrubbed cleanly: %q", attURL)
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
	if err := aclOut.Validate(); err != nil {
		t.Fatalf("ConnectorResolveACLOutput.Validate failed: %v", err)
	}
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
		http.Redirect(w, r, evilTarget.URL+"/steal?token=leaked", http.StatusFound)
	}))
	defer redirectingAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         redirectingAPI.URL,
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()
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
	if strings.Contains(probeOut.Message, "leaked") || strings.Contains(probeOut.Message, "sec_test") {
		t.Fatalf("redirect error leaked secret: %q", probeOut.Message)
	}
}

func TestFeishuConnector_SSRFAndEgressFailClosed(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	badURLs := []string{
		"http://open.feishu.cn",
		"http://169.254.169.254",
		"https://127.0.0.1:8443",
		"https://evil.example.com",
		"https://user:pass@open.feishu.cn",
		"https://open.feishu.cn?token=abc",
		"https://metadata.google.internal",
	}
	for _, u := range badURLs {
		if _, err := conn.resolveBaseURL(map[string]any{"api_base_url": u}); err == nil {
			t.Errorf("expected resolveBaseURL(%q) to fail closed", u)
		}
	}
	if got, err := conn.resolveBaseURL(map[string]any{"api_base_url": "https://open.larksuite.com/"}); err != nil || got != "https://open.larksuite.com" {
		t.Fatalf("expected allowed https larksuite URL, got %q err=%v", got, err)
	}

	blockedIPs := []string{
		"127.0.0.1", "::1", "10.0.0.1", "172.16.0.1", "192.168.1.10",
		"169.254.169.254", "fe80::1", "fc00::1", "100.64.0.1", "100.100.100.200",
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "fd00:ec2::254", "0.0.0.0",
	}
	for _, raw := range blockedIPs {
		addr := netip.MustParseAddr(raw)
		if !isBlockedIP(addr) {
			t.Errorf("expected isBlockedIP(%s) == true", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		addr := netip.MustParseAddr(raw)
		if isBlockedIP(addr) {
			t.Errorf("expected public IP %s to be allowed", raw)
		}
	}

	dialFn := safeDialContext(&net.Dialer{Timeout: time.Second}, false)
	for _, target := range []string{"127.0.0.1:80", "169.254.169.254:80", "localhost:80", "metadata.google.internal:80"} {
		if _, err := dialFn(context.Background(), "tcp", target); err == nil {
			t.Errorf("expected safeDialContext(%q) to block", target)
		}
	}
}

func TestFeishuConnector_RateLimitRetry_StalledPagination_And_ACLFailClosed(t *testing.T) {
	var attempts atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-retry-ok"})
		case strings.HasPrefix(r.URL.Path, "/open-apis/wiki/v2/spaces/sp_stall/nodes"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items":      []map[string]any{},
					"page_token": "same_cursor",
					"has_more":   true,
				},
			})
		case strings.HasPrefix(r.URL.Path, "/open-apis/wiki/v2/spaces/sp_acl_err/nodes"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{{"node_token": "n1", "obj_token": "d1", "title": "Secret Doc"}},
				},
			})
		case r.URL.Path == "/open-apis/docx/v1/documents/d1/raw_content":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"content": "body"}})
		case r.URL.Path == "/open-apis/drive/v1/permissions/d1/members":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991663, "msg": "permission denied Bearer t-retry-ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// 1. Probe on 429 reports RateLimitRemaining=0 and RateLimitResetAt.
	probeOut := conn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
		Config:  map[string]any{"app_id": "cli_1"},
		Secrets: map[string]string{"app_secret": "sec_1"},
	})
	if probeOut.OK || probeOut.RateLimitRemaining != 0 || probeOut.RateLimitResetAt == nil {
		t.Fatalf("expected 429 rate-limit probe metadata, got %+v", probeOut)
	}

	// 2. Sync retries 429 transparently and stops stalled pagination cursor.
	attempts.Store(0)
	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "eng",
		RootRef:   "sp_stall",
		Cursor:    "same_cursor",
		Config:    map[string]any{"app_id": "cli_1"},
		Secrets:   map[string]string{"app_secret": "sec_1"},
	})
	if err != nil {
		t.Fatalf("expected 429 retry to succeed, got %v", err)
	}
	if out.HasMore || out.NextCursor != "" {
		t.Fatalf("expected stalled pagination guard to clear has_more/next_cursor, got %+v", out)
	}

	// 3. Non-zero API code on ACL endpoint fails closed and scrubs token.
	_, err = conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "eng",
		RootRef:   "sp_acl_err",
		Config:    map[string]any{"app_id": "cli_1"},
		Secrets:   map[string]string{"app_secret": "sec_1"},
	})
	if err == nil {
		t.Fatalf("expected non-zero ACL error code to fail closed")
	}
	if strings.Contains(err.Error(), "t-retry-ok") {
		t.Fatalf("ACL error leaked bearer token: %q", err.Error())
	}

	// 4. Oversized body cap check.
	if _, err := readBoundedBody(bytes.NewReader(make([]byte, 1025)), 1024); err == nil {
		t.Fatalf("expected readBoundedBody to reject oversized payload")
	}
}

func TestFeishuConnector_TokenCache_AndConcurrentNodeOrder(t *testing.T) {
	var tokenFetches atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			tokenFetches.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":                0,
				"tenant_access_token": "t-cached-tok",
				"expire":              7200,
			})
		case strings.HasPrefix(r.URL.Path, "/open-apis/wiki/v2/spaces/sp_batch/nodes"):
			items := []map[string]any{
				{"node_token": "n1", "obj_token": "doc_1", "title": "Doc 1"},
				{"node_token": "n2", "obj_token": "doc_2", "title": "Doc 2"},
				{"node_token": "n3", "obj_token": "doc_3", "title": "Doc 3"},
				{"node_token": "n4", "obj_token": "doc_4", "title": "Doc 4"},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": items}})
		case strings.HasPrefix(r.URL.Path, "/open-apis/docx/v1/documents/"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/open-apis/docx/v1/documents/"), "/raw_content")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"content": "content-" + id}})
		case strings.HasPrefix(r.URL.Path, "/open-apis/drive/v1/permissions/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []map[string]any{}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	in := extsdk.ConnectorSyncDeltaInput{
		BindingID: "b-batch",
		SpaceSlug: "eng",
		RootRef:   "sp_batch",
		Config:    map[string]any{"app_id": "cli_cache"},
		Secrets:   map[string]string{"app_secret": "sec_cache"},
	}
	out1, err := conn.syncDelta(context.Background(), in)
	if err != nil || len(out1.Items) != 4 {
		t.Fatalf("syncDelta 1 failed: (%+v, %v)", out1, err)
	}
	for i, wantID := range []string{"doc_1", "doc_2", "doc_3", "doc_4"} {
		if out1.Items[i].ExternalID != wantID || out1.Items[i].ContentMarkdown != "content-"+wantID {
			t.Fatalf("item[%d] = %+v, want %s", i, out1.Items[i], wantID)
		}
	}
	// Second syncDelta reuses cached tenant token (tokenFetches remains 1).
	if _, err := conn.syncDelta(context.Background(), in); err != nil {
		t.Fatalf("syncDelta 2 failed: %v", err)
	}
	if got := tokenFetches.Load(); got != 1 {
		t.Fatalf("expected 1 cached token fetch across 2 syncs, got %d", got)
	}
	// probeHealth MUST bypass cache and verify live credentials (tokenFetches becomes 2).
	probe := conn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
		Config:  in.Config,
		Secrets: in.Secrets,
	})
	if !probe.OK || tokenFetches.Load() != 2 {
		t.Fatalf("expected live probeHealth (2 token fetches), got probe=%+v fetches=%d", probe, tokenFetches.Load())
	}
}

func BenchmarkFeishu_ScrubSecrets(b *testing.B) {
	secrets := []string{"sec_super_secret_feishu", "t-tenant-access-token-xyz"}
	b.Run("clean", func(b *testing.B) {
		msg := "feishu openapi HTTP 503 service unavailable"
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = scrubSecrets(msg, secrets...)
		}
	})
	b.Run("dirty", func(b *testing.B) {
		msg := "error Authorization: Bearer t-tenant-access-token-xyz at https://u:p@open.feishu.cn/x?token=abc"
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = scrubSecrets(msg, secrets...)
		}
	})
}
