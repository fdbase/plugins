package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func generateTestServiceAccountPEM(t *testing.T) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestGDriveServiceAccountJWTAndIncrementalChangesTreeSync(t *testing.T) {
	var tokenCalls atomic.Int32
	var gotGrantType string
	var gotAssertion string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			tokenCalls.Add(1)
			_ = r.ParseForm()
			gotGrantType = r.FormValue("grant_type")
			gotAssertion = r.FormValue("assertion")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "ya29.sa_token_1",
				"expires_in":   3600,
			})
		case r.URL.Path == "/drive/v3/about":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{"emailAddress": "sync@acme.iam.gserviceaccount.com"},
			})
		case r.URL.Path == "/drive/v3/changes/startPageToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"startPageToken": "10"})
		case r.URL.Path == "/drive/v3/files":
			switch r.URL.Query().Get("pageToken") {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "fp2",
					"files": []map[string]any{
						{
							"id":           "f_doc_1",
							"name":         "Architecture Spec",
							"mimeType":     "application/vnd.google-apps.document",
							"modifiedTime": "2026-12-25T08:00:00Z",
							"version":      "7",
							"webViewLink":  "https://drive.google.com/file/d/f_doc_1/view",
							"parents":      []string{"dir_specs"},
						},
					},
				})
			case "fp2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{
							"id":             "f_bin_2",
							"name":           "q4-budget.pdf",
							"mimeType":       "application/pdf",
							"size":           "2048",
							"sha256Checksum": "abcdef0123456789",
							"modifiedTime":   "2026-12-25T08:05:00Z",
							"version":        "3",
							"parents":        []string{"dir_specs"},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		case r.URL.Path == "/drive/v3/changes":
			if got := r.URL.Query().Get("pageToken"); got != "10" {
				t.Errorf("expected changes pageToken=10, got %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"newStartPageToken": "11",
				"changes": []map[string]any{
					{
						"fileId": "f_doc_1",
						"file": map[string]any{
							"id":           "f_doc_1",
							"name":         "Architecture Spec",
							"mimeType":     "application/vnd.google-apps.document",
							"modifiedTime": "2026-12-25T08:10:00Z",
							"version":      "8",
							"webViewLink":  "https://drive.google.com/file/d/f_doc_1/view",
							"parents":      []string{"dir_specs"},
						},
					},
					{
						"fileId":  "f_deleted_3",
						"removed": true,
					},
				},
			})
		case r.URL.Path == "/drive/v3/files/dir_specs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "dir_specs",
				"name":    "Specs",
				"parents": []string{"dir_eng"},
			})
		case r.URL.Path == "/drive/v3/files/dir_eng":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "dir_eng",
				"name":    "Engineering",
				"parents": []string{"root"},
			})
		case r.URL.Path == "/drive/v3/files/f_doc_1/export":
			_, _ = w.Write([]byte("# Architecture Spec\nGrounded content."))
		case strings.HasSuffix(r.URL.Path, "/permissions"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"permissions": []map[string]any{
					{"id": "u1", "type": "user", "emailAddress": "alice@acme.com"},
					{"id": "g1", "type": "group", "emailAddress": "eng@acme.com"},
					{"id": "d1", "type": "domain", "domain": "acme.com"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	saPEM := generateTestServiceAccountPEM(t)
	conn, err := NewConnector(Config{
		APIBaseURL:      srv.URL + "/drive/v3",
		TokenURL:        srv.URL + "/token",
		AllowCustomBase: true,
		Now:             func() time.Time { return time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}

	cfgMap := map[string]any{
		"auth_mode":             "service_account",
		"service_account_email": "sync@acme.iam.gserviceaccount.com",
		"delegated_subject":     "admin@acme.com",
		"sync_acl":              true,
	}
	secMap := map[string]string{
		"service_account_private_key": saPEM,
	}

	// 1. Health probe.
	probeOut := conn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
		Config:  cfgMap,
		Secrets: secMap,
	})
	if !probeOut.OK || probeOut.Status != extsdk.ConnectorStatusReady {
		t.Fatalf("probeHealth failed: %+v", probeOut)
	}
	if gotGrantType != "urn:ietf:params:oauth:grant-type:jwt-bearer" || strings.Count(gotAssertion, ".") != 2 {
		t.Fatalf("expected RS256 JWT bearer grant, got grant=%q assertion=%q", gotGrantType, gotAssertion)
	}

	// 2. Initial full backfill (Cursor == "") paginates /drive/v3/files then switches to startPageToken ("10").
	pass1, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		SpaceSlug: "engineering",
		RootRef:   "root",
		Config:    cfgMap,
		Secrets:   secMap,
	})
	if err != nil {
		t.Fatalf("syncDelta initial page 1: %v", err)
	}
	if !pass1.HasMore || !strings.HasPrefix(pass1.NextCursor, "{") || len(pass1.Items) != 1 {
		t.Fatalf("expected paginated initial backfill cursor + 1 doc, got hasMore=%v cursor=%q items=%d", pass1.HasMore, pass1.NextCursor, len(pass1.Items))
	}
	doc := pass1.Items[0]
	if doc.RelPath != "Engineering/Specs/Architecture Spec" {
		t.Fatalf("expected resolved directory tree path, got %q", doc.RelPath)
	}
	if !strings.Contains(doc.ContentMarkdown, "Grounded content.") {
		t.Fatalf("expected exported Google Doc inline text, got %q", doc.ContentMarkdown)
	}
	if len(doc.Attachments) != 1 || !strings.Contains(doc.Attachments[0].StreamURL, "/export?mimeType=") {
		t.Fatalf("expected Google Doc export AttachmentRef, got %+v", doc.Attachments)
	}

	pass2, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		SpaceSlug: "engineering",
		RootRef:   "root",
		Cursor:    pass1.NextCursor,
		Config:    cfgMap,
		Secrets:   secMap,
	})
	if err != nil {
		t.Fatalf("syncDelta initial page 2: %v", err)
	}
	if pass2.HasMore || pass2.NextCursor != "10" || len(pass2.Items) != 1 {
		t.Fatalf("expected initial backfill completion switching to startPageToken=10, got hasMore=%v cursor=%q items=%d", pass2.HasMore, pass2.NextCursor, len(pass2.Items))
	}
	pdf := pass2.Items[0]
	if pdf.RelPath != "Engineering/Specs/q4-budget.pdf" || len(pdf.Attachments) != 1 || !strings.Contains(pdf.Attachments[0].StreamURL, "alt=media") {
		t.Fatalf("unexpected binary file delta: %+v", pdf)
	}

	// 3. Subsequent incremental sync uses /drive/v3/changes?pageToken=10 and emits updates + deletion tombstones.
	delta, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		SpaceSlug: "engineering",
		RootRef:   "root",
		Cursor:    pass2.NextCursor,
		Config:    cfgMap,
		Secrets:   secMap,
	})
	if err != nil {
		t.Fatalf("syncDelta incremental changes: %v", err)
	}
	if delta.NextCursor != "11" || delta.HasMore {
		t.Fatalf("unexpected incremental cursor: next=%q hasMore=%v", delta.NextCursor, delta.HasMore)
	}
	if len(delta.DeletedExternalIDs) != 1 || delta.DeletedExternalIDs[0] != "f_deleted_3" {
		t.Fatalf("expected deletion tombstone f_deleted_3, got %v", delta.DeletedExternalIDs)
	}
	if len(delta.Items) != 1 || delta.Items[0].ExternalRev != "8" {
		t.Fatalf("expected updated doc rev=8, got %+v", delta.Items)
	}

	// 4. ACL mapping resolution.
	aclOut := conn.resolveACL(extsdk.ConnectorResolveACLInput{
		ExternalPrincipals: doc.ACLPrincipals,
	})
	if len(aclOut.Mappings) < 3 {
		t.Fatalf("expected user/group/org ACL mappings, got %+v", aclOut.Mappings)
	}
}

func TestGDriveOAuth2401RetrySSRFAndSecretScrubbing(t *testing.T) {
	var tokenCalls atomic.Int32
	var changesCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			n := tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "ya29.tok_" + string(rune('0'+n)),
				"expires_in":   3600,
			})
		case "/drive/v3/changes":
			n := changesCalls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"expired"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"newStartPageToken": "99", "changes": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{
		APIBaseURL:      srv.URL + "/drive/v3",
		TokenURL:        srv.URL + "/token",
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		SpaceSlug: "ops",
		RootRef:   "root",
		Cursor:    "98",
		Config:    map[string]any{"client_id": "cid"},
		Secrets:   map[string]string{"client_secret": "g_secret_999", "refresh_token": "g_refresh_999"},
	})
	if err != nil || out.NextCursor != "99" || tokenCalls.Load() != 2 {
		t.Fatalf("expected 401 refresh retry: out=%+v err=%v tokenCalls=%d", out, err, tokenCalls.Load())
	}

	// SSRF protection blocks metadata IP & non-egress hosts when AllowCustomBase=false.
	strictConn, err := NewConnector(Config{
		APIBaseURL: "http://169.254.169.254/latest/meta-data",
		TokenURL:   defaultGoogleOAuthTokenURL,
	})
	if err != nil {
		t.Fatalf("NewConnector strict: %v", err)
	}
	probe := strictConn.probeHealth(context.Background(), extsdk.ConnectorHealthProbeInput{
		Secrets: map[string]string{"access_token": "g_secret_tok"},
	})
	if probe.OK || strings.Contains(probe.Message, "g_secret_tok") {
		t.Fatalf("expected SSRF block without secret leak: %+v", probe)
	}
}

func TestGDriveConcurrentFetchCancelNoDeadlock(t *testing.T) {
	files := make([]map[string]any, 0, 12)
	for i := 0; i < 12; i++ {
		files = append(files, map[string]any{
			"id":           fmt.Sprintf("file_%02d", i),
			"name":         fmt.Sprintf("doc-%02d.pdf", i),
			"mimeType":     "application/pdf",
			"modifiedTime": "2026-12-25T08:00:00Z",
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/drive/v3/changes/startPageToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"startPageToken": "10"})
		case r.URL.Path == "/drive/v3/files":
			_ = json.NewEncoder(w).Encode(map[string]any{"files": files})
		case strings.HasSuffix(r.URL.Path, "/permissions"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{
		APIBaseURL:      srv.URL + "/drive/v3",
		TokenURL:        srv.URL + "/token",
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, syncErr := conn.syncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
			SpaceSlug: "ops",
			RootRef:   "root",
			Config:    map[string]any{"sync_acl": true},
			Secrets:   map[string]string{"access_token": "ya29.test_tok"},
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
}
