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

func TestConfluence_AuthenticatedAttachmentVFSMediaUpload(t *testing.T) {
	const pluginTok = "conf-vfs-plugin-tok"

	var dlHits, vfsHits atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/rest/api/content/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{
					"id":    "pg_1",
					"title": "Architecture",
					"version": map[string]any{
						"number": 2,
						"when":   "2026-12-26T00:00:00Z",
					},
					"body": map[string]any{"storage": map[string]any{"value": "<p>Hello</p>"}},
					"children": map[string]any{
						"attachment": map[string]any{
							"results": []map[string]any{{
								"title":      "diagram.png",
								"metadata":   map[string]any{"mediaType": "image/png"},
								"extensions": map[string]any{"fileSize": 13},
								"_links":     map[string]any{"download": "/download/attachments/pg_1/diagram.png"},
							}},
						},
					},
				}},
			})
		case "/download/attachments/pg_1/diagram.png":
			dlHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("conf-png-data"))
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
		if string(body) != "conf-png-data" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		vfsHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"vfs_uri":"fdb://kb/vfs/file/conf-diagram"}`)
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
		BindingID: "b_conf",
		SpaceSlug: "kb",
		RootRef:   "ENG",
		Config:    map[string]any{"base_url": mockAPI.URL, "auth_email": "bot@acme.io"},
		Secrets:   map[string]string{"api_token": "conf-tok"},
	})
	if err != nil {
		t.Fatalf("syncDelta: %v", err)
	}
	if len(out.Items) != 1 || len(out.Items[0].Attachments) != 1 {
		t.Fatalf("expected 1 uploaded attachment, got %+v", out.Items)
	}
	att := out.Items[0].Attachments[0]
	if att.URI != "fdb://kb/vfs/file/conf-diagram" || att.StreamURL != "" || att.SizeBytes != 13 || len(att.SHA256) != 64 {
		t.Fatalf("unexpected attachment ref: %+v", att)
	}
	if err := att.Validate(); err != nil {
		t.Fatalf("att.Validate(): %v", err)
	}
	if dlHits.Load() != 1 || vfsHits.Load() != 1 {
		t.Fatalf("expected 1 authenticated download + 1 VFS upload, got dl=%d vfs=%d", dlHits.Load(), vfsHits.Load())
	}
}
