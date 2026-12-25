package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	defaultHTTPTimeout = 30 * time.Second
	maxSanitizedErrLen = 512
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	awsMetaV6       = netip.MustParseAddr("fd00:ec2::254")
	linkLocalV4     = netip.MustParsePrefix("169.254.0.0/16")

	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|api_key|apikey|key|secret|password|passwd|pwd|auth|authorization|cookie|session|sig|signature)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)

	wsReplacer           = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
	pathSanitizeReplacer = strings.NewReplacer("\x00", "", "/", "-", "\\", "-")
)

func isMetadataIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() ||
		linkLocalV4.Contains(addr) || addr == awsMetaV6
}

func isBlockedPublicIP(addr netip.Addr) bool {
	if isMetadataIP(addr) {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsInterfaceLocalMulticast() || !addr.IsGlobalUnicast() {
		return true
	}
	return cgnatPrefix.Contains(addr) || benchmarkPrefix.Contains(addr)
}

func isForbiddenMetadataHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if h == "metadata.google.internal" || h == "metadata.goog" || h == "instance-data" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return isMetadataIP(ip)
	}
	return false
}

func isForbiddenPublicHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if isForbiddenMetadataHost(h) {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return isBlockedPublicIP(ip)
	}
	return false
}

func safeDialContext(dialer *net.Dialer, allowPrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q", address)
		}
		if allowPrivate {
			if isForbiddenMetadataHost(host) {
				return nil, fmt.Errorf("outbound connection to cloud metadata host %q blocked", host)
			}
			return dialer.DialContext(ctx, network, address)
		}
		if isForbiddenPublicHost(host) {
			return nil, fmt.Errorf("outbound connection to forbidden host %q blocked", host)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if isBlockedPublicIP(ip) {
				return nil, fmt.Errorf("outbound connection to non-public IP %s blocked", ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("dns lookup failed for %q: %w", host, err)
		}
		if len(resolved) == 0 {
			return nil, fmt.Errorf("dns lookup returned no addresses for %q", host)
		}
		var lastErr error
		for _, r := range resolved {
			addr, ok := netip.AddrFromSlice(r.IP)
			if !ok || isBlockedPublicIP(addr) {
				return nil, fmt.Errorf("outbound connection to resolved private/metadata IP for %q blocked", host)
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

func newHardenedTransport(allowPrivate bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           safeDialContext(dialer, allowPrivate),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

func newHardenedHTTPClient(allowPrivate bool, provided *http.Client) *http.Client {
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("stopped after %d redirects", len(via))
		}
		if req.URL == nil || req.URL.User != nil {
			return errors.New("refusing redirect with empty URL or embedded credentials")
		}
		if isForbiddenMetadataHost(req.URL.Hostname()) {
			return fmt.Errorf("refusing redirect to metadata host %q", req.URL.Hostname())
		}
		if len(via) > 0 && via[0].URL != nil {
			if !strings.EqualFold(via[0].URL.Scheme, req.URL.Scheme) || !strings.EqualFold(via[0].URL.Host, req.URL.Host) {
				return fmt.Errorf("refusing cross-origin redirect from %s to %s", via[0].URL.Host, req.URL.Host)
			}
		}
		if !allowPrivate && (!strings.EqualFold(req.URL.Scheme, "https") || isForbiddenPublicHost(req.URL.Hostname())) {
			return fmt.Errorf("refusing redirect to forbidden host %q", req.URL.Hostname())
		}
		return nil
	}
	if provided == nil {
		return &http.Client{
			Timeout:       defaultHTTPTimeout,
			Transport:     newHardenedTransport(allowPrivate),
			CheckRedirect: checkRedirect,
		}
	}
	cp := *provided
	if cp.Timeout <= 0 {
		cp.Timeout = defaultHTTPTimeout
	}
	if cp.Transport == nil {
		cp.Transport = newHardenedTransport(allowPrivate)
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = checkRedirect
	}
	return &cp
}

func validateEndpointURL(raw string, allowPrivate bool, label string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("invalid %s", label)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s must not embed credentials", label)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s must not contain query or fragment", label)
	}
	if isForbiddenMetadataHost(u.Hostname()) {
		return "", fmt.Errorf("%s targets forbidden cloud metadata host", label)
	}
	if !allowPrivate {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("%s must use https scheme", label)
		}
		if isForbiddenPublicHost(u.Hostname()) {
			return "", fmt.Errorf("%s targets forbidden private or local host %q", label, u.Hostname())
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("invalid %s scheme %q", label, u.Scheme)
		}
	}
	return base, nil
}

func validatePreviewResultURL(raw, dcsEndpoint string, allowPrivate bool, egressDomains []string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "//") {
		return "", errors.New("dcs returned empty or protocol-relative preview URL")
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "file:") {
		return "", errors.New("dcs returned unsafe preview URL scheme")
	}
	if strings.HasPrefix(s, "/") {
		s = strings.TrimRight(dcsEndpoint, "/") + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("dcs returned malformed preview URL")
	}
	if u.User != nil {
		return "", errors.New("dcs returned preview URL with embedded credentials")
	}
	host := u.Hostname()
	if isForbiddenMetadataHost(host) {
		return "", fmt.Errorf("dcs preview URL targets forbidden metadata host %q", host)
	}

	dcsURL, _ := url.Parse(dcsEndpoint)
	sameAsDCS := dcsURL != nil && strings.EqualFold(host, dcsURL.Hostname())
	allowedByEgress := extsdk.MatchEgressHost(host, egressDomains)

	if !allowPrivate {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("dcs preview URL must use https, got %q", u.Scheme)
		}
		if isForbiddenPublicHost(host) {
			return "", fmt.Errorf("dcs preview URL targets forbidden host %q", host)
		}
		if !sameAsDCS && !allowedByEgress {
			return "", fmt.Errorf("dcs preview URL host %q outside allowed dcs_endpoint/egressDomains", host)
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("dcs preview URL has unsupported scheme %q", u.Scheme)
		}
		if !sameAsDCS && !allowedByEgress {
			return "", fmt.Errorf("dcs preview URL host %q outside allowed dcs_endpoint/egressDomains", host)
		}
	}
	return u.String(), nil
}

func validateStreamURL(raw string, allowPrivate bool, label string) (string, error) {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("invalid %s", label)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s must not embed credentials", label)
	}
	if isForbiddenMetadataHost(u.Hostname()) {
		return "", fmt.Errorf("%s targets forbidden cloud metadata host", label)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("invalid %s scheme %q", label, u.Scheme)
	}
	if !allowPrivate && (!strings.EqualFold(u.Scheme, "https") || isForbiddenPublicHost(u.Hostname())) {
		return "", fmt.Errorf("%s must use https on non-private host", label)
	}
	return s, nil
}

func sanitizeFilename(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "document"
	}
	if strings.ContainsAny(clean, "\x00/\\") {
		clean = pathSanitizeReplacer.Replace(clean)
	}
	for strings.Contains(clean, "..") {
		clean = strings.ReplaceAll(clean, "..", "-")
	}
	clean = strings.TrimSpace(clean)
	if clean == "" {
		return "document"
	}
	return clean
}

func containsFoldASCII(s, substr string) bool {
	n := len(substr)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := substr[0]
	firstAlt := first ^ 0x20
	for i := 0; i <= len(s)-n; i++ {
		c := s[i]
		if (c == first || c == firstAlt) && strings.EqualFold(s[i:i+n], substr) {
			return true
		}
	}
	return false
}

func collectSecretValues(m map[string]string, extra ...string) []string {
	vals := make([]string, 0, len(m)+len(extra))
	for _, v := range m {
		if t := strings.TrimSpace(v); t != "" {
			vals = append(vals, t)
		}
	}
	for _, v := range extra {
		if t := strings.TrimSpace(v); t != "" {
			vals = append(vals, t)
		}
	}
	return vals
}

func scrubSecrets(msg string, secrets ...string) string {
	if msg == "" {
		return ""
	}
	out := msg
	if len(secrets) > 0 {
		hasEscaped := strings.ContainsAny(out, "%+")
		for _, sec := range secrets {
			s := strings.TrimSpace(sec)
			if s == "" {
				continue
			}
			if strings.Contains(out, s) {
				out = strings.ReplaceAll(out, s, "[REDACTED]")
			}
			if hasEscaped {
				if esc := url.QueryEscape(s); esc != s && esc != "" && strings.Contains(out, esc) {
					out = strings.ReplaceAll(out, esc, "[REDACTED]")
				}
			}
		}
	}
	if strings.IndexByte(out, '@') >= 0 && strings.Contains(out, "://") {
		out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
	}
	if strings.IndexByte(out, '=') >= 0 && strings.ContainsAny(out, "?&") {
		out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	}
	if containsFoldASCII(out, "bearer") || containsFoldASCII(out, "basic") {
		out = reAuthHeader.ReplaceAllString(out, "${1}${2} [REDACTED]")
	}
	if containsFoldASCII(out, "cookie") {
		out = reCookieHeader.ReplaceAllString(out, "${1}: [REDACTED]")
	}
	if strings.ContainsAny(out, "\r\n\t") {
		out = wsReplacer.Replace(out)
	}
	out = strings.TrimSpace(out)
	if len(out) > maxSanitizedErrLen {
		out = out[:maxSanitizedErrLen] + "..."
	}
	return out
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("upstream response exceeded %d byte limit", maxBytes)
	}
	return raw, nil
}
