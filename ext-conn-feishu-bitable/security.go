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
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	defaultHTTPTimeout  = 25 * time.Second
	maxSanitizedErrLen  = 512
	webhookReplayWindow = 5 * time.Minute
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
		"tmp_url":              {},
	}
)

// isBlockedIP returns true for any IP that must never be reached by outbound connector traffic:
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

// safeDialContext blocks private/loopback/CGNAT/metadata IPs and mitigates DNS rebinding
// by resolving DNS once, rejecting any address set containing a blocked IP, and dialing
// only the verified IP literals directly.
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
		MaxIdleConnsPerHost:   12,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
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

func isSensitiveQueryKey(k string) bool {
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

func sanitizeExternalLink(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "//") {
		return ""
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "file:") || strings.HasPrefix(lower, "vbscript:") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	if u.Scheme != "" && !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "mailto") {
		return ""
	}
	if u.User != nil {
		u.User = nil
	}
	return u.String()
}

func sanitizeAttachmentFilename(name string) string {
	clean := sanitizePathSegment(name)
	if clean == "" {
		return "attachment"
	}
	return clean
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
		if secs <= 0 {
			return 0, true
		}
		if secs > 1_000_000_000 {
			d := time.Unix(int64(secs), 0).Sub(now)
			if d < 0 {
				d = 0
			}
			return d, true
		}
		return time.Duration(secs) * time.Second, true
	}
	if fsecs, err := strconv.ParseFloat(s, 64); err == nil {
		if fsecs <= 0 {
			return 0, true
		}
		return time.Duration(fsecs * float64(time.Second)), true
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
	for _, key := range []string{"X-Ogw-Ratelimit-Remaining", "X-RateLimit-Remaining"} {
		if raw := strings.TrimSpace(h.Get(key)); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
				remaining = n
				break
			}
		}
	}
	var resetAt *time.Time
	if d, ok := parseOgwResetWait(h, now); ok {
		t := now.Add(d).UTC()
		resetAt = &t
	}
	return remaining, resetAt
}

// parseOgwResetWait extracts the Feishu/Lark rate limit wait duration prioritizing
// x-ogw-ratelimit-reset, then Retry-After, then X-RateLimit-Reset.
func parseOgwResetWait(h http.Header, now time.Time) (time.Duration, bool) {
	if h == nil {
		return 0, false
	}
	for _, key := range []string{"x-ogw-ratelimit-reset", "Retry-After", "X-RateLimit-Reset"} {
		if raw := strings.TrimSpace(h.Get(key)); raw != "" {
			if d, ok := parseRetryAfter(raw, now); ok {
				return d, true
			}
		}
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

// isCloudMetadataHost returns true for cloud instance metadata endpoints that must be
// blocked even on internal host VFS HTTP connections.
func isCloudMetadataHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "metadata.google.internal" || h == "metadata.goog" || h == "instance-data" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		ip = ip.Unmap()
		if ip.IsLinkLocalUnicast() || ip == awsMetaV6 {
			return true
		}
	}
	return false
}

// validateVFSUploadURL validates a host VFS upload endpoint (permitting loopback/private
// control-plane endpoints while blocking embedded credentials, non-http(s) schemes,
// and cloud metadata endpoints).
func validateVFSUploadURL(raw string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return "", ErrMediaSinkUnconfigured
	}
	u, err := url.Parse(cleaned)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("invalid host VFS endpoint URL")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("host VFS endpoint must use http or https scheme (got %q)", u.Scheme)
	}
	if u.User != nil {
		return "", errors.New("host VFS endpoint must not embed credentials")
	}
	if isCloudMetadataHost(u.Hostname()) {
		return "", fmt.Errorf("host VFS endpoint host %q is forbidden", u.Hostname())
	}
	return cleaned, nil
}

func newVFSHTTPClient(provided *http.Client) *http.Client {
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return fmt.Errorf("stopped after %d redirects", len(via))
		}
		if req.URL == nil || req.URL.User != nil {
			return errors.New("refusing unsafe VFS redirect")
		}
		if len(via) > 0 && via[0].URL != nil {
			if !strings.EqualFold(via[0].URL.Scheme, req.URL.Scheme) || !strings.EqualFold(via[0].URL.Host, req.URL.Host) {
				return fmt.Errorf("refusing cross-origin VFS redirect from %s to %s", via[0].URL.Host, req.URL.Host)
			}
		}
		if isCloudMetadataHost(req.URL.Hostname()) {
			return fmt.Errorf("refusing VFS redirect to forbidden host %q", req.URL.Hostname())
		}
		return nil
	}
	if provided == nil {
		return &http.Client{
			Timeout:       60 * time.Second,
			Transport:     newHardenedTransport(true),
			CheckRedirect: checkRedirect,
		}
	}
	cp := *provided
	if cp.Timeout <= 0 {
		cp.Timeout = 60 * time.Second
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = checkRedirect
	}
	return &cp
}

func headerValueCI(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), name) {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func constantTimeEqualString(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return hmac.Equal([]byte(a), []byte(b))
}

func parseWebhookTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		if n > 1_000_000_000_000 {
			return time.UnixMilli(n).UTC(), true
		}
		return time.Unix(n, 0).UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// verifyFeishuBitableWebhookSignature verifies inbound Feishu Open Platform Event v2
// signatures using sha256(timestamp + nonce + encryptKey + rawBody) or HMAC-SHA256
// and enforces a ±5 minute timestamp replay window.
func verifyFeishuBitableWebhookSignature(
	headers map[string]string,
	reqTimestamp string,
	rawBody []byte,
	encryptKey string,
	now time.Time,
) (bool, string) {
	key := strings.TrimSpace(encryptKey)
	if key == "" {
		return false, "webhook_encrypt_key is not configured (fail-closed)"
	}

	tsRaw := firstNonEmptyStr(
		headerValueCI(headers, "X-Lark-Request-Timestamp"),
		headerValueCI(headers, "X-Feishu-Request-Timestamp"),
		reqTimestamp,
	)
	ts, ok := parseWebhookTimestamp(tsRaw)
	if !ok {
		return false, "missing or invalid Feishu webhook timestamp"
	}
	drift := now.UTC().Sub(ts)
	if drift < 0 {
		drift = -drift
	}
	if drift > webhookReplayWindow {
		return false, fmt.Sprintf("webhook timestamp outside ±%ds replay window", int(webhookReplayWindow.Seconds()))
	}

	nonce := firstNonEmptyStr(
		headerValueCI(headers, "X-Lark-Request-Nonce"),
		headerValueCI(headers, "X-Feishu-Request-Nonce"),
	)
	sigHeader := firstNonEmptyStr(
		headerValueCI(headers, "X-Lark-Signature"),
		headerValueCI(headers, "X-Feishu-Signature"),
	)
	if sigHeader == "" {
		return false, "missing Feishu webhook signature header"
	}
	rawHex := sigHeader
	if strings.HasPrefix(strings.ToLower(rawHex), "sha256=") {
		rawHex = rawHex[len("sha256="):]
	}
	gotSig, err := hex.DecodeString(strings.TrimSpace(rawHex))
	if err != nil || len(gotSig) != sha256.Size {
		return false, "malformed SHA-256 webhook signature"
	}

	// Standard Feishu Open Platform Event v2 signature: sha256(timestamp + nonce + encryptKey + rawBody).
	h := sha256.New()
	h.Write([]byte(tsRaw))
	h.Write([]byte(nonce))
	h.Write([]byte(key))
	h.Write(rawBody)
	if hmac.Equal(gotSig, h.Sum(nil)) {
		return true, ""
	}

	// Also accept HMAC-SHA256(encryptKey, timestamp + nonce + rawBody) for enterprise gateway variants.
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(tsRaw))
	mac.Write([]byte(nonce))
	mac.Write(rawBody)
	if hmac.Equal(gotSig, mac.Sum(nil)) {
		return true, ""
	}

	return false, "invalid Feishu webhook SHA-256 signature"
}
