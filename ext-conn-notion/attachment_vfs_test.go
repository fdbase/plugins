package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func TestNotion_PresignedS3AttachmentAndVFSMediaUpload(t *testing.T) {
	const pluginTok = "notion-vfs-plugin-tok"
	const s3Sig = "aws_sig_valid_999"

	var s3Hits, vfsHits atomic.Int32
	var mockAPI *httptest.Server
	mockAPI = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{
					"id":               "pg_att_1",
					"last_edited_time": "2026-12-26T00:00:00Z",
					"url":              "https://www.notion.so/pg_att_1",
					"properties":       map[string]any{"Name": map[string]any{"type": "title", "title": []map[string]any{{"plain_text": "Spec"}}}},
				}},
				"has_more": false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/pg_att_1/children":
			// S3 pre-signed URL hosted on mockAPI (allowed via AllowCustomBase).
			presignedURL := mockAPI.URL + "/s3/arch.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIA123&X-Amz-Signature=" + s3Sig + "&token=dropme"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{
					"id":   "blk_pdf_1",
					"type": "file",
					"file": map[string]any{
						"name": "arch.pdf",
						"type": "file",
						"file": map[string]any{"url": presignedURL},
					},
				}},
				"has_more": false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/s3/arch.pdf":
			s3Hits.Add(1)
			if r.URL.Query().Get("X-Amz-Signature") != s3Sig {
				http.Error(w, "missing S3 signature", http.StatusForbidden)
				return
			}
			if r.URL.Query().Get("token") != "" {
				http.Error(w, "non-S3 token should have been scrubbed", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.7-notion-bytes"))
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
		if string(body) != "%PDF-1.7-notion-bytes" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		vfsHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"vfs_uri":"fdb://kb/vfs/file/notion-arch-pdf"}`)
	}))
	defer vfsSrv.Close()

	conn, err := NewConnector(Config{
		BaseURL:           mockAPI.URL,
		AllowCustomBase:   true,
		Token:             pluginTok,
		FDBaseInternalURL: vfsSrv.URL,
		VFSHTTPClient:     vfsSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	out, err := conn.syncDelta(context.Background(), extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "kb",
		RootRef:   "workspace",
		Secrets:   map[string]string{"integration_token": "ntn_tok"},
	})
	if err != nil {
		t.Fatalf("syncDelta: %v", err)
	}
	if len(out.Items) != 1 || len(out.Items[0].Attachments) != 1 {
		t.Fatalf("expected 1 uploaded attachment, got %+v", out.Items)
	}
	att := out.Items[0].Attachments[0]
	if att.URI != "fdb://kb/vfs/file/notion-arch-pdf" || att.StreamURL != "" || att.SizeBytes != int64(len("%PDF-1.7-notion-bytes")) || len(att.SHA256) != 64 {
		t.Fatalf("expected VFS URI attachment ref without StreamURL, got %+v", att)
	}
	if err := att.Validate(); err != nil {
		t.Fatalf("att.Validate(): %v", err)
	}
	if s3Hits.Load() != 1 || vfsHits.Load() != 1 {
		t.Fatalf("expected 1 S3 download and 1 VFS upload, got s3=%d vfs=%d", s3Hits.Load(), vfsHits.Load())
	}
	if strings.Contains(out.Items[0].ContentMarkdown, s3Sig) {
		t.Fatalf("S3 signature must never leak into Markdown content")
	}
}
