package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func newFeishuDriveMock(t *testing.T, tokenCalls, listCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			n := tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":                0,
				"tenant_access_token": "t-drive-token-" + string(rune('0'+n)),
				"expire":              7200,
			})
		case r.URL.Path == "/open-apis/drive/v1/files":
			n := listCalls.Add(1)
			if n == 1 && r.Header.Get("Authorization") == "Bearer t-drive-token-1" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991663, "msg": "token expired"})
				return
			}
			switch r.URL.Query().Get("folder_token") {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
					"files": []map[string]any{
						{"token": "fld_eng", "name": "Engineering", "type": "folder", "modified_time": "1700000000"},
						{"token": "file_root", "name": "readme.txt", "type": "file", "modified_time": "1700000100", "url": "https://acme.feishu.cn/file/file_root"},
					},
					"has_more": false,
				}})
			case "fld_eng":
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
					"files": []map[string]any{
						{"token": "doc_spec", "name": "Spec", "type": "docx", "modified_time": "1700000300"},
						{"token": "file_pdf", "name": "budget.pdf", "type": "file", "modified_time": "1700000200"},
					},
					"has_more": false,
				}})
			default:
				http.NotFound(w, r)
			}
		case r.URL.Path == "/open-apis/docx/v1/documents/doc_spec/raw_content":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"content": "Spec body"}})
		case strings.HasPrefix(r.URL.Path, "/open-apis/drive/v1/permissions/") && strings.HasSuffix(r.URL.Path, "/members"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []map[string]any{
				{"member_type": "openid", "member_id": "ou_alice"},
				{"member_type": "opendepartmentid", "member_id": "od_eng"},
				{"member_type": "email", "member_id": "Bob@Acme.com"},
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestFeishuDriveBFSIncrementalSyncTreeACLAndTokenRefresh(t *testing.T) {
	var tokenCalls, listCalls atomic.Int32
	srv := newFeishuDriveMock(t, &tokenCalls, &listCalls)
	defer srv.Close()

	conn, err := NewConnector(Config{
		BaseURL:         srv.URL,
		AllowCustomBase: true,
		Now:             func() time.Time { return time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	cfg := map[string]any{"app_id": "cli_drive", "sync_acl": true}
	sec := map[string]string{"app_secret": "drive_app_secret_zzz"}

	var items []extsdk.ExternalDocDelta
	cursor := ""
	for i := 0; i < 10; i++ {
		out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
			SpaceSlug: "drive", RootRef: "root", Cursor: cursor, Config: cfg, Secrets: sec,
		})
		if err != nil {
			t.Fatalf("syncDelta pass %d: %v", i, err)
		}
		items = append(items, out.Items...)
		cursor = out.NextCursor
		if !out.HasMore {
			break
		}
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("expected token refresh after expiry code, got %d token calls", tokenCalls.Load())
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 files across folder tree, got %d: %+v", len(items), items)
	}
	paths := map[string]extsdk.ExternalDocDelta{}
	for _, it := range items {
		paths[it.RelPath] = it
	}
	if _, ok := paths["readme.txt"]; !ok {
		t.Fatalf("missing root file, got %v", paths)
	}
	spec, ok := paths["Engineering/Spec.md"]
	if !ok || spec.ContentMarkdown != "Spec body" {
		t.Fatalf("expected inlined docx under directory path, got %+v", spec)
	}
	pdf, ok := paths["Engineering/budget.pdf"]
	if !ok || len(pdf.Attachments) != 1 || !strings.HasSuffix(pdf.Attachments[0].StreamURL, "/open-apis/drive/v1/files/file_pdf/download") {
		t.Fatalf("expected AttachmentRef stream for pdf, got %+v", pdf)
	}
	if len(pdf.ACLPrincipals) != 3 {
		t.Fatalf("expected 3 mirrored principals, got %v", pdf.ACLPrincipals)
	}
	if aclOut := conn.resolveACL(extsdk.ConnectorResolveACLInput{ExternalPrincipals: pdf.ACLPrincipals}); len(aclOut.Mappings) != 3 {
		t.Fatalf("expected 3 ACL mappings, got %+v", aclOut.Mappings)
	}

	// The finished cursor carries a watermark: the next traversal emits nothing new.
	st, err := decodeDriveCursor(cursor)
	if err != nil || st.W != 1700000300 || st.Started {
		t.Fatalf("unexpected finished cursor %q: %+v err=%v", cursor, st, err)
	}
	var again []extsdk.ExternalDocDelta
	for i := 0; i < 10; i++ {
		out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
			SpaceSlug: "drive", RootRef: "root", Cursor: cursor, Config: cfg, Secrets: sec,
		})
		if err != nil {
			t.Fatalf("second traversal: %v", err)
		}
		again = append(again, out.Items...)
		cursor = out.NextCursor
		if !out.HasMore {
			break
		}
	}
	if len(again) != 0 {
		t.Fatalf("expected no items after watermark, got %d", len(again))
	}
}

func TestFeishuDriveSSRFInvalidCursorAndSecretScrubbing(t *testing.T) {
	// Non-egress host and metadata IP base URLs are rejected without leaking secrets.
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	for _, base := range []string{"https://evil.example.com", "http://169.254.169.254", "https://127.0.0.1"} {
		probe := conn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
			Config:  map[string]any{"app_id": "cli_x", "api_base_url": base},
			Secrets: map[string]string{"app_secret": "super_secret_value"},
		})
		if probe.OK || strings.Contains(probe.Message, "super_secret_value") {
			t.Fatalf("expected SSRF rejection for %s: %+v", base, probe)
		}
	}

	if _, err := decodeDriveCursor("{not-json"); err == nil {
		t.Fatal("expected invalid cursor error")
	}

	// Redirects to hosts outside egressDomains are refused.
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)
	}))
	defer redirector.Close()
	strictClient := newHardenedHTTPClient(false, []string{"open.feishu.cn"}, nil)
	if err := strictClient.CheckRedirect(&http.Request{URL: mustURL(t, "https://evil.example.com/steal")}, []*http.Request{{URL: mustURL(t, "https://open.feishu.cn/x")}}); err == nil {
		t.Fatal("expected cross-origin redirect refusal")
	}

	scrubbed := scrubSecrets("GET /x?access_token=abc123&app_secret=super_secret_value Authorization: Bearer t-abc", "super_secret_value")
	if strings.Contains(scrubbed, "super_secret_value") || strings.Contains(scrubbed, "abc123") || strings.Contains(scrubbed, "t-abc") {
		t.Fatalf("secret leaked: %q", scrubbed)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestFeishuDriveConcurrentFetchCancelNoDeadlockAndCycleGuard(t *testing.T) {
	// 1. >6 files with ACL failure must cancel cleanly without deadlocking.
	files := make([]map[string]any, 0, 12)
	for i := 0; i < 12; i++ {
		files = append(files, map[string]any{
			"token":         fmt.Sprintf("file_%02d", i),
			"name":          fmt.Sprintf("doc-%02d.pdf", i),
			"type":          "file",
			"modified_time": "1700000100",
		})
	}
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-ok", "expire": 7200})
		case r.URL.Path == "/open-apis/drive/v1/files":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"files": files, "has_more": false}})
		case strings.Contains(r.URL.Path, "/permissions/"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":500,"msg":"acl boom"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer failSrv.Close()

	conn, err := NewConnector(Config{BaseURL: failSrv.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, syncErr := conn.syncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
			SpaceSlug: "drive", RootRef: "root",
			Config:  map[string]any{"app_id": "cli_x", "sync_acl": true},
			Secrets: map[string]string{"app_secret": "sec_x"},
		})
		done <- syncErr
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected syncDelta error when ACL fetch fails")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("syncDelta deadlocked after concurrent fetch cancellation")
	}

	// 2. Cyclic folder references must not cause infinite BFS enqueueing.
	cycleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-ok", "expire": 7200})
		case r.URL.Path == "/open-apis/drive/v1/files":
			switch r.URL.Query().Get("folder_token") {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
					"files": []map[string]any{{"token": "fld_a", "name": "A", "type": "folder"}},
				}})
			case "fld_a":
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
					"files": []map[string]any{{"token": "fld_b", "name": "B", "type": "folder"}},
				}})
			case "fld_b":
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
					"files": []map[string]any{{"token": "fld_a", "name": "A-loop", "type": "folder"}},
				}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer cycleSrv.Close()

	cycleConn, _ := NewConnector(Config{BaseURL: cycleSrv.URL, AllowCustomBase: true})
	cursor := ""
	finished := false
	for i := 0; i < 6; i++ {
		out, err := cycleConn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
			SpaceSlug: "drive", RootRef: "root", Cursor: cursor,
			Config:  map[string]any{"app_id": "cli_x", "sync_acl": false},
			Secrets: map[string]string{"app_secret": "sec_x"},
		})
		if err != nil {
			t.Fatalf("cycle sync pass %d: %v", i, err)
		}
		cursor = out.NextCursor
		if !out.HasMore {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("expected cyclic folder traversal to terminate via visited guard")
	}
}
