package main

import (
	"bytes"
	"context"
	"encoding/base64"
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

func TestConfluenceConnector_ManifestCompliance(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	m := conn.ManifestV2()
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		t.Fatalf("ValidateConnectorManifest: %v", err)
	}
	if m.Version != "0.8.1" {
		t.Fatalf("expected version 0.8.1, got %q", m.Version)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0 license, got %q", m.License)
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("expected complete bilingual en/zh-CN i18n")
	}
	for _, dom := range m.Permissions.EgressDomains {
		if err := extsdk.ValidateEgressDomainPattern(dom); err != nil {
			t.Fatalf("invalid egressDomain %q: %v", dom, err)
		}
	}
}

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
			w.Header().Set("X-RateLimit-Remaining", "77")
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
						"_links": map[string]any{"webui": "/spaces/ENG/pages/98765?token=leak_me&view=full"},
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
										"title":      "../topology.pdf",
										"metadata":   map[string]any{"mediaType": "application/pdf"},
										"extensions": map[string]any{"fileSize": 4096},
										"_links":     map[string]any{"download": "/download/attachments/98765/topology.pdf?api_key=secret123&version=2"},
									},
									{
										"id":     "att_proto_rel",
										"title":  "evil.pdf",
										"_links": map[string]any{"download": "//evil.example.com/steal.pdf"},
									},
									{
										"id":     "att_ssrf",
										"title":  "meta.txt",
										"_links": map[string]any{"download": "http://169.254.169.254/latest/meta-data/"},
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
	defer conn.Close()

	ctx := context.Background()

	// 1. Health probe with DC invalid token -> reauth_required; valid token -> ok + header rate limit.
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
	okProbe := conn.probeHealth(ctx, extsdk.ConnectorHealthProbeInput{
		Config:  map[string]any{"deployment_mode": "datacenter"},
		Secrets: map[string]string{"api_token": "dc-pat-ok"},
	})
	if !okProbe.OK || okProbe.RateLimitRemaining != 77 {
		t.Fatalf("expected ok probe with rate_limit_remaining=77, got %+v", okProbe)
	}

	// 2. Sync delta with CQL cursor, XHTML->Markdown, restrictions ACL, sanitized attachments & tombstone.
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
	if err := deltaOut.Validate(); err != nil {
		t.Fatalf("ConnectorSyncDeltaOutput.Validate failed: %v", err)
	}
	if len(deltaOut.Items) != 1 || len(deltaOut.DeletedExternalIDs) != 1 || deltaOut.NextCursor != "2026-12-21 14:30" {
		t.Fatalf("unexpected confluence sync_delta: %+v", deltaOut)
	}
	md := deltaOut.Items[0].ContentMarkdown
	if !strings.Contains(md, "# Incident Runbook") || !strings.Contains(md, "**alerts**") || !strings.Contains(md, "kubectl get pods") {
		t.Fatalf("XHTML->Markdown conversion unexpected: %q", md)
	}
	if strings.Contains(deltaOut.Items[0].ExternalURL, "leak_me") || !strings.Contains(deltaOut.Items[0].ExternalURL, "view=full") {
		t.Fatalf("ExternalURL query token not scrubbed: %q", deltaOut.Items[0].ExternalURL)
	}
	if len(deltaOut.Items[0].Attachments) != 1 {
		t.Fatalf("expected exactly 1 safe attachment (protocol-relative & SSRF filtered), got %+v", deltaOut.Items[0].Attachments)
	}
	att := deltaOut.Items[0].Attachments[0]
	if strings.Contains(att.Filename, "..") || strings.Contains(att.Filename, "/") {
		t.Fatalf("attachment filename traversal not sanitized: %q", att.Filename)
	}
	if strings.Contains(att.StreamURL, "secret123") || !strings.Contains(att.StreamURL, "version=2") {
		t.Fatalf("attachment URL api_key not scrubbed: %q", att.StreamURL)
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
	if err := aclOut.Validate(); err != nil {
		t.Fatalf("ConnectorResolveACLOutput.Validate failed: %v", err)
	}
	if len(aclOut.Mappings) != 3 {
		t.Fatalf("expected 3 ACL mappings, got %+v", aclOut.Mappings)
	}
}

func TestConfluenceConnector_RejectsCrossOriginRedirect_And_ScrubsBasicSecret(t *testing.T) {
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("cross-origin redirect target must never be reached")
		w.WriteHeader(http.StatusOK)
	}))
	defer evilTarget.Close()

	basicB64 := base64.StdEncoding.EncodeToString([]byte("bot@corp.io:super_secret_pat"))
	redirectingAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilTarget.URL+"/steal?pat=super_secret_pat", http.StatusFound)
	}))
	defer redirectingAPI.Close()

	conn, err := NewConnector(Config{BaseURL: redirectingAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	probeOut := conn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
		Config:  map[string]any{"deployment_mode": "cloud", "auth_email": "bot@corp.io"},
		Secrets: map[string]string{"api_token": "super_secret_pat"},
	})
	if probeOut.OK || !strings.Contains(probeOut.Message, "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect rejection, got %+v", probeOut)
	}
	if strings.Contains(probeOut.Message, "super_secret_pat") || strings.Contains(probeOut.Message, basicB64) {
		t.Fatalf("probe message leaked secret: %q", probeOut.Message)
	}
}

func TestConfluenceConnector_SSRFAndEgressFailClosed(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	for _, bad := range []string{
		"http://acme.atlassian.net/wiki",
		"http://169.254.169.254/wiki",
		"https://127.0.0.1/wiki",
		"https://evil.example.com/wiki",
		"https://user:pass@acme.atlassian.net/wiki",
		"https://acme.atlassian.net/wiki?token=abc",
	} {
		if _, err := conn.resolveBaseURL(map[string]any{"base_url": bad}); err == nil {
			t.Errorf("expected resolveBaseURL(%q) to fail closed", bad)
		}
	}
	if got, err := conn.resolveBaseURL(map[string]any{"base_url": "https://acme.atlassian.net/wiki/"}); err != nil || got != "https://acme.atlassian.net/wiki" {
		t.Fatalf("expected valid https atlassian URL, got %q err=%v", got, err)
	}

	for _, raw := range []string{"127.0.0.1", "::1", "10.0.0.1", "172.16.0.1", "192.168.0.1", "169.254.169.254", "100.64.0.1", "::ffff:169.254.169.254", "fd00:ec2::254"} {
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

func TestConfluenceConnector_RateLimitRetry_CQLSanitization_And_StalledPagination(t *testing.T) {
	var hits atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/user/current":
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/rest/api/content/search":
			if hits.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			cql := r.URL.Query().Get("cql")
			if strings.ContainsAny(cql, "\\'\n\r") {
				t.Errorf("CQL injection characters not sanitized: %q", cql)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":      "101",
						"status":  "current",
						"title":   "../Escape",
						"version": map[string]any{"number": 1, "when": "2026-12-01T00:00:00Z"},
					},
				},
				"_links": map[string]any{"next": "/rest/api/content/search?start=50"},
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
		Config:  map[string]any{"deployment_mode": "datacenter"},
		Secrets: map[string]string{"api_token": "dc-pat-ok"},
	})
	if probe.OK || probe.RateLimitRemaining != 0 || probe.RateLimitResetAt == nil {
		t.Fatalf("expected 429 probe rate-limit metadata, got %+v", probe)
	}

	// CQL injection + path traversal + stalled cursor (same timestamp as input cursor).
	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "eng",
		RootRef:   `../ENG\" OR 1=1`,
		Cursor:    "2026-12-01 00:00",
		Config:    map[string]any{"deployment_mode": "datacenter"},
		Secrets:   map[string]string{"api_token": "dc-pat-ok"},
	})
	if err != nil {
		t.Fatalf("expected 429 retry to succeed, got %v", err)
	}
	if out.HasMore {
		t.Fatalf("expected stalled cursor guard to clear has_more, got %+v", out)
	}
	if len(out.Items) != 1 || strings.Contains(out.Items[0].RelPath, "..") {
		t.Fatalf("expected sanitized RelPath without traversal, got %+v", out.Items)
	}

	if _, err := readBoundedBody(bytes.NewReader(make([]byte, 257)), 256); err == nil {
		t.Fatalf("expected readBoundedBody to reject oversized payload")
	}
}

func BenchmarkConfluence_XHTMLStorageToMarkdown(b *testing.B) {
	plain := "Plain text confluence note without HTML tags."
	rich := `<h1>Release Runbook</h1><p>Check <strong>production</strong> <a href="https://example.atlassian.net/wiki/1">dashboard</a> and run <code>make verify</code>.</p><ac:structured-macro ac:name="code"><ac:plain-text-body><![CDATA[go test -race ./...]]></ac:plain-text-body></ac:structured-macro><ul><li>Item &amp; Check</li></ul>`
	b.Run("plain_fastpath", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = XHTMLStorageToMarkdown(plain)
		}
	})
	b.Run("rich_xhtml", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = XHTMLStorageToMarkdown(rich)
		}
	})
}

func BenchmarkConfluence_ScrubSecrets(b *testing.B) {
	secrets := []string{"ATATT3x_super_secret_confluence_token"}
	msg := "confluence api HTTP 503 service unavailable"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = scrubSecrets(msg, secrets...)
	}
}
