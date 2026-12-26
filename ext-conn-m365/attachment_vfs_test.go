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

func TestM365_AuthenticatedAttachmentVFSMediaUpload(t *testing.T) {
	const pluginTok = "m365-vfs-plugin-tok"
	const bearerTok = "m365-bearer-secret"

	var contentHits, vfsHits atomic.Int32
	mockGraph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tenant-1/oauth2/v2.0/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": bearerTok, "expires_in": 3600})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/drv_1/root/delta":
			if r.Header.Get("Authorization") != "Bearer "+bearerTok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{{
					"id":                   "item_1",
					"name":                 "design.pdf",
					"size":                 15,
					"eTag":                 "etag-1",
					"lastModifiedDateTime": "2026-12-26T00:00:00Z",
					"webUrl":               "https://contoso.sharepoint.com/design.pdf",
					"parentReference":      map[string]any{"driveId": "drv_1", "path": "/drive/root:/Specs"},
					"file":                 map[string]any{"mimeType": "application/pdf"},
				}},
				"@odata.deltaLink": "https://graph.microsoft.com/v1.0/drives/drv_1/root/delta?token=next1",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/drv_1/items/item_1/content":
			if r.Header.Get("Authorization") != "Bearer "+bearerTok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			contentHits.Add(1)
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("m365-pdf-binary"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGraph.Close()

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
		if string(body) != "m365-pdf-binary" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		vfsHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"vfs_uri":"fdb://kb/vfs/file/m365-item-1"}`)
	}))
	defer vfsSrv.Close()

	conn, err := NewConnector(Config{
		GraphBaseURL:      mockGraph.URL,
		AuthBaseURL:       mockGraph.URL,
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
		BindingID: "b_m365",
		SpaceSlug: "kb",
		RootRef:   "drv_1",
		Config:    map[string]any{"tenant_id": "tenant-1", "client_id": "cid-1", "sync_acl": false},
		Secrets:   map[string]string{"client_secret": "csec-1"},
	})
	if err != nil {
		t.Fatalf("syncDelta: %v", err)
	}
	if len(out.Items) != 1 || len(out.Items[0].Attachments) != 1 {
		t.Fatalf("expected 1 uploaded attachment, got %+v", out.Items)
	}
	att := out.Items[0].Attachments[0]
	if att.URI != "fdb://kb/vfs/file/m365-item-1" || att.StreamURL != "" || att.SizeBytes != 15 || len(att.SHA256) != 64 {
		t.Fatalf("expected fdb:// URI without Bearer StreamURL, got %+v", att)
	}
	if err := att.Validate(); err != nil {
		t.Fatalf("att.Validate(): %v", err)
	}
	if contentHits.Load() != 1 || vfsHits.Load() != 1 {
		t.Fatalf("expected 1 authenticated download and 1 VFS upload, got content=%d vfs=%d", contentHits.Load(), vfsHits.Load())
	}
}
