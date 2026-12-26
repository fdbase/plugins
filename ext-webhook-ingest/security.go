package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/internal/netsecutil"
)

const (
	defaultReplayWindowSeconds = 300
	defaultDedupCacheSize      = 4096
	defaultDedupTTL            = 24 * time.Hour
	defaultMaxJSONBytes        = 4 << 20   // 4 MiB hard cap
	defaultMaxAudioBytes       = 256 << 20 // 256 MiB hard cap
	hardMaxJSONBytes           = 4 << 20
	hardMaxAudioBytes          = 256 << 20
	defaultOutboundTimeout     = 15 * time.Second
)

var (
	// ErrAuthFailed indicates webhook HMAC or Bearer authentication failed.
	ErrAuthFailed = errors.New("webhook authentication failed")
	// ErrReplayWindow indicates X-FDBase-Timestamp is missing, malformed, or outside the replay window.
	ErrReplayWindow = errors.New("webhook timestamp outside allowed replay window")
	// ErrSSRFBlocked indicates an outbound target or embedded URL violated SSRF policy.
	ErrSSRFBlocked = errors.New("outbound request blocked by SSRF policy")

	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	awsMetaV6       = netip.MustParseAddr("fd00:ec2::254")
	alibabaMetaV4   = netip.MustParseAddr("100.100.100.200")
	awsMetaV4       = netip.MustParseAddr("169.254.169.254")
	ecsMetaV4       = netip.MustParseAddr("169.254.170.2")

	blockedMetaHosts = map[string]bool{
		"metadata.google.internal": true,
		"metadata.goog":            true,
		"metadata":                 true,
		"instance-data":            true,
		"169.254.169.254":          true,
		"169.254.170.2":            true,
		"100.100.100.200":          true,
		"fd00:ec2::254":            true,
	}

	uriCredsRe   = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+:)([^@\s]+)(@)`)
	bearerAuthRe = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
	kvSecretRe   = regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:password|passwd|secret|token|api_key|apikey|authorization|signature))\s*[:=]\s*([^\s,;'"&]+)`)
)

// AuthConfig configures fail-closed inbound webhook authentication.
type AuthConfig struct {
	RequireAuth         bool
	HMACSecret          string
	BearerToken         string
	ReplayWindowSeconds int
}

// AuthResult describes the verified authentication method.
type AuthResult struct {
	Authenticated bool
	Method        string // "hmac_sha256" | "bearer" | "disabled"
	HeaderUsed    string
}

// ComputeWebhookHMAC computes the canonical FDBase/Omi HMAC-SHA256 signature over "<timestamp>.<body>".
func ComputeWebhookHMAC(secret, timestampHeader string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestampHeader))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyWebhookAuth enforces fail-closed constant-time HMAC-SHA256 (with ±300s replay protection)
// and optional constant-time Bearer token authentication.
func VerifyWebhookAuth(r *http.Request, body []byte, cfg AuthConfig, now time.Time) (AuthResult, error) {
	if !cfg.RequireAuth {
		return AuthResult{Authenticated: true, Method: "disabled"}, nil
	}
	hmacSecret := strings.TrimSpace(cfg.HMACSecret)
	bearerSecret := strings.TrimSpace(cfg.BearerToken)
	if hmacSecret == "" && bearerSecret == "" {
		return AuthResult{}, fmt.Errorf("%w: no webhook credentials configured", ErrAuthFailed)
	}

	windowSec := cfg.ReplayWindowSeconds
	if windowSec <= 0 {
		windowSec = defaultReplayWindowSeconds
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// 1. Check HMAC signature headers first (X-FDBase-Signature / X-Omi-Signature).
	sigHeaderName := ""
	sigHeaderVal := strings.TrimSpace(r.Header.Get("X-FDBase-Signature"))
	if sigHeaderVal != "" {
		sigHeaderName = "X-FDBase-Signature"
	} else if omiSig := strings.TrimSpace(r.Header.Get("X-Omi-Signature")); omiSig != "" {
		sigHeaderVal = omiSig
		sigHeaderName = "X-Omi-Signature"
	}

	if sigHeaderVal != "" {
		if hmacSecret == "" {
			return AuthResult{}, fmt.Errorf("%w: HMAC secret not configured", ErrAuthFailed)
		}
		tsRaw := strings.TrimSpace(r.Header.Get("X-FDBase-Timestamp"))
		if tsRaw == "" {
			tsRaw = strings.TrimSpace(r.Header.Get("X-Omi-Timestamp"))
		}
		if err := validateReplayTimestamp(tsRaw, now, int64(windowSec)); err != nil {
			return AuthResult{}, err
		}
		if err := verifyHMACHeader(hmacSecret, tsRaw, body, sigHeaderVal); err != nil {
			return AuthResult{}, err
		}
		return AuthResult{
			Authenticated: true,
			Method:        "hmac_sha256",
			HeaderUsed:    sigHeaderName,
		}, nil
	}

	// 2. Fallback to optional Bearer token when configured.
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if bearerSecret != "" && len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "Bearer ") {
		gotToken := strings.TrimSpace(authHdr[7:])
		if gotToken != "" && subtle.ConstantTimeCompare([]byte(gotToken), []byte(bearerSecret)) == 1 {
			// If caller also attached a timestamp header, enforce replay window anyway.
			if tsRaw := strings.TrimSpace(r.Header.Get("X-FDBase-Timestamp")); tsRaw != "" {
				if err := validateReplayTimestamp(tsRaw, now, int64(windowSec)); err != nil {
					return AuthResult{}, err
				}
			}
			return AuthResult{
				Authenticated: true,
				Method:        "bearer",
				HeaderUsed:    "Authorization",
			}, nil
		}
		return AuthResult{}, fmt.Errorf("%w: invalid bearer token", ErrAuthFailed)
	}

	return AuthResult{}, fmt.Errorf("%w: missing valid HMAC signature or bearer token", ErrAuthFailed)
}

func validateReplayTimestamp(tsRaw string, now time.Time, windowSec int64) error {
	trimmed := strings.TrimSpace(tsRaw)
	if trimmed == "" {
		return fmt.Errorf("%w: missing X-FDBase-Timestamp header", ErrReplayWindow)
	}
	var tsUnix int64
	if parsedInt, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		tsUnix = parsedInt
	} else if parsedTime, err := time.Parse(time.RFC3339, trimmed); err == nil {
		tsUnix = parsedTime.Unix()
	} else {
		return fmt.Errorf("%w: malformed timestamp header", ErrReplayWindow)
	}

	nowUnix := now.Unix()
	// Overflow-proof signed difference check.
	if tsUnix > nowUnix {
		if tsUnix-nowUnix > windowSec {
			return fmt.Errorf("%w: timestamp too far in the future", ErrReplayWindow)
		}
	} else {
		if nowUnix-tsUnix > windowSec {
			return fmt.Errorf("%w: timestamp expired", ErrReplayWindow)
		}
	}
	return nil
}

func verifyHMACHeader(secret, tsRaw string, body []byte, headerVal string) error {
	rawHex := strings.TrimSpace(headerVal)
	if len(rawHex) > 7 && strings.EqualFold(rawHex[:7], "sha256=") {
		rawHex = strings.TrimSpace(rawHex[7:])
	}
	gotSig, err := hex.DecodeString(rawHex)
	if err != nil || len(gotSig) != sha256.Size {
		return fmt.Errorf("%w: malformed HMAC-SHA256 signature", ErrAuthFailed)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(tsRaw))
	mac.Write([]byte("."))
	mac.Write(body)
	expected := mac.Sum(nil)

	if !hmac.Equal(gotSig, expected) {
		return fmt.Errorf("%w: HMAC-SHA256 signature mismatch", ErrAuthFailed)
	}
	return nil
}

// DedupEntry holds a cached idempotent webhook response.
type DedupEntry struct {
	Payload   []byte
	CreatedAt time.Time
}

// DedupCache is a thread-safe bounded FIFO + TTL idempotency cache for delivery_id and SHA-256 keys.
type DedupCache struct {
	mu       sync.Mutex
	capacity int
	ttl      time.Duration
	entries  map[string]DedupEntry
	order    []string
	now      func() time.Time
}

// NewDedupCache creates a bounded FIFO deduplication cache.
func NewDedupCache(capacity int, ttl time.Duration, now func() time.Time) *DedupCache {
	if capacity <= 0 {
		capacity = defaultDedupCacheSize
	}
	if ttl <= 0 {
		ttl = defaultDedupTTL
	}
	if now == nil {
		now = time.Now
	}
	return &DedupCache{
		capacity: capacity,
		ttl:      ttl,
		entries:  make(map[string]DedupEntry, min(capacity, 256)),
		order:    make([]string, 0, min(capacity, 256)),
		now:      now,
	}
}

// Get looks up any of the provided keys, returning the cached response payload if present and fresh.
func (c *DedupCache) Get(keys ...string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for _, k := range keys {
		if k == "" {
			continue
		}
		ent, ok := c.entries[k]
		if !ok {
			continue
		}
		if now.Sub(ent.CreatedAt) > c.ttl {
			delete(c.entries, k)
			continue
		}
		out := make([]byte, len(ent.Payload))
		copy(out, ent.Payload)
		return out, true
	}
	return nil, false
}

// Put stores payload under all non-empty keys with FIFO eviction when capacity is exceeded.
func (c *DedupCache) Put(payload []byte, keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	copied := make([]byte, len(payload))
	copy(copied, payload)
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, exists := c.entries[k]; !exists {
			for len(c.entries) >= c.capacity && len(c.order) > 0 {
				oldest := c.order[0]
				c.order = c.order[1:]
				delete(c.entries, oldest)
			}
			c.order = append(c.order, k)
		}
		c.entries[k] = DedupEntry{
			Payload:   copied,
			CreatedAt: now,
		}
	}
}

// Len returns the current number of cached keys.
func (c *DedupCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// SSRFPolicy governs all outbound HTTP requests and untrusted URL checks.
type SSRFPolicy struct {
	AllowedDomains        []string
	TrustedControlPlane   string // Exact configured FDBase control plane base URL origin (scheme + host + port)
	AllowTestLoopback     bool   // Unit tests only; MUST remain false in production.
}

func normalizeOrigin(rawURL string) (scheme, hostPort, hostname string, err error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", "", "", err
	}
	scheme = strings.ToLower(strings.TrimSpace(u.Scheme))
	hostname = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else if scheme == "http" {
			port = "80"
		}
	}
	return scheme, net.JoinHostPort(hostname, port), hostname, nil
}

func isMetadataOrLinkLocal(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	return addr == awsMetaV4 || addr == ecsMetaV4 || addr == alibabaMetaV4 || addr == awsMetaV6
}

func isPrivateOrNonPublic(addr netip.Addr) bool {
	if isMetadataOrLinkLocal(addr) {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || !addr.IsGlobalUnicast() {
		return true
	}
	return cgnatPrefix.Contains(addr) || benchmarkPrefix.Contains(addr)
}

func matchesAllowedDomain(host string, patterns []string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	// Never match raw IP literals against domain allowlist.
	if _, err := netip.ParseAddr(h); err == nil {
		return false
	}
	for _, pat := range patterns {
		p := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(pat), "."))
		if p == "" || p == "*" || p == "*.*" {
			continue
		}
		if strings.HasPrefix(p, "*.") {
			suffix := p[1:] // ".example.com"
			if len(suffix) > 1 && strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				return true
			}
		} else if h == p {
			return true
		}
	}
	return false
}

// ValidateOutboundURL enforces strict SSRF, scheme, metadata, private IP, and domain allowlist rules.
func (p SSRFPolicy) ValidateOutboundURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%w: empty URL", ErrSSRFBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: malformed URL", ErrSSRFBlocked)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("%w: forbidden URL scheme %q", ErrSSRFBlocked, scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: URL userinfo credentials are not permitted", ErrSSRFBlocked)
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return fmt.Errorf("%w: missing hostname", ErrSSRFBlocked)
	}
	if blockedMetaHosts[host] || (strings.HasSuffix(host, ".internal") && strings.Contains(host, "metadata")) {
		return fmt.Errorf("%w: cloud metadata host %q is blocked", ErrSSRFBlocked, host)
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if isMetadataOrLinkLocal(addr) {
			return fmt.Errorf("%w: metadata/link-local IP %s is blocked", ErrSSRFBlocked, addr.String())
		}
	}

	// Check if target exactly matches the administrator-configured trusted FDBase control plane origin.
	if strings.TrimSpace(p.TrustedControlPlane) != "" {
		tScheme, tOrigin, _, tErr := normalizeOrigin(p.TrustedControlPlane)
		reqScheme, reqOrigin, _, rErr := normalizeOrigin(trimmed)
		if tErr == nil && rErr == nil && tScheme == reqScheme && tOrigin == reqOrigin {
			// Even for the configured control plane, metadata / unspecified IPs are already rejected above.
			return nil
		}
	}

	// Any non-control-plane outbound request must be HTTPS (unless test loopback), public IP, and explicitly allowlisted.
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if p.AllowTestLoopback && addr.IsLoopback() {
			return nil
		}
		if isPrivateOrNonPublic(addr) {
			return fmt.Errorf("%w: private/loopback/non-public IP %s is blocked", ErrSSRFBlocked, addr.String())
		}
		return fmt.Errorf("%w: raw IP literal %s is not permitted", ErrSSRFBlocked, addr.String())
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if !p.AllowTestLoopback {
			return fmt.Errorf("%w: localhost target is blocked", ErrSSRFBlocked)
		}
		return nil
	}
	if scheme != "https" && !p.AllowTestLoopback {
		return fmt.Errorf("%w: non-HTTPS outbound target %q is blocked", ErrSSRFBlocked, host)
	}
	if !matchesAllowedDomain(host, p.AllowedDomains) {
		return fmt.Errorf("%w: host %q is not in allowed_egress_domains", ErrSSRFBlocked, host)
	}
	return nil
}

// ValidateUntrustedPayloadURL strictly rejects any non-allowlisted, private, loopback, or metadata URL
// supplied inside an untrusted inbound webhook payload (never inherits TrustedControlPlane).
func ValidateUntrustedPayloadURL(rawURL string, allowedDomains []string) error {
	strict := SSRFPolicy{
		AllowedDomains: allowedDomains,
	}
	return strict.ValidateOutboundURL(rawURL)
}

// NewSSRFSafeHTTPClient creates an HTTP client that blocks DNS-rebinding SSRF, cloud metadata IPs,
// unauthorized private networks, and unsafe redirects.
func NewSSRFSafeHTTPClient(policy SSRFPolicy, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultOutboundTimeout
	}
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	trustedScheme, trustedOrigin, trustedHost, trustedErr := normalizeOrigin(policy.TrustedControlPlane)
	baseProxy := netsecutil.ProxyFunc(policy.AllowTestLoopback)

	transport := &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if req != nil && req.URL != nil && trustedErr == nil && trustedOrigin != "" {
				if rScheme, rOrigin, _, err := normalizeOrigin(req.URL.String()); err == nil && rScheme == trustedScheme && rOrigin == trustedOrigin {
					// Never route TrustedControlPlane calls (which carry X-FDBase-Plugin-Token) through ambient proxies.
					return nil, nil
				}
			}
			return baseProxy(req)
		},
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if netsecutil.IsConfiguredProxyAddress(address) {
				return dialer.DialContext(ctx, network, address)
			}
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid dial address", ErrSSRFBlocked)
			}
			cleanHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			if blockedMetaHosts[cleanHost] || (strings.HasSuffix(cleanHost, ".internal") && strings.Contains(cleanHost, "metadata")) {
				return nil, fmt.Errorf("%w: blocked metadata host %q", ErrSSRFBlocked, cleanHost)
			}

			isTrustedCP := trustedErr == nil && trustedOrigin != "" &&
				net.JoinHostPort(cleanHost, port) == trustedOrigin && cleanHost == trustedHost

			// Resolve host via DNS (or parse IP literal) and validate every resolved address before dialing.
			var ips []netip.Addr
			if addr, parseErr := netip.ParseAddr(cleanHost); parseErr == nil {
				ips = []netip.Addr{addr.Unmap()}
			} else {
				resolved, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", cleanHost)
				if lookupErr != nil {
					return nil, fmt.Errorf("dns lookup failed for %q: %w", cleanHost, lookupErr)
				}
				if len(resolved) == 0 {
					return nil, fmt.Errorf("%w: no IP addresses resolved for %q", ErrSSRFBlocked, cleanHost)
				}
				for _, ip := range resolved {
					ips = append(ips, ip.Unmap())
				}
			}

			var safeIP netip.Addr
			for _, ip := range ips {
				if isMetadataOrLinkLocal(ip) {
					return nil, fmt.Errorf("%w: resolved IP %s is a blocked metadata/link-local address", ErrSSRFBlocked, ip.String())
				}
				if !isTrustedCP && !(policy.AllowTestLoopback && ip.IsLoopback()) && isPrivateOrNonPublic(ip) {
					return nil, fmt.Errorf("%w: resolved IP %s is a blocked private/loopback address", ErrSSRFBlocked, ip.String())
				}
				if !safeIP.IsValid() {
					safeIP = ip
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Refuse cross-origin or multi-hop redirects to prevent SSRF bypasses.
			if len(via) >= 2 {
				return fmt.Errorf("%w: too many redirects", ErrSSRFBlocked)
			}
			if err := policy.ValidateOutboundURL(req.URL.String()); err != nil {
				return err
			}
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return fmt.Errorf("%w: cross-host redirect to %q blocked", ErrSSRFBlocked, req.URL.Host)
			}
			return nil
		},
	}
}

// ScrubSecrets removes explicit secrets, Bearer tokens, URI passwords, and key=value secrets
// from any log message or error string.
func ScrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		}
	}
	out = uriCredsRe.ReplaceAllString(out, "${1}[REDACTED]${3}")
	out = bearerAuthRe.ReplaceAllString(out, "Bearer [REDACTED]")
	out = kvSecretRe.ReplaceAllString(out, "${1}=[REDACTED]")
	return out
}
