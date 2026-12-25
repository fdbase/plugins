package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	defaultMaxFileBytes     int64 = 50 << 20 // 50 MiB input limit
	defaultMaxResponseBytes int64 = 20 << 20 // 20 MiB sidecar response limit
	defaultRequestTimeout         = 120 * time.Second
	defaultMaxConcurrency         = 2
	maxSanitizedErrLen            = 512
)

var (
	// ErrSSRFBlocked signals a URL or resolved IP rejected by zero-egress SSRF guardrails.
	ErrSSRFBlocked = errors.New("request blocked by SSRF guardrail")
	// ErrSizeLimitExceeded signals an input document or sidecar response exceeding safety caps.
	ErrSizeLimitExceeded = errors.New("payload exceeds configured safety size limit")

	allowedParseExtSet = map[string]struct{}{
		".pdf":  {},
		".docx": {},
		".doc":  {},
		".xlsx": {},
		".xls":  {},
		".xlsm": {},
		".pptx": {},
		".ppt":  {},
		".odt":  {},
		".ods":  {},
		".odp":  {},
		".rtf":  {},
		".html": {},
		".htm":  {},
		".csv":  {},
		".txt":  {},
		".md":   {},
		".png":  {},
		".jpg":  {},
		".jpeg": {},
		".tif":  {},
		".tiff": {},
		".webp": {},
	}

	awsMetaV6      = netip.MustParseAddr("fd00:ec2::254")
	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|plugin_token|api_key|apikey|key|secret|password|passwd|pwd|auth|authorization|cookie|session|sig|signature|ticket)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
	wsReplacer     = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validateSupportedExtension(filename string) (string, error) {
	trimmed := strings.TrimSpace(filename)
	if trimmed == "" {
		return "", errors.New("filename is required")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", errors.New("filename contains forbidden null byte")
	}
	ext := strings.ToLower(filepath.Ext(trimmed))
	if ext == "" {
		return "", fmt.Errorf("filename %q has no file extension", sanitizeFilename(trimmed, ""))
	}
	if _, ok := allowedParseExtSet[ext]; !ok {
		return "", fmt.Errorf("unsupported document extension %q", ext)
	}
	return ext, nil
}

func sanitizeFilename(filename, fallbackExt string) string {
	base := strings.TrimSpace(filename)
	base = strings.ReplaceAll(base, "\\", "/")
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('_')
		}
	}
	clean := strings.Trim(b.String(), "._ ")
	if clean == "" || clean == "." || clean == ".." {
		clean = "document"
	}
	if fallbackExt != "" && !strings.HasSuffix(strings.ToLower(clean), strings.ToLower(fallbackExt)) {
		clean += fallbackExt
	}
	if len(clean) > 120 {
		ext := filepath.Ext(clean)
		clean = clean[:120-len(ext)] + ext
	}
	return clean
}

// isMetadataOrUnsafeIP blocks cloud metadata, link-local, multicast, and unspecified IPs.
func isMetadataOrUnsafeIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr == awsMetaV6
}

// isInternalOrLoopbackIP reports whether addr is loopback or private (RFC1918 / IPv6 ULA),
// explicitly excluding link-local / cloud metadata / public internet addresses.
func isInternalOrLoopbackIP(addr netip.Addr) bool {
	if !addr.IsValid() || isMetadataOrUnsafeIP(addr) {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate()
}

func isForbiddenMetadataHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	switch h {
	case "metadata.google.internal",
		"metadata.goog",
		"metadata.azure.internal",
		"instance-data",
		"instance-data.ec2.internal":
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return isMetadataOrUnsafeIP(ip)
	}
	return false
}

func hasPathTraversal(u *url.URL) bool {
	check := func(p string) bool {
		if strings.ContainsRune(p, '\x00') || strings.Contains(p, "\\") {
			return true
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." {
				return true
			}
		}
		return false
	}
	if check(u.Path) {
		return true
	}
	if u.RawPath != "" && check(u.RawPath) {
		return true
	}
	if unescaped, err := url.PathUnescape(u.EscapedPath()); err == nil && check(unescaped) {
		return true
	}
	return false
}

func parseHostAllowlist(csv string) map[string]struct{} {
	out := map[string]struct{}{
		"xberg":     {},
		"docling":   {},
		"localhost": {},
		"127.0.0.1": {},
		"::1":       {},
	}
	for _, part := range strings.Split(csv, ",") {
		h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(part), "."))
		if h != "" {
			out[h] = struct{}{}
		}
	}
	return out
}

// validateSidecarURL enforces strict SSRF / zero-egress validation on sidecar URLs.
// Only loopback, RFC1918 private IPs, or explicitly allowlisted internal service hostnames
// are permitted (blocking cloud metadata, public internet IPs/domains, schemes != http/https,
// embedded credentials, and path traversal).
func validateSidecarURL(rawURL, fieldName string, allowedHosts map[string]struct{}) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%s is required", fieldName)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: %s invalid URL: %v", ErrSSRFBlocked, fieldName, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: %s must use http or https scheme, got %q", ErrSSRFBlocked, fieldName, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: %s must not contain embedded userinfo credentials", ErrSSRFBlocked, fieldName)
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return nil, fmt.Errorf("%w: %s missing host", ErrSSRFBlocked, fieldName)
	}
	if isForbiddenMetadataHost(host) {
		return nil, fmt.Errorf("%w: %s targets forbidden metadata or unsafe host %q", ErrSSRFBlocked, fieldName, host)
	}
	if hasPathTraversal(u) {
		return nil, fmt.Errorf("%w: %s contains path traversal segment", ErrSSRFBlocked, fieldName)
	}

	// Literal IP check: must strictly be loopback or RFC1918/ULA private (zero public internet egress).
	if ip, err := netip.ParseAddr(host); err == nil {
		if !isInternalOrLoopbackIP(ip) {
			return nil, fmt.Errorf("%w: %s targets non-private public IP %s (zero-egress policy)", ErrSSRFBlocked, fieldName, ip.String())
		}
		return u, nil
	}

	// Hostname check: must either be in explicit allowedHosts or a bare single-label Docker service
	// / internal domain (.internal, .local, .svc, .cluster.local) — never an arbitrary public FQDN!
	if _, ok := allowedHosts[host]; ok {
		return u, nil
	}
	if !strings.Contains(host, ".") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".svc") ||
		strings.HasSuffix(host, ".cluster.local") {
		return u, nil
	}
	return nil, fmt.Errorf("%w: %s targets non-allowlisted external hostname %q (zero-egress policy)", ErrSSRFBlocked, fieldName, host)
}

// validateVFSStreamURL validates an FDBase VFS stream GET URL against SSRF and optional origin/prefix pinning.
func validateVFSStreamURL(rawURL, allowedBase string, allowedHosts map[string]struct{}) (*url.URL, error) {
	u, err := validateSidecarURL(rawURL, "vfs_stream_url", allowedHosts)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(allowedBase) == "" {
		return u, nil
	}
	base, err := validateSidecarURL(allowedBase, "allowed_vfs_base", allowedHosts)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return nil, fmt.Errorf("%w: vfs_stream_url origin %s://%s does not match allowed base %s://%s",
			ErrSSRFBlocked, u.Scheme, u.Host, base.Scheme, base.Host)
	}
	basePath := strings.TrimRight(base.Path, "/")
	if basePath != "" && u.Path != basePath && !strings.HasPrefix(u.Path, basePath+"/") {
		return nil, fmt.Errorf("%w: vfs_stream_url path %q is outside allowed base prefix %q", ErrSSRFBlocked, u.Path, basePath)
	}
	return u, nil
}

func safeInternalOnlyDialContext(dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid dial address %q", ErrSSRFBlocked, address)
		}
		if isForbiddenMetadataHost(host) {
			return nil, fmt.Errorf("%w: outbound dial to metadata host %q blocked", ErrSSRFBlocked, host)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if !isInternalOrLoopbackIP(ip) {
				return nil, fmt.Errorf("%w: outbound dial to non-private IP %s blocked", ErrSSRFBlocked, ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		}
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("dns lookup failed for %q: %w", host, err)
		}
		if len(resolved) == 0 {
			return nil, fmt.Errorf("dns lookup returned no addresses for %q", host)
		}
		safeIPs := make([]netip.Addr, 0, len(resolved))
		for _, r := range resolved {
			addr, ok := netip.AddrFromSlice(r.IP)
			if !ok || !isInternalOrLoopbackIP(addr) {
				return nil, fmt.Errorf("%w: resolved non-private/unsafe IP for %q blocked (DNS rebinding guard)", ErrSSRFBlocked, host)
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

func newHardenedSidecarHTTPClient(timeout time.Duration, base *http.Client) *http.Client {
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	var transport http.RoundTripper
	if base != nil && base.Transport != nil {
		transport = base.Transport
	} else {
		dialer := &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		transport = &http.Transport{
			Proxy:                 nil, // Never leak internal traffic through external HTTP_PROXY
			DialContext:           safeInternalOnlyDialContext(dialer),
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
			ExpectContinueTimeout: 1 * time.Second,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return fmt.Errorf("%w: HTTP redirects are forbidden for internal sidecar/VFS requests", ErrSSRFBlocked)
		},
	}
}

func scrubSecrets(text string, extras ...string) string {
	out := text
	for _, secret := range extras {
		s := strings.TrimSpace(secret)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	out = reAuthHeader.ReplaceAllString(out, "${1}${2} [REDACTED]")
	out = reCookieHeader.ReplaceAllString(out, "${1}: [REDACTED]")
	out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
	out = wsReplacer.Replace(out)
	out = strings.TrimSpace(out)
	if len(out) > maxSanitizedErrLen {
		out = out[:maxSanitizedErrLen] + "...(truncated)"
	}
	return out
}
