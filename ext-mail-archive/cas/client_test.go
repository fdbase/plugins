package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestHTTPClientL2CAS01LifecycleAndSecurity(t *testing.T) {
	const (
		validToken = "tok-ext-mail-archive-001"
		validOrg   = "11111111-1111-1111-1111-111111111111"
		otherOrg   = "99999999-9999-9999-9999-999999999999"
	)

	var (
		mu       sync.Mutex
		blobs    = make(map[string][]byte)
		putCalls atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get(HeaderPluginSlug) != PluginSlug {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/ext/cas/")
		org, digest, ok := strings.Cut(trimmed, "/")
		if !ok || org != validOrg {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		key, _ := PluginBlobKey(org, digest)

		switch r.Method {
		case http.MethodHead:
			mu.Lock()
			data, exists := blobs[key]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("X-Blob-Key", key)
			w.Header().Set("X-Blob-Size", strconv.Itoa(len(data)))
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)

		case http.MethodPut:
			putCalls.Add(1)
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if shaHex(raw) != digest {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			blobs[key] = raw
			mu.Unlock()
			w.Header().Set("X-Blob-Key", key)
			w.WriteHeader(http.StatusCreated)

		case http.MethodGet:
			mu.Lock()
			data, exists := blobs[key]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set(HeaderBlobContentType, "application/pdf")
			if r.Header.Get("Range") == "bytes=0-3" && len(data) >= 4 {
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[:4])
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)

		case http.MethodDelete:
			mu.Lock()
			delete(blobs, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	client, err := NewHTTPClient(HTTPClientConfig{
		BaseURL:        srv.URL,
		PluginToken:    validToken,
		MaxObjectBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	ctx := context.Background()
	payload := []byte("hello-cas-01")
	digest := shaHex(payload)

	// 1. First PutWithDedup uploads payload (PUT #1).
	meta, err := PutWithDedup(ctx, client, validOrg, digest, "application/pdf", bytes.NewReader(payload), int64(len(payload)), false)
	if err != nil || meta.Existed || putCalls.Load() != 1 {
		t.Fatalf("first upload failed: meta=%+v puts=%d err=%v", meta, putCalls.Load(), err)
	}

	// 2. Second PutWithDedup short-circuits on HEAD with ZERO PUT network upload!
	meta2, err := PutWithDedup(ctx, client, validOrg, digest, "application/pdf", bytes.NewReader(payload), int64(len(payload)), false)
	if err != nil || !meta2.Existed || putCalls.Load() != 1 {
		t.Fatalf("expected HEAD short-circuit (puts=1), got meta=%+v puts=%d err=%v", meta2, putCalls.Load(), err)
	}

	// 3. ForcePut (during GC 'deleting' recovery) bypasses HEAD and re-PUTs!
	if _, err := PutWithDedup(ctx, client, validOrg, digest, "application/pdf", bytes.NewReader(payload), int64(len(payload)), true); err != nil || putCalls.Load() != 2 {
		t.Fatalf("expected forcePut to trigger PUT #2, puts=%d err=%v", putCalls.Load(), err)
	}

	// 4. Cross-tenant org_id rejected with ErrForbidden (403).
	if _, _, err := client.Stat(ctx, otherOrg, digest); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for cross-tenant org, got %v", err)
	}

	// 5. Tampered SHA-256 rejected with ErrChecksumMismatch!
	if _, err := client.Put(ctx, validOrg, digest, "application/pdf", bytes.NewReader([]byte("tampered-data")), 13); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch, got %v", err)
	}

	// 6. Over-limit payload rejected with ErrObjectTooLarge!
	big := bytes.Repeat([]byte("A"), 2048)
	if _, err := client.Put(ctx, validOrg, shaHex(big), "application/octet-stream", bytes.NewReader(big), int64(len(big))); !errors.Is(err, ErrObjectTooLarge) {
		t.Fatalf("expected ErrObjectTooLarge, got %v", err)
	}

	// 7. Range GET (reads X-Blob-Content-Type despite locked octet-stream) & DELETE.
	rc, getMeta, err := client.Get(ctx, validOrg, digest, "bytes=0-3")
	if err != nil {
		t.Fatalf("Range GET: %v", err)
	}
	if getMeta.ContentType != "application/pdf" {
		t.Fatalf("expected X-Blob-Content-Type application/pdf, got %q", getMeta.ContentType)
	}
	gotRange, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotRange) != "hell" {
		t.Fatalf("range read = %q, want hell", string(gotRange))
	}
	if err := client.Delete(ctx, validOrg, digest); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, exists, err := client.Stat(ctx, validOrg, digest); err != nil || exists {
		t.Fatalf("expected deleted blob not found, exists=%v err=%v", exists, err)
	}
}

func TestLocalCASStoreOsRootIsolationAndRange(t *testing.T) {
	dir := t.TempDir()
	st, err := NewLocalCASStore(dir, 1<<20)
	if err != nil {
		t.Fatalf("NewLocalCASStore: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	orgID := "org-local-1"
	data := []byte("0123456789abcdef")
	digest := shaHex(data)

	// Path traversal org_id must be rejected.
	if _, err := st.Put(ctx, "../escape", digest, "text/plain", bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrInvalidOrgID) {
		t.Fatalf("expected ErrInvalidOrgID for path traversal, got %v", err)
	}

	meta, err := st.Put(ctx, orgID, digest, "text/plain", bytes.NewReader(data), int64(len(data)))
	if err != nil || meta.SizeBytes != int64(len(data)) {
		t.Fatalf("LocalCAS Put failed: %+v err=%v", meta, err)
	}
	rc, _, err := st.Get(ctx, orgID, digest, "bytes=4-7")
	if err != nil {
		t.Fatalf("LocalCAS Range Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "4567" {
		t.Fatalf("LocalCAS Range = %q, want 4567", string(got))
	}
	if err := st.Delete(ctx, orgID, digest); err != nil {
		t.Fatalf("LocalCAS Delete: %v", err)
	}
}
