package netsecutil

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"golang.org/x/net/http/httpproxy"
)

const (
	DefaultHTTPTimeout  = 20 * time.Second
	MaxRateLimitRetries = 2
	MaxRetryAfterWait   = 5 * time.Second
	DefaultRetryBackoff = 200 * time.Millisecond
	MaxSanitizedErrLen  = 512
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	awsMetaV6       = netip.MustParseAddr("fd00:ec2::254")

	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|api_key|apikey|key|secret|app_secret|client_secret|password|passwd|pwd|auth|authorization|cookie|session|session_id|sid|sig|signature|x-amz-signature|x-amz-credential|x-amz-security-token|x-goog-signature|x-goog-credential|pat|ticket)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)

	wsReplacer = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")

	sensitiveQueryKeys = map[string]struct{}{
		"token":                {},
		"access_token":         {},
		"refresh_token":        {},
		"id_token":             {},
		"api_key":              {},
		"apikey":               {},
		"key":                  {},
		"secret":               {},
		"app_secret":           {},
		"client_secret":        {},
		"password":             {},
		"passwd":               {},
		"pwd":                  {},
		"auth":                 {},
		"authorization":        {},
		"bearer":               {},
		"pat":                  {},
		"cookie":               {},
		"session":              {},
		"session_id":           {},
		"sid":                  {},
		"sig":                  {},
		"signature":            {},
		"x-amz-signature":      {},
		"x-amz-credential":     {},
		"x-amz-security-token": {},
		"x-goog-signature":     {},
		"x-goog-credential":    {},
	}

	// ErrForbiddenTarget indicates an outbound request targeted a blocked host, IP, or proxy endpoint.
	ErrForbiddenTarget = errors.New("outbound request to forbidden target blocked")
)

// IsMetadataIP returns true for link-local, cloud metadata, multicast, or unspecified IPs.
func IsMetadataIP(addr netip.Addr) bool {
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

// IsBlockedIP returns true for any IP that must not be reached by public outbound traffic:
// loopback, RFC1918/ULA private, link-local/cloud metadata (169.254.0.0/16, fe80::/10, fd00:ec2::254),
// CGNAT (100.64.0.0/10), multicast, unspecified, benchmark, and non-global-unicast ranges.
func IsBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		IsMetadataIP(addr) ||
		!addr.IsGlobalUnicast() {
		return true
	}
	if cgnatPrefix.Contains(addr) || benchmarkPrefix.Contains(addr) {
		return true
	}
	return false
}

// IsMetadataHost returns true for well-known cloud metadata hostnames or metadata IP literals.
func IsMetadataHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if h == "metadata.google.internal" || h == "metadata.goog" || h == "instance-data" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return IsMetadataIP(ip)
	}
	return false
}

// IsForbiddenHost returns true for empty, localhost, cloud metadata, or non-public literal IP hosts.
func IsForbiddenHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" || h == "metadata.goog" || h == "instance-data" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return IsBlockedIP(ip)
	}
	return false
}

// normalizeHostPort returns a lowercased canonical host:port string, applying default scheme ports.
func normalizeHostPort(scheme, hostport string) (string, bool) {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return "", false
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		// No explicit port; strip IPv6 brackets if any.
		host = strings.Trim(hostport, "[]")
		switch strings.ToLower(strings.TrimSpace(scheme)) {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	port = strings.TrimSpace(port)
	if host == "" || port == "" {
		return "", false
	}
	return net.JoinHostPort(host, port), true
}

// configuredProxyTargets collects normalized host:port targets from environment proxy variables
// (HTTP_PROXY, HTTPS_PROXY, FDBASE_NETSEC_PROXY, and lowercase equivalents).
func configuredProxyTargets() []string {
	var out []string
	seen := make(map[string]struct{}, 4)
	addRaw := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return
		}
		if norm, ok := normalizeHostPort(u.Scheme, u.Host); ok {
			if _, exists := seen[norm]; !exists {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	cfg := httpproxy.FromEnvironment()
	addRaw(cfg.HTTPProxy)
	addRaw(cfg.HTTPSProxy)
	addRaw(os.Getenv("FDBASE_NETSEC_PROXY"))
	return out
}

// IsConfiguredProxyAddress returns true when address (host:port) matches an active
// HTTP_PROXY / HTTPS_PROXY / FDBASE_NETSEC_PROXY target or any explicitly allowed proxy address.
func IsConfiguredProxyAddress(address string, extraAllowed ...string) bool {
	return isConfiguredProxyAddress(address, extraAllowed...)
}

func isConfiguredProxyAddress(address string, extraAllowed ...string) bool {
	host, port, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return false
	}
	target := net.JoinHostPort(strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), ".")), strings.TrimSpace(port))
	for _, p := range configuredProxyTargets() {
		if p == target {
			return true
		}
	}
	for _, extra := range extraAllowed {
		if norm, ok := normalizeHostPort("http", extra); ok && norm == target {
			return true
		}
	}
	return false
}

// ProxyFunc returns a hardened Proxy function for http.Transport.
// When allowPrivate is false, it validates that the request's destination URL is not a
// forbidden host (localhost/private literal IP/cloud metadata) and does not directly target
// the configured proxy host:port itself, before resolving the environment proxy (HTTP_PROXY /
// HTTPS_PROXY / NO_PROXY) dynamically.
func ProxyFunc(allowPrivate bool) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		if !allowPrivate {
			host := req.URL.Hostname()
			if IsForbiddenHost(host) {
				return nil, fmt.Errorf("%w: forbidden host %q", ErrForbiddenTarget, host)
			}
		}
		proxyURL, err := httpproxy.FromEnvironment().ProxyFunc()(req.URL)
		if err != nil {
			return nil, err
		}
		if !allowPrivate {
			reqTarget, ok := normalizeHostPort(req.URL.Scheme, req.URL.Host)
			if ok && isConfiguredProxyAddress(reqTarget) {
				return nil, fmt.Errorf("%w: direct request to proxy endpoint %q blocked", ErrForbiddenTarget, req.URL.Host)
			}
		}
		return proxyURL, nil
	}
}

// SafeDialContext returns a CONNECT-proxy-aware DialContext that enforces strict SSRF,
// private-IP, cloud-metadata, and DNS-rebinding protections on direct dials while exempting
// dialing the configured HTTP/HTTPS proxy host:port so ProxyFromEnvironment + SafeDialContext
// compose cleanly without deadlocking on loopback/RFC1918 proxies (e.g. fdbase-netsec:3128).
func SafeDialContext(dialer *net.Dialer, allowPrivate bool, allowedProxyAddrs ...string) func(ctx context.Context, network, address string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if allowPrivate {
			return dialer.DialContext(ctx, network, address)
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q", address)
		}
		// Exempt the explicitly configured HTTP/HTTPS CONNECT proxy host:port from private-IP blocking.
		// Direct requests targeting the proxy itself are already rejected by ProxyFunc(false).
		if isConfiguredProxyAddress(address, allowedProxyAddrs...) {
			return dialer.DialContext(ctx, network, address)
		}
		if IsForbiddenHost(host) {
			return nil, fmt.Errorf("outbound connection to forbidden host %q blocked", host)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if IsBlockedIP(ip) {
				return nil, fmt.Errorf("outbound connection to non-public IP %s blocked", ip.String())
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
			if !ok || IsBlockedIP(addr) {
				return nil, fmt.Errorf("outbound connection to resolved private/metadata IP for %q blocked", host)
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

// NewHardenedTransport returns an http.Transport with CONNECT-proxy-aware SSRF defense,
// TLS >= 1.2, and conservative connection pool & header timeouts.
func NewHardenedTransport(allowPrivate bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy:                 ProxyFunc(allowPrivate),
		DialContext:           SafeDialContext(dialer, allowPrivate),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

// MakeCheckRedirect returns a redirect guard enforcing max 5 hops, same-origin enforcement,
// no embedded credentials, and HTTPS + egressDomains enforcement when !allowCustomBase.
func MakeCheckRedirect(allowCustomBase bool, egressDomains []string) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("stopped after %d redirects", len(via))
		}
		if req.URL == nil {
			return errors.New("refusing redirect with empty target URL")
		}
		if req.URL.User != nil {
			return errors.New("refusing redirect containing embedded credentials")
		}
		if len(via) > 0 && via[0].URL != nil {
			if !strings.EqualFold(via[0].URL.Scheme, req.URL.Scheme) || !strings.EqualFold(via[0].URL.Host, req.URL.Host) {
				return fmt.Errorf("refusing cross-origin redirect from %s to %s", via[0].URL.Host, req.URL.Host)
			}
		}
		if !allowCustomBase {
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing non-https redirect scheme %q", req.URL.Scheme)
			}
			host := req.URL.Hostname()
			if IsForbiddenHost(host) || (len(egressDomains) > 0 && !extsdk.MatchEgressHost(host, egressDomains)) {
				return fmt.Errorf("refusing redirect to host %q outside egressDomains", host)
			}
		}
		return nil
	}
}

// NewHardenedHTTPClient wraps an optional provided http.Client (or builds a new one) with
// hardened CONNECT-aware SSRF transport, timeouts, and redirect validation.
func NewHardenedHTTPClient(allowCustomBase bool, egressDomains []string, timeout time.Duration, provided *http.Client) *http.Client {
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	checkRedirect := MakeCheckRedirect(allowCustomBase, egressDomains)
	if provided == nil {
		return &http.Client{
			Timeout:       timeout,
			Transport:     NewHardenedTransport(allowCustomBase),
			CheckRedirect: checkRedirect,
		}
	}
	cp := *provided
	if cp.Timeout <= 0 {
		cp.Timeout = timeout
	}
	if cp.Transport == nil {
		cp.Transport = NewHardenedTransport(allowCustomBase)
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = checkRedirect
	}
	return &cp
}

// ValidateBaseURL validates a connector/channel upstream base URL against scheme, credentials, and egressDomains.
func ValidateBaseURL(raw string, allowCustomBase bool, egressDomains []string, label string) (string, error) {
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
	if !allowCustomBase {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("%s must use https scheme", label)
		}
		host := u.Hostname()
		if IsForbiddenHost(host) || (len(egressDomains) > 0 && !extsdk.MatchEgressHost(host, egressDomains)) {
			return "", fmt.Errorf("%s host %q violates egressDomains", label, host)
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("invalid %s scheme %q", label, u.Scheme)
		}
	}
	return base, nil
}

// IsSensitiveQueryKey reports whether a URL query parameter name holds credentials or signatures.
func IsSensitiveQueryKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if _, ok := sensitiveQueryKeys[lk]; ok {
		return true
	}
	return strings.Contains(lk, "secret") ||
		strings.Contains(lk, "token") ||
		strings.Contains(lk, "password") ||
		strings.Contains(lk, "passwd") ||
		strings.Contains(lk, "apikey") ||
		strings.Contains(lk, "api_key") ||
		strings.Contains(lk, "signature")
}

// ScrubURLCredentials removes userinfo and sensitive query keys from u for safe display/logging.
func ScrubURLCredentials(u *url.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	cp.User = nil
	if cp.RawQuery != "" {
		q := cp.Query()
		for k := range q {
			if IsSensitiveQueryKey(k) {
				q.Del(k)
			}
		}
		cp.RawQuery = q.Encode()
	}
	return cp.String()
}

// ScrubSecrets redacts explicit secrets and common auth/query/userinfo patterns from log/error text.
func ScrubSecrets(text string, secrets ...string) string {
	out := strings.TrimSpace(wsReplacer.Replace(text))
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	out = reAuthHeader.ReplaceAllString(out, "[REDACTED]")
	out = reCookieHeader.ReplaceAllString(out, "[REDACTED]")
	out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
	if len(out) > MaxSanitizedErrLen {
		out = out[:MaxSanitizedErrLen] + "..."
	}
	return out
}

// ReadBoundedBody reads at most maxBytes from r, returning an error if exceeded.
func ReadBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 4 << 20
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeded limit of %d bytes", maxBytes)
	}
	return data, nil
}

// ParseRetryAfter parses an HTTP Retry-After header (delta-seconds or HTTP-date), capped to MaxRetryAfterWait.
func ParseRetryAfter(hdr string) time.Duration {
	h := strings.TrimSpace(hdr)
	if h == "" {
		return 0
	}
	if secs, err := strconv.Atoi(h); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > MaxRetryAfterWait {
			return MaxRetryAfterWait
		}
		return d
	}
	if ts, err := http.ParseTime(h); err == nil {
		d := time.Until(ts)
		if d <= 0 {
			return 0
		}
		if d > MaxRetryAfterWait {
			return MaxRetryAfterWait
		}
		return d
	}
	return 0
}

// DoWithRateLimitRetry executes makeReq with bounded retries on HTTP 429 and 502/503/504,
// honoring Retry-After headers with full jitter.
func DoWithRateLimitRetry(ctx context.Context, client *http.Client, makeReq func() (*http.Request, error), secrets ...string) (*http.Response, error) {
	if client == nil {
		client = NewHardenedHTTPClient(false, nil, DefaultHTTPTimeout, nil)
	}
	for attempt := 0; ; attempt++ {
		req, err := makeReq()
		if err != nil {
			return nil, errors.New(ScrubSecrets(err.Error(), secrets...))
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, errors.New(ScrubSecrets(err.Error(), secrets...))
		}
		if resp.StatusCode != http.StatusTooManyRequests &&
			resp.StatusCode != http.StatusBadGateway &&
			resp.StatusCode != http.StatusServiceUnavailable &&
			resp.StatusCode != http.StatusGatewayTimeout {
			return resp, nil
		}
		if attempt >= MaxRateLimitRetries {
			return resp, nil
		}
		wait := ParseRetryAfter(resp.Header.Get("Retry-After"))
		if wait <= 0 {
			base := DefaultRetryBackoff << attempt
			if base > MaxRetryAfterWait {
				base = MaxRetryAfterWait
			}
			// Equal/full jitter in [base/2, base].
			wait = base/2 + time.Duration(rand.Int64N(int64(base/2)+1))
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
