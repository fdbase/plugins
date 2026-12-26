package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/netsecutil"
)

const (
	defaultHTTPTimeout      = netsecutil.DefaultHTTPTimeout
	maxFeishuRespBytes      = 4 << 20
	webhookReplayWindow     = 300 * time.Second
	defaultAntiLoopTTL      = 30 * time.Second
	maxAntiLoopEntries      = 8192
	defaultWritebackIdemTTL = 10 * time.Minute
	maxWritebackIdemEntries = 2048
)

var rePluginTokenHeader = regexp.MustCompile(`(?i)(x-plugin-token)\s*[:=]\s*[A-Za-z0-9._~+/=-]{6,}`)

func isBlockedIP(addr netip.Addr) bool {
	return netsecutil.IsBlockedIP(addr)
}

func isForbiddenHost(host string) bool {
	return netsecutil.IsForbiddenHost(host)
}

func safeDialContext(dialer *net.Dialer, allowLoopbackForTests bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return netsecutil.SafeDialContext(dialer, allowLoopbackForTests)
}

func newHardenedTransport(allowLoopbackForTests bool) *http.Transport {
	return netsecutil.NewHardenedTransport(allowLoopbackForTests)
}

func makeCheckRedirect(allowLoopbackForTests bool, egressDomains []string) func(req *http.Request, via []*http.Request) error {
	return netsecutil.MakeCheckRedirect(allowLoopbackForTests, egressDomains)
}

func newHardenedHTTPClient(allowLoopbackForTests bool, egressDomains []string, provided *http.Client) *http.Client {
	return netsecutil.NewHardenedHTTPClient(allowLoopbackForTests, egressDomains, defaultHTTPTimeout, provided)
}

func validateBaseURL(raw string, allowLoopbackForTests bool, egressDomains []string, label string) (string, error) {
	return netsecutil.ValidateBaseURL(raw, allowLoopbackForTests, egressDomains, label)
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
	out = rePluginTokenHeader.ReplaceAllString(out, "${1}: [REDACTED]")
	return netsecutil.ScrubSecrets(out, collectSecretValues(secrets, extra...)...)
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
