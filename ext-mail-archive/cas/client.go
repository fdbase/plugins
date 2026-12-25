package cas

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// PluginSlug is the canonical plugin identifier used for CAS namespace prefix isolation.
	PluginSlug = "ext-mail-archive"

	// HeaderPluginToken authenticates sidecar calls to the L2-CAS-01 data plane.
	HeaderPluginToken = "X-FDBase-Plugin-Token"
	// HeaderPluginSlug identifies the calling plugin for namespace prefix isolation in L2-CAS-01.
	HeaderPluginSlug = "X-FDBase-Plugin-Slug"
	// HeaderBlobContentType carries the original MIME type when GET locks Content-Type to application/octet-stream.
	HeaderBlobContentType = "X-Blob-Content-Type"

	// DefaultMaxObjectBytes enforces the 128 MiB single-object ceiling (ADR-0014).
	DefaultMaxObjectBytes int64 = 128 << 20
)

var (
	ErrInvalidDigest    = errors.New("cas: invalid sha256 digest")
	ErrInvalidOrgID     = errors.New("cas: invalid org_id")
	ErrNotFound         = errors.New("cas: object not found")
	ErrForbidden        = errors.New("cas: forbidden cross-tenant or unauthorized access")
	ErrChecksumMismatch = errors.New("cas: sha256 digest mismatch")
	ErrObjectTooLarge   = errors.New("cas: object exceeds size limit")
)

// BlobMeta describes an immutable content-addressed object stored in S3/RustFS or local CAS.
type BlobMeta struct {
	OrgID       string `json:"org_id"`
	SHA256      string `json:"sha256"`
	BlobKey     string `json:"blob_key"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type,omitempty"`
	Existed     bool   `json:"existed,omitempty"`
}

// Store abstracts the L2-CAS-01 streaming data plane (HTTP client or local os.Root fallback).
type Store interface {
	Stat(ctx context.Context, orgID, sha256Hex string) (BlobMeta, bool, error)
	Put(ctx context.Context, orgID, sha256Hex, contentType string, r io.Reader, size int64) (BlobMeta, error)
	Get(ctx context.Context, orgID, sha256Hex, rangeHeader string) (io.ReadCloser, BlobMeta, error)
	Delete(ctx context.Context, orgID, sha256Hex string) error
}

// PutWithDedup performs an O(1) HEAD existence check before uploading unless forcePut is true
// (forcePut MUST be set when recovering from a concurrent GC 'deleting' state to avoid TOCTOU data loss).
func PutWithDedup(
	ctx context.Context,
	st Store,
	orgID, sha256Hex, contentType string,
	r io.Reader,
	size int64,
	forcePut bool,
) (BlobMeta, error) {
	if !forcePut {
		if meta, ok, err := st.Stat(ctx, orgID, sha256Hex); err == nil && ok {
			meta.Existed = true
			return meta, nil
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return BlobMeta{}, err
		}
	}
	return st.Put(ctx, orgID, sha256Hex, contentType, r, size)
}

// PluginBlobKey returns the canonical namespace-isolated CAS key:
//
//	blobs/<orgID>/ext/ext-mail-archive/<sha256[0:2]>/<sha256>
func PluginBlobKey(orgID, sha256Hex string) (string, error) {
	org, err := sanitizeOrgID(orgID)
	if err != nil {
		return "", err
	}
	digest, err := validateSHA256(sha256Hex)
	if err != nil {
		return "", err
	}
	return path.Join("blobs", org, "ext", PluginSlug, digest[:2], digest), nil
}

func sanitizeOrgID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 128 {
		return "", ErrInvalidOrgID
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return "", fmt.Errorf("%w: forbidden character in %q", ErrInvalidOrgID, raw)
		}
	}
	return s, nil
}

func validateSHA256(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 64 {
		return "", fmt.Errorf("%w: length %d", ErrInvalidDigest, len(s))
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", fmt.Errorf("%w: non-hex byte", ErrInvalidDigest)
		}
	}
	return s, nil
}

// HTTPClientConfig configures an L2-CAS-01 streaming HTTP client.
type HTTPClientConfig struct {
	BaseURL        string
	PluginToken    string
	MaxObjectBytes int64
	HTTPClient     *http.Client
}

// HTTPClient streams blobs to/from fdbased's L2-CAS-01 data plane without holding S3 credentials.
type HTTPClient struct {
	baseURL        string
	pluginToken    string
	maxObjectBytes int64
	client         *http.Client
}

// NewHTTPClient creates an L2-CAS-01 client targeting /api/v1/ext/cas/{org_id}/{sha256}.
func NewHTTPClient(cfg HTTPClientConfig) (*HTTPClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("cas: base URL is required")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("cas: invalid base URL %q", cfg.BaseURL)
	}
	maxBytes := cfg.MaxObjectBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxObjectBytes
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: 5 * time.Minute,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return errors.New("cas: redirects are forbidden to prevent plugin token leakage")
			},
		}
	} else if hc.CheckRedirect == nil {
		cp := *hc
		cp.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return errors.New("cas: redirects are forbidden to prevent plugin token leakage")
		}
		hc = &cp
	}
	return &HTTPClient{
		baseURL:        base,
		pluginToken:    strings.TrimSpace(cfg.PluginToken),
		maxObjectBytes: maxBytes,
		client:         hc,
	}, nil
}

func (c *HTTPClient) endpoint(orgID, sha256Hex string) (string, string, string, error) {
	org, err := sanitizeOrgID(orgID)
	if err != nil {
		return "", "", "", err
	}
	digest, err := validateSHA256(sha256Hex)
	if err != nil {
		return "", "", "", err
	}
	return fmt.Sprintf("%s/api/v1/ext/cas/%s/%s", c.baseURL, url.PathEscape(org), digest), org, digest, nil
}

func (c *HTTPClient) applyAuth(req *http.Request) {
	if c.pluginToken != "" {
		req.Header.Set(HeaderPluginToken, c.pluginToken)
	}
	req.Header.Set(HeaderPluginSlug, PluginSlug)
}

// Stat executes HEAD /api/v1/ext/cas/{org_id}/{sha256} for zero-byte dedup short-circuiting.
func (c *HTTPClient) Stat(ctx context.Context, orgID, sha256Hex string) (BlobMeta, bool, error) {
	ep, org, digest, err := c.endpoint(orgID, sha256Hex)
	if err != nil {
		return BlobMeta{}, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, ep, nil)
	if err != nil {
		return BlobMeta{}, false, err
	}
	c.applyAuth(req)

	resp, err := c.client.Do(req)
	if err != nil {
		return BlobMeta{}, false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	switch resp.StatusCode {
	case http.StatusOK:
		sz, _ := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-Blob-Size")), 10, 64)
		if sz <= 0 && resp.ContentLength > 0 {
			sz = resp.ContentLength
		}
		key := strings.TrimSpace(resp.Header.Get("X-Blob-Key"))
		if key == "" {
			key, _ = PluginBlobKey(org, digest)
		}
		ct := strings.TrimSpace(resp.Header.Get(HeaderBlobContentType))
		if ct == "" {
			ct = resp.Header.Get("Content-Type")
		}
		return BlobMeta{
			OrgID:       org,
			SHA256:      digest,
			BlobKey:     key,
			SizeBytes:   sz,
			ContentType: ct,
			Existed:     true,
		}, true, nil
	case http.StatusNotFound:
		return BlobMeta{}, false, nil
	case http.StatusForbidden, http.StatusUnauthorized:
		return BlobMeta{}, false, ErrForbidden
	default:
		return BlobMeta{}, false, fmt.Errorf("cas: HEAD unexpected status %d", resp.StatusCode)
	}
}

// Put streams r directly to PUT /api/v1/ext/cas/{org_id}/{sha256} with bounded RAM and SHA-256 enforcement.
func (c *HTTPClient) Put(ctx context.Context, orgID, sha256Hex, contentType string, r io.Reader, size int64) (BlobMeta, error) {
	if r == nil {
		return BlobMeta{}, errors.New("cas: reader is nil")
	}
	ep, org, digest, err := c.endpoint(orgID, sha256Hex)
	if err != nil {
		return BlobMeta{}, err
	}
	if size > c.maxObjectBytes {
		return BlobMeta{}, fmt.Errorf("%w: %d > %d", ErrObjectTooLarge, size, c.maxObjectBytes)
	}

	// Stream via pipe so we verify SHA-256 and max size without buffering payload in memory.
	pr, pw := io.Pipe()
	type streamRes struct {
		n      int64
		digest string
		err    error
	}
	resCh := make(chan streamRes, 1)
	go func() {
		h := sha256.New()
		mw := io.MultiWriter(pw, h)
		n, copyErr := io.Copy(mw, io.LimitReader(r, c.maxObjectBytes+1))
		if copyErr != nil {
			_ = pw.CloseWithError(copyErr)
			resCh <- streamRes{n: n, err: copyErr}
			return
		}
		if n > c.maxObjectBytes {
			_ = pw.CloseWithError(ErrObjectTooLarge)
			resCh <- streamRes{n: n, err: ErrObjectTooLarge}
			return
		}
		got := hex.EncodeToString(h.Sum(nil))
		if got != digest {
			_ = pw.CloseWithError(ErrChecksumMismatch)
			resCh <- streamRes{n: n, digest: got, err: ErrChecksumMismatch}
			return
		}
		_ = pw.Close()
		resCh <- streamRes{n: n, digest: got}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, ep, pr)
	if err != nil {
		_ = pr.Close()
		<-resCh
		return BlobMeta{}, err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	req.Header.Set("Content-Type", ct)
	c.applyAuth(req)

	resp, doErr := c.client.Do(req)
	_ = pr.Close()
	sr := <-resCh
	if sr.err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return BlobMeta{}, sr.err
	}
	if doErr != nil {
		return BlobMeta{}, doErr
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		key := strings.TrimSpace(resp.Header.Get("X-Blob-Key"))
		if key == "" {
			key, _ = PluginBlobKey(org, digest)
		}
		return BlobMeta{
			OrgID:       org,
			SHA256:      digest,
			BlobKey:     key,
			SizeBytes:   sr.n,
			ContentType: ct,
			Existed:     resp.StatusCode == http.StatusOK,
		}, nil
	case http.StatusBadRequest:
		return BlobMeta{}, ErrChecksumMismatch
	case http.StatusRequestEntityTooLarge:
		return BlobMeta{}, ErrObjectTooLarge
	case http.StatusForbidden, http.StatusUnauthorized:
		return BlobMeta{}, ErrForbidden
	default:
		return BlobMeta{}, fmt.Errorf("cas: PUT unexpected status %d", resp.StatusCode)
	}
}

// Get streams an object from GET /api/v1/ext/cas/{org_id}/{sha256}, optionally supporting HTTP Range.
func (c *HTTPClient) Get(ctx context.Context, orgID, sha256Hex, rangeHeader string) (io.ReadCloser, BlobMeta, error) {
	ep, org, digest, err := c.endpoint(orgID, sha256Hex)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	if strings.TrimSpace(rangeHeader) != "" {
		req.Header.Set("Range", strings.TrimSpace(rangeHeader))
	}
	c.applyAuth(req)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
		key, _ := PluginBlobKey(org, digest)
		ct := strings.TrimSpace(resp.Header.Get(HeaderBlobContentType))
		if ct == "" {
			ct = resp.Header.Get("Content-Type")
		}
		return resp.Body, BlobMeta{
			OrgID:       org,
			SHA256:      digest,
			BlobKey:     key,
			SizeBytes:   resp.ContentLength,
			ContentType: ct,
		}, nil
	case http.StatusNotFound:
		resp.Body.Close()
		return nil, BlobMeta{}, ErrNotFound
	case http.StatusForbidden, http.StatusUnauthorized:
		resp.Body.Close()
		return nil, BlobMeta{}, ErrForbidden
	default:
		resp.Body.Close()
		return nil, BlobMeta{}, fmt.Errorf("cas: GET unexpected status %d", resp.StatusCode)
	}
}

// Delete removes a blob from this plugin's isolated CAS namespace (only after 24h GC cooldown + zero refs + zero legal holds).
func (c *HTTPClient) Delete(ctx context.Context, orgID, sha256Hex string) error {
	ep, _, _, err := c.endpoint(orgID, sha256Hex)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, ep, nil)
	if err != nil {
		return err
	}
	c.applyAuth(req)

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	case http.StatusForbidden, http.StatusUnauthorized:
		return ErrForbidden
	default:
		return fmt.Errorf("cas: DELETE unexpected status %d", resp.StatusCode)
	}
}

// LocalCASStore provides a kernel-confined os.Root content-addressed blob store for
// local fallback and deterministic unit tests without S3 credentials.
type LocalCASStore struct {
	root           *os.Root
	baseDir        string
	maxObjectBytes int64
	mu             sync.Mutex
}

// NewLocalCASStore initializes an os.Root-confined CAS store at dir.
func NewLocalCASStore(dir string, maxObjectBytes int64) (*LocalCASStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("cas: local dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cas: mkdir %s: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("cas: open root %s: %w", dir, err)
	}
	if maxObjectBytes <= 0 {
		maxObjectBytes = DefaultMaxObjectBytes
	}
	return &LocalCASStore{
		root:           root,
		baseDir:        dir,
		maxObjectBytes: maxObjectBytes,
	}, nil
}

// Close closes the underlying os.Root directory handle.
func (s *LocalCASStore) Close() error {
	if s == nil || s.root == nil {
		return nil
	}
	return s.root.Close()
}

func (s *LocalCASStore) Stat(_ context.Context, orgID, sha256Hex string) (BlobMeta, bool, error) {
	key, err := PluginBlobKey(orgID, sha256Hex)
	if err != nil {
		return BlobMeta{}, false, err
	}
	info, err := s.root.Stat(key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return BlobMeta{}, false, nil
		}
		return BlobMeta{}, false, err
	}
	digest, _ := validateSHA256(sha256Hex)
	org, _ := sanitizeOrgID(orgID)
	return BlobMeta{
		OrgID:     org,
		SHA256:    digest,
		BlobKey:   key,
		SizeBytes: info.Size(),
		Existed:   true,
	}, true, nil
}

func (s *LocalCASStore) Put(ctx context.Context, orgID, sha256Hex, contentType string, r io.Reader, size int64) (BlobMeta, error) {
	if err := ctx.Err(); err != nil {
		return BlobMeta{}, err
	}
	if r == nil {
		return BlobMeta{}, errors.New("cas: reader is nil")
	}
	key, err := PluginBlobKey(orgID, sha256Hex)
	if err != nil {
		return BlobMeta{}, err
	}
	if size > s.maxObjectBytes {
		return BlobMeta{}, fmt.Errorf("%w: %d > %d", ErrObjectTooLarge, size, s.maxObjectBytes)
	}
	org, _ := sanitizeOrgID(orgID)
	digest, _ := validateSHA256(sha256Hex)

	parentRel := path.Dir(key)
	if err := os.MkdirAll(filepath.Join(s.baseDir, filepath.FromSlash(parentRel)), 0o700); err != nil {
		return BlobMeta{}, err
	}

	tmpName := path.Join(parentRel, fmt.Sprintf(".tmp-%s-%d", digest[:12], time.Now().UnixNano()))
	f, err := s.root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return BlobMeta{}, err
	}
	cleanup := func() {
		_ = f.Close()
		_ = s.root.Remove(tmpName)
	}

	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, s.maxObjectBytes+1))
	if copyErr != nil {
		cleanup()
		return BlobMeta{}, copyErr
	}
	if n > s.maxObjectBytes {
		cleanup()
		return BlobMeta{}, fmt.Errorf("%w: > %d bytes", ErrObjectTooLarge, s.maxObjectBytes)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != digest {
		cleanup()
		return BlobMeta{}, fmt.Errorf("%w: want %s got %s", ErrChecksumMismatch, digest, got)
	}
	if err := f.Close(); err != nil {
		_ = s.root.Remove(tmpName)
		return BlobMeta{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	_, statErr := s.root.Stat(key)
	existed := statErr == nil
	if err := os.Rename(filepath.Join(s.baseDir, filepath.FromSlash(tmpName)), filepath.Join(s.baseDir, filepath.FromSlash(key))); err != nil {
		_ = s.root.Remove(tmpName)
		return BlobMeta{}, err
	}
	return BlobMeta{
		OrgID:       org,
		SHA256:      digest,
		BlobKey:     key,
		SizeBytes:   n,
		ContentType: contentType,
		Existed:     existed,
	}, nil
}

func (s *LocalCASStore) Get(ctx context.Context, orgID, sha256Hex, rangeHeader string) (io.ReadCloser, BlobMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, BlobMeta{}, err
	}
	key, err := PluginBlobKey(orgID, sha256Hex)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	f, err := s.root.Open(key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, BlobMeta{}, ErrNotFound
		}
		return nil, BlobMeta{}, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, BlobMeta{}, err
	}
	org, _ := sanitizeOrgID(orgID)
	digest, _ := validateSHA256(sha256Hex)
	totalSize := info.Size()

	if rh := strings.TrimSpace(rangeHeader); rh != "" {
		start, end, rErr := parseByteRange(rh, totalSize)
		if rErr != nil {
			_ = f.Close()
			return nil, BlobMeta{}, rErr
		}
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, BlobMeta{}, err
		}
		length := end - start + 1
		return &limitedReadCloser{Reader: io.LimitReader(f, length), Closer: f}, BlobMeta{
			OrgID:     org,
			SHA256:    digest,
			BlobKey:   key,
			SizeBytes: length,
		}, nil
	}

	return f, BlobMeta{
		OrgID:     org,
		SHA256:    digest,
		BlobKey:   key,
		SizeBytes: totalSize,
	}, nil
}

func (s *LocalCASStore) Delete(_ context.Context, orgID, sha256Hex string) error {
	key, err := PluginBlobKey(orgID, sha256Hex)
	if err != nil {
		return err
	}
	err = s.root.Remove(key)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

func parseByteRange(header string, total int64) (int64, int64, error) {
	if !strings.HasPrefix(strings.ToLower(header), "bytes=") {
		return 0, 0, fmt.Errorf("cas: unsupported range %q", header)
	}
	spec := strings.TrimSpace(header[6:])
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok || strings.Contains(spec, ",") {
		return 0, 0, fmt.Errorf("cas: invalid range %q", header)
	}
	var start, end int64
	if startStr == "" {
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, fmt.Errorf("cas: invalid suffix range %q", header)
		}
		start = max(0, total-suffix)
		end = total - 1
	} else {
		var err error
		start, err = strconv.ParseInt(startStr, 10, 64)
		if err != nil || start < 0 || start >= total {
			return 0, 0, fmt.Errorf("cas: range start out of bounds %q", header)
		}
		if endStr == "" {
			end = total - 1
		} else {
			end, err = strconv.ParseInt(endStr, 10, 64)
			if err != nil || end < start {
				return 0, 0, fmt.Errorf("cas: invalid range end %q", header)
			}
			if end >= total {
				end = total - 1
			}
		}
	}
	return start, end, nil
}
