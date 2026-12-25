package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
)

const (
	envAllowPrivateHosts = "FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS"

	defaultHTTPTimeout  = 20 * time.Second
	maxRateLimitRetries = 2
	maxRetryAfterWait   = 5 * time.Second
	defaultRetryBackoff = 200 * time.Millisecond
	maxSanitizedErrLen  = 512
	maxJiraRespBytes    = 4 << 20
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	awsMetaV6       = netip.MustParseAddr("fd00:ec2::254")
	linkLocalV4     = netip.MustParsePrefix("169.254.0.0/16")

	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic|token)\s+[A-Za-z0-9._~+/=-]+`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|api_key|apikey|key|secret|app_secret|client_secret|password|passwd|pwd|auth|authorization|cookie|session|session_id|sid|sig|signature|webhook_secret|pat)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)

	wsReplacer = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
)

// isMetadataOrLoopbackIP returns true for IPs that must NEVER be dialed even when a private
// Jira Data Center hostname is explicitly allowlisted via FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS.
func isMetadataOrLoopbackIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		linkLocalV4.Contains(addr) ||
		addr == awsMetaV6 {
		return true
	}
	return false
}

// isBlockedIP returns true for any non-public IP: loopback, RFC1918/ULA private,
// link-local/cloud metadata (169.254.0.0/16, fe80::/10, fd00:ec2::254), CGNAT,
// multicast, unspecified, benchmark, and non-global-unicast ranges.
func isBlockedIP(addr netip.Addr) bool {
	if isMetadataOrLoopbackIP(addr) {
		return true
	}
	addr = addr.Unmap()
	if addr.IsPrivate() || !addr.IsGlobalUnicast() {
		return true
	}
	if cgnatPrefix.Contains(addr) || benchmarkPrefix.Contains(addr) {
		return true
	}
	return false
}

func isMetadataHostname(h string) bool {
	return h == "" ||
		h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" ||
		h == "metadata.goog" ||
		h == "instance-data"
}

func isForbiddenHost(host string) bool {
	h := normalizeHost(host)
	if isMetadataHostname(h) {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return isBlockedIP(ip)
	}
	return false
}

func normalizeHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// parsePrivateHostAllowlist parses FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS into an exact-match
// set of hostnames allowed for private Jira Data Center deployments (always requiring HTTPS TLS).
// Wildcards, metadata hosts, localhost, and raw metadata/loopback IP literals are strictly rejected.
func parsePrivateHostAllowlist(raw string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		h := normalizeHost(part)
		if h == "" {
			continue
		}
		if strings.ContainsAny(h, "*/\\:@?# \t\r\n") {
			continue
		}
		if isMetadataHostname(h) {
			continue
		}
		if ip, err := netip.ParseAddr(h); err == nil {
			if isMetadataOrLoopbackIP(ip) {
				continue
			}
		}
		out[h] = struct{}{}
	}
	return out
}

func loadPrivateHostAllowlist(explicit []string) map[string]struct{} {
	if len(explicit) > 0 {
		return parsePrivateHostAllowlist(strings.Join(explicit, ","))
	}
	return parsePrivateHostAllowlist(os.Getenv(envAllowPrivateHosts))
}

func isAllowlistedPrivateHost(host string, allowlist map[string]struct{}) bool {
	if len(allowlist) == 0 {
		return false
	}
	h := normalizeHost(host)
	if h == "" || isMetadataHostname(h) {
		return false
	}
	_, ok := allowlist[h]
	return ok
}

// safeDialContext enforces SSRF protection at dial time, blocking loopback, cloud metadata,
// private RFC1918/ULA ranges, and DNS rebinding.
//
// Private Jira Data Center hosts are permitted ONLY when the dialed hostname exactly matches
// privateAllowlist (populated from FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS); even then, loopback and
// cloud metadata IPs (169.254.0.0/16, fd00:ec2::254, fe80::/10) remain unconditionally blocked.
// allowLoopbackForTests is an explicit unit-test seam for httptest loopback servers.
func safeDialContext(
	dialer *net.Dialer,
	allowLoopbackForTests bool,
	privateAllowlist map[string]struct{},
) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if allowLoopbackForTests {
			return dialer.DialContext(ctx, network, address)
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q", address)
		}
		normHost := normalizeHost(host)
		if isMetadataHostname(normHost) {
			return nil, fmt.Errorf("outbound connection to forbidden host %q blocked", host)
		}

		allowPrivateHost := isAllowlistedPrivateHost(normHost, privateAllowlist)
		ipBlocked := func(addr netip.Addr) bool {
			if allowPrivateHost {
				return isMetadataOrLoopbackIP(addr)
			}
			return isBlockedIP(addr)
		}

		if ip, err := netip.ParseAddr(normHost); err == nil {
			if ipBlocked(ip) {
				return nil, fmt.Errorf("outbound connection to blocked IP %s rejected", ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		}

		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, normHost)
		if err != nil {
			return nil, fmt.Errorf("dns lookup failed for %q: %w", host, err)
		}
		if len(resolved) == 0 {
			return nil, fmt.Errorf("dns lookup returned no addresses for %q", host)
		}

		safeIPs := make([]netip.Addr, 0, len(resolved))
		for _, r := range resolved {
			addr, ok := netip.AddrFromSlice(r.IP)
			if !ok || ipBlocked(addr) {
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

func newHardenedTransport(allowLoopbackForTests bool, privateAllowlist map[string]struct{}) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           safeDialContext(dialer, allowLoopbackForTests, privateAllowlist),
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

func makeCheckRedirect(allowLoopbackForTests bool, egressDomains []string, privateAllowlist map[string]struct{}) func(req *http.Request, via []*http.Request) error {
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
		if !allowLoopbackForTests {
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing non-https redirect scheme %q", req.URL.Scheme)
			}
			host := req.URL.Hostname()
			if !isAllowedJiraHost(host, egressDomains, privateAllowlist) {
				return fmt.Errorf("refusing redirect to host %q outside egressDomains and private allowlist", host)
			}
		}
		return nil
	}
}

func isAllowedJiraHost(host string, egressDomains []string, privateAllowlist map[string]struct{}) bool {
	norm := normalizeHost(host)
	if isMetadataHostname(norm) {
		return false
	}
	if isAllowlistedPrivateHost(norm, privateAllowlist) {
		return true
	}
	if isForbiddenHost(norm) {
		return false
	}
	return extsdk.MatchEgressHost(norm, egressDomains)
}

func newHardenedHTTPClient(allowLoopbackForTests bool, egressDomains []string, privateAllowlist map[string]struct{}, provided *http.Client) *http.Client {
	checkRedirect := makeCheckRedirect(allowLoopbackForTests, egressDomains, privateAllowlist)
	if provided == nil {
		return &http.Client{
			Timeout:       defaultHTTPTimeout,
			Transport:     newHardenedTransport(allowLoopbackForTests, privateAllowlist),
			CheckRedirect: checkRedirect,
		}
	}
	cp := *provided
	if cp.Timeout <= 0 {
		cp.Timeout = defaultHTTPTimeout
	}
	if cp.Transport == nil {
		cp.Transport = newHardenedTransport(allowLoopbackForTests, privateAllowlist)
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = checkRedirect
	}
	return &cp
}

func validateBaseURL(raw string, allowLoopbackForTests bool, egressDomains []string, privateAllowlist map[string]struct{}, label string) (string, error) {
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
	if !allowLoopbackForTests {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("%s must use https scheme (TLS required)", label)
		}
		host := u.Hostname()
		if !isAllowedJiraHost(host, egressDomains, privateAllowlist) {
			return "", fmt.Errorf("%s host %q violates egressDomains (for private Jira Data Center, register exact host in %s with HTTPS)", label, host, envAllowPrivateHosts)
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("invalid %s scheme %q", label, u.Scheme)
		}
	}
	return base, nil
}

func scrubSecrets(msg string, secrets map[string]string, extra ...string) string {
	if msg == "" {
		return ""
	}
	out := extsdk.ScrubSecrets(msg, secrets)
	for _, sec := range extra {
		s := strings.TrimSpace(sec)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
			if esc := url.QueryEscape(s); esc != "" && esc != s {
				out = strings.ReplaceAll(out, esc, "[REDACTED]")
			}
		}
	}
	if strings.IndexByte(out, '@') >= 0 && strings.Contains(out, "://") {
		out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
	}
	if strings.IndexByte(out, '=') >= 0 && strings.ContainsAny(out, "?&") {
		out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	}
	out = reAuthHeader.ReplaceAllString(out, "${1}${2} [REDACTED]")
	out = reCookieHeader.ReplaceAllString(out, "${1}: [REDACTED]")
	if strings.ContainsAny(out, "\r\n\t") {
		out = wsReplacer.Replace(out)
	}
	out = strings.TrimSpace(out)
	if len(out) > maxSanitizedErrLen {
		out = out[:maxSanitizedErrLen] + "..."
	}
	return out
}

func verifyJiraWebhookHMAC(rawBody []byte, sigHeader, secret string) bool {
	secret = strings.TrimSpace(secret)
	sigHeader = strings.TrimSpace(sigHeader)
	if secret == "" || sigHeader == "" {
		return false
	}
	rawHex := sigHeader
	if strings.HasPrefix(strings.ToLower(rawHex), "sha256=") {
		rawHex = rawHex[len("sha256="):]
	}
	gotMAC, err := hex.DecodeString(strings.TrimSpace(rawHex))
	if err != nil || len(gotMAC) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(rawBody)
	expectedMAC := mac.Sum(nil)
	return hmac.Equal(gotMAC, expectedMAC)
}

func headerValueCI(headers map[string]string, target string) string {
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseRetryAfter(val string, now time.Time) (time.Duration, bool) {
	s := strings.TrimSpace(val)
	if s == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(s); err == nil {
		if secs < 0 {
			return 0, true
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(s); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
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

func doWithRateLimitRetry(ctx context.Context, hc *http.Client, makeReq func() (*http.Request, error), secrets map[string]string, extra ...string) (*http.Response, error) {
	for attempt := 0; attempt <= maxRateLimitRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := makeReq()
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secrets, extra...))
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secrets, extra...))
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt == maxRateLimitRetries {
			return resp, nil
		}
		wait, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now().UTC())
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if !ok {
			wait = defaultRetryBackoff << attempt
		}
		if wait > maxRetryAfterWait {
			wait = maxRetryAfterWait
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, errors.New("rate limit retry loop exhausted")
}
