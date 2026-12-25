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
	defaultHTTPTimeout    = 20 * time.Second
	maxRateLimitRetries   = 2
	maxRetryAfterWait     = 5 * time.Second
	defaultRetryBackoff   = 200 * time.Millisecond
	maxSanitizedErrLen    = 512
	maxFeishuRespBytes    = 4 << 20
	webhookReplayWindow   = 300 * time.Second
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	linkLocalV4     = netip.MustParsePrefix("169.254.0.0/16")
	awsMetaV6       = netip.MustParseAddr("fd00:ec2::254")

	reAuthHeader   = regexp.MustCompile(`(?i)(authorization|x-plugin-token)\s*[:=]\s*(?:(?:bearer|basic|token)\s+)?[A-Za-z0-9._~+/=-]{6,}`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|plugin_token|plugin_secret|token|api_key|apikey|key|secret|encrypt_key|verification_token|password|passwd|auth|signature|sig)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)

	wsReplacer = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
)

// isBlockedIP blocks loopback, RFC1918/ULA private, link-local/cloud metadata
// (169.254.0.0/16, fe80::/10, fd00:ec2::254), CGNAT, benchmark, multicast, and unspecified ranges.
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
	if linkLocalV4.Contains(addr) || cgnatPrefix.Contains(addr) || benchmarkPrefix.Contains(addr) || addr == awsMetaV6 {
		return true
	}
	return false
}

func isForbiddenHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" ||
		h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" ||
		h == "metadata.goog" ||
		h == "instance-data" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return isBlockedIP(ip)
	}
	return false
}

func safeDialContext(dialer *net.Dialer, allowLoopbackForTests bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if allowLoopbackForTests {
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

func newHardenedTransport(allowLoopbackForTests bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           safeDialContext(dialer, allowLoopbackForTests),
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

func makeCheckRedirect(allowLoopbackForTests bool, egressDomains []string) func(req *http.Request, via []*http.Request) error {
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
			if isForbiddenHost(host) || !extsdk.MatchEgressHost(host, egressDomains) {
				return fmt.Errorf("refusing redirect to host %q outside egressDomains", host)
			}
		}
		return nil
	}
}

func newHardenedHTTPClient(allowLoopbackForTests bool, egressDomains []string, provided *http.Client) *http.Client {
	checkRedirect := makeCheckRedirect(allowLoopbackForTests, egressDomains)
	if provided == nil {
		return &http.Client{
			Timeout:       defaultHTTPTimeout,
			Transport:     newHardenedTransport(allowLoopbackForTests),
			CheckRedirect: checkRedirect,
		}
	}
	cp := *provided
	if cp.Timeout <= 0 {
		cp.Timeout = defaultHTTPTimeout
	}
	if cp.Transport == nil {
		cp.Transport = newHardenedTransport(allowLoopbackForTests)
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = checkRedirect
	}
	return &cp
}

func validateBaseURL(raw string, allowLoopbackForTests bool, egressDomains []string, label string) (string, error) {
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
	out = reAuthHeader.ReplaceAllString(out, "${1}: [REDACTED]")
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

func headerValueCI(headers map[string]string, target string) string {
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return strings.TrimSpace(v)
		}
	}
	return ""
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

// verifyFeishuProjectWebhook verifies Feishu Project / Lark webhook signature (SHA-256 + hmac.Equal)
// and enforces a ±300s timestamp replay window. Fail-closed if encrypt key is missing.
func verifyFeishuProjectWebhook(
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

	tsRaw := firstNonEmpty(
		headerValueCI(headers, "X-Lark-Request-Timestamp"),
		headerValueCI(headers, "X-Meego-Timestamp"),
		headerValueCI(headers, "X-Feishu-Request-Timestamp"),
		reqTimestamp,
	)
	ts, ok := parseWebhookTimestamp(tsRaw)
	if !ok {
		return false, "missing or invalid webhook timestamp"
	}
	drift := now.UTC().Sub(ts)
	if drift < 0 {
		drift = -drift
	}
	if drift > webhookReplayWindow {
		return false, fmt.Sprintf("webhook timestamp outside ±%ds replay window", int(webhookReplayWindow.Seconds()))
	}

	nonce := firstNonEmpty(
		headerValueCI(headers, "X-Lark-Request-Nonce"),
		headerValueCI(headers, "X-Meego-Nonce"),
		headerValueCI(headers, "X-Feishu-Request-Nonce"),
	)
	sigHeader := firstNonEmpty(
		headerValueCI(headers, "X-Lark-Signature"),
		headerValueCI(headers, "X-Meego-Signature"),
		headerValueCI(headers, "X-Feishu-Signature"),
	)
	if sigHeader == "" {
		return false, "missing Feishu Project webhook signature header"
	}
	rawHex := sigHeader
	if strings.HasPrefix(strings.ToLower(rawHex), "sha256=") {
		rawHex = rawHex[len("sha256="):]
	}
	gotSig, err := hex.DecodeString(strings.TrimSpace(rawHex))
	if err != nil || len(gotSig) != sha256.Size {
		return false, "malformed SHA-256 webhook signature"
	}

	// Standard Feishu Open Platform / Meego SHA-256 signature: sha256(timestamp + nonce + encryptKey + rawBody).
	h := sha256.New()
	h.Write([]byte(tsRaw))
	h.Write([]byte(nonce))
	h.Write([]byte(key))
	h.Write(rawBody)
	expectedDigest := h.Sum(nil)
	if hmac.Equal(gotSig, expectedDigest) {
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

	return false, "invalid Feishu Project webhook SHA-256 signature"
}

func constantTimeEqualString(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return hmac.Equal([]byte(a), []byte(b))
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
