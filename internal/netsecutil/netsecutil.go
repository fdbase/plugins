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
	"github.com/fdbase/fdbase/server/pkg/extsdk/netsec"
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
	awsMetaV6 = netip.MustParseAddr("fd00:ec2::254")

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

// IsBlockedIP delegates to extsdk/netsec.IsForbiddenIP for loopback, RFC1918/ULA private,
// link-local/cloud metadata (169.254.0.0/16, fe80::/10, fd00:ec2::254), CGNAT (100.64.0.0/10),
// multicast, unspecified, benchmark, and non-global-unicast ranges.
func IsBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	return netsec.IsForbiddenIP(addr) || !addr.IsGlobalUnicast()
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

// IsForbiddenHost delegates to extsdk/netsec.IsForbiddenHost for empty, localhost,
// mDNS, cloud metadata, or non-public literal IP hosts.
func IsForbiddenHost(host string) bool {
	return netsec.IsForbiddenHost(host)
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

func parseProxyURL(raw string) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || strings.TrimSpace(u.Host) == "" {
		return nil
	}
	return u
}

// configuredProxyTargets collects normalized host:port targets from environment proxy variables
// (HTTP_PROXY, HTTPS_PROXY, FDBASE_NETSEC_PROXY, and lowercase equivalents).
func configuredProxyTargets() []string {
	var out []string
	seen := make(map[string]struct{}, 4)
	addRaw := func(raw string) {
		u := parseProxyURL(raw)
		if u == nil {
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

func dialOptionsFromEnv(dialer *net.Dialer, allowPrivate bool, extraProxy string) (netsec.DialOptions, bool) {
	opts := netsec.DialOptions{
		AllowPrivate: allowPrivate,
		DialTimeout:  5 * time.Second,
		KeepAlive:    30 * time.Second,
	}
	if dialer != nil {
		if dialer.Timeout > 0 {
			opts.DialTimeout = dialer.Timeout
		}
		if dialer.KeepAlive > 0 {
			opts.KeepAlive = dialer.KeepAlive
		}
		opts.BaseDialContext = dialer.DialContext
	}

	envCfg := httpproxy.FromEnvironment()
	netsecProxy := parseProxyURL(os.Getenv("FDBASE_NETSEC_PROXY"))
	if opts.ProxyURL == nil && strings.TrimSpace(extraProxy) != "" {
		opts.ProxyURL = parseProxyURL(extraProxy)
	}
	if opts.ProxyURL == nil && netsecProxy != nil {
		opts.ProxyURL = netsecProxy
	}
	hasDynamicEnvProxy := strings.TrimSpace(envCfg.HTTPProxy) != "" || strings.TrimSpace(envCfg.HTTPSProxy) != ""
	if !hasDynamicEnvProxy && opts.ProxyURL == nil {
		// Avoid invoking stdlib http.ProxyFromEnvironment (process-global sync.Once) when no proxy env is active.
		opts.DisableEnvProxy = true
		return opts, false
	}
	if opts.ProxyURL == nil && strings.TrimSpace(envCfg.NoProxy) == "" {
		httpU := parseProxyURL(envCfg.HTTPProxy)
		httpsU := parseProxyURL(envCfg.HTTPSProxy)
		switch {
		case httpU != nil && (httpsU == nil || httpU.String() == httpsU.String()):
			opts.ProxyURL = httpU
		case httpsU != nil && httpU == nil:
			opts.ProxyURL = httpsU
		}
	}
	return opts, hasDynamicEnvProxy || netsecProxy != nil
}

// ProxyFunc returns a hardened Proxy function for http.Transport backed by extsdk/netsec.
// When allowPrivate is false, it enforces extsdk/netsec.ValidateEgressHost (blocking localhost,
// private literal IPs, cloud metadata) and blocks direct requests targeting the configured proxy
// host:port itself, before resolving HTTP_PROXY / HTTPS_PROXY / NO_PROXY / FDBASE_NETSEC_PROXY dynamically.
func ProxyFunc(allowPrivate bool) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		if !allowPrivate {
			host := req.URL.Hostname()
			if err := netsec.ValidateEgressHost(host, nil, false); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrForbiddenTarget, err)
			}
			reqTarget, ok := normalizeHostPort(req.URL.Scheme, req.URL.Host)
			if ok && isConfiguredProxyAddress(reqTarget) {
				return nil, fmt.Errorf("%w: direct request to proxy endpoint %q blocked", ErrForbiddenTarget, req.URL.Host)
			}
		}
		envCfg := httpproxy.FromEnvironment()
		proxyURL, err := envCfg.ProxyFunc()(req.URL)
		if err != nil {
			return nil, err
		}
		if proxyURL == nil {
			if np := parseProxyURL(os.Getenv("FDBASE_NETSEC_PROXY")); np != nil {
				return np, nil
			}
		}
		return proxyURL, nil
	}
}

// SafeDialContext delegates CONNECT-proxy-aware SSRF, private-IP, cloud-metadata, and
// anti-DNS-rebinding dialing directly to extsdk/netsec.SafeDialContext while preserving
// support for FDBASE_NETSEC_PROXY and explicit allowedProxyAddrs.
func SafeDialContext(dialer *net.Dialer, allowPrivate bool, allowedProxyAddrs ...string) func(ctx context.Context, network, address string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}
	}
	var firstExtra string
	if len(allowedProxyAddrs) > 0 {
		firstExtra = allowedProxyAddrs[0]
	}
	opts, _ := dialOptionsFromEnv(dialer, allowPrivate, firstExtra)
	sdkDial := netsec.SafeDialContext(opts)

	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if allowPrivate {
			return dialer.DialContext(ctx, network, address)
		}
		if len(allowedProxyAddrs) > 0 && isConfiguredProxyAddress(address, allowedProxyAddrs...) {
			return dialer.DialContext(ctx, network, address)
		}
		return sdkDial(ctx, network, address)
	}
}

// NewHardenedTransport delegates transport construction directly to extsdk/netsec.NewHardenedTransport,
// adding TLS >= 1.2, conservative idle pool sizing, response header timeouts, and dynamic env proxy
// resolution (avoiding stdlib http.ProxyFromEnvironment sync.Once caching across test env changes).
func NewHardenedTransport(allowPrivate bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	opts, hasProxy := dialOptionsFromEnv(dialer, allowPrivate, "")
	tr := netsec.NewHardenedTransport(opts)
	if hasProxy && opts.ProxyURL == nil {
		// Multi-proxy or NO_PROXY env configuration: attach dynamic SSRF-guarded proxy resolver
		// while keeping extsdk/netsec.SafeDialContext for connection dialing.
		tr.Proxy = ProxyFunc(allowPrivate)
	} else if !hasProxy {
		// Still guard direct requests against SSRF before dialing via ProxyFunc when no proxy is set.
		tr.Proxy = ProxyFunc(allowPrivate)
	}
	tr.MaxIdleConnsPerHost = 8
	tr.TLSHandshakeTimeout = 5 * time.Second
	tr.ResponseHeaderTimeout = 15 * time.Second
	tr.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	return tr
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
			if err := netsec.ValidateEgressHost(host, egressDomains, false); err != nil {
				return fmt.Errorf("refusing redirect to host %q outside egressDomains: %w", host, err)
			}
			if len(egressDomains) > 0 && !extsdk.MatchEgressHost(host, egressDomains) {
				return fmt.Errorf("refusing redirect to host %q outside egressDomains", host)
			}
		}
		return nil
	}
}

// NewHardenedHTTPClient wraps an optional provided http.Client (or builds a new one) with
// hardened CONNECT-aware SSRF transport (delegated to extsdk/netsec), timeouts, and redirect validation.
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
		if err := netsec.ValidateEgressHost(host, egressDomains, false); err != nil {
			return "", fmt.Errorf("%s host %q violates egressDomains: %w", label, host, err)
		}
		if len(egressDomains) > 0 && !extsdk.MatchEgressHost(host, egressDomains) {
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
