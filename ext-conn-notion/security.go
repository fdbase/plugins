package main

import (
	"context"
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
	"github.com/fdbase/plugins/internal/netsecutil"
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
	return netsecutil.IsBlockedIP(addr)
}

func isForbiddenHost(host string) bool {
	return netsecutil.IsForbiddenHost(host)
}

func safeDialContext(dialer *net.Dialer, allowPrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return netsecutil.SafeDialContext(dialer, allowPrivate)
}

func newHardenedTransport(allowCustomBase bool) *http.Transport {
	return netsecutil.NewHardenedTransport(allowCustomBase)
}

func makeCheckRedirect(allowCustomBase bool, egressDomains []string) func(req *http.Request, via []*http.Request) error {
	return netsecutil.MakeCheckRedirect(allowCustomBase, egressDomains)
}

func newHardenedHTTPClient(allowCustomBase bool, egressDomains []string, provided *http.Client) *http.Client {
	return netsecutil.NewHardenedHTTPClient(allowCustomBase, egressDomains, defaultHTTPTimeout, provided)
}

func validateBaseURL(raw string, allowCustomBase bool, egressDomains []string, label string) (string, error) {
	return netsecutil.ValidateBaseURL(raw, allowCustomBase, egressDomains, label)
}

func isSensitiveQueryKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if _, ok := sensitiveQueryKeys[lk]; ok {
		return true
	}
	return strings.Contains(lk, "secret") || strings.Contains(lk, "token") || strings.Contains(lk, "password") || strings.Contains(lk, "passwd") || strings.Contains(lk, "apikey") || strings.Contains(lk, "api_key") || strings.Contains(lk, "signature")
}

func isPresignedS3QueryKey(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-expires",
		"x-amz-signedheaders", "x-amz-signature", "x-amz-security-token",
		"x-amz-content-sha256", "x-id":
		return true
	default:
		return false
	}
}

func hasPresignedS3Query(u *url.URL) bool {
	if u == nil || u.RawQuery == "" {
		return false
	}
	q := u.Query()
	for k := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "x-amz-signature" || lk == "x-amz-credential" {
			return true
		}
	}
	return false
}

// scrubAttachmentStreamURL removes userinfo and arbitrary sensitive query keys while preserving
// AWS S3 SigV4 pre-signed authentication parameters so Notion S3 attachment URLs remain downloadable.
func scrubAttachmentStreamURL(u *url.URL) string {
	cp := *u
	cp.User = nil
	if cp.RawQuery != "" {
		keepS3 := hasPresignedS3Query(&cp)
		q := cp.Query()
		for k := range q {
			if keepS3 && isPresignedS3QueryKey(k) {
				continue
			}
			if isSensitiveQueryKey(k) {
				q.Del(k)
			}
		}
		cp.RawQuery = q.Encode()
	}
	return cp.String()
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

func sanitizeAttachmentURLWithDisplay(raw, baseURL string, allowCustomBase bool, egressDomains []string) (downloadURL, displayURL string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "//") {
		return "", "", false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "file:") {
		return "", "", false
	}
	if strings.HasPrefix(s, "/") {
		if baseURL == "" {
			return "", "", false
		}
		s = strings.TrimRight(baseURL, "/") + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return "", "", false
	}
	host := u.Hostname()
	if !allowCustomBase {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", "", false
		}
		if isForbiddenHost(host) || !extsdk.MatchEgressHost(host, egressDomains) {
			return "", "", false
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", "", false
		}
		baseHost := ""
		if bu, berr := url.Parse(baseURL); berr == nil {
			baseHost = bu.Hostname()
		}
		sameAsBase := baseHost != "" && strings.EqualFold(host, baseHost)
		if !sameAsBase && (isForbiddenHost(host) || !extsdk.MatchEgressHost(host, egressDomains)) {
			return "", "", false
		}
	}
	return scrubAttachmentStreamURL(u), scrubURLCredentials(u), true
}

func sanitizeAttachmentURL(raw, baseURL string, allowCustomBase bool, egressDomains []string) (string, bool) {
	downloadURL, _, ok := sanitizeAttachmentURLWithDisplay(raw, baseURL, allowCustomBase, egressDomains)
	return downloadURL, ok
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
	} else if raw := strings.TrimSpace(h.Get("X-RateLimit-Reset")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			if n > 1_000_000_000 {
				t := time.Unix(n, 0).UTC()
				resetAt = &t
			} else {
				t := now.Add(time.Duration(n) * time.Second).UTC()
				resetAt = &t
			}
		}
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
