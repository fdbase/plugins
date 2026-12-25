package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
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

func TestWPSAdapter_ManifestCompliance(t *testing.T) {
	adapter, err := NewAdapter(Config{})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	m := adapter.ManifestV2()
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m.Slug != "ext-office-wps" || m.License != "Apache-2.0" {
		t.Fatalf("unexpected manifest identity: slug=%q license=%q", m.Slug, m.License)
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("expected bilingual i18n, got name=%v desc=%v", m.Name, m.Description)
	}
	if len(m.UISlots) != 1 || m.UISlots[0].Slot != extsdk.UISlotSpacePreviewTab {
		t.Fatalf("expected 1 space.previewTab uiSlot, got %+v", m.UISlots)
	}
	props := m.UISlots[0].Props
	if props["render_mode"] != "iframe" {
		t.Fatalf("expected render_mode=iframe, got %v", props["render_mode"])
	}
	if _, ok := props["mobile_fallback"].(map[string]any); !ok {
		t.Fatalf("expected mobile_fallback object in space.previewTab props")
	}
}

func TestWPSAdapter_Session_Callbacks_And_OptimisticWriteback(t *testing.T) {
	initialBytes := []byte("original-docx-content-v1")
	initialSum := sha256.Sum256(initialBytes)
	initialSHA := hex.EncodeToString(initialSum[:])

	var (
		vfsMu      sync.Mutex
		vfsContent = append([]byte(nil), initialBytes...)
		vfsSHA     = initialSHA
		vfsWrites  int
	)

	mockVFS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerFDBasePluginToken) != "fdb-plug-tok-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		vfsMu.Lock()
		defer vfsMu.Unlock()
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
			_, _ = w.Write(vfsContent)
		case http.MethodPut:
			expected := r.Header.Get(headerExpectedSHA256)
			if expected != "" && expected != vfsSHA {
				http.Error(w, "sha256 mismatch", http.StatusConflict)
				return
			}
			body, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(body)
			vfsContent = body
			vfsSHA = hex.EncodeToString(sum[:])
			vfsWrites++
			w.Header().Set("X-File-SHA256", vfsSHA)
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	defer mockVFS.Close()

	mockWPSServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockWPSServer.Close()

	now := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	var nowMu sync.RWMutex
	getNow := func() time.Time {
		nowMu.RLock()
		defer nowMu.RUnlock()
		return now
	}

	const (
		appID     = "wps_app_001"
		appSecret = "wps_super_secret_key_999"
	)

	var adapter *Adapter
	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		adapter.Handler().ServeHTTP(w, r)
	}))
	defer cbServer.Close()

	var err error
	adapter, err = NewAdapter(Config{
		WPSEndpoint:      mockWPSServer.URL,
		AppID:            appID,
		AppSecret:        appSecret,
		CallbackBaseURL:  cbServer.URL,
		AllowEdit:        true,
		WatermarkEnabled: true,
		AllowCustomBase:  true,
		Now:              getNow,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer adapter.Close()

	ctx := context.Background()

	// 1. Verify office.wps_status via wire v2 Dispatch.
	statusParams, _ := json.Marshal(extsdk.ToolInvocation{ToolName: toolWPSStatus})
	rawRes, rpcErr := adapter.Dispatch(ctx, wireclient.MethodToolInvoke, statusParams)
	if rpcErr != nil {
		t.Fatalf("dispatch wps_status: %v", rpcErr)
	}
	var toolRes extsdk.ToolResult
	if err := json.Unmarshal(rawRes, &toolRes); err != nil {
		t.Fatalf("unmarshal toolRes: %v", err)
	}
	var statusOut WPSStatusOutput
	if err := json.Unmarshal(toolRes.Data, &statusOut); err != nil {
		t.Fatalf("unmarshal statusOut: %v", err)
	}
	if !statusOut.OK || statusOut.Status != "ready" || !statusOut.AllowEdit || !statusOut.WatermarkEnabled {
		t.Fatalf("unexpected status output: %+v", statusOut)
	}

	// 2. Mint editable session for .docx and read-only session for .ofd.
	editSession, err := adapter.createSession(WPSSessionInput{
		FileID:       "file_doc_1",
		Filename:     "Q4-Report.docx",
		Size:         int64(len(initialBytes)),
		Version:      1,
		SHA256:       initialSHA,
		UserID:       "u_alice",
		UserName:     "Alice",
		AvatarURL:    "https://example.com/alice.png",
		Mode:         "edit",
		VFSStreamURL: mockVFS.URL + "/vfs/file_doc_1",
		PluginToken:  "fdb-plug-tok-secret",
	})
	if err != nil {
		t.Fatalf("createSession edit: %v", err)
	}
	if editSession.WPSFileType != "w" || !editSession.CanWrite {
		t.Fatalf("unexpected edit session: %+v", editSession)
	}
	if strings.Contains(editSession.IframeURL, editSession.WebofficeToken) || strings.Contains(editSession.IframeURL, appSecret) {
		t.Fatalf("iframe_url leaked token or secret: %s", editSession.IframeURL)
	}

	// Fixed-layout .ofd must reject edit mode, allow view mode.
	if _, err := adapter.createSession(WPSSessionInput{
		FileID:       "file_ofd_1",
		Filename:     "notice.ofd",
		UserID:       "u_bob",
		Mode:         "edit",
		VFSStreamURL: mockVFS.URL + "/vfs/file_ofd_1",
	}); err == nil {
		t.Fatalf("expected .ofd edit mode to be rejected")
	}
	viewSession, err := adapter.createSession(WPSSessionInput{
		FileID:       "file_doc_1",
		Filename:     "Q4-Report.docx",
		UserID:       "u_bob",
		UserName:     "Bob",
		Mode:         "view",
		VFSStreamURL: mockVFS.URL + "/vfs/file_doc_1",
		PluginToken:  "fdb-plug-tok-secret",
	})
	if err != nil {
		t.Fatalf("createSession view: %v", err)
	}
	if viewSession.CanWrite {
		t.Fatalf("expected CanWrite=false for view session")
	}

	signedCall := func(method, path, token, contentType string, body []byte) *http.Response {
		t.Helper()
		req, reqErr := http.NewRequest(method, cbServer.URL+path, bytes.NewReader(body))
		if reqErr != nil {
			t.Fatalf("new request: %v", reqErr)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if token != "" {
			req.Header.Set(headerWebofficeToken, token)
		}
		SignWPS4Request(req, appID, appSecret, body, getNow())
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("http do %s %s: %v", method, path, doErr)
		}
		return resp
	}

	// 3. GET /v3/3rd/files/{file_id} (file metadata).
	resp := signedCall(http.MethodGet, "/v3/3rd/files/file_doc_1", editSession.WebofficeToken, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("file info status=%d", resp.StatusCode)
	}
	var infoEnv struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&infoEnv)
	_ = resp.Body.Close()
	if infoEnv.Code != 0 || infoEnv.Data["name"] != "Q4-Report.docx" || int(infoEnv.Data["version"].(float64)) != 1 {
		t.Fatalf("unexpected file info payload: %+v", infoEnv)
	}

	// 4. GET /v3/3rd/files/{file_id}/download + follow short-lived stream URL.
	resp = signedCall(http.MethodGet, "/v3/3rd/files/file_doc_1/download", editSession.WebofficeToken, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download info status=%d", resp.StatusCode)
	}
	var dlEnv struct {
		Code int `json:"code"`
		Data struct {
			URL    string `json:"url"`
			Digest string `json:"digest"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dlEnv)
	_ = resp.Body.Close()
	if dlEnv.Code != 0 || dlEnv.Data.URL == "" || dlEnv.Data.Digest != initialSHA {
		t.Fatalf("unexpected download envelope: %+v", dlEnv)
	}

	streamResp, err := http.Get(dlEnv.Data.URL)
	if err != nil {
		t.Fatalf("fetch stream URL: %v", err)
	}
	streamedBytes, _ := io.ReadAll(streamResp.Body)
	_ = streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK || !bytes.Equal(streamedBytes, initialBytes) {
		t.Fatalf("unexpected stream response status=%d body=%q", streamResp.StatusCode, string(streamedBytes))
	}

	// 5. GET /v3/3rd/files/{file_id}/permission (writable vs read-only).
	resp = signedCall(http.MethodGet, "/v3/3rd/files/file_doc_1/permission", editSession.WebofficeToken, "", nil)
	var permEnv struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&permEnv)
	_ = resp.Body.Close()
	if permEnv.Code != 0 || int(permEnv.Data["update"].(float64)) != 1 || permEnv.Data["watermark"] == nil {
		t.Fatalf("unexpected writable permission: %+v", permEnv)
	}

	resp = signedCall(http.MethodGet, "/v3/3rd/files/file_doc_1/permission", viewSession.WebofficeToken, "", nil)
	permEnv.Data = nil
	_ = json.NewDecoder(resp.Body).Decode(&permEnv)
	_ = resp.Body.Close()
	if permEnv.Code != 0 || int(permEnv.Data["update"].(float64)) != 0 {
		t.Fatalf("expected update=0 for read-only token, got %+v", permEnv)
	}

	// 6. POST /v3/3rd/files/{file_id}/upload — read-only token MUST be rejected with 403.
	resp = signedCall(http.MethodPost, "/v3/3rd/files/file_doc_1/upload", viewSession.WebofficeToken, "application/octet-stream", []byte("blocked-write"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only upload, got %d", resp.StatusCode)
	}

	// 7. POST /v3/3rd/files/{file_id}/upload — writable token with multipart upload succeeds & bumps version.
	updatedBytes := []byte("edited-docx-content-v2")
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	part, _ := mw.CreateFormFile("file", "Q4-Report.docx")
	_, _ = part.Write(updatedBytes)
	_ = mw.Close()

	resp = signedCall(http.MethodPost, "/v3/3rd/files/file_doc_1/upload", editSession.WebofficeToken, mw.FormDataContentType(), mpBuf.Bytes())
	var upEnv struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&upEnv)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || upEnv.Code != 0 || int(upEnv.Data["version"].(float64)) != 2 {
		t.Fatalf("expected upload success version=2, status=%d body=%+v", resp.StatusCode, upEnv)
	}
	vfsMu.Lock()
	if vfsWrites != 1 || !bytes.Equal(vfsContent, updatedBytes) {
		t.Fatalf("expected VFS writeback content to match, writes=%d content=%q", vfsWrites, string(vfsContent))
	}
	// Simulate concurrent external edit on VFS to test optimistic lock 409 conflict.
	vfsSHA = "external_concurrent_sha256"
	vfsMu.Unlock()

	resp = signedCall(http.MethodPost, "/v3/3rd/files/file_doc_1/upload", editSession.WebofficeToken, "application/octet-stream", []byte("stale-edit-v3"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", resp.StatusCode)
	}

	// 8. GET /v3/3rd/users?user_ids=u_alice,u_bob.
	resp = signedCall(http.MethodGet, "/v3/3rd/users?user_ids=u_alice,u_bob", editSession.WebofficeToken, "", nil)
	var usersEnv struct {
		Code int             `json:"code"`
		Data []wpsUserRecord `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&usersEnv)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || usersEnv.Code != 0 || len(usersEnv.Data) != 2 {
		t.Fatalf("unexpected users response status=%d body=%+v", resp.StatusCode, usersEnv)
	}

	// 9. Auth hardening checks: missing/tampered WPS-4 signature, stale clock, missing/expired token.
	badReq, _ := http.NewRequest(http.MethodGet, cbServer.URL+"/v3/3rd/files/file_doc_1", nil)
	badReq.Header.Set(headerWebofficeToken, editSession.WebofficeToken)
	badResp, _ := http.DefaultClient.Do(badReq)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when WPS-4 signature missing, got %d", badResp.StatusCode)
	}

	staleReq, _ := http.NewRequest(http.MethodGet, cbServer.URL+"/v3/3rd/files/file_doc_1", nil)
	staleReq.Header.Set(headerWebofficeToken, editSession.WebofficeToken)
	SignWPS4Request(staleReq, appID, appSecret, nil, getNow().Add(-30*time.Minute))
	staleResp, _ := http.DefaultClient.Do(staleReq)
	_ = staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for stale Wps-Docs-Date, got %d", staleResp.StatusCode)
	}

	// Advance clock past token expiry.
	nowMu.Lock()
	now = now.Add(2 * time.Hour)
	nowMu.Unlock()
	expResp := signedCall(http.MethodGet, "/v3/3rd/files/file_doc_1", editSession.WebofficeToken, "", nil)
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired X-Weboffice-Token, got %d", expResp.StatusCode)
	}
}

func TestWPSAdapter_SecurityAndConcurrency(t *testing.T) {
	if _, err := validateEndpointURL("http://169.254.169.254/latest/meta-data", true, "wps_endpoint"); err == nil {
		t.Fatalf("expected cloud metadata endpoint to be blocked even when allowPrivate=true")
	}
	if !isBlockedPublicIP(netip.MustParseAddr("127.0.0.1")) || !isMetadataIP(netip.MustParseAddr("169.254.169.254")) {
		t.Fatalf("expected loopback and metadata IPs to be blocked")
	}
	scrubbed := scrubSecrets("failed Authorization: WPS-4 app1:secret123 app_secret=mysecret Cookie: sid=abc", "mysecret")
	if strings.Contains(scrubbed, "mysecret") || strings.Contains(scrubbed, "secret123") || strings.Contains(scrubbed, "sid=abc") {
		t.Fatalf("scrubSecrets leaked credentials: %q", scrubbed)
	}

	adapter, err := NewAdapter(Config{
		WPSEndpoint:     "https://wps.corp.example.com",
		AppID:           "app1",
		AppSecret:       "sec1",
		CallbackBaseURL: "https://cb.corp.example.com",
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer adapter.Close()

	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, sErr := adapter.createSession(WPSSessionInput{
				FileID:       "doc_concurrent",
				Filename:     "deck.pptx",
				UserID:       "u1",
				VFSStreamURL: "https://vfs.corp.example.com/stream/1",
			}); sErr == nil {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 8 {
		t.Fatalf("expected 8 concurrent sessions to succeed, got %d", okCount.Load())
	}
}
