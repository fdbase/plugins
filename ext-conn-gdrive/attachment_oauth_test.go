package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func TestGDrive_AttachmentVFS_ACLSubjectType_And_RefreshRotationSingleflight(t *testing.T) {
	const pluginTok = "gdrive-vfs-plugin-tok"

	var tokenCalls, downloadHits, vfsHits atomic.Int32
	var seenRefresh []string
	var mu sync.Mutex

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			_ = r.ParseForm()
			n := tokenCalls.Add(1)
			time.Sleep(25 * time.Millisecond)
			mu.Lock()
			seenRefresh = append(seenRefresh, r.FormValue("refresh_token"))
			mu.Unlock()
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "gd-access-v1",
					"refresh_token": "gd-refresh-rotated-v2",
					"expires_in":    120,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "gd-access-v2",
				"refresh_token": "gd-refresh-rotated-v3",
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/changes/startPageToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"startPageToken": "tok-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/files":
			if r.Header.Get("Authorization") != "Bearer gd-access-v1" && r.Header.Get("Authorization") != "Bearer gd-access-v2" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{{
					"id":           "gd_pdf_1",
					"name":         "budget.pdf",
					"mimeType":     "application/pdf",
					"size":         "14",
					"version":      "3",
					"modifiedTime": "2026-12-26T00:00:00Z",
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/files/gd_pdf_1":
			if r.Header.Get("Authorization") != "Bearer gd-access-v1" && r.Header.Get("Authorization") != "Bearer gd-access-v2" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			downloadHits.Add(1)
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("gdrive-pdf-bin"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	vfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/api/v1/ext/vfs-stream" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-FDBase-Plugin-Token") != pluginTok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != "gdrive-pdf-bin" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		vfsHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"vfs_uri":"fdb://kb/vfs/file/gd-pdf-1"}`)
	}))
	defer vfsSrv.Close()

	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	conn, err := NewConnector(Config{
		APIBaseURL:        mockAPI.URL,
		TokenURL:          mockAPI.URL + "/token",
		AllowCustomBase:   true,
		Token:             pluginTok,
		FDBaseInternalURL: vfsSrv.URL,
		VFSHTTPClient:     vfsSrv.Client(),
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	cfgMap := map[string]any{"client_id": "gd-client", "sync_acl": false}
	secMap := map[string]string{"client_secret": "gd-secret", "refresh_token": "gd-refresh-v1"}

	// 1. Concurrent token refreshes coalesce via singleflight.
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, tErr := conn.fetchAccessToken(context.Background(), mockAPI.URL+"/token", cfgMap, secMap, true)
			if tErr != nil || res.Token != "gd-access-v1" {
				t.Errorf("fetchAccessToken: res=%+v err=%v", res, tErr)
			}
		}()
	}
	wg.Wait()
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce 6 concurrent refreshes into 1 call, got %d", tokenCalls.Load())
	}

	// 2. Advance past expiry -> next refresh MUST use rotated refresh_token v2!
	nowMu.Lock()
	now = now.Add(10 * time.Minute)
	nowMu.Unlock()
	res2, err := conn.fetchAccessToken(context.Background(), mockAPI.URL+"/token", cfgMap, secMap, true)
	if err != nil || res2.Token != "gd-access-v2" {
		t.Fatalf("expected second refresh to yield gd-access-v2, got %+v err=%v", res2, err)
	}
	mu.Lock()
	if len(seenRefresh) != 2 || seenRefresh[0] != "gd-refresh-v1" || seenRefresh[1] != "gd-refresh-rotated-v2" {
		mu.Unlock()
		t.Fatalf("expected rotated refresh token to be used on second refresh, got %v", seenRefresh)
	}
	mu.Unlock()

	// 3. Authenticated attachment download + VFS upload returns fdb:// URI (no Bearer StreamURL).
	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b_gd",
		SpaceSlug: "kb",
		RootRef:   "root",
		Config:    cfgMap,
		Secrets:   secMap,
	})
	if err != nil {
		t.Fatalf("syncDelta: %v", err)
	}
	if len(out.Items) != 1 || len(out.Items[0].Attachments) != 1 {
		t.Fatalf("expected 1 uploaded attachment, got %+v", out.Items)
	}
	att := out.Items[0].Attachments[0]
	if att.URI != "fdb://kb/vfs/file/gd-pdf-1" || att.StreamURL != "" || att.SizeBytes != 14 || len(att.SHA256) != 64 {
		t.Fatalf("unexpected uploaded attachment ref: %+v", att)
	}
	if err := att.Validate(); err != nil {
		t.Fatalf("att.Validate(): %v", err)
	}
	if downloadHits.Load() != 1 || vfsHits.Load() != 1 {
		t.Fatalf("expected 1 download + 1 VFS upload, got dl=%d vfs=%d", downloadHits.Load(), vfsHits.Load())
	}

	// 4. ACL org: principal maps to valid extsdk SubjectType ("department") and passes Validate().
	aclOut := conn.resolveACL(extsdk.ConnectorResolveACLInput{
		ExternalPrincipals: []string{
			"ext_user:gdrive:u1",
			"ext_dept:gdrive:g1",
			"email:alice@example.com",
			"org:example.com",
		},
	})
	if len(aclOut.Mappings) != 4 {
		t.Fatalf("expected 4 ACL mappings, got %+v", aclOut.Mappings)
	}
	if aclOut.Mappings[3].SubjectType != "department" {
		t.Fatalf("expected org: principal SubjectType=department, got %q", aclOut.Mappings[3].SubjectType)
	}
	for i, m := range aclOut.Mappings {
		if err := m.Validate(); err != nil {
			t.Fatalf("ACL mapping %d failed Validate(): %v (%+v)", i, err, m)
		}
	}
}
