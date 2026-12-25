package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	defaultHTTPTimeout  = 20 * time.Second
	maxRateLimitRetries = 2
	maxRetryAfterWait   = 5 * time.Second
	defaultRetryBackoff = 200 * time.Millisecond
	maxSanitizedErrLen  = 512
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	awsMetaV6       = netip.MustParseAddr("fd00:ec2::254")

	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic|token)\s+[A-Za-z0-9._~+/=-]+`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
	reOriginTag    = regexp.MustCompile(`<!--\s*fdbase-origin:([A-Za-z0-9._:/-]{1,128})\s*-->`)
	reValidOrigin  = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,128}$`)
	reLinkNext     = regexp.MustCompile(`<([^>]+)>\s*;\s*[^,]*rel="next"`)

	wsReplacer = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
)

// isBlockedIP returns true for any IP that must not be reached by outbound connector traffic:
// loopback, RFC1918/ULA private, link-local/cloud metadata (169.254.0.0/16, fe80::/10, fd00:ec2::254),
// CGNAT (100.64.0.0/10), multicast, unspecified, benchmark, and non-global-unicast ranges.
func isBlockedIP(addr netip.Addr) bool {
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
	if cgnatPrefix.Contains(addr) || benchmarkPrefix.Contains(addr) || addr == awsMetaV6 {
		return true
	}
	return false
}

func isForbiddenHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" || h == "metadata.goog" || h == "instance-data" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return isBlockedIP(ip)
	}
	return false
}

func safeDialContext(dialer *net.Dialer, allowPrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if allowPrivate {
			return dialer.DialContext(ctx, network, address)
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q", address)
		}
		if isForbiddenHost(host) {
			return nil, fmt.Errorf("outbound connection to forbidden host %q blocked", host)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if isBlockedIP(ip) {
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
			if !ok || isBlockedIP(addr) {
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

func newHardenedTransport(allowCustomBase bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           safeDialContext(dialer, allowCustomBase),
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

func makeCheckRedirect(allowCustomBase bool, egressDomains []string) func(req *http.Request, via []*http.Request) error {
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
			if isForbiddenHost(host) || !extsdk.MatchEgressHost(host, egressDomains) {
				return fmt.Errorf("refusing redirect to host %q outside egressDomains", host)
			}
		}
		return nil
	}
}

func newHardenedHTTPClient(allowCustomBase bool, egressDomains []string, provided *http.Client) *http.Client {
	checkRedirect := makeCheckRedirect(allowCustomBase, egressDomains)
	if provided == nil {
		return &http.Client{
			Timeout:       defaultHTTPTimeout,
			Transport:     newHardenedTransport(allowCustomBase),
			CheckRedirect: checkRedirect,
		}
	}
	cp := *provided
	if cp.Timeout <= 0 {
		cp.Timeout = defaultHTTPTimeout
	}
	if cp.Transport == nil {
		cp.Transport = newHardenedTransport(allowCustomBase)
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = checkRedirect
	}
	return &cp
}

func validateBaseURL(raw string, allowCustomBase bool, egressDomains []string, label string) (string, error) {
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
		if isForbiddenHost(host) || !extsdk.MatchEgressHost(host, egressDomains) {
			return "", fmt.Errorf("%s host %q violates egressDomains", label, host)
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("invalid %s scheme %q", label, u.Scheme)
		}
	}
	return base, nil
}

// validateSameOriginNextURL ensures a paginated Link/cursor URL stays strictly on the
// same origin as the validated API baseURL so untrusted Link headers cannot cause SSRF.
func validateSameOriginNextURL(rawNext, baseURL string) (string, error) {
	nextU, err := url.Parse(strings.TrimSpace(rawNext))
	if err != nil || nextU.Hostname() == "" {
		return "", errors.New("invalid pagination next URL")
	}
	if nextU.User != nil {
		return "", errors.New("pagination next URL must not embed credentials")
	}
	baseU, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || baseU.Hostname() == "" {
		return "", errors.New("invalid base URL")
	}
	if !strings.EqualFold(nextU.Scheme, baseU.Scheme) || !strings.EqualFold(nextU.Host, baseU.Host) {
		return "", fmt.Errorf("refusing cross-origin pagination URL host %q", nextU.Host)
	}
	return nextU.String(), nil
}

func scrubSecrets(msg string, secrets map[string]string, extra ...string) string {
	if msg == "" {
		return ""
	}
	merged := make(map[string]string, len(secrets)+len(extra))
	for k, v := range secrets {
		if t := strings.TrimSpace(v); t != "" {
			merged[k] = t
		}
	}
	for i, v := range extra {
		if t := strings.TrimSpace(v); t != "" {
			merged[fmt.Sprintf("_extra_%d", i)] = t
		}
	}
	out := extsdk.ScrubSecrets(msg, merged)
	if strings.IndexByte(out, '@') >= 0 && strings.Contains(out, "://") {
		out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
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

func headerGetFold(headers map[string]string, target string) string {
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// verifyGitHubHMAC256 verifies GitHub's `X-Hub-Signature-256: sha256=<hex>` header
// using constant-time hmac.Equal comparison. Fail-closed on any missing or malformed input.
func verifyGitHubHMAC256(secret string, body []byte, signatureHeader string) bool {
	if strings.TrimSpace(secret) == "" {
		return false
	}
	sig := strings.TrimSpace(signatureHeader)
	if !strings.HasPrefix(sig, "sha256=") {
		return false
	}
	hexPart := strings.TrimPrefix(sig, "sha256=")
	gotMAC, err := hex.DecodeString(hexPart)
	if err != nil || len(gotMAC) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	expectedMAC := mac.Sum(nil)
	return hmac.Equal(gotMAC, expectedMAC)
}

func extractOriginTag(texts ...string) string {
	for _, txt := range texts {
		if txt == "" {
			continue
		}
		if m := reOriginTag.FindStringSubmatch(txt); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func appendOriginTag(body, originTag string) string {
	tag := strings.TrimSpace(originTag)
	if tag == "" || !reValidOrigin.MatchString(tag) {
		return body
	}
	marker := fmt.Sprintf("<!-- fdbase-origin:%s -->", tag)
	if strings.Contains(body, marker) {
		return body
	}
	trimmed := strings.TrimRight(body, "\r\n")
	if trimmed == "" {
		return marker
	}
	return trimmed + "\n\n" + marker
}

func computeRecordChecksum(data map[string]any) string {
	raw, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func parseNextLinkURL(linkHeader string) string {
	if strings.TrimSpace(linkHeader) == "" {
		return ""
	}
	if m := reLinkNext.FindStringSubmatch(linkHeader); len(m) == 2 {
		return strings.TrimSpace(m[1])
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

func doWithRateLimitRetry(ctx context.Context, hc *http.Client, makeReq func() (*http.Request, error), secrets map[string]string) (*http.Response, error) {
	for attempt := 0; attempt <= maxRateLimitRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := makeReq()
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secrets))
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secrets))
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

func validateDataConnectorManifest(m *extsdk.ManifestV2, expectedCap string) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if !m.HasCapability(expectedCap) {
		return fmt.Errorf("connector manifest %q must declare %q in provides", m.Slug, expectedCap)
	}
	if len(m.Permissions.EgressDomains) == 0 {
		return fmt.Errorf("connector manifest %q must declare permissions.egressDomains allowlist", m.Slug)
	}
	for i, d := range m.Permissions.EgressDomains {
		if err := extsdk.ValidateEgressDomainPattern(d); err != nil {
			return fmt.Errorf("connector manifest %q permissions.egressDomains[%d]: %w", m.Slug, i, err)
		}
	}
	props, _ := m.ConfigSchema["properties"].(map[string]any)
	for name, rawDef := range props {
		lower := strings.ToLower(strings.TrimSpace(name))
		if strings.Contains(lower, "secret") || strings.Contains(lower, "token") || strings.Contains(lower, "api_key") || strings.Contains(lower, "password") {
			def, ok := rawDef.(map[string]any)
			if !ok {
				return fmt.Errorf("configSchema secret property %q must be an object with x-secret: true", name)
			}
			if sec, _ := def["x-secret"].(bool); !sec {
				return fmt.Errorf("configSchema secret property %q must declare x-secret: true", name)
			}
		}
	}
	return nil
}
