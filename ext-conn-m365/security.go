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

	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|api_key|apikey|key|secret|app_secret|client_secret|password|passwd|pwd|auth|authorization|cookie|session|session_id|sid|sig|signature|x-amz-signature|x-amz-credential|x-amz-security-token|x-goog-signature|x-goog-credential|pat)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)

	wsReplacer           = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
	pathSanitizeReplacer = strings.NewReplacer("\x00", "", "/", "-", "\\", "-")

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
)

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

func validateGraphCursorURL(raw, graphBaseURL string, allowCustomBase bool, egressDomains []string) (string, error) {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("invalid Graph cursor URL")
	}
	if u.User != nil {
		return "", errors.New("Graph cursor URL must not embed credentials")
	}
	baseU, berr := url.Parse(graphBaseURL)
	if berr != nil || baseU.Hostname() == "" {
		return "", errors.New("invalid Graph base URL")
	}
	if !strings.EqualFold(u.Host, baseU.Host) {
		return "", fmt.Errorf("Graph cursor host %q does not match Graph base host %q", u.Host, baseU.Host)
	}
	if !allowCustomBase {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", errors.New("Graph cursor URL must use https")
		}
		if isForbiddenHost(u.Hostname()) || !extsdk.MatchEgressHost(u.Hostname(), egressDomains) {
			return "", fmt.Errorf("Graph cursor host %q violates egressDomains", u.Hostname())
		}
	} else if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("invalid Graph cursor scheme %q", u.Scheme)
	}
	return u.String(), nil
}

func isSensitiveQueryKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if _, ok := sensitiveQueryKeys[lk]; ok {
		return true
	}
	return strings.Contains(lk, "secret") || strings.Contains(lk, "token") || strings.Contains(lk, "password") || strings.Contains(lk, "passwd") || strings.Contains(lk, "apikey") || strings.Contains(lk, "api_key") || strings.Contains(lk, "signature")
}

func scrubURLCredentials(u *url.URL) string {
	cp := *u
	cp.User = nil
	if cp.RawQuery != "" {
		q := cp.Query()
		for k := range q {
			if isSensitiveQueryKey(k) {
				q.Del(k)
			}
		}
		cp.RawQuery = q.Encode()
	}
	return cp.String()
}

func sanitizeAttachmentURL(raw, baseURL string, allowCustomBase bool, egressDomains []string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "//") {
		return "", false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "file:") {
		return "", false
	}
	if strings.HasPrefix(s, "/") {
		if baseURL == "" {
			return "", false
		}
		s = strings.TrimRight(baseURL, "/") + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	host := u.Hostname()
	if !allowCustomBase {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", false
		}
		if isForbiddenHost(host) || !extsdk.MatchEgressHost(host, egressDomains) {
			return "", false
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", false
		}
		baseHost := ""
		if bu, berr := url.Parse(baseURL); berr == nil {
			baseHost = bu.Hostname()
		}
		sameAsBase := baseHost != "" && strings.EqualFold(host, baseHost)
		if !sameAsBase && (isForbiddenHost(host) || !extsdk.MatchEgressHost(host, egressDomains)) {
			return "", false
		}
	}
	return scrubURLCredentials(u), true
}

func sanitizeExternalURL(raw, fallback, baseURL string, allowCustomBase bool) string {
	trySanitize := func(candidate string) (string, bool) {
		s := strings.TrimSpace(candidate)
		if s == "" || strings.HasPrefix(s, "//") {
			return "", false
		}
		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "file:") {
			return "", false
		}
		if strings.HasPrefix(s, "/") {
			if baseURL == "" {
				return "", false
			}
			s = strings.TrimRight(baseURL, "/") + s
		}
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" {
			return "", false
		}
		if !allowCustomBase {
			if !strings.EqualFold(u.Scheme, "https") || isForbiddenHost(u.Hostname()) {
				return "", false
			}
		} else {
			if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
				return "", false
			}
			baseHost := ""
			if bu, berr := url.Parse(baseURL); berr == nil {
				baseHost = bu.Hostname()
			}
			if !(baseHost != "" && strings.EqualFold(u.Hostname(), baseHost)) && isForbiddenHost(u.Hostname()) {
				return "", false
			}
		}
		return scrubURLCredentials(u), true
	}
	if clean, ok := trySanitize(raw); ok {
		return clean
	}
	if clean, ok := trySanitize(fallback); ok {
		return clean
	}
	return ""
}

func sanitizeAttachmentFilename(name string) string {
	return sanitizePathSegment(name)
}

func sanitizePathSegment(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return ""
	}
	if strings.ContainsAny(clean, "\x00/\\") {
		clean = pathSanitizeReplacer.Replace(clean)
	}
	for strings.Contains(clean, "..") {
		clean = strings.ReplaceAll(clean, "..", "-")
	}
	return strings.TrimSpace(clean)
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

func parseRateLimitHeaders(h http.Header, now time.Time, fallbackRemaining int) (int, *time.Time) {
	remaining := fallbackRemaining
	if raw := strings.TrimSpace(h.Get("X-RateLimit-Remaining")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			remaining = n
		}
	}
	var resetAt *time.Time
	if d, ok := parseRetryAfter(h.Get("Retry-After"), now); ok {
		t := now.Add(d).UTC()
		resetAt = &t
	}
	return remaining, resetAt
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

func doWithRateLimitRetry(ctx context.Context, hc *http.Client, makeReq func() (*http.Request, error), secrets ...string) (*http.Response, error) {
	for attempt := 0; attempt <= maxRateLimitRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := makeReq()
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secrets...))
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secrets...))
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
