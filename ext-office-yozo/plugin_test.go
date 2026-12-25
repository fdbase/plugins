package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func TestYozoAdapter_ManifestCompliance(t *testing.T) {
	adapter, err := NewAdapter(Config{})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	m := adapter.ManifestV2()
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m.Slug != "ext-office-yozo" || m.License != "Apache-2.0" {
		t.Fatalf("unexpected manifest identity: slug=%q license=%q", m.Slug, m.License)
	}
	if len(m.UISlots) != 1 || m.UISlots[0].Slot != extsdk.UISlotSpacePreviewTab {
		t.Fatalf("expected 1 space.previewTab uiSlot, got %+v", m.UISlots)
	}
	props := m.UISlots[0].Props
	if props["render_mode"] != "iframe" {
		t.Fatalf("expected render_mode=iframe, got %v", props["render_mode"])
	}
	fm, _ := props["file_match"].(map[string]any)
	exts, _ := fm["extensions"].([]any)
	hasOFD, hasUOF := false, false
	for _, e := range exts {
		if e == ".ofd" {
			hasOFD = true
		}
		if e == ".uof" {
			hasUOF = true
		}
	}
	if !hasOFD || !hasUOF {
		t.Fatalf("expected .ofd and .uof in file_match extensions, got %v", exts)
	}
}

func TestYozoAdapter_StreamingPreview_Cache_Watermark_And_Security(t *testing.T) {
	sourceDoc := []byte("sample-ofd-binary-payload-v1")
	sum := sha256.Sum256(sourceDoc)
	sourceSHA := hex.EncodeToString(sum[:])

	mockVFS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerFDBasePluginToken) != "vfs-secret-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(sourceDoc)
	}))
	defer mockVFS.Close()

	var (
		dcsHits         atomic.Int32
		mu              sync.Mutex
		lastConvertType string
		lastWMContent   string
		lastFilename    string
		lastUploaded    []byte
		returnUnsafeURL atomic.Bool
		rejectAuth      atomic.Bool
	)

	var mockDCS *httptest.Server
	mockDCS = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rejectAuth.Load() || r.Header.Get("X-DCS-API-Key") != "yozo-api-key-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"result":401,"message":"invalid key yozo-api-key-secret Cookie: sid=xyz"}`))
			return
		}
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/composite/upload":
			dcsHits.Add(1)
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, "bad multipart", http.StatusBadRequest)
				return
			}
			var ct, wm, fname string
			var uploaded []byte
			for {
				part, pErr := mr.NextPart()
				if pErr == io.EOF {
					break
				}
				if pErr != nil {
					http.Error(w, pErr.Error(), http.StatusBadRequest)
					return
				}
				data, _ := io.ReadAll(part)
				switch part.FormName() {
				case "convertType":
					ct = string(data)
				case "wmContent":
					wm = string(data)
				case "file":
					fname = part.FileName()
					uploaded = data
				}
				_ = part.Close()
			}
			mu.Lock()
			lastConvertType = ct
			lastWMContent = wm
			lastFilename = fname
			lastUploaded = uploaded
			mu.Unlock()

			viewURL := mockDCS.URL + "/view/preview-123/index.html"
			if returnUnsafeURL.Load() {
				viewURL = "http://evil.attacker.example/xss.html"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":  0,
				"message": "success",
				"data":    []string{viewURL},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockDCS.Close()

	now := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	var nowMu sync.RWMutex
	getNow := func() time.Time {
		nowMu.RLock()
		defer nowMu.RUnlock()
		return now
	}

	adapter, err := NewAdapter(Config{
		DCSEndpoint:      mockDCS.URL,
		APIKey:           "yozo-api-key-secret",
		ConvertType:      "html_hd",
		WatermarkText:    "CONFIDENTIAL - {user}",
		WatermarkEnabled: true,
		CacheTTL:         10 * time.Minute,
		AllowCustomBase:  true,
		Now:              getNow,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer adapter.Close()

	ctx := context.Background()

	// 1. First preview call via wire v2 Dispatch (streams from mockVFS to mockDCS).
	args, _ := json.Marshal(YozoPreviewInput{
		FileID:       "f_ofd_1",
		Filename:     "official-doc.ofd",
		SHA256:       sourceSHA,
		VFSStreamURL: mockVFS.URL + "/vfs/f_ofd_1",
		PluginToken:  "vfs-secret-tok",
		UserName:     "Alice",
	})
	invRaw, _ := json.Marshal(extsdk.ToolInvocation{ToolName: toolYozoPreview, Arguments: args})
	rawResp, rpcErr := adapter.Dispatch(ctx, wireclient.MethodToolInvoke, invRaw)
	if rpcErr != nil {
		t.Fatalf("dispatch yozo_preview: %v", rpcErr)
	}
	var toolRes extsdk.ToolResult
	_ = json.Unmarshal(rawResp, &toolRes)
	if toolRes.IsError {
		t.Fatalf("unexpected tool error: %s", toolRes.Content)
	}
	var out1 YozoPreviewOutput
	_ = json.Unmarshal(toolRes.Data, &out1)
	if out1.CacheHit || out1.DCSConvertCode != "61" || !out1.WatermarkApplied || out1.WatermarkText != "CONFIDENTIAL - Alice" {
		t.Fatalf("unexpected preview output: %+v", out1)
	}
	mu.Lock()
	if lastConvertType != "61" || lastWMContent != "CONFIDENTIAL - Alice" || lastFilename != "official-doc.ofd" || string(lastUploaded) != string(sourceDoc) {
		t.Fatalf("unexpected multipart payload: ct=%q wm=%q fn=%q len=%d", lastConvertType, lastWMContent, lastFilename, len(lastUploaded))
	}
	mu.Unlock()

	// 2. Second preview call with identical SHA-256 + options MUST hit cache without calling DCS.
	out2, err := adapter.generatePreview(ctx, YozoPreviewInput{
		FileID:       "f_ofd_1",
		Filename:     "official-doc.ofd",
		SHA256:       sourceSHA,
		VFSStreamURL: mockVFS.URL + "/vfs/f_ofd_1",
		PluginToken:  "vfs-secret-tok",
		UserName:     "Alice",
	})
	if err != nil {
		t.Fatalf("second preview: %v", err)
	}
	if !out2.CacheHit || out2.PreviewURL != out1.PreviewURL || dcsHits.Load() != 1 {
		t.Fatalf("expected cache hit with dcsHits=1, got hit=%v hits=%d", out2.CacheHit, dcsHits.Load())
	}

	// 3. Different convert_type (pdf) + .uof file misses cache and invokes DCS with code "20".
	out3, err := adapter.generatePreview(ctx, YozoPreviewInput{
		FileID:       "f_uof_2",
		Filename:     "archive.uof",
		VFSStreamURL: mockVFS.URL + "/vfs/f_uof_2",
		PluginToken:  "vfs-secret-tok",
		ConvertType:  "pdf",
		UserName:     "Bob",
	})
	if err != nil {
		t.Fatalf("uof pdf preview: %v", err)
	}
	if out3.CacheHit || out3.DCSConvertCode != "20" || out3.SHA256 != sourceSHA || dcsHits.Load() != 2 {
		t.Fatalf("unexpected uof pdf output: %+v hits=%d", out3, dcsHits.Load())
	}

	// 4. Reject unsafe / off-domain preview URL returned by compromised DCS.
	returnUnsafeURL.Store(true)
	if _, err := adapter.generatePreview(ctx, YozoPreviewInput{
		FileID:       "f_bad",
		Filename:     "doc.docx",
		VFSStreamURL: mockVFS.URL + "/vfs/f_bad",
		PluginToken:  "vfs-secret-tok",
	}); err == nil {
		t.Fatalf("expected off-domain DCS preview URL to be rejected")
	}
	returnUnsafeURL.Store(false)

	// 5. Status check healthy, then reauth_required on 401.
	st := adapter.checkStatus(ctx, YozoStatusInput{})
	if !st.OK || st.Status != "ready" || st.CacheEntries < 2 {
		t.Fatalf("unexpected healthy status: %+v", st)
	}

	rejectAuth.Store(true)
	stBad := adapter.checkStatus(ctx, YozoStatusInput{})
	if stBad.OK || stBad.Status != "reauth_required" {
		t.Fatalf("expected reauth_required status, got %+v", stBad)
	}
	// Verify error sanitization on preview failure with 401 echoing api_key and Cookie.
	_, err = adapter.generatePreview(ctx, YozoPreviewInput{
		FileID:       "f_err",
		Filename:     "err.docx",
		VFSStreamURL: mockVFS.URL + "/vfs/f_err",
		PluginToken:  "vfs-secret-tok",
	})
	if err == nil {
		t.Fatalf("expected error on 401")
	}
	if strings.Contains(err.Error(), "yozo-api-key-secret") || strings.Contains(err.Error(), "sid=xyz") {
		t.Fatalf("secret leaked in error message: %q", err.Error())
	}
	rejectAuth.Store(false)

	// 6. SSRF check: cloud metadata endpoint blocked even when allowPrivate=true.
	if _, err := validateEndpointURL("http://169.254.169.254/latest", true, "dcs_endpoint"); err == nil {
		t.Fatalf("expected metadata endpoint to be rejected")
	}

	// 7. Concurrent cache reads/writes under -race.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = adapter.generatePreview(ctx, YozoPreviewInput{
				FileID:       "f_ofd_1",
				Filename:     "official-doc.ofd",
				SHA256:       sourceSHA,
				VFSStreamURL: mockVFS.URL + "/vfs/f_ofd_1",
				PluginToken:  "vfs-secret-tok",
				UserName:     "Alice",
			})
		}()
	}
	wg.Wait()
}
