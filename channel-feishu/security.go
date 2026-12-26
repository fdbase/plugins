package main

import (
	"context"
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
	"github.com/fdbase/plugins/internal/netsecutil"
)

const (
	defaultHTTPTimeout  = 15 * time.Second
	maxFeishuRespBytes  = 4 << 20
	maxWebhookBodyBytes = 4 << 20
	maxSanitizedErrLen  = 512
)

var (
	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|token|secret|app_secret|client_secret|encrypt_key|password|sig|signature)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
	wsReplacer     = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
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

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("body exceeded %d byte limit", maxBytes)
	}
	return raw, nil
}

func scrubSecrets(msg string, secrets ...string) string {
	if msg == "" {
		return ""
	}
	out := msg
	for _, sec := range secrets {
		s := strings.TrimSpace(sec)
		if s == "" {
			continue
		}
		if strings.Contains(out, s) {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
		if esc := url.QueryEscape(s); esc != s && esc != "" && strings.Contains(out, esc) {
			out = strings.ReplaceAll(out, esc, "[REDACTED]")
		}
	}
	if strings.IndexByte(out, '@') >= 0 && strings.Contains(out, "://") {
		out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
	}
	if strings.IndexByte(out, '=') >= 0 && strings.ContainsAny(out, "?&") {
		out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	}
	out = reAuthHeader.ReplaceAllString(out, "${1}${2} [REDACTED]")
	if strings.ContainsAny(out, "\r\n\t") {
		out = wsReplacer.Replace(out)
	}
	out = strings.TrimSpace(out)
	if len(out) > maxSanitizedErrLen {
		out = out[:maxSanitizedErrLen] + "..."
	}
	return out
}
