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
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/netsecutil"
)

const (
	defaultHTTPTimeout = 15 * time.Second
	maxTokenRespBytes  = 1 << 20
	maxEmailRawBytes   = 16 << 20
	maxSanitizedErrLen = 512
)

var (
	reAuthHeader  = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic|xoauth2)\s+[A-Za-z0-9._~+/=-]+`)
	reQuerySecret = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|client_secret|token|secret|password|sig)=)[^&\s"'<>]+`)
	reURLUserInfo = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
	wsReplacer    = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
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

func validateTokenURL(raw string, allowCustomBase bool, egressDomains []string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "", errors.New("invalid oauth endpoint URL")
	}
	if u.User != nil {
		return "", errors.New("oauth endpoint URL must not embed credentials")
	}
	if !allowCustomBase {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", errors.New("oauth endpoint URL must use https")
		}
		host := u.Hostname()
		if isForbiddenHost(host) || !extsdk.MatchEgressHost(host, egressDomains) {
			return "", fmt.Errorf("oauth endpoint host %q violates egressDomains", host)
		}
	} else if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("invalid oauth endpoint scheme %q", u.Scheme)
	}
	return u.String(), nil
}

func validateMailHost(host string, allowPrivate bool) error {
	h := strings.TrimSpace(host)
	if h == "" {
		return errors.New("mail host is required")
	}
	if strings.ContainsAny(h, " \r\n\t/@:") {
		return fmt.Errorf("invalid mail host %q", h)
	}
	if !allowPrivate && isForbiddenHost(h) {
		return fmt.Errorf("mail host %q is forbidden", h)
	}
	return nil
}

func sanitizeHeaderValue(val string) (string, error) {
	if strings.ContainsAny(val, "\r\n\x00") {
		return "", errors.New("header value contains forbidden CRLF or NUL characters")
	}
	return strings.TrimSpace(val), nil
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
