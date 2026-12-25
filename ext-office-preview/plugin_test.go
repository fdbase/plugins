package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func samplePDFBytes(tag string) []byte {
	return []byte("%PDF-1.7\n% FDBase test preview " + tag + "\n1 0 obj <<>> endobj\n%%EOF\n")
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestManifestCompliance(t *testing.T) {
	plug, err := NewPlugin(Config{
		Backend:  backendLocalSoffice,
		CacheDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m := plug.ManifestV2()
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0 license, got %q", m.License)
	}
	if m.Runtime.Tier != extsdk.TierSidecar {
		t.Fatalf("expected runtime.tier=sidecar, got %q", m.Runtime.Tier)
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("expected bilingual en/zh-CN name and description")
	}

	if len(m.UISlots) != 1 {
		t.Fatalf("expected 1 uiSlot, got %d", len(m.UISlots))
	}
	slot := m.UISlots[0]
	if slot.Slot != extsdk.UISlotSpacePreviewTab {
		t.Fatalf("expected space.previewTab slot, got %q", slot.Slot)
	}
	if got, _ := slot.Props["render_mode"].(string); got != "stream_pdf" {
		t.Fatalf("expected render_mode=stream_pdf, got %q", got)
	}
	if got, _ := slot.Props["default_for_binary"].(bool); !got {
		t.Fatalf("expected default_for_binary=true")
	}

	fm, ok := slot.Props["file_match"].(map[string]any)
	if !ok {
		t.Fatalf("expected file_match map in uiSlot props")
	}
	if maxBytes, _ := fm["max_bytes"].(float64); int64(maxBytes) != defaultMaxSourceBytes {
		t.Fatalf("expected max_bytes=%d, got %v", defaultMaxSourceBytes, fm["max_bytes"])
	}
	rawExts, _ := fm["extensions"].([]any)
	if len(rawExts) != len(AllowedOfficeExtensions) {
		t.Fatalf("expected %d extensions, got %d", len(AllowedOfficeExtensions), len(rawExts))
	}
	for i, want := range AllowedOfficeExtensions {
		if got, _ := rawExts[i].(string); got != want {
			t.Fatalf("extensions[%d]: want %q, got %q", i, want, got)
		}
	}

	// Verify x-secret annotations for all secret-like configSchema fields.
	props, _ := m.ConfigSchema["properties"].(map[string]any)
	for _, secretField := range []string{"gotenberg_basic_auth_password", "gotenberg_api_token"} {
		def, ok := props[secretField].(map[string]any)
		if !ok {
			t.Fatalf("missing configSchema field %q", secretField)
		}
		if isSecret, _ := def["x-secret"].(bool); !isSecret {
			t.Fatalf("configSchema field %q must declare x-secret: true", secretField)
		}
	}

	// Verify egressDomains has no wildcards, raw IPs, or localhost.
	for _, dom := range m.Permissions.EgressDomains {
		if strings.Contains(dom, "*") || strings.EqualFold(dom, "localhost") {
			t.Fatalf("forbidden egressDomain %q", dom)
		}
	}
}

func TestGotenbergV9Converter_SinglePageAndDiagnostics(t *testing.T) {
	var (
		mu              sync.Mutex
		seenSinglePage  []string
		seenDeprecated  int
		seenAuthHeaders []string
		seenFilenames   []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"up"}`))
			return
		case "/forms/libreoffice/convert":
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, "bad multipart: "+err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			seenAuthHeaders = append(seenAuthHeaders, r.Header.Get("Authorization"))
			seenSinglePage = append(seenSinglePage, r.FormValue("singlePage"))
			if r.FormValue("singlePageSheets") != "" {
				seenDeprecated++
			}
			if files := r.MultipartForm.File["files"]; len(files) > 0 {
				seenFilenames = append(seenFilenames, files[0].Filename)
			}
			mu.Unlock()

			// Simulate error scrubbing test when filename is trigger_err.docx
			if files := r.MultipartForm.File["files"]; len(files) > 0 {
				switch files[0].Filename {
				case "trigger_err.docx":
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte("libreoffice crash with secret super-secret-token-xyz"))
					return
				case "bad_magic.docx":
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("<html>not a pdf</html>"))
					return
				case "huge_pdf.docx":
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("A"), 2048)...))
					return
				}
			}

			w.Header().Set("Content-Type", "application/pdf")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(samplePDFBytes("gotenberg"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gc, err := NewGotenbergConverter(GotenbergConfig{
		BaseURL:     srv.URL,
		APIToken:    "super-secret-token-xyz",
		Timeout:     10 * time.Second,
		MaxPDFBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewGotenbergConverter: %v", err)
	}

	if err := gc.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}

	tmpDir := t.TempDir()
	srcXLSX := filepath.Join(tmpDir, "budget.xlsx")
	if err := os.WriteFile(srcXLSX, []byte("PK-fake-xlsx-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	outXLSX := filepath.Join(tmpDir, "budget.pdf")
	res, err := gc.ConvertToPDF(context.Background(), ConvertRequest{
		InputPath:  srcXLSX,
		Filename:   "../../Q4 budget.xlsx",
		Ext:        ".xlsx",
		SinglePage: true,
	}, outXLSX)
	if err != nil {
		t.Fatalf("ConvertToPDF(.xlsx): %v", err)
	}
	if res.Backend != backendGotenberg || res.PDFBytes <= 0 {
		t.Fatalf("unexpected ConvertResult: %+v", res)
	}

	// Non-spreadsheet .docx must NOT send singlePage=true.
	srcDOCX := filepath.Join(tmpDir, "memo.docx")
	if err := os.WriteFile(srcDOCX, []byte("PK-fake-docx-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	outDOCX := filepath.Join(tmpDir, "memo.pdf")
	if _, err := gc.ConvertToPDF(context.Background(), ConvertRequest{
		InputPath:  srcDOCX,
		Filename:   "memo.docx",
		Ext:        ".docx",
		SinglePage: true, // even if true, .docx is not a spreadsheet
	}, outDOCX); err != nil {
		t.Fatalf("ConvertToPDF(.docx): %v", err)
	}

	mu.Lock()
	if seenDeprecated != 0 {
		t.Fatalf("deprecated singlePageSheets field was sent %d times", seenDeprecated)
	}
	if len(seenSinglePage) != 2 || seenSinglePage[0] != "true" || seenSinglePage[1] != "" {
		t.Fatalf("unexpected singlePage values: %#v (want [\"true\", \"\"])", seenSinglePage)
	}
	if seenFilenames[0] != "Q4_budget.xlsx" {
		t.Fatalf("expected sanitized filename Q4_budget.xlsx, got %q", seenFilenames[0])
	}
	if seenAuthHeaders[0] != "Bearer super-secret-token-xyz" {
		t.Fatalf("expected Bearer auth header, got %q", seenAuthHeaders[0])
	}
	mu.Unlock()

	// Error response must scrub secrets.
	_, err = gc.ConvertToPDF(context.Background(), ConvertRequest{
		InputPath: srcDOCX,
		Filename:  "trigger_err.docx",
		Ext:       ".docx",
	}, filepath.Join(tmpDir, "err.pdf"))
	if err == nil {
		t.Fatal("expected error from trigger_err.docx")
	}
	if strings.Contains(err.Error(), "super-secret-token-xyz") {
		t.Fatalf("error leaked secret: %v", err)
	}

	// Non-PDF response must be rejected.
	_, err = gc.ConvertToPDF(context.Background(), ConvertRequest{
		InputPath: srcDOCX,
		Filename:  "bad_magic.docx",
		Ext:       ".docx",
	}, filepath.Join(tmpDir, "bad.pdf"))
	if err == nil || !strings.Contains(err.Error(), "%PDF-") {
		t.Fatalf("expected %%PDF- magic error, got: %v", err)
	}

	// Oversized PDF must be rejected.
	_, err = gc.ConvertToPDF(context.Background(), ConvertRequest{
		InputPath: srcDOCX,
		Filename:  "huge_pdf.docx",
		Ext:       ".docx",
	}, filepath.Join(tmpDir, "huge.pdf"))
	if err == nil || !strings.Contains(err.Error(), "maximum size limit") {
		t.Fatalf("expected max size limit error, got: %v", err)
	}
}

func TestLocalSoffice_HardenedProfileArgsAndProcessGroup(t *testing.T) {
	tmpDir := t.TempDir()
	profileDir := filepath.Join(tmpDir, "lo profile")
	xcuPath, err := writeHardenedLibreOfficeProfile(profileDir)
	if err != nil {
		t.Fatalf("writeHardenedLibreOfficeProfile: %v", err)
	}
	xcuBytes, err := os.ReadFile(xcuPath)
	if err != nil {
		t.Fatalf("read xcu: %v", err)
	}
	xcu := string(xcuBytes)
	for _, needle := range []string{
		`oor:name="DisableMacrosExecution"`,
		`<value>true</value>`,
		`oor:name="MacroSecurityLevel"`,
		`<value>3</value>`,
		`oor:name="BlockUntrustedRefererLinks"`,
		`/org.openoffice.Office.Writer/Content/Update`,
		`/org.openoffice.Office.Calc/Content/Update`,
	} {
		if !strings.Contains(xcu, needle) {
			t.Fatalf("registrymodifications.xcu missing %q", needle)
		}
	}

	outDir := filepath.Join(tmpDir, "out")
	args := buildSofficeArgs(profileDir, outDir, filepath.Join(tmpDir, "sample.docx"))
	joined := strings.Join(args, " ")
	for _, flag := range []string{
		"--headless",
		"--nologo",
		"--nodefault",
		"--norestore",
		"--nolockcheck",
		"-env:UserInstallation=file://",
		"--convert-to pdf",
	} {
		if !strings.Contains(joined, flag) {
			t.Fatalf("soffice args missing %q: %v", flag, args)
		}
	}

	if runtime.GOOS == "windows" {
		t.Skip("shell script fake soffice test runs on unix platforms")
	}

	// Verify secret environment stripping, isolated profile XCU presence, and PDF output with a fake soffice script.
	t.Setenv("FDBASE_PLUGIN_TOKEN", "top-secret-host-token")

	fakeBin := filepath.Join(tmpDir, "fake-soffice.sh")
	script := `#!/bin/sh
set -e
if [ -n "$FDBASE_PLUGIN_TOKEN" ]; then
  echo "LEAKED_TOKEN" >&2
  exit 9
fi
OUT_DIR=""
PROFILE_URI=""
while [ $# -gt 0 ]; do
  case "$1" in
    --outdir) OUT_DIR="$2"; shift 2 ;;
    -env:UserInstallation=*) PROFILE_URI="${1#-env:UserInstallation=}"; shift ;;
    *) shift ;;
  esac
done
PROFILE_DIR="${PROFILE_URI#file://}"
if [ ! -f "$PROFILE_DIR/user/registrymodifications.xcu" ]; then
  echo "MISSING_XCU" >&2
  exit 8
fi
printf '%%PDF-1.7\n%% fake soffice output\n%%%%EOF\n' > "$OUT_DIR/result.pdf"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	srcDoc := filepath.Join(tmpDir, "report.docx")
	if err := os.WriteFile(srcDoc, []byte("fake-docx"), 0o600); err != nil {
		t.Fatal(err)
	}
	outPDF := filepath.Join(tmpDir, "report.pdf")

	lc := NewLocalSofficeConverter(fakeBin, 5*time.Second, 1<<20)
	res, err := lc.ConvertToPDF(context.Background(), ConvertRequest{
		InputPath: srcDoc,
		Filename:  "report.docx",
		Ext:       ".docx",
	}, outPDF)
	if err != nil {
		t.Fatalf("LocalSofficeConverter.ConvertToPDF: %v", err)
	}
	if res.Backend != backendLocalSoffice || res.PDFBytes <= 0 {
		t.Fatalf("unexpected local soffice result: %+v", res)
	}

	// Verify timeout process-group kill terminates hanging soffice + child quickly.
	hangBin := filepath.Join(tmpDir, "hang-soffice.sh")
	hangScript := `#!/bin/sh
sleep 30 &
wait
`
	if err := os.WriteFile(hangBin, []byte(hangScript), 0o700); err != nil {
		t.Fatal(err)
	}
	hangConv := NewLocalSofficeConverter(hangBin, 200*time.Millisecond, 1<<20)
	start := time.Now()
	_, err = hangConv.ConvertToPDF(context.Background(), ConvertRequest{
		InputPath: srcDoc,
		Filename:  "hang.docx",
		Ext:       ".docx",
	}, filepath.Join(tmpDir, "hang.pdf"))
	elapsed := time.Since(start)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded from hanging soffice, got: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("process group kill took too long (%v)", elapsed)
	}
}

func TestPreviewCache_LRU_Recovery_And_Singleflight(t *testing.T) {
	cacheDir := t.TempDir()
	// Capacity enough for ~2 small PDFs (~45 bytes each), forcing eviction on 3rd.
	pdf1 := samplePDFBytes("doc1")
	pdf2 := samplePDFBytes("doc2")
	pdf3 := samplePDFBytes("doc3")
	maxCap := int64(len(pdf1) + len(pdf2) + 4)

	cache, err := NewPreviewCache(cacheDir, maxCap)
	if err != nil {
		t.Fatalf("NewPreviewCache: %v", err)
	}

	writeTmp := func(name string, data []byte) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	k1 := makeCacheKey(sha256HexBytes([]byte("1")), false)
	k2 := makeCacheKey(sha256HexBytes([]byte("2")), false)
	k3 := makeCacheKey(sha256HexBytes([]byte("3")), false)

	if ok, err := cache.PutFile(k1, writeTmp("1.pdf", pdf1)); err != nil || !ok {
		t.Fatalf("PutFile k1: ok=%v err=%v", ok, err)
	}
	if ok, err := cache.PutFile(k2, writeTmp("2.pdf", pdf2)); err != nil || !ok {
		t.Fatalf("PutFile k2: ok=%v err=%v", ok, err)
	}

	// Touch k1 so k2 becomes the LRU candidate.
	f, sz, ok := cache.Open(k1)
	if !ok || sz != int64(len(pdf1)) {
		t.Fatalf("expected k1 cache hit, got ok=%v sz=%d", ok, sz)
	}
	_ = f.Close()

	// Insert k3 -> should evict k2 and retain k1 + k3.
	if ok, err := cache.PutFile(k3, writeTmp("3.pdf", pdf3)); err != nil || !ok {
		t.Fatalf("PutFile k3: ok=%v err=%v", ok, err)
	}

	if f2, _, hit := cache.Open(k2); hit {
		_ = f2.Close()
		t.Fatalf("expected k2 to be evicted by LRU")
	}
	if f1, _, hit := cache.Open(k1); !hit {
		t.Fatalf("expected k1 to remain cached")
	} else {
		_ = f1.Close()
	}
	if f3, _, hit := cache.Open(k3); !hit {
		t.Fatalf("expected k3 to be cached")
	} else {
		_ = f3.Close()
	}

	st := cache.Stats()
	if st.Entries != 2 || st.Evictions < 1 || st.Hits < 3 {
		t.Fatalf("unexpected cache stats: %+v", st)
	}

	// Create a stale .tmp file and reload cache to verify startup recovery + cleanup.
	staleTmp := filepath.Join(cacheDir, "stale.tmp")
	if err := os.WriteFile(staleTmp, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewPreviewCache(cacheDir, maxCap)
	if err != nil {
		t.Fatalf("reload PreviewCache: %v", err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale.tmp to be removed on startup")
	}
	if reloaded.Stats().Entries != 2 {
		t.Fatalf("expected 2 entries recovered, got %d", reloaded.Stats().Entries)
	}
}

type countingConverter struct {
	calls atomic.Int32
	delay time.Duration
}

func (c *countingConverter) ConvertToPDF(ctx context.Context, req ConvertRequest, outputPath string) (ConvertResult, error) {
	c.calls.Add(1)
	if c.delay > 0 {
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return ConvertResult{}, ctx.Err()
		}
	}
	data := samplePDFBytes("singleflight-" + req.Ext)
	if err := os.WriteFile(outputPath, data, 0o600); err != nil {
		return ConvertResult{}, err
	}
	return ConvertResult{Backend: "mock", PDFBytes: int64(len(data))}, nil
}

func (c *countingConverter) Status(context.Context) BackendStatus {
	return BackendStatus{ConfiguredMode: "mock", ActiveBackend: "mock", Healthy: true, Detail: "ok"}
}

func TestRenderPreview_SingleflightConcurrencyDeduplication(t *testing.T) {
	srcContent := []byte("fake-spreadsheet-bytes-for-singleflight")
	srcSHA := sha256HexBytes(srcContent)
	var vfsGets atomic.Int32
	var uploads atomic.Int32

	dataPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/vfs/doc.xlsx":
			vfsGets.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(srcContent)
		case r.Method == http.MethodPut && r.URL.Path == "/preview/upload":
			body, _ := io.ReadAll(r.Body)
			if !isPDFHeader(body) {
				http.Error(w, "invalid pdf", http.StatusBadRequest)
				return
			}
			uploads.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dataPlane.Close()

	conv := &countingConverter{delay: 80 * time.Millisecond}
	plug, err := NewPlugin(Config{
		CacheDir:          t.TempDir(),
		MaxConcurrency:    1,
		ConverterOverride: conv,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := plug.RenderPreview(context.Background(), RenderPreviewInput{
				VFSStreamURL:     dataPlane.URL + "/vfs/doc.xlsx",
				PreviewUploadURL: dataPlane.URL + "/preview/upload",
				Filename:         "quarterly.xlsx",
				SHA256:           srcSHA,
				PluginToken:      "tok-1234",
			})
			if err != nil {
				errCh <- err
				return
			}
			if out.SHA256 != srcSHA || out.PDFBytes <= 0 || !out.SinglePage {
				errCh <- errors.New("unexpected render output")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent RenderPreview failed: %v", err)
	}

	if got := conv.calls.Load(); got != 1 {
		t.Fatalf("expected singleflight to deduplicate into 1 conversion, got %d", got)
	}
	if got := vfsGets.Load(); got != 1 {
		t.Fatalf("expected 1 VFS source fetch, got %d", got)
	}
	if got := uploads.Load(); got != workers {
		t.Fatalf("expected %d preview uploads, got %d", workers, got)
	}
}

func TestRenderPreview_Validation_SizeLimit_And_SSRF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vfs/oversized":
			// Stream without Content-Length to test chunked limit enforcement.
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("X"), 2048))
			if flusher != nil {
				flusher.Flush()
			}
		case "/vfs/small":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("small-docx-payload"))
		case "/preview/upload":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug, err := NewPlugin(Config{
		CacheDir:          t.TempDir(),
		MaxSourceBytes:    512,
		AllowedVFSBaseURL: srv.URL,
		ConverterOverride: &countingConverter{},
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	cases := []struct {
		name    string
		in      RenderPreviewInput
		wantErr string
	}{
		{
			name: "disallowed extension .exe",
			in: RenderPreviewInput{
				VFSStreamURL:     srv.URL + "/vfs/small",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "malware.exe",
			},
			wantErr: "unsupported file extension",
		},
		{
			name: "disallowed extension .pdf",
			in: RenderPreviewInput{
				VFSStreamURL:     srv.URL + "/vfs/small",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "already.pdf",
			},
			wantErr: "unsupported file extension",
		},
		{
			name: "invalid sha256",
			in: RenderPreviewInput{
				VFSStreamURL:     srv.URL + "/vfs/small",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "doc.docx",
				SHA256:           "not-a-sha256",
			},
			wantErr: "sha256",
		},
		{
			name: "aws metadata ssrf",
			in: RenderPreviewInput{
				VFSStreamURL:     "http://169.254.169.254/latest/meta-data/",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "doc.docx",
			},
			wantErr: "forbidden metadata",
		},
		{
			name: "gcp metadata ssrf",
			in: RenderPreviewInput{
				VFSStreamURL:     "http://metadata.google.internal/computeMetadata/v1/",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "doc.docx",
			},
			wantErr: "forbidden metadata",
		},
		{
			name: "file scheme rejected",
			in: RenderPreviewInput{
				VFSStreamURL:     "file:///etc/passwd",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "doc.docx",
			},
			wantErr: "http or https",
		},
		{
			name: "userinfo rejected",
			in: RenderPreviewInput{
				VFSStreamURL:     "http://admin:pass@127.0.0.1/vfs/small",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "doc.docx",
			},
			wantErr: "embedded userinfo",
		},
		{
			name: "path traversal rejected",
			in: RenderPreviewInput{
				VFSStreamURL:     srv.URL + "/vfs/../etc/passwd",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "doc.docx",
			},
			wantErr: "path traversal",
		},
		{
			name: "disallowed origin outside AllowedVFSBaseURL",
			in: RenderPreviewInput{
				VFSStreamURL:     "https://evil.example.com/file.docx",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "doc.docx",
			},
			wantErr: "does not match allowed base",
		},
		{
			name: "oversized source document rejected",
			in: RenderPreviewInput{
				VFSStreamURL:     srv.URL + "/vfs/oversized",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "big.docx",
			},
			wantErr: "exceeds",
		},
		{
			name: "sha256 mismatch rejected",
			in: RenderPreviewInput{
				VFSStreamURL:     srv.URL + "/vfs/small",
				PreviewUploadURL: srv.URL + "/preview/upload",
				Filename:         "doc.docx",
				SHA256:           strings.Repeat("a", 64),
			},
			wantErr: "sha256 mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := plug.RenderPreview(context.Background(), tc.in)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestWireClient_ToolList_Status_And_StreamingRenderE2E(t *testing.T) {
	sourceBytes := []byte("PK\x03\x04-mock-xlsx-payload")
	sourceSHA := sha256HexBytes(sourceBytes)

	var (
		vfsFetchCount   atomic.Int32
		gotenbergCount  atomic.Int32
		uploadCacheHdrs []string
		uploadedPDF     []byte
		mu              sync.Mutex
	)

	gotenbergSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"up"}`))
		case "/forms/libreoffice/convert":
			gotenbergCount.Add(1)
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.FormValue("singlePage") != "true" {
				http.Error(w, "missing singlePage=true", http.StatusBadRequest)
				return
			}
			if r.FormValue("singlePageSheets") != "" {
				http.Error(w, "deprecated singlePageSheets must not be sent", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(samplePDFBytes("e2e-gotenberg"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gotenbergSrv.Close()

	fdbaseDataPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-FDBase-Plugin-Token") != "wire-token-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/vfs-stream/tkt1":
			vfsFetchCount.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(sourceBytes)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/internal/preview/upload/tkt1":
			if r.Header.Get("Content-Type") != "application/pdf" {
				http.Error(w, "wrong content-type", http.StatusBadRequest)
				return
			}
			if r.Header.Get("X-Source-SHA256") != sourceSHA {
				http.Error(w, "wrong source sha", http.StatusBadRequest)
				return
			}
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploadCacheHdrs = append(uploadCacheHdrs, r.Header.Get("X-Preview-Cache"))
			uploadedPDF = body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fdbaseDataPlane.Close()

	plug, err := NewPlugin(Config{
		Backend:      backendGotenberg,
		GotenbergURL: gotenbergSrv.URL,
		CacheDir:     t.TempDir(),
		Token:        "wire-token-secret",
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. tool.list via wireclient.Dispatch
	listRaw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list RPC error: %+v", rpcErr)
	}
	var tools []extsdk.ToolSpec
	if err := json.Unmarshal(listRaw, &tools); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("expected 2 registered tools, got %d", len(tools))
	}
	for _, spec := range tools {
		if !spec.ReadOnly || spec.RiskLevel != extsdk.RiskL0 {
			t.Fatalf("tool %q must be ReadOnly L0, got read_only=%v risk=%q", spec.Name, spec.ReadOnly, spec.RiskLevel)
		}
	}

	// 2. office.preview_status via tool.invoke
	statusParams, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolOfficePreviewStatus,
		Arguments: json.RawMessage(`{}`),
	})
	statusRaw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolInvoke, statusParams)
	if rpcErr != nil {
		t.Fatalf("office.preview_status RPC error: %+v", rpcErr)
	}
	var statusToolRes extsdk.ToolResult
	if err := json.Unmarshal(statusRaw, &statusToolRes); err != nil {
		t.Fatalf("unmarshal status tool result: %v", err)
	}
	var statusOut PreviewStatusOutput
	if err := json.Unmarshal(statusToolRes.Data, &statusOut); err != nil {
		t.Fatalf("unmarshal PreviewStatusOutput: %v", err)
	}
	if !statusOut.Healthy || statusOut.Backend.ActiveBackend != backendGotenberg {
		t.Fatalf("expected healthy gotenberg backend, got %+v", statusOut)
	}

	// 3. First office.render_preview call -> cache miss -> fetch VFS -> Gotenberg v9 -> PUT PDF
	invokeRender := func() RenderPreviewOutput {
		args, _ := json.Marshal(RenderPreviewInput{
			VFSStreamURL:     fdbaseDataPlane.URL + "/api/v1/internal/vfs-stream/tkt1",
			PreviewUploadURL: fdbaseDataPlane.URL + "/api/v1/internal/preview/upload/tkt1",
			Filename:         "sales-2026.xlsx",
			SHA256:           sourceSHA,
			PluginToken:      "wire-token-secret",
		})
		params, _ := json.Marshal(extsdk.ToolInvocation{
			ToolName:  toolOfficeRenderPreview,
			Arguments: args,
		})
		raw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolInvoke, params)
		if rpcErr != nil {
			t.Fatalf("office.render_preview RPC error: %+v", rpcErr)
		}
		var tr extsdk.ToolResult
		if err := json.Unmarshal(raw, &tr); err != nil {
			t.Fatalf("unmarshal render ToolResult: %v", err)
		}
		if tr.IsError {
			t.Fatalf("office.render_preview returned error: %s", tr.Content)
		}
		var out RenderPreviewOutput
		if err := json.Unmarshal(tr.Data, &out); err != nil {
			t.Fatalf("unmarshal RenderPreviewOutput: %v", err)
		}
		return out
	}

	first := invokeRender()
	if first.CacheHit || first.Backend != backendGotenberg || !first.SinglePage || first.SHA256 != sourceSHA {
		t.Fatalf("unexpected first render output: %+v", first)
	}

	// 4. Second call with same SHA-256 -> cache hit -> zero extra VFS/Gotenberg calls, direct PUT PDF
	second := invokeRender()
	if !second.CacheHit || second.Backend != "cache" || second.PDFBytes != first.PDFBytes {
		t.Fatalf("unexpected second render output: %+v", second)
	}

	if vfsFetchCount.Load() != 1 {
		t.Fatalf("expected exactly 1 VFS download across 2 calls, got %d", vfsFetchCount.Load())
	}
	if gotenbergCount.Load() != 1 {
		t.Fatalf("expected exactly 1 Gotenberg conversion across 2 calls, got %d", gotenbergCount.Load())
	}
	mu.Lock()
	if len(uploadCacheHdrs) != 2 || uploadCacheHdrs[0] != "miss" || uploadCacheHdrs[1] != "hit" {
		t.Fatalf("expected X-Preview-Cache headers [miss, hit], got %v", uploadCacheHdrs)
	}
	if !isPDFHeader(uploadedPDF) {
		t.Fatalf("uploaded payload is not a valid PDF")
	}
	mu.Unlock()

	// 5. plugin.health check via wireclient.Dispatch
	healthRaw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil)
	if rpcErr != nil {
		t.Fatalf("plugin.health RPC error: %+v", rpcErr)
	}
	var hs extsdk.HealthStatus
	if err := json.Unmarshal(healthRaw, &hs); err != nil {
		t.Fatalf("unmarshal health status: %v", err)
	}
	if !hs.Healthy || hs.State != "ready" {
		t.Fatalf("unexpected plugin health status: %+v", hs)
	}

	// 6. Unknown tool -> CodeMethodNotFound
	badToolParams, _ := json.Marshal(extsdk.ToolInvocation{ToolName: "office.does_not_exist"})
	_, rpcErr = plug.Dispatch(context.Background(), wireclient.MethodToolInvoke, badToolParams)
	if rpcErr == nil || rpcErr.Code != wireclient.CodeMethodNotFound {
		t.Fatalf("expected CodeMethodNotFound, got %+v", rpcErr)
	}
}
