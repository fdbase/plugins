package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/netsecutil"
)

const (
	envAllowPrivateHosts = "FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS"

	defaultHTTPTimeout      = netsecutil.DefaultHTTPTimeout
	maxJiraRespBytes        = 4 << 20
	defaultAntiLoopTTL      = 30 * time.Second
	maxAntiLoopEntries      = 8192
	defaultWritebackIdemTTL = 10 * time.Minute
	maxWritebackIdemEntries = 2048
)

// isMetadataOrLoopbackIP returns true for IPs that must NEVER be dialed even when a private
// Jira Data Center hostname is explicitly allowlisted via FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS.
func isMetadataOrLoopbackIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	return addr.Unmap().IsLoopback() || netsecutil.IsMetadataIP(addr)
}

func isBlockedIP(addr netip.Addr) bool {
	return netsecutil.IsBlockedIP(addr)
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
	return netsecutil.IsForbiddenHost(host)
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

// safeDialContext delegates to netsecutil.SafeDialContext (CONNECT-proxy-aware SSRF defense),
// while honoring exact-match private Jira Data Center hosts when privateAllowlist is non-empty
// (still unconditionally blocking loopback and cloud metadata IPs).
func safeDialContext(
	dialer *net.Dialer,
	allowLoopbackForTests bool,
	privateAllowlist map[string]struct{},
) func(ctx context.Context, network, address string) (net.Conn, error) {
	baseDial := netsecutil.SafeDialContext(dialer, allowLoopbackForTests)
	if allowLoopbackForTests || len(privateAllowlist) == 0 {
		return baseDial
	}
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
		normHost := normalizeHost(host)
		if !isAllowlistedPrivateHost(normHost, privateAllowlist) {
			return baseDial(ctx, network, address)
		}
		if ip, err := netip.ParseAddr(normHost); err == nil {
			if isMetadataOrLoopbackIP(ip) {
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
			if !ok || isMetadataOrLoopbackIP(addr) {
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
	tr := netsecutil.NewHardenedTransport(allowLoopbackForTests)
	if allowLoopbackForTests || len(privateAllowlist) == 0 {
		return tr
	}
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	strictProxy := netsecutil.ProxyFunc(false)
	allowPrivateProxy := netsecutil.ProxyFunc(true)
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		if req != nil && req.URL != nil && isAllowlistedPrivateHost(req.URL.Hostname(), privateAllowlist) {
			return allowPrivateProxy(req)
		}
		return strictProxy(req)
	}
	tr.DialContext = safeDialContext(dialer, false, privateAllowlist)
	return tr
}

func makeCheckRedirect(allowLoopbackForTests bool, egressDomains []string, privateAllowlist map[string]struct{}) func(req *http.Request, via []*http.Request) error {
	if allowLoopbackForTests || len(privateAllowlist) == 0 {
		return netsecutil.MakeCheckRedirect(allowLoopbackForTests, egressDomains)
	}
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
		if !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("refusing non-https redirect scheme %q", req.URL.Scheme)
		}
		host := req.URL.Hostname()
		if !isAllowedJiraHost(host, egressDomains, privateAllowlist) {
			return fmt.Errorf("refusing redirect to host %q outside egressDomains and private allowlist", host)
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
	if allowLoopbackForTests || len(privateAllowlist) == 0 {
		return netsecutil.NewHardenedHTTPClient(allowLoopbackForTests, egressDomains, defaultHTTPTimeout, provided)
	}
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
	if allowLoopbackForTests || len(privateAllowlist) == 0 {
		return netsecutil.ValidateBaseURL(raw, allowLoopbackForTests, egressDomains, label)
	}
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
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%s must use https scheme (TLS required)", label)
	}
	host := u.Hostname()
	if !isAllowedJiraHost(host, egressDomains, privateAllowlist) {
		return "", fmt.Errorf("%s host %q violates egressDomains (for private Jira Data Center, register exact host in %s with HTTPS)", label, host, envAllowPrivateHosts)
	}
	return base, nil
}

func collectSecretValues(secrets map[string]string, extra ...string) []string {
	vals := make([]string, 0, len(secrets)+len(extra))
	for _, v := range secrets {
		if t := strings.TrimSpace(v); t != "" {
			vals = append(vals, t)
			if esc := url.QueryEscape(t); esc != "" && esc != t {
				vals = append(vals, esc)
			}
		}
	}
	for _, v := range extra {
		if t := strings.TrimSpace(v); t != "" {
			vals = append(vals, t)
			if esc := url.QueryEscape(t); esc != "" && esc != t {
				vals = append(vals, esc)
			}
		}
	}
	return vals
}

func scrubSecrets(msg string, secrets map[string]string, extra ...string) string {
	if msg == "" {
		return ""
	}
	out := extsdk.ScrubSecrets(msg, secrets)
	return netsecutil.ScrubSecrets(out, collectSecretValues(secrets, extra...)...)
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

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	return netsecutil.ReadBoundedBody(r, maxBytes)
}

func doWithRateLimitRetry(ctx context.Context, hc *http.Client, makeReq func() (*http.Request, error), secrets map[string]string, extra ...string) (*http.Response, error) {
	return netsecutil.DoWithRateLimitRetry(ctx, hc, makeReq, collectSecretValues(secrets, extra...)...)
}

// antiLoopGuard suppresses echoed webhooks for a bounded TTL when (entity_key, writable_fields_sha256)
// matches a recent FDBase writeback, without polluting upstream descriptions or comments.
type antiLoopGuard struct {
	mu      sync.Mutex
	ttl     time.Duration
	nowFn   func() time.Time
	entries map[string]time.Time
}

func newAntiLoopGuard(ttl time.Duration, nowFn func() time.Time) *antiLoopGuard {
	if ttl <= 0 {
		ttl = defaultAntiLoopTTL
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &antiLoopGuard{
		ttl:     ttl,
		nowFn:   nowFn,
		entries: make(map[string]time.Time),
	}
}

func antiLoopEntryKey(entityKey, fieldsHash string) string {
	return strings.TrimSpace(entityKey) + "\x00" + strings.TrimSpace(fieldsHash)
}

func (g *antiLoopGuard) Record(entityKey, fieldsHash string) {
	if strings.TrimSpace(entityKey) == "" || strings.TrimSpace(fieldsHash) == "" {
		return
	}
	now := g.nowFn().UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.entries) >= maxAntiLoopEntries {
		for k, exp := range g.entries {
			if !now.Before(exp) {
				delete(g.entries, k)
			}
		}
		if len(g.entries) >= maxAntiLoopEntries {
			clear(g.entries)
		}
	}
	g.entries[antiLoopEntryKey(entityKey, fieldsHash)] = now.Add(g.ttl)
}

func (g *antiLoopGuard) IsSuppressed(entityKey, fieldsHash string) bool {
	if strings.TrimSpace(entityKey) == "" || strings.TrimSpace(fieldsHash) == "" {
		return false
	}
	now := g.nowFn().UTC()
	key := antiLoopEntryKey(entityKey, fieldsHash)
	g.mu.Lock()
	defer g.mu.Unlock()
	exp, ok := g.entries[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(g.entries, key)
		return false
	}
	return true
}

// writebackIdemCache caches succeeded WritebackResponses by idempotency key with bounded TTL.
type writebackIdemEntry struct {
	resp      extsdk.WritebackResponse
	expiresAt time.Time
}

type writebackIdemCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	nowFn   func() time.Time
	entries map[string]writebackIdemEntry
}

func newWritebackIdemCache(ttl time.Duration, nowFn func() time.Time) *writebackIdemCache {
	if ttl <= 0 {
		ttl = defaultWritebackIdemTTL
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &writebackIdemCache{
		ttl:     ttl,
		nowFn:   nowFn,
		entries: make(map[string]writebackIdemEntry),
	}
}

func (c *writebackIdemCache) Get(key string) (extsdk.WritebackResponse, bool) {
	k := strings.TrimSpace(key)
	if k == "" {
		return extsdk.WritebackResponse{}, false
	}
	now := c.nowFn().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[k]
	if !ok {
		return extsdk.WritebackResponse{}, false
	}
	if !now.Before(ent.expiresAt) {
		delete(c.entries, k)
		return extsdk.WritebackResponse{}, false
	}
	return ent.resp, true
}

func (c *writebackIdemCache) Put(key string, resp extsdk.WritebackResponse) {
	k := strings.TrimSpace(key)
	if k == "" {
		return
	}
	now := c.nowFn().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= maxWritebackIdemEntries {
		for ek, ent := range c.entries {
			if !now.Before(ent.expiresAt) {
				delete(c.entries, ek)
			}
		}
		if len(c.entries) >= maxWritebackIdemEntries {
			clear(c.entries)
		}
	}
	c.entries[k] = writebackIdemEntry{
		resp:      resp,
		expiresAt: now.Add(c.ttl),
	}
}
