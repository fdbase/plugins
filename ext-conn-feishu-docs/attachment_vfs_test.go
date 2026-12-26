package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func TestFeishuDocs_AuthenticatedAttachmentVFSMediaUpload(t *testing.T) {
	const pluginTok = "fdocs-vfs-plugin-tok"
	const tenantTok = "t-feishu-docs-secret"

	var dlHits, vfsHits atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": tenantTok, "expire": 3600})
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/wiki/v2/spaces/sp_1/nodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"has_more": false,
					"items": []map[string]any{{
						"node_token":     "nd_1",
						"obj_token":      "doc_1",
						"obj_type":       "docx",
						"title":          "Handbook",
						"obj_edit_time":  "1700000000",
						"media_files": []map[string]any{{
							"file_token": "med_1",
							"name":       "guide.pdf",
							"mime_type":  "application/pdf",
							"size_bytes": 15,
						}},
					}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/docx/v1/documents/doc_1/blocks":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []any{}, "has_more": false}})
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/docx/v1/documents/doc_1/raw_content":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"content": "Hello Feishu"}})
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/drive/v1/permissions/doc_1/members":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []any{}}})
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/drive/v1/medias/med_1/download":
			if r.Header.Get("Authorization") != "Bearer "+tenantTok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			dlHits.Add(1)
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("feishu-doc-file"))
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
		if string(body) != "feishu-doc-file" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		vfsHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"vfs_uri":"fdb://kb/vfs/file/fdocs-med-1"}`)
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
		BindingID: "b_fd",
		SpaceSlug: "kb",
		RootRef:   "sp_1",
		Config:    map[string]any{"app_id": "cli_1"},
		Secrets:   map[string]string{"app_secret": "sec_1"},
	})
	if err != nil {
		t.Fatalf("syncDelta: %v", err)
	}
	if len(out.Items) != 1 || len(out.Items[0].Attachments) != 1 {
		t.Fatalf("expected 1 uploaded attachment, got %+v", out.Items)
	}
	att := out.Items[0].Attachments[0]
	if att.URI != "fdb://kb/vfs/file/fdocs-med-1" || att.StreamURL != "" || att.SizeBytes != 15 || len(att.SHA256) != 64 {
		t.Fatalf("unexpected attachment ref: %+v", att)
	}
	if err := att.Validate(); err != nil {
		t.Fatalf("att.Validate(): %v", err)
	}
	if dlHits.Load() != 1 || vfsHits.Load() != 1 {
		t.Fatalf("expected 1 authenticated download + 1 VFS upload, got dl=%d vfs=%d", dlHits.Load(), vfsHits.Load())
	}
}
