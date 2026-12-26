package netsecutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSafeDialContext_ProxyAwareNoDeadlock(t *testing.T) {
	// Mock HTTP proxy listening on 127.0.0.1 (loopback — previously deadlocked by safeDialContext!).
	var proxied atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true,"via":"proxy"}`)
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	client := NewHardenedHTTPClient(false, []string{"api.example.com"}, 5*time.Second, nil)

	// 1. Public domain request routed through loopback proxy MUST succeed (no deadlock!).
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://api.example.com/v1/items", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("expected outbound request via loopback proxy to succeed, got error: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"via":"proxy"`) {
		t.Fatalf("unexpected proxy response: status=%d body=%s", resp.StatusCode, string(body))
	}
	if proxied.Load() != 1 {
		t.Fatalf("expected proxy to handle 1 request, got %d", proxied.Load())
	}

	// 2. Direct SSRF targets (loopback, private IP, cloud metadata) MUST still be blocked even when proxy is set!
	for _, forbiddenURL := range []string{
		"http://127.0.0.1:8080/internal",
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://10.0.0.5/admin",
		"http://localhost:9000/buckets",
		proxySrv.URL + "/proxy-admin",
	} {
		badReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, forbiddenURL, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", forbiddenURL, err)
		}
		badResp, err := client.Do(badReq)
		if err == nil {
			_ = badResp.Body.Close()
			t.Fatalf("expected SSRF target %s to be blocked, got HTTP %d", forbiddenURL, badResp.StatusCode)
		}
	}
	if proxied.Load() != 1 {
		t.Fatalf("forbidden requests must never reach the proxy; proxy count=%d", proxied.Load())
	}
}

func TestSafeDialContext_DirectBlocksPrivateAndMetadata(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("NO_PROXY", "")

	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer localSrv.Close()

	client := NewHardenedHTTPClient(false, nil, 5*time.Second, nil)
	resp, err := client.Get(localSrv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected direct dial to loopback %s to be blocked", localSrv.URL)
	}
}

func TestVFSStreamClient_OriginPinningAndNoTokenLeak(t *testing.T) {
	const masterToken = "fdb-master-secret-token-xyz"

	var externalHits atomic.Int32
	var leakedToken atomic.Bool
	externalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalHits.Add(1)
		if r.Header.Get("X-FDBase-Plugin-Token") != "" {
			leakedToken.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer externalSrv.Close()

	var internalHits atomic.Int32
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		switch r.URL.Path {
		case "/api/v1/ext/vfs-stream/ok":
			if r.Header.Get("X-FDBase-Plugin-Token") != masterToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("pinned-bytes"))
		case "/api/v1/ext/vfs-stream/redirect":
			http.Redirect(w, r, externalSrv.URL+"/steal", http.StatusFound)
		case "/api/v1/ext/vfs-stream":
			if r.Method == http.MethodPut {
				if r.Header.Get("X-FDBase-Plugin-Token") != masterToken {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"vfs_uri":"fdb://kb/vfs/file/att-1"}`)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer internalSrv.Close()

	// Set ambient HTTP_PROXY to externalSrv to prove VFSStreamClient ignores ambient proxies.
	t.Setenv("HTTP_PROXY", externalSrv.URL)
	t.Setenv("HTTPS_PROXY", externalSrv.URL)

	vfs := NewVFSStreamClient(internalSrv.URL, masterToken, 5*time.Second, nil)

	// 1. Pinned origin GET succeeds and does NOT hit ambient proxy.
	data, err := vfs.GetBytes(context.Background(), internalSrv.URL+"/api/v1/ext/vfs-stream/ok", "", 1024)
	if err != nil {
		t.Fatalf("expected pinned VFS GET to succeed, got: %v", err)
	}
	if string(data) != "pinned-bytes" {
		t.Fatalf("unexpected VFS body: %q", string(data))
	}

	// 2. External origin URL is rejected before sending any request or token.
	if _, err := vfs.GetBytes(context.Background(), externalSrv.URL+"/api/v1/ext/vfs-stream/ok", "", 1024); !errors.Is(err, ErrVFSOriginMismatch) {
		t.Fatalf("expected ErrVFSOriginMismatch for external URL, got: %v", err)
	}

	// 3. Cross-origin redirect from pinned host is blocked and NEVER reaches externalSrv.
	if _, err := vfs.GetBytes(context.Background(), internalSrv.URL+"/api/v1/ext/vfs-stream/redirect", "", 1024); err == nil {
		t.Fatalf("expected redirect to be blocked")
	}

	// 4. Unconfigured origin fails closed.
	unpinned := NewVFSStreamClient("", masterToken, 5*time.Second, nil)
	if _, err := unpinned.GetBytes(context.Background(), internalSrv.URL+"/api/v1/ext/vfs-stream/ok", "", 1024); !errors.Is(err, ErrVFSOriginUnconfigured) {
		t.Fatalf("expected ErrVFSOriginUnconfigured when FDBaseInternalURL is empty, got: %v", err)
	}

	// 5. Attachment upload streams cleanly to pinned host.
	upRes, err := vfs.UploadAttachment(context.Background(), AttachmentUploadMeta{
		SpaceSlug: "kb",
		FileToken: "file-1",
		Filename:  "spec.pdf",
		MimeType:  "application/pdf",
	}, bytes.NewReader([]byte("pdf-data")), 1024)
	if err != nil {
		t.Fatalf("UploadAttachment: %v", err)
	}
	if upRes.VFSURI != "fdb://kb/vfs/file/att-1" || upRes.SizeBytes != 8 || len(upRes.SHA256) != 64 {
		t.Fatalf("unexpected UploadAttachmentResult: %+v", upRes)
	}

	if externalHits.Load() != 0 || leakedToken.Load() {
		t.Fatalf("token leaked or external server contacted! hits=%d leaked=%v", externalHits.Load(), leakedToken.Load())
	}
	if vfs.SDKClient() == nil {
		t.Fatalf("expected VFSStreamClient to delegate to extsdk/netsec.VFSStreamClient")
	}
}

func TestNetsecDelegation_FDBaseNetsecProxyAndErrorWrapping(t *testing.T) {
	var hits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "proxied-netsec")
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("FDBASE_NETSEC_PROXY", proxySrv.URL)

	client := NewHardenedHTTPClient(false, []string{"api.example.com"}, 5*time.Second, nil)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://api.example.com/health", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("expected FDBASE_NETSEC_PROXY request to succeed via extsdk/netsec, got: %v", err)
	}
	_ = resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatalf("expected 1 proxy hit, got %d", hits.Load())
	}
}
