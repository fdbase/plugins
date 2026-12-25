package security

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
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	defaultHTTPTimeout = 20 * time.Second
	maxRedirects       = 5
)

// DefaultEgressDomains lists the official Tencent Meeting API and COS domains.
var DefaultEgressDomains = []string{
	"api.meeting.qq.com",
	"meeting.tencent.com",
	"work.medialab.qq.com",
	"*.meeting.qq.com",
	"*.cos.ap-guangzhou.myqcloud.com",
	"*.cos.ap-shanghai.myqcloud.com",
	"*.cos.ap-beijing.myqcloud.com",
	"*.myqcloud.com",
}

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	awsMetaV6       = netip.MustParseAddr("fd00:ec2::254")

	reAuthHeader   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reCookieHeader = regexp.MustCompile(`(?i)(set-cookie|cookie)\s*[:=]\s*[^\r\n]+`)
	reTencentHdr   = regexp.MustCompile(`(?i)(x-tc-key|x-tc-signature|sts-token|x-fdbase-plugin-token)\s*[:=]\s*[^\s,;'"\r\n]+`)
	reQuerySecret  = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|api_key|apikey|key|secret|secret_id|secret_key|encoding_aes_key|webhook_token|sts_token|fdbase_pat|password|passwd|pwd|auth|authorization|cookie|session|session_id|sid|sig|signature|pat)=)[^&\s"'<>]+`)
	reURLUserInfo  = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
)

// IsBlockedIP returns true for loopback, RFC1918/ULA private, link-local/cloud metadata
// (169.254.0.0/16, fe80::/10, fd00:ec2::254), CGNAT, multicast, unspecified, and benchmark IPs.
func IsBlockedIP(addr netip.Addr) bool {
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

// IsForbiddenHost returns true for localhost, cloud metadata hostnames, or blocked IP literals.
func IsForbiddenHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" || h == "metadata.goog" || h == "instance-data" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return IsBlockedIP(ip)
	}
	return false
}

func isInternalHostAllowed(host string, allowInternalHosts []string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	for _, allowed := range allowInternalHosts {
		a := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(allowed), "."))
		if a != "" && h == a {
			return true
		}
	}
	return false
}

// IsHostAllowed checks whether host is explicitly authorized in allowInternalHosts
// or matches allowedDomains while not being a forbidden/private host.
func IsHostAllowed(host string, allowedDomains []string, allowInternalHosts []string) bool {
	if isInternalHostAllowed(host, allowInternalHosts) {
		return true
	}
	if IsForbiddenHost(host) {
		return false
	}
	return extsdk.MatchEgressHost(host, allowedDomains)
}

// ValidateOutboundURL verifies scheme, absence of embedded credentials, and domain allowlist.
func ValidateOutboundURL(rawURL string, allowedDomains []string, allowInternalHosts []string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid outbound url")
	}
	if u.User != nil {
		return nil, errors.New("outbound url must not embed credentials")
	}
	host := u.Hostname()
	internal := isInternalHostAllowed(host, allowInternalHosts)
	if !internal {
		if !strings.EqualFold(u.Scheme, "https") {
			return nil, fmt.Errorf("outbound url scheme %q blocked; https required", u.Scheme)
		}
		if IsForbiddenHost(host) || !extsdk.MatchEgressHost(host, allowedDomains) {
			return nil, fmt.Errorf("outbound host %q blocked by allowlist", host)
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return nil, fmt.Errorf("invalid internal url scheme %q", u.Scheme)
		}
	}
	return u, nil
}

// SafeDialContext returns a DialContext function that blocks loopback, RFC1918,
// link-local/cloud metadata (169.254.169.254), and ::1 after DNS resolution to prevent SSRF
// and DNS rebinding, unless the host is explicitly whitelisted in allowInternalHosts.
func SafeDialContext(dialer *net.Dialer, allowInternalHosts []string) func(ctx context.Context, network, address string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q", address)
		}
		if isInternalHostAllowed(host, allowInternalHosts) {
			return dialer.DialContext(ctx, network, address)
		}
		if IsForbiddenHost(host) {
			return nil, fmt.Errorf("outbound connection to forbidden host %q blocked", host)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if IsBlockedIP(ip) {
				return nil, fmt.Errorf("outbound connection to blocked IP %s rejected", ip.String())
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
			if !ok || IsBlockedIP(addr) {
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

type allowlistRoundTripper struct {
	base               http.RoundTripper
	allowedDomains     []string
	allowInternalHosts []string
}

func (rt *allowlistRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("outbound request missing URL")
	}
	if _, err := ValidateOutboundURL(req.URL.String(), rt.allowedDomains, rt.allowInternalHosts); err != nil {
		return nil, err
	}
	return rt.base.RoundTrip(req)
}

// NewSafeHTTPClient builds a hardened http.Client with SafeDialContext SSRF defense,
// domain allowlist enforcement, TLS 1.2+ floor, and cross-allowlist 30x redirect blocking.
func NewSafeHTTPClient(allowedDomains []string, allowInternalHosts []string) *http.Client {
	domains := append([]string(nil), allowedDomains...)
	internals := append([]string(nil), allowInternalHosts...)

	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	baseTransport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           SafeDialContext(dialer, internals),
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

	return &http.Client{
		Timeout: defaultHTTPTimeout,
		Transport: &allowlistRoundTripper{
			base:               baseTransport,
			allowedDomains:     domains,
			allowInternalHosts: internals,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("stopped after %d redirects", len(via))
			}
			if req.URL == nil {
				return errors.New("refusing redirect with empty target URL")
			}
			if _, err := ValidateOutboundURL(req.URL.String(), domains, internals); err != nil {
				return fmt.Errorf("refusing redirect: %w", err)
			}
			// Strip sensitive auth headers whenever redirecting to a different host.
			if len(via) > 0 && via[0].URL != nil && !strings.EqualFold(via[0].URL.Host, req.URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("X-TC-Key")
				req.Header.Del("X-TC-Signature")
				req.Header.Del("STS-Token")
			}
			return nil
		},
	}
}

// ScrubSecrets redacts explicit secrets and common credential patterns from logs and errors.
func ScrubSecrets(input string, secrets ...string) string {
	out := input
	for _, s := range secrets {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		if esc := url.QueryEscape(trimmed); esc != trimmed && esc != "" {
			out = strings.ReplaceAll(out, esc, "[REDACTED]")
		}
	}
	out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
	out = reAuthHeader.ReplaceAllString(out, "${1}${2} [REDACTED]")
	out = reCookieHeader.ReplaceAllString(out, "${1}: [REDACTED]")
	out = reTencentHdr.ReplaceAllString(out, "${1}: [REDACTED]")
	out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	return out
}
