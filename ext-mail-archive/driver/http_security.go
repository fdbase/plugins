package driver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultCloudMetadataTimeout = 30 * time.Second
	maxCloudJSONRespBytes       = 8 << 20   // 8 MiB cap for JSON metadata / delta / history pages
	maxCloudRawMessageBytes     = 128 << 20 // 128 MiB hard cap per raw .eml stream
	maxWebhookBodyBytes         = 1 << 20   // 1 MiB hard cap for inbound webhook notifications
	maxOAuthTokenCacheEntries   = 64
	tokenExpirySkewMargin       = 60 * time.Second
	maxScrubbedErrLen           = 512
)

var (
	cloudCGNATPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	cloudBenchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	cloudAWSMetaV6       = netip.MustParseAddr("fd00:ec2::254")

	reDriverAuthHeader  = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reDriverQuerySecret = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|client_secret|password|secret|key|sig|signature)=)[^&\s"'<>]+`)
	reDriverURLUserInfo = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
	driverWSReplacer    = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
)

func isBlockedCloudIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		!addr.IsGlobalUnicast() {
		return true
	}
	if cloudCGNATPrefix.Contains(addr) || cloudBenchmarkPrefix.Contains(addr) || addr == cloudAWSMetaV6 {
		return true
	}
	return false
}

func isForbiddenCloudHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" || h == "metadata.goog" || h == "instance-data" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return isBlockedCloudIP(ip)
	}
	return false
}

func matchEgressDomain(host string, allowed []string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	for _, entry := range allowed {
		e := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(entry), "."))
		if e == "" {
			continue
		}
		if strings.HasPrefix(e, "*.") {
			suffix := e[1:] // ".example.com"
			if strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				return true
			}
			continue
		}
		if h == e {
			return true
		}
	}
	return false
}

func safeCloudDialContext(dialer *net.Dialer, allowCustomBase bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if allowCustomBase {
			return dialer.DialContext(ctx, network, address)
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q", address)
		}
		if isForbiddenCloudHost(host) {
			return nil, fmt.Errorf("outbound connection to forbidden host %q blocked", host)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if isBlockedCloudIP(ip) {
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
		safeIPs := make([]netip.Addr, 0, len(resolved))
		for _, r := range resolved {
			addr, ok := netip.AddrFromSlice(r.IP)
			if !ok || isBlockedCloudIP(addr) {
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

func newHardenedCloudTransport(allowCustomBase bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           safeCloudDialContext(dialer, allowCustomBase),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

func makeCloudCheckRedirect(allowCustomBase bool, egressDomains []string) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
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
			if isForbiddenCloudHost(host) || !matchEgressDomain(host, egressDomains) {
				return fmt.Errorf("refusing redirect to host %q outside egressDomains", host)
			}
		}
		return nil
	}
}

// newHardenedCloudHTTPClient constructs a hardened HTTP client with Timeout=0 so large
// 25-128 MiB raw .eml streams are governed by caller ctx while transport enforces dial/TLS/header timeouts.
func newHardenedCloudHTTPClient(allowCustomBase bool, egressDomains []string, provided *http.Client) *http.Client {
	checkRedirect := makeCloudCheckRedirect(allowCustomBase, egressDomains)
	if provided == nil {
		return &http.Client{
			Timeout:       0,
			Transport:     newHardenedCloudTransport(allowCustomBase),
			CheckRedirect: checkRedirect,
		}
	}
	cp := *provided
	if cp.Transport == nil {
		cp.Transport = newHardenedCloudTransport(allowCustomBase)
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = checkRedirect
	}
	return &cp
}

// withCloudMetadataTimeout bounds small JSON/OAuth requests without truncating large raw message streams.
func withCloudMetadataTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultCloudMetadataTimeout)
}

func validateCloudBaseURL(raw string, allowCustomBase bool, egressDomains []string, label string) (string, error) {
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
		if isForbiddenCloudHost(host) || !matchEgressDomain(host, egressDomains) {
			return "", fmt.Errorf("%s host %q violates egressDomains", label, host)
		}
	} else if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("invalid %s scheme %q", label, u.Scheme)
	}
	return base, nil
}

func validateSameOriginCursorURL(raw, expectedBaseURL string, allowCustomBase bool, egressDomains []string, label string) (string, error) {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("invalid %s URL", label)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s URL must not embed credentials", label)
	}
	baseU, bErr := url.Parse(expectedBaseURL)
	if bErr != nil || baseU.Hostname() == "" {
		return "", fmt.Errorf("invalid base URL for %s", label)
	}
	if !strings.EqualFold(u.Host, baseU.Host) {
		return "", fmt.Errorf("%s host %q does not match allowed host %q", label, u.Host, baseU.Host)
	}
	if !allowCustomBase {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("%s URL must use https", label)
		}
		if isForbiddenCloudHost(u.Hostname()) || !matchEgressDomain(u.Hostname(), egressDomains) {
			return "", fmt.Errorf("%s host %q violates egressDomains", label, u.Hostname())
		}
	} else if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("invalid %s scheme %q", label, u.Scheme)
	}
	return u.String(), nil
}

// parseRetryAfter parses HTTP Retry-After header values (integer seconds or HTTP-date).
func parseRetryAfter(headerVal string, now time.Time) time.Duration {
	v := strings.TrimSpace(headerVal)
	if v == "" {
		return 30 * time.Second
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return time.Second
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return time.Second
		}
		return d
	}
	return 30 * time.Second
}

func collectCredSecrets(creds *TransientCreds, extra ...string) []string {
	var out []string
	if creds != nil {
		for _, v := range []string{creds.Password, creds.AccessToken, creds.RefreshToken, creds.ClientSecret} {
			if len(strings.TrimSpace(v)) >= 4 {
				out = append(out, v)
			}
		}
	}
	for _, v := range extra {
		if len(strings.TrimSpace(v)) >= 4 {
			out = append(out, v)
		}
	}
	return out
}

// scrubDriverSecrets redacts known transient credentials, Authorization headers, and sensitive query params.
func scrubDriverSecrets(msg string, secrets ...string) string {
	s := driverWSReplacer.Replace(msg)
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		s = strings.ReplaceAll(s, sec, "[REDACTED]")
		if esc := url.QueryEscape(sec); esc != sec && esc != "" {
			s = strings.ReplaceAll(s, esc, "[REDACTED]")
		}
	}
	s = reDriverAuthHeader.ReplaceAllString(s, "${1}${2} [REDACTED]")
	s = reDriverQuerySecret.ReplaceAllString(s, "${1}[REDACTED]")
	s = reDriverURLUserInfo.ReplaceAllString(s, "${1}[REDACTED]@")
	if len(s) > maxScrubbedErrLen {
		s = s[:maxScrubbedErrLen] + "...[truncated]"
	}
	return s
}

func configString(cfg map[string]any, keys ...string) string {
	for _, k := range keys {
		if cfg == nil {
			break
		}
		if v, ok := cfg[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
