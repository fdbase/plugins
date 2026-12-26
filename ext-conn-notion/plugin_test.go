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

func TestNotionConnector_ManifestCompliance(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	m := conn.ManifestV2()
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		t.Fatalf("ValidateConnectorManifest: %v", err)
	}
	if m.Version != "0.9.0" {
		t.Fatalf("expected version 0.9.0, got %q", m.Version)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0 license, got %q", m.License)
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("expected complete bilingual en/zh-CN i18n")
	}
	for _, dom := range m.Permissions.EgressDomains {
		if strings.Contains(dom, "*") {
			t.Fatalf("notion egressDomain %q must not use broad wildcards", dom)
		}
	}
}

func TestNotionConnector_RecursiveBlocks_Pagination_Tombstones_And_Health(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ntn_valid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/users/me":
			w.Header().Set("X-RateLimit-Remaining", "85")
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "user", "id": "bot_1"})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":               "page_101",
						"object":           "page",
						"url":              "https://www.notion.so/page_101?token=secret_leak&p=1",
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
					{"id": "blk_file", "type": "file", "file": map[string]any{"name": "../../diagram.png", "file": map[string]any{"url": "https://prod-files-secure.s3.us-west-2.amazonaws.com/bucket/diagram.png?X-Amz-Signature=sig123&X-Amz-Security-Token=tok456&v=1"}}},
					{"id": "blk_ssrf", "type": "file", "file": map[string]any{"name": "meta.json", "external": map[string]any{"url": "http://169.254.169.254/latest/meta-data"}}},
				},
				"has_more": false,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/blk_parent/children":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "blk_child", "type": "paragraph", "paragraph": map[string]any{"rich_text": []map[string]any{{"plain_text": "Recursive nested content"}}}},
					// Cycle back to blk_parent must be ignored cleanly.
					{"id": "blk_parent", "type": "paragraph", "has_children": true, "paragraph": map[string]any{"rich_text": []map[string]any{{"plain_text": "Cycle node"}}}},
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
	defer conn.Close()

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

	okProbe := conn.probeHealth(ctx, extsdk.ConnectorHealthProbeInput{Secrets: map[string]string{"integration_token": "ntn_valid"}})
	if !okProbe.OK || okProbe.RateLimitRemaining != 85 {
		t.Fatalf("expected ok health probe with rate_limit_remaining=85, got %+v", okProbe)
	}

	// 2. Sync delta recursively renders child blocks + sanitized attachments + tombstones + cycle protection.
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
	if err := deltaOut.Validate(); err != nil {
		t.Fatalf("ConnectorSyncDeltaOutput.Validate failed: %v", err)
	}
	if len(deltaOut.Items) != 1 || len(deltaOut.DeletedExternalIDs) != 1 || deltaOut.NextCursor != "cur_notion_2" {
		t.Fatalf("unexpected notion sync_delta: %+v", deltaOut)
	}
	md := deltaOut.Items[0].ContentMarkdown
	if !strings.Contains(md, "# Overview") || !strings.Contains(md, "Recursive nested content") {
		t.Fatalf("expected recursive Markdown rendering, got %q", md)
	}
	if strings.Contains(deltaOut.Items[0].ExternalURL, "secret_leak") || !strings.Contains(deltaOut.Items[0].ExternalURL, "p=1") {
		t.Fatalf("ExternalURL query token not scrubbed: %q", deltaOut.Items[0].ExternalURL)
	}
	if len(deltaOut.Items[0].Attachments) != 1 {
		t.Fatalf("expected exactly 1 safe attachment (SSRF filtered), got %+v", deltaOut.Items[0].Attachments)
	}
	att := deltaOut.Items[0].Attachments[0]
	if strings.Contains(att.Filename, "..") || strings.Contains(att.Filename, "/") {
		t.Fatalf("attachment filename traversal not sanitized: %q", att.Filename)
	}
	// AWS S3 pre-signed auth parameters (X-Amz-Signature / X-Amz-Security-Token) MUST be preserved on StreamURL
	// so S3 downloads do not 403 when no VFS sink is configured, while v=1 is retained.
	if !strings.Contains(att.StreamURL, "X-Amz-Signature=sig123") || !strings.Contains(att.StreamURL, "v=1") {
		t.Fatalf("expected AWS S3 pre-signed auth preserved on StreamURL, got: %q", att.StreamURL)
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
	if err := aclOut.Validate(); err != nil {
		t.Fatalf("ConnectorResolveACLOutput.Validate failed: %v", err)
	}
	if len(aclOut.Mappings) != 1 || aclOut.Mappings[0].Email != "alice@acme.io" {
		t.Fatalf("unexpected notion resolve_acl: %+v", aclOut)
	}
}

func TestNotionConnector_RejectsCrossOriginRedirect_And_ScrubsSecrets(t *testing.T) {
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("cross-origin redirect target must never be reached")
		w.WriteHeader(http.StatusOK)
	}))
	defer evilTarget.Close()

	redirectingAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilTarget.URL+"/steal?access_token=ntn_super_secret", http.StatusFound)
	}))
	defer redirectingAPI.Close()

	conn, err := NewConnector(Config{BaseURL: redirectingAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	probeOut := conn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
		Secrets: map[string]string{"integration_token": "ntn_super_secret"},
	})
	if probeOut.OK || !strings.Contains(probeOut.Message, "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect rejection, got %+v", probeOut)
	}
	if strings.Contains(probeOut.Message, "ntn_super_secret") {
		t.Fatalf("probe message leaked integration_token: %q", probeOut.Message)
	}
}

func TestNotionConnector_SSRFAndEgressFailClosed(t *testing.T) {
	for _, bad := range []string{
		"http://api.notion.com",
		"http://169.254.169.254",
		"https://127.0.0.1",
		"https://evil.example.com",
		"https://user:pass@api.notion.com",
		"https://api.notion.com?api_key=abc",
	} {
		conn, err := NewConnector(Config{BaseURL: bad})
		if err != nil {
			t.Fatalf("NewConnector: %v", err)
		}
		if _, err := conn.resolveBaseURL(); err == nil {
			t.Errorf("expected resolveBaseURL(%q) to fail closed", bad)
		}
		conn.Close()
	}

	for _, raw := range []string{"127.0.0.1", "::1", "10.0.0.5", "169.254.169.254", "100.64.0.1", "::ffff:127.0.0.1", "fd00:ec2::254"} {
		if !isBlockedIP(netip.MustParseAddr(raw)) {
			t.Errorf("expected %s to be blocked", raw)
		}
	}
	dialFn := safeDialContext(&net.Dialer{Timeout: time.Second}, false)
	for _, target := range []string{"127.0.0.1:443", "169.254.169.254:80", "localhost:443", "metadata.google.internal:80"} {
		if _, err := dialFn(context.Background(), "tcp", target); err == nil {
			t.Errorf("expected safeDialContext(%q) to block", target)
		}
	}
}

func TestNotionConnector_RateLimitRetry_StalledCursor_And_BoundedBody(t *testing.T) {
	var hits atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/users/me":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/v1/search":
			if hits.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results":     []map[string]any{},
				"next_cursor": "stalled_cur",
				"has_more":    true,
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
	defer conn.Close()

	probe := conn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
		Secrets: map[string]string{"integration_token": "ntn_ok"},
	})
	if probe.OK || probe.RateLimitRemaining != 0 || probe.RateLimitResetAt == nil {
		t.Fatalf("expected 429 probe rate-limit metadata, got %+v", probe)
	}

	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "product",
		RootRef:   "ws",
		Cursor:    "stalled_cur",
		Secrets:   map[string]string{"integration_token": "ntn_ok"},
	})
	if err != nil {
		t.Fatalf("expected 429 retry to succeed, got %v", err)
	}
	if out.HasMore || out.NextCursor != "" {
		t.Fatalf("expected stalled cursor guard to clear has_more/next_cursor, got %+v", out)
	}

	if _, err := readBoundedBody(bytes.NewReader(make([]byte, 513)), 512); err == nil {
		t.Fatalf("expected readBoundedBody to reject oversized body")
	}
}

func TestNotionConnector_ConcurrentPages_PreserveOrder(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "pg-1", "object": "page", "title": []map[string]any{{"plain_text": "Page One"}}},
					{"id": "pg-2", "object": "page", "title": []map[string]any{{"plain_text": "Page Two"}}},
					{"id": "pg-3", "object": "page", "title": []map[string]any{{"plain_text": "Page Three"}}},
					{"id": "pg-4", "object": "page", "title": []map[string]any{{"plain_text": "Page Four"}}},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/v1/blocks/"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/blocks/"), "/children")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": "b-" + id, "type": "paragraph", "paragraph": map[string]any{
						"rich_text": []map[string]any{{"plain_text": "body-"}, {"plain_text": id}},
					}},
				},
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
	defer conn.Close()

	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b-order",
		SpaceSlug: "kb",
		RootRef:   "ws",
		Secrets:   map[string]string{"integration_token": "ntn_secret"},
	})
	if err != nil || len(out.Items) != 4 {
		t.Fatalf("syncDelta failed: (%+v, %v)", out, err)
	}
	for i, wantID := range []string{"pg-1", "pg-2", "pg-3", "pg-4"} {
		if out.Items[i].ExternalID != wantID || out.Items[i].ContentMarkdown != "body-"+wantID {
			t.Fatalf("item[%d] = %+v, want %s", i, out.Items[i], wantID)
		}
	}
}

func BenchmarkNotion_ScrubSecrets(b *testing.B) {
	secrets := []string{"ntn_super_secret_token_123"}
	msg := "notion api HTTP 503 service unavailable"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = scrubSecrets(msg, secrets...)
	}
}
