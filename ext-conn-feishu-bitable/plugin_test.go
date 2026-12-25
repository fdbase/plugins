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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func TestFeishuBitable_ManifestCompliance_AndToolRegistration(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	m := conn.ManifestV2()
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		t.Fatalf("ValidateConnectorManifest: %v", err)
	}
	if m.Slug != "ext-conn-feishu-bitable" {
		t.Fatalf("expected slug ext-conn-feishu-bitable, got %q", m.Slug)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0 license, got %q", m.License)
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("incomplete bilingual i18n: name=%v desc=%v", m.Name, m.Description)
	}
	wantEgress := []string{"open.feishu.cn", "open.larksuite.com"}
	if len(m.Permissions.EgressDomains) != len(wantEgress) {
		t.Fatalf("expected egressDomains %v, got %v", wantEgress, m.Permissions.EgressDomains)
	}
	for i, dom := range wantEgress {
		if m.Permissions.EgressDomains[i] != dom {
			t.Fatalf("egressDomains[%d] = %q, want %q", i, m.Permissions.EgressDomains[i], dom)
		}
	}
	hasTableWrite := false
	for _, sc := range m.Permissions.Scopes {
		if sc == "tables:write" {
			t.Fatalf("manifest scopes must use singular table:write, found plural tables:write")
		}
		if sc == "table:write" {
			hasTableWrite = true
		}
	}
	if !hasTableWrite {
		t.Fatalf("manifest scopes missing table:write: %v", m.Permissions.Scopes)
	}

	rawTools, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list failed: %v", rpcErr)
	}
	var specs []extsdk.ToolSpec
	if err := json.Unmarshal(rawTools, &specs); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	gotNames := make(map[string]bool, len(specs))
	for _, s := range specs {
		gotNames[s.Name] = true
		if s.Name == wireclient.MethodConnectorWriteback {
			if len(s.RequiredScopes) != 1 || s.RequiredScopes[0] != "table:write" {
				t.Fatalf("writeback tool required scopes = %v, want [table:write]", s.RequiredScopes)
			}
		}
	}
	for _, want := range []string{
		extsdk.ToolConnectorHealthProbe,
		extsdk.ToolConnectorSyncDelta,
		extsdk.ToolConnectorResolveACL,
		MethodConnectorDiscoverSchema,
		MethodConnectorReconcileStats,
		wireclient.MethodConnectorSyncBatch,
		wireclient.MethodConnectorWriteback,
		wireclient.MethodConnectorIngestWebhook,
		MethodProcessCDCEvt,
	} {
		if !gotNames[want] {
			t.Errorf("expected tool %q to be registered in tool.list", want)
		}
	}
}

func TestFeishuBitable_SSRF_Redirect_TokenCache_Reauth_ScrubSecrets(t *testing.T) {
	// 1. SSRF & egress domain fail-closed checks.
	prodConn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer prodConn.Close()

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
		if _, err := prodConn.resolveBaseURL(map[string]any{"api_base_url": u}); err == nil {
			t.Errorf("expected resolveBaseURL(%q) to fail closed", u)
		}
	}
	if got, err := prodConn.resolveBaseURL(map[string]any{"api_base_url": "https://open.larksuite.com/"}); err != nil || got != "https://open.larksuite.com" {
		t.Fatalf("expected allowed https larksuite URL, got %q err=%v", got, err)
	}

	blockedIPs := []string{
		"127.0.0.1", "::1", "10.0.0.1", "172.16.0.1", "192.168.1.10",
		"169.254.169.254", "fe80::1", "fc00::1", "100.64.0.1", "100.100.100.200",
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "fd00:ec2::254", "0.0.0.0",
	}
	for _, raw := range blockedIPs {
		if !isBlockedIP(netip.MustParseAddr(raw)) {
			t.Errorf("expected isBlockedIP(%s) == true", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if isBlockedIP(netip.MustParseAddr(raw)) {
			t.Errorf("expected public IP %s to be allowed", raw)
		}
	}

	dialFn := safeDialContext(&net.Dialer{Timeout: time.Second}, false)
	for _, target := range []string{"127.0.0.1:80", "169.254.169.254:80", "localhost:80", "metadata.google.internal:80"} {
		if _, err := dialFn(context.Background(), "tcp", target); err == nil {
			t.Errorf("expected safeDialContext(%q) to block", target)
		}
	}

	// 2. Cross-origin redirect rejection + secret scrubbing.
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("cross-origin redirect target must never be reached")
		w.WriteHeader(http.StatusOK)
	}))
	defer evilTarget.Close()

	redirectingAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilTarget.URL+"/steal?access_token=leaked_tok", http.StatusFound)
	}))
	defer redirectingAPI.Close()

	redirConn, err := NewConnector(Config{BaseURL: redirectingAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer redirConn.Close()

	probe := redirConn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
		Config:  map[string]any{"app_id": "cli_redir"},
		Secrets: map[string]string{"app_secret": "sec_top_secret"},
	})
	if probe.OK || !strings.Contains(probe.Message, "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect rejection, got %+v", probe)
	}
	if strings.Contains(probe.Message, "leaked_tok") || strings.Contains(probe.Message, "sec_top_secret") {
		t.Fatalf("redirect error leaked secret: %q", probe.Message)
	}

	// 3. ReauthRequired codes (10003, 10014, 99991663, 99991664) + 60s early refresh token cache.
	var (
		clockMu    sync.Mutex
		nowTime    = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		tokenCalls atomic.Int32
		injectCode atomic.Int32
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		nowTime = nowTime.Add(d)
		clockMu.Unlock()
	}

	authAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/open-apis/auth/v3/tenant_access_token/internal" {
			http.NotFound(w, r)
			return
		}
		if code := injectCode.Load(); code != 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": code,
				"msg":  "auth error Authorization: Bearer tok_leak Cookie: sid=secret123 sec_auth_99",
			})
			return
		}
		n := tokenCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":                0,
			"tenant_access_token": "t-live-" + string(rune('0'+n)),
			"expire":              120, // 120s -> early refresh at +60s
		})
	}))
	defer authAPI.Close()

	authConn, err := NewConnector(Config{
		BaseURL:         authAPI.URL,
		AllowCustomBase: true,
		NowFunc:         nowFn,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer authConn.Close()

	for _, code := range []int32{10003, 10014, 99991663, 99991664} {
		injectCode.Store(code)
		p := authConn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
			Config:  map[string]any{"app_id": "cli_auth"},
			Secrets: map[string]string{"app_secret": "sec_auth_99"},
		})
		if !p.ReauthRequired || p.Status != extsdk.ConnectorStatusReauthRequired {
			t.Fatalf("code %d: expected ReauthRequired, got %+v", code, p)
		}
		if strings.Contains(p.Message, "tok_leak") || strings.Contains(p.Message, "secret123") || strings.Contains(p.Message, "sec_auth_99") {
			t.Fatalf("code %d: leaked secret in message %q", code, p.Message)
		}
	}

	// Token cache concurrency (singleflight dedupes cold refresh to 1 upstream call) + 60s early refresh check.
	injectCode.Store(0)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, fErr := authConn.fetchTenantAccessToken(context.Background(), authAPI.URL, map[string]any{"app_id": "cli_cache"}, map[string]string{"app_secret": "sec_cache"}, true)
			if fErr != nil || res.Token == "" {
				t.Errorf("concurrent fetchTenantAccessToken failed: %+v %v", res, fErr)
			}
		}()
	}
	wg.Wait()
	initialCalls := tokenCalls.Load()
	if initialCalls != 1 {
		t.Fatalf("expected singleflight to coalesce 16 concurrent cold token refreshes into 1 HTTP call, got %d", initialCalls)
	}

	// At +50s (within 120-60=60s window), cache must hit without HTTP call.
	advanceClock(50 * time.Second)
	res1, err := authConn.fetchTenantAccessToken(context.Background(), authAPI.URL, map[string]any{"app_id": "cli_cache"}, map[string]string{"app_secret": "sec_cache"}, true)
	if err != nil || res1.Token == "" {
		t.Fatalf("cached fetch failed: %v", err)
	}
	if tokenCalls.Load() != initialCalls {
		t.Fatalf("expected cache hit at +50s, calls grew %d -> %d", initialCalls, tokenCalls.Load())
	}

	// At +61s (past 60s early refresh boundary), must refresh token.
	advanceClock(11 * time.Second)
	res2, err := authConn.fetchTenantAccessToken(context.Background(), authAPI.URL, map[string]any{"app_id": "cli_cache"}, map[string]string{"app_secret": "sec_cache"}, true)
	if err != nil || res2.Token == "" {
		t.Fatalf("early refresh fetch failed: %v", err)
	}
	if tokenCalls.Load() != initialCalls+1 {
		t.Fatalf("expected early refresh at +61s, calls=%d want %d", tokenCalls.Load(), initialCalls+1)
	}

	// Oversized response body guard.
	if _, err := readBoundedBody(bytes.NewReader(make([]byte, 2049)), 2048); err == nil {
		t.Fatalf("expected readBoundedBody to reject oversized body")
	}
}

func TestFeishuBitable_RateLimit_DualBuckets_429_And_99991400(t *testing.T) {
	// Verify default conservative dual QPS caps: 15 QPS data / 8 QPS meta.
	defaultConn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer defaultConn.Close()
	if defaultConn.dataLimiter.Rate() != 15.0 {
		t.Fatalf("expected dataLimiter 15 QPS, got %v", defaultConn.dataLimiter.Rate())
	}
	if defaultConn.metaLimiter.Rate() != 8.0 {
		t.Fatalf("expected metaLimiter 8 QPS, got %v", defaultConn.metaLimiter.Rate())
	}
	if defaultConn.dataLimiter.Rate()+defaultConn.dataLimiter.Burst() > 20.0 {
		t.Fatalf("dataLimiter 1s burst ceiling exceeds 20 QPS: rate=%v burst=%v", defaultConn.dataLimiter.Rate(), defaultConn.dataLimiter.Burst())
	}
	if defaultConn.metaLimiter.Rate()+defaultConn.metaLimiter.Burst() > 10.0 {
		t.Fatalf("metaLimiter 1s burst ceiling exceeds 10 QPS: rate=%v burst=%v", defaultConn.metaLimiter.Rate(), defaultConn.metaLimiter.Burst())
	}
	if defaultConn.globalLimiter.Rate()+defaultConn.globalLimiter.Burst() > 20.0 {
		t.Fatalf("globalLimiter 1s burst ceiling exceeds 20 QPS: rate=%v burst=%v", defaultConn.globalLimiter.Rate(), defaultConn.globalLimiter.Burst())
	}

	// Verify 429 and Feishu code 99991400 backoff parsing of x-ogw-ratelimit-reset.
	var (
		attempts   atomic.Int32
		sleepMu    sync.Mutex
		sleepWaits []time.Duration
		reasons    []string
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		switch n {
		case 1:
			w.Header().Set("x-ogw-ratelimit-reset", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991400, "msg": "rate limit"})
		case 2:
			// HTTP 200 with Feishu error code 99991400 + x-ogw-ratelimit-reset
			w.Header().Set("x-ogw-ratelimit-reset", "3")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991400, "msg": "app rate limit exceeded"})
		case 3:
			// HTTP 429 without header -> exponential backoff fallback
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"ok": true},
			})
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		DataQPS:         1000,
		MetaQPS:         1000,
		SleepFunc: func(_ context.Context, d time.Duration) error {
			sleepMu.Lock()
			sleepWaits = append(sleepWaits, d)
			sleepMu.Unlock()
			return nil
		},
		OnRetryNotice: func(_ int, _ time.Duration, reason string) {
			sleepMu.Lock()
			reasons = append(reasons, reason)
			sleepMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	var dst struct {
		Code int `json:"code"`
		Data struct {
			OK bool `json:"ok"`
		} `json:"data"`
	}
	makeReq := func() (*http.Request, error) {
		return http.NewRequestWithContext(context.Background(), http.MethodGet, mockAPI.URL+"/open-apis/bitable/v1/test", nil)
	}
	_, _, err = conn.doFeishuJSON(context.Background(), bucketData, makeReq, &dst)
	if err != nil || !dst.Data.OK {
		t.Fatalf("expected retry to recover on 4th attempt, got dst=%+v err=%v", dst, err)
	}
	if len(sleepWaits) != 3 {
		t.Fatalf("expected 3 retry sleeps, got %v", sleepWaits)
	}
	if sleepWaits[0] != 2*time.Second {
		t.Fatalf("attempt 1 sleep = %v, want 2s from x-ogw-ratelimit-reset", sleepWaits[0])
	}
	if sleepWaits[1] != 3*time.Second {
		t.Fatalf("attempt 2 sleep = %v, want 3s from x-ogw-ratelimit-reset", sleepWaits[1])
	}
	// Attempt index 2 fallback exponential backoff: 200ms << 2 = 800ms.
	if sleepWaits[2] != 800*time.Millisecond {
		t.Fatalf("attempt 3 sleep = %v, want 800ms exponential backoff", sleepWaits[2])
	}
	if reasons[1] != "feishu_99991400" {
		t.Fatalf("expected attempt 2 reason feishu_99991400, got %v", reasons)
	}
}

func TestFeishuBitable_ResolveACL_SyncDeltaBridge_And_ResourceHandlers(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-bridge", "expire": 7200})
		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnBr1/tables/tbl1/fields":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1, "is_primary": true},
					},
				},
			})
		case r.URL.Path == "/open-apis/bitable/v1/apps/bascnBr1/tables/tbl1/records/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"has_more": false,
					"items": []map[string]any{
						{"record_id": "rec_br_1", "fields": map[string]any{"Title": "Bridged Row"}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true, DataQPS: 1000, MetaQPS: 1000})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// 1. connector.sync_delta bridge tool
	deltaArgs, _ := json.Marshal(extsdk.ConnectorSyncDeltaInput{
		BindingID: "bind_1",
		SpaceSlug: "trade",
		RootRef:   "bascnBr1:tbl1",
		Config:    map[string]any{"app_id": "cli_br"},
		Secrets:   map[string]string{"app_secret": "sec_br"},
	})
	invDelta, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorSyncDelta, Arguments: deltaArgs})
	rawDelta, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodToolInvoke, invDelta)
	if rpcErr != nil {
		t.Fatalf("sync_delta bridge failed: %v", rpcErr)
	}
	var tr extsdk.ToolResult
	_ = json.Unmarshal(rawDelta, &tr)
	var deltaOut extsdk.ConnectorSyncDeltaOutput
	_ = json.Unmarshal(tr.Data, &deltaOut)
	if len(deltaOut.Items) != 1 || deltaOut.Items[0].ExternalID != "rec_br_1" {
		t.Fatalf("unexpected sync_delta bridge output: %+v", deltaOut)
	}

	// 2. connector.resolve_acl tool
	aclArgs, _ := json.Marshal(extsdk.ConnectorResolveACLInput{
		BindingID: "bind_1",
		SpaceSlug: "trade",
		ExternalPrincipals: []string{
			extsdk.PrincipalPrefixExtUser + "feishu:on_alice",
			extsdk.PrincipalPrefixExtDept + "feishu:od_sales",
			extsdk.PrincipalPrefixEmail + "Alice@Example.com",
		},
		Config: map[string]any{"tenant_key": "tk_trade"},
	})
	invACL, _ := json.Marshal(extsdk.ToolInvocation{ToolName: extsdk.ToolConnectorResolveACL, Arguments: aclArgs})
	rawACL, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodToolInvoke, invACL)
	if rpcErr != nil {
		t.Fatalf("resolve_acl failed: %v", rpcErr)
	}
	tr = extsdk.ToolResult{}
	_ = json.Unmarshal(rawACL, &tr)
	var aclOut extsdk.ConnectorResolveACLOutput
	_ = json.Unmarshal(tr.Data, &aclOut)
	if err := aclOut.Validate(); err != nil || len(aclOut.Mappings) != 3 {
		t.Fatalf("unexpected resolve_acl output: %+v err=%v", aclOut, err)
	}

	// 3. plugin.health, search.query, resource.resolve
	if _, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil); rpcErr != nil {
		t.Fatalf("plugin.health failed: %v", rpcErr)
	}
	sqParams, _ := json.Marshal(wireclient.SearchQueryParams{Query: extsdk.SearchQuery{Query: "order"}})
	if _, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodSearchQuery, sqParams); rpcErr != nil {
		t.Fatalf("search.query failed: %v", rpcErr)
	}
	rrParams, _ := json.Marshal(wireclient.ResourceResolveParams{URI: "fdb://trade/ext:ext-conn-feishu-bitable/record/rec_1"})
	if _, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodResourceResolve, rrParams); rpcErr != nil {
		t.Fatalf("resource.resolve failed: %v", rpcErr)
	}
}

func TestFeishuBitable_TokenEvictionAndRefreshOn99991663(t *testing.T) {
	var tokenSeq atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			n := tokenSeq.Add(1)
			tok := "t-stale"
			if n >= 2 {
				tok = "t-fresh"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":                0,
				"tenant_access_token": tok,
				"expire":              7200,
			})
		case "/open-apis/bitable/v1/apps/bascnTok1/tables/tbl1/fields":
			if r.Header.Get("Authorization") != "Bearer t-fresh" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 99991663,
					"msg":  "Invalid access token for authorization",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"field_id": "fld_title", "field_name": "Title", "type": 1, "is_primary": true},
					},
				},
			})
		case "/open-apis/bitable/v1/apps/bascnTok1/tables/tbl1/records/search":
			if r.Header.Get("Authorization") != "Bearer t-fresh" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991663, "msg": "token expired"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"has_more": false,
					"items": []map[string]any{
						{"record_id": "rec_refreshed_1", "fields": map[string]any{"Title": "Recovered After 99991663"}},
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
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	res, err := conn.handleSyncBatch(context.Background(), extsdk.Principal{}, extsdk.SyncBatchRequest{
		ConnectorID: "conn_tok",
		SpaceSlug:   "trade",
		SourceTable: "tbl1",
		SyncMode:    extsdk.SyncModeFullRefresh,
		Config: map[string]any{
			"app_id":    "cli_tok",
			"app_token": "bascnTok1",
			"table_id":  "tbl1",
		},
		Secrets: map[string]string{
			"app_secret": "sec_tok_vault",
		},
	})
	if err != nil {
		t.Fatalf("expected transparent 99991663 token eviction and refresh, got err=%v", err)
	}
	if len(res.Records) != 1 || res.Records[0].SourcePK != "rec_refreshed_1" {
		t.Fatalf("unexpected records after 99991663 refresh: %+v", res.Records)
	}
	if tokenSeq.Load() != 2 {
		t.Fatalf("expected exactly 2 token fetches (stale + refreshed), got %d", tokenSeq.Load())
	}
}
