package netsecutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk/netsec"
)

const (
	DefaultVFSTimeout     = 30 * time.Second
	DefaultMaxVFSBytes    = 50 << 20 // 50 MiB
	maxVFSErrorReplyBytes = 1 << 20
)

var (
	// ErrVFSOriginUnconfigured is returned when FDBaseInternalURL is not configured (fail closed).
	ErrVFSOriginUnconfigured = errors.New("vfs stream target rejected: FDBaseInternalURL origin is not configured")
	// ErrVFSOriginMismatch is returned when a vfs_stream_url does not match the pinned FDBaseInternalURL origin.
	ErrVFSOriginMismatch = errors.New("vfs stream target rejected: origin does not match pinned FDBaseInternalURL")
	// ErrVFSRedirectBlocked is returned when a VFS stream request receives any HTTP redirect.
	ErrVFSRedirectBlocked = errors.New("redirects are forbidden for vfs stream requests")
)

// DeriveOriginFromEndpoint derives an http(s)://host[:port] origin from an ext/wire v2
// endpoint (ws://, wss://, http://, or https://). Returns "" if endpoint cannot be parsed.
func DeriveOriginFromEndpoint(endpoint string) string {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	switch scheme {
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	case "http", "https":
	default:
		return ""
	}
	return scheme + "://" + u.Host
}

// NormalizeOrigin extracts the canonical (scheme, host:port) origin of an http/https URL.
func NormalizeOrigin(rawURL string) (scheme, hostPort string, err error) {
	u, parseErr := url.Parse(strings.TrimSpace(rawURL))
	if parseErr != nil || u.Scheme == "" || u.Host == "" {
		return "", "", errors.New("invalid http/https origin URL")
	}
	scheme = strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("unsupported origin scheme %q", u.Scheme)
	}
	if u.User != nil {
		return "", "", errors.New("origin URL must not contain embedded credentials")
	}
	norm, ok := normalizeHostPort(scheme, u.Host)
	if !ok {
		return "", "", errors.New("invalid origin host")
	}
	return scheme, norm, nil
}

// ValidateVFSStreamURL validates that rawURL is a clean http/https URL with no embedded
// credentials, does not target cloud metadata hosts/IPs, and strictly matches the origin
// (scheme + canonical host:port) of fdbaseInternalURL via extsdk/netsec.VFSStreamClient.
func ValidateVFSStreamURL(rawURL, fdbaseInternalURL string) (*url.URL, error) {
	pinned := strings.TrimSpace(fdbaseInternalURL)
	if pinned == "" {
		return nil, ErrVFSOriginUnconfigured
	}
	if _, _, err := NormalizeOrigin(pinned); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrVFSOriginUnconfigured, err)
	}
	sdkClient, err := netsec.NewVFSStreamClient(netsec.VFSStreamConfig{
		FDBaseInternalURL: pinned,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrVFSOriginUnconfigured, err)
	}
	return validateVFSURLWithSDK(sdkClient, rawURL)
}

func validateVFSURLWithSDK(sdkClient *netsec.VFSStreamClient, rawURL string) (*url.URL, error) {
	u, err := sdkClient.ValidateTargetURL(rawURL)
	if err != nil {
		if errors.Is(err, netsec.ErrOriginMismatch) {
			return nil, fmt.Errorf("%w: %w", ErrVFSOriginMismatch, err)
		}
		return nil, err
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if IsMetadataHost(host) {
		return nil, fmt.Errorf("vfs_stream_url targets forbidden metadata host %q", host)
	}
	return u, nil
}

// safeInternalVFSDialContext allows loopback and private RFC1918 FDBase hosts while still
// blocking link-local / cloud metadata IPs after DNS resolution (anti-DNS-rebinding).
func safeInternalVFSDialContext(dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid vfs dial address %q", address)
		}
		if IsMetadataHost(host) {
			return nil, fmt.Errorf("vfs dial to forbidden metadata host %q blocked", host)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if IsMetadataIP(ip) {
				return nil, fmt.Errorf("vfs dial to forbidden IP %s blocked", ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		}
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("vfs dns lookup failed for %q: %w", host, err)
		}
		if len(resolved) == 0 {
			return nil, fmt.Errorf("vfs dns lookup returned no addresses for %q", host)
		}
		safeIPs := make([]netip.Addr, 0, len(resolved))
		for _, r := range resolved {
			addr, ok := netip.AddrFromSlice(r.IP)
			if !ok || IsMetadataIP(addr) {
				return nil, fmt.Errorf("vfs dial to resolved metadata/link-local IP for %q blocked", host)
			}
			safeIPs = append(safeIPs, addr.Unmap())
		}
		var lastErr error
		for _, ip := range safeIPs {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// VFSStreamClient is an origin-pinned HTTP client for internal FDBase VFS/CAS stream calls
// backed directly by extsdk/netsec.VFSStreamClient.
// It strictly verifies that every target URL matches FDBaseInternalURL's exact origin,
// disables HTTP redirects, bypasses ambient HTTP_PROXY/HTTPS_PROXY (so X-FDBase-Plugin-Token
// is never leaked to external proxies), and blocks cloud metadata IPs after DNS resolution.
type VFSStreamClient struct {
	pinnedOrigin string
	defaultToken string
	timeout      time.Duration
	transport    http.RoundTripper
	sdkClient    *netsec.VFSStreamClient
}

// NewVFSStreamClient builds an origin-pinned VFSStreamClient delegating origin-pinning,
// token attachment, and proxy-bypassed streaming to extsdk/netsec.VFSStreamClient.
// If baseClient is non-nil, its Transport and Timeout are reused (with redirects strictly blocked).
func NewVFSStreamClient(fdbaseInternalURL, defaultToken string, timeout time.Duration, baseClient *http.Client) *VFSStreamClient {
	if timeout <= 0 {
		timeout = DefaultVFSTimeout
	}
	var tr http.RoundTripper
	if baseClient != nil {
		if baseClient.Timeout > 0 {
			timeout = baseClient.Timeout
		}
		tr = baseClient.Transport
	}
	if tr == nil {
		tr = &http.Transport{
			// Explicitly disable ambient HTTP_PROXY/HTTPS_PROXY so internal
			// X-FDBase-Plugin-Token credentials can never leak to a proxy.
			Proxy:                 nil,
			DialContext:           safeInternalVFSDialContext(nil),
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: timeout,
		}
	}

	pinned := strings.TrimRight(strings.TrimSpace(fdbaseInternalURL), "/")
	tok := strings.TrimSpace(defaultToken)
	var sdkClient *netsec.VFSStreamClient
	if pinned != "" {
		if _, _, err := NormalizeOrigin(pinned); err == nil {
			if sc, err := netsec.NewVFSStreamClient(netsec.VFSStreamConfig{
				FDBaseInternalURL: pinned,
				PluginToken:       tok,
				Timeout:           timeout,
				Transport:         tr,
			}); err == nil {
				sdkClient = sc
			}
		}
	}
	return &VFSStreamClient{
		pinnedOrigin: pinned,
		defaultToken: tok,
		timeout:      timeout,
		transport:    tr,
		sdkClient:    sdkClient,
	}
}

// PinnedOrigin returns the configured FDBaseInternalURL origin.
func (c *VFSStreamClient) PinnedOrigin() string {
	if c == nil {
		return ""
	}
	return c.pinnedOrigin
}

// SDKClient returns the underlying extsdk/netsec.VFSStreamClient when configured.
func (c *VFSStreamClient) SDKClient() *netsec.VFSStreamClient {
	if c == nil {
		return nil
	}
	return c.sdkClient
}

// ValidateURL verifies rawURL is strictly pinned to this client's FDBaseInternalURL origin.
func (c *VFSStreamClient) ValidateURL(rawURL string) (*url.URL, error) {
	if c == nil || c.sdkClient == nil {
		return nil, ErrVFSOriginUnconfigured
	}
	return validateVFSURLWithSDK(c.sdkClient, rawURL)
}

// CloseIdleConnections releases idle HTTP connections held by the underlying transport.
func (c *VFSStreamClient) CloseIdleConnections() {
	if c == nil || c.transport == nil {
		return
	}
	if closer, ok := c.transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (c *VFSStreamClient) sdkClientForToken(overrideToken string) (*netsec.VFSStreamClient, string, error) {
	if c == nil || c.sdkClient == nil {
		return nil, "", ErrVFSOriginUnconfigured
	}
	tok := strings.TrimSpace(overrideToken)
	if tok == "" || tok == c.defaultToken {
		return c.sdkClient, c.defaultToken, nil
	}
	sc, err := netsec.NewVFSStreamClient(netsec.VFSStreamConfig{
		FDBaseInternalURL: c.pinnedOrigin,
		PluginToken:       tok,
		Timeout:           c.timeout,
		Transport:         c.transport,
	})
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrVFSOriginUnconfigured, err)
	}
	return sc, tok, nil
}

// Do validates rawURL against the pinned FDBaseInternalURL origin via extsdk/netsec.VFSStreamClient,
// attaches X-FDBase-Plugin-Token (using overrideToken if non-empty, otherwise defaultToken),
// and executes the request with redirects strictly disabled.
func (c *VFSStreamClient) Do(ctx context.Context, method, rawURL, overrideToken string, body io.Reader, headers map[string]string) (*http.Response, error) {
	u, err := c.ValidateURL(rawURL)
	if err != nil {
		return nil, err
	}
	sc, tok, err := c.sdkClientForToken(overrideToken)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("build vfs stream %s request: %w", method, err)
	}
	for k, v := range headers {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := sc.Do(req)
	if err != nil {
		return nil, errors.New(ScrubSecrets(err.Error(), tok))
	}
	return resp, nil
}

// GetBytes downloads a bounded payload from an origin-pinned VFS stream URL.
func (c *VFSStreamClient) GetBytes(ctx context.Context, rawURL, overrideToken string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxVFSBytes
	}
	resp, err := c.Do(ctx, http.MethodGet, rawURL, overrideToken, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("vfs stream GET failed with HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read vfs stream body: %s", ScrubSecrets(err.Error(), overrideToken, c.defaultToken))
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("vfs stream payload exceeds max %d bytes", maxBytes)
	}
	return data, nil
}

// PutBytes uploads a payload with SHA-256 integrity header to an origin-pinned VFS stream URL.
func (c *VFSStreamClient) PutBytes(ctx context.Context, rawURL, overrideToken, contentType string, payload []byte, extraHeaders map[string]string) error {
	u, err := c.ValidateURL(rawURL)
	if err != nil {
		return err
	}
	sc, tok, err := c.sdkClientForToken(overrideToken)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build vfs stream PUT request: %w", err)
	}
	req.ContentLength = int64(len(payload))
	if strings.TrimSpace(contentType) != "" {
		req.Header.Set("Content-Type", strings.TrimSpace(contentType))
	}
	req.Header.Set("X-Content-SHA256", hex.EncodeToString(sum[:]))
	for k, v := range extraHeaders {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := sc.Do(req)
	if err != nil {
		return errors.New(ScrubSecrets(err.Error(), tok))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("vfs stream PUT failed with HTTP %d", resp.StatusCode)
	}
	return nil
}

// AttachmentUploadMeta describes metadata for uploading a connector-downloaded attachment
// into the FDBase host VFS/CAS stream endpoint (`PUT /api/v1/ext/vfs-stream`).
type AttachmentUploadMeta struct {
	SpaceSlug   string
	FileToken   string
	Filename    string
	MimeType    string
	ETag        string
	UploadURL   string
	UploadToken string
}

// UploadAttachmentResult holds the host-confirmed fdb:// URI and computed digest/size.
type UploadAttachmentResult struct {
	VFSURI    string
	SHA256    string
	SizeBytes int64
}

// UploadAttachment streams body (bounded to maxBytes) to the origin-pinned FDBase VFS/CAS
// endpoint via HTTP PUT and returns the host-confirmed fdb:// URI + SHA-256 + exact byte count.
func (c *VFSStreamClient) UploadAttachment(ctx context.Context, meta AttachmentUploadMeta, body io.Reader, maxBytes int64) (*UploadAttachmentResult, error) {
	if c == nil || c.pinnedOrigin == "" {
		return nil, ErrVFSOriginUnconfigured
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxVFSBytes
	}
	rawTarget := strings.TrimSpace(meta.UploadURL)
	if rawTarget == "" {
		rawTarget = c.pinnedOrigin + "/api/v1/ext/vfs-stream"
	}
	u, err := c.ValidateURL(rawTarget)
	if err != nil {
		return nil, err
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/api/v1/ext/vfs-stream"
	}

	hasher := sha256.New()
	limited := &limitCountingReader{
		r:      io.TeeReader(body, hasher),
		limit:  maxBytes,
		exceed: false,
	}

	// Stream via io.Pipe so we do not buffer full attachments in RAM, while enforcing maxBytes.
	pr, pw := io.Pipe()
	copyErrCh := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(pw, limited)
		if copyErr == nil && limited.exceed {
			copyErr = fmt.Errorf("attachment exceeded max size of %d bytes", maxBytes)
		}
		_ = pw.CloseWithError(copyErr)
		copyErrCh <- copyErr
	}()

	mimeType := strings.TrimSpace(meta.MimeType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	headers := map[string]string{
		"Content-Type":        mimeType,
		"X-FDBase-Space-Slug": strings.TrimSpace(meta.SpaceSlug),
		"X-FDBase-File-Token": strings.TrimSpace(meta.FileToken),
		"X-FDBase-Filename":   sanitizeFilenameHeader(meta.Filename),
	}
	if meta.ETag != "" {
		headers["X-Source-ETag"] = strings.TrimSpace(meta.ETag)
	}

	resp, doErr := c.Do(ctx, http.MethodPut, u.String(), meta.UploadToken, pr, headers)
	_ = pr.Close()
	copyErr := <-copyErrCh
	if copyErr != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, copyErr
	}
	if doErr != nil {
		return nil, fmt.Errorf("host VFS attachment upload failed: %w", doErr)
	}
	defer resp.Body.Close()

	raw, readErr := ReadBoundedBody(resp.Body, maxVFSErrorReplyBytes)
	if readErr != nil {
		return nil, fmt.Errorf("read host VFS upload response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("host VFS upload returned HTTP %d: %s", resp.StatusCode, ScrubSecrets(string(raw), meta.UploadToken, c.defaultToken))
	}

	var parsed struct {
		VFSURI  string `json:"vfs_uri"`
		URI     string `json:"uri"`
		RelPath string `json:"rel_path"`
		FileID  string `json:"file_id"`
		ID      string `json:"id"`
		SHA256  string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode host VFS upload response: %w", err)
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	uri := strings.TrimSpace(parsed.VFSURI)
	if uri == "" {
		uri = strings.TrimSpace(parsed.URI)
	}
	if uri == "" {
		sp := strings.TrimSpace(meta.SpaceSlug)
		if sp == "" {
			sp = "default"
		}
		switch {
		case strings.TrimSpace(parsed.RelPath) != "":
			uri = fmt.Sprintf("fdb://%s/vfs/file/%s", sp, strings.TrimLeft(strings.TrimSpace(parsed.RelPath), "/"))
		case strings.TrimSpace(parsed.FileID) != "":
			uri = fmt.Sprintf("fdb://%s/vfs/file/%s", sp, strings.TrimSpace(parsed.FileID))
		case strings.TrimSpace(parsed.ID) != "":
			uri = fmt.Sprintf("fdb://%s/vfs/file/%s", sp, strings.TrimSpace(parsed.ID))
		case strings.TrimSpace(parsed.SHA256) != "":
			uri = fmt.Sprintf("fdb://%s/vfs/file/%s", sp, strings.TrimSpace(parsed.SHA256))
		default:
			return nil, errors.New("host VFS upload response missing vfs_uri, rel_path, file_id, or sha256")
		}
	}
	return &UploadAttachmentResult{
		VFSURI:    uri,
		SHA256:    digest,
		SizeBytes: limited.read,
	}, nil
}

type limitCountingReader struct {
	r      io.Reader
	limit  int64
	read   int64
	exceed bool
}

func (l *limitCountingReader) Read(p []byte) (int, error) {
	if l.read > l.limit {
		l.exceed = true
		return 0, io.EOF
	}
	maxRead := l.limit - l.read + 1
	if int64(len(p)) > maxRead {
		p = p[:maxRead]
	}
	n, err := l.r.Read(p)
	l.read += int64(n)
	if l.read > l.limit {
		l.exceed = true
		return 0, fmt.Errorf("attachment exceeded max size of %d bytes", l.limit)
	}
	return n, err
}

func sanitizeFilenameHeader(name string) string {
	s := strings.TrimSpace(wsReplacer.Replace(name))
	s = strings.ReplaceAll(s, "\x00", "")
	if s == "" {
		return "attachment.bin"
	}
	if len(s) > 180 {
		s = s[:180]
	}
	return s
}
