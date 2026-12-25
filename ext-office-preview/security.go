package main

import (
	"context"
	"crypto/tls"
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
	defaultMaxSourceBytes int64 = 50 * 1024 * 1024  // 50 MiB (52,428,800 bytes)
	defaultMaxPDFBytes    int64 = 100 * 1024 * 1024 // 100 MiB safety cap on rendered PDF
	maxSanitizedErrLen          = 512
)

var (
	// AllowedOfficeExtensions lists the exact read-only Office document extensions
	// supported by ext-office-preview (synchronized with fdbase-extension.json).
	AllowedOfficeExtensions = []string{
		".docx",
		".doc",
		".xlsx",
		".xls",
		".xlsm",
		".pptx",
		".ppt",
		".odt",
		".ods",
		".odp",
		".rtf",
	}

	allowedExtSet = map[string]struct{}{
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
	}

	spreadsheetExtSet = map[string]struct{}{
		".xlsx": {},
		".xls":  {},
		".xlsm": {},
		".ods":  {},
	}

	awsMetaV6 = netip.MustParseAddr("fd00:ec2::254")

	reSHA256Hex    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|plugin_token|api_key|apikey|key|secret|password|passwd|pwd|auth|authorization|cookie|session|sig|signature)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)

	wsReplacer = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
)

// validateAllowedExtension extracts and validates the lowercased extension of filename.
func validateAllowedExtension(filename string) (string, error) {
	trimmed := strings.TrimSpace(filename)
	if trimmed == "" {
		return "", errors.New("filename is required")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", errors.New("filename contains invalid null byte")
	}
	ext := strings.ToLower(filepath.Ext(trimmed))
	if ext == "" {
		return "", fmt.Errorf("filename %q has no file extension", sanitizeFilename(trimmed, ""))
	}
	if _, ok := allowedExtSet[ext]; !ok {
		return "", fmt.Errorf("unsupported file extension %q", ext)
	}
	return ext, nil
}

// isSpreadsheetExt reports whether ext is a spreadsheet format eligible for
// Gotenberg v9 singlePage=true rendering.
func isSpreadsheetExt(ext string) bool {
	_, ok := spreadsheetExtSet[strings.ToLower(strings.TrimSpace(ext))]
	return ok
}

// validateSHA256 normalizes and validates a 64-char hex SHA-256 digest.
// An empty string returns ("", nil) to indicate the digest should be computed on the fly.
func validateSHA256(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	if !reSHA256Hex.MatchString(s) {
		return "", errors.New("sha256 must be a 64-character hexadecimal string")
	}
	return s, nil
}

// sanitizeFilename strips path separators and unsafe characters for multipart/temp usage.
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
		stem := clean[:120-len(ext)]
		clean = stem + ext
	}
	return clean
}

// isPDFHeader checks whether b begins with the standard "%PDF-" magic bytes.
func isPDFHeader(b []byte) bool {
	return len(b) >= 5 && string(b[:5]) == "%PDF-"
}

// isMetadataOrUnsafeIP returns true for cloud metadata, link-local, multicast,
// or unspecified addresses that must never be dialed by data-plane or converter clients.
// Note: loopback and RFC1918 private addresses are allowed because FDBase control-plane
// VFS endpoints and Gotenberg sidecars typically communicate over loopback or private Docker networks.
func isMetadataOrUnsafeIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr == awsMetaV6 {
		return true
	}
	return false
}

// isForbiddenMetadataHost blocks well-known cloud metadata hostnames and unsafe IP literals.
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

// hasPathTraversal checks raw and decoded URL path segments for ".." or null bytes.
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

// validateHTTPServiceURL validates an internal or external HTTP(S) service URL against
// scheme smuggling, embedded credentials, path traversal, and cloud metadata SSRF.
func validateHTTPServiceURL(rawURL, fieldName string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%s is required", fieldName)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%s is invalid URL: %w", fieldName, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%s must use http or https scheme, got %q", fieldName, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%s must not contain embedded userinfo credentials", fieldName)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%s must include a valid host", fieldName)
	}
	if isForbiddenMetadataHost(host) {
		return nil, fmt.Errorf("%s targets forbidden metadata or unsafe host %q", fieldName, host)
	}
	if hasPathTraversal(u) {
		return nil, fmt.Errorf("%s contains forbidden path traversal segment", fieldName)
	}
	return u, nil
}

// validateDataPlaneURL validates a VFS stream or preview upload URL and optionally
// enforces that it stays within allowedBase (same scheme, host, and path prefix).
func validateDataPlaneURL(rawURL, allowedBase, fieldName string) (*url.URL, error) {
	u, err := validateHTTPServiceURL(rawURL, fieldName)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(allowedBase) == "" {
		return u, nil
	}
	base, err := validateHTTPServiceURL(allowedBase, "allowed_vfs_base")
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return nil, fmt.Errorf("%s origin %s://%s does not match allowed base %s://%s",
			fieldName, u.Scheme, u.Host, base.Scheme, base.Host)
	}
	basePath := strings.TrimRight(base.Path, "/")
	if basePath != "" && u.Path != basePath && !strings.HasPrefix(u.Path, basePath+"/") {
		return nil, fmt.Errorf("%s path %q is outside allowed base prefix %q", fieldName, u.Path, basePath)
	}
	return u, nil
}

func safeInternalDialContext(dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q", address)
		}
		if isForbiddenMetadataHost(host) {
			return nil, fmt.Errorf("outbound dial to forbidden metadata host %q blocked", host)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if isMetadataOrUnsafeIP(ip) {
				return nil, fmt.Errorf("outbound dial to metadata/unsafe IP %s blocked", ip.String())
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
			if !ok || isMetadataOrUnsafeIP(addr) {
				return nil, fmt.Errorf("outbound dial to resolved metadata/unsafe IP for %q blocked", host)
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

func newHardenedHTTPClient(timeout time.Duration, base *http.Client) *http.Client {
	if timeout <= 0 {
		timeout = 60 * time.Second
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
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           safeInternalDialContext(dialer),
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
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return fmt.Errorf("stopped after %d redirects", len(via))
			}
			if req.URL == nil {
				return errors.New("refusing redirect with empty URL")
			}
			if _, err := validateHTTPServiceURL(req.URL.String(), "redirect_url"); err != nil {
				return err
			}
			if len(via) > 0 && via[0].URL != nil {
				orig := via[0].URL
				if !strings.EqualFold(orig.Scheme, req.URL.Scheme) || !strings.EqualFold(orig.Host, req.URL.Host) {
					return fmt.Errorf("refusing cross-origin redirect from %s to %s", orig.Host, req.URL.Host)
				}
			}
			return nil
		},
	}
}

// scrubSecrets strips secret values, authorization headers, cookies, URL userinfo,
// and sensitive query parameters from logs and error responses.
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
