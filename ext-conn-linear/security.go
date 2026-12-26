package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/netsecutil"
)

const (
	defaultHTTPTimeout        = netsecutil.DefaultHTTPTimeout
	defaultWebhookMaxSkewSecs = 300
	defaultAntiLoopTTL        = 30 * time.Second
	maxAntiLoopEntries        = 8192
	defaultWritebackIdemTTL   = 10 * time.Minute
	maxWritebackIdemEntries   = 2048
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

func headerGetFold(headers map[string]string, target string) string {
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// verifyLinearHMAC256 verifies Linear's `Linear-Signature` header (hex HMAC-SHA256 of raw body)
// using constant-time hmac.Equal comparison. Fail-closed on any missing or invalid input.
func verifyLinearHMAC256(secret string, body []byte, signatureHeader string) bool {
	if strings.TrimSpace(secret) == "" {
		return false
	}
	sig := strings.TrimSpace(signatureHeader)
	if sig == "" {
		return false
	}
	gotMAC, err := hex.DecodeString(sig)
	if err != nil || len(gotMAC) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	expectedMAC := mac.Sum(nil)
	return hmac.Equal(gotMAC, expectedMAC)
}

// verifyLinearWebhookTimestamp validates Linear's webhookTimestamp (Unix ms or seconds)
// against now within +/- maxSkew to reject replayed or future-dated webhook payloads.
func verifyLinearWebhookTimestamp(webhookTimestamp int64, fallbackHeader string, now time.Time, maxSkew time.Duration) error {
	if maxSkew <= 0 {
		maxSkew = defaultWebhookMaxSkewSecs * time.Second
	}
	tsVal := webhookTimestamp
	if tsVal <= 0 && strings.TrimSpace(fallbackHeader) != "" {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(fallbackHeader), 10, 64); err == nil && parsed > 0 {
			tsVal = parsed
		}
	}
	if tsVal <= 0 {
		return errors.New("linear webhookTimestamp is missing")
	}
	var eventTime time.Time
	// Linear sends webhookTimestamp in milliseconds since Unix epoch (~1.7e12).
	if tsVal >= 1_000_000_000_000 {
		eventTime = time.UnixMilli(tsVal).UTC()
	} else {
		eventTime = time.Unix(tsVal, 0).UTC()
	}
	delta := now.UTC().Sub(eventTime)
	if delta < 0 {
		delta = -delta
	}
	if delta > maxSkew {
		return fmt.Errorf("linear webhookTimestamp outside +/-%ds replay window", int(maxSkew.Seconds()))
	}
	return nil
}

func computeRecordChecksum(data map[string]any) string {
	raw, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	return netsecutil.ReadBoundedBody(r, maxBytes)
}

func doWithRateLimitRetry(ctx context.Context, hc *http.Client, makeReq func() (*http.Request, error), secrets map[string]string) (*http.Response, error) {
	return netsecutil.DoWithRateLimitRetry(ctx, hc, makeReq, collectSecretValues(secrets)...)
}

func validateDataConnectorManifest(m *extsdk.ManifestV2, expectedCap string) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if !m.HasCapability(expectedCap) {
		return fmt.Errorf("connector manifest %q must declare %q in provides", m.Slug, expectedCap)
	}
	if len(m.Permissions.EgressDomains) == 0 {
		return fmt.Errorf("connector manifest %q must declare permissions.egressDomains allowlist", m.Slug)
	}
	for i, d := range m.Permissions.EgressDomains {
		if err := extsdk.ValidateEgressDomainPattern(d); err != nil {
			return fmt.Errorf("connector manifest %q permissions.egressDomains[%d]: %w", m.Slug, i, err)
		}
	}
	props, _ := m.ConfigSchema["properties"].(map[string]any)
	for name, rawDef := range props {
		lower := strings.ToLower(strings.TrimSpace(name))
		if strings.Contains(lower, "secret") || strings.Contains(lower, "token") || strings.Contains(lower, "api_key") || strings.Contains(lower, "password") {
			def, ok := rawDef.(map[string]any)
			if !ok {
				return fmt.Errorf("configSchema secret property %q must be an object with x-secret: true", name)
			}
			if sec, _ := def["x-secret"].(bool); !sec {
				return fmt.Errorf("configSchema secret property %q must declare x-secret: true", name)
			}
		}
	}
	return nil
}

// antiLoopGuard suppresses echoed webhooks for a bounded TTL when (entity_key, writable_fields_sha256)
// matches a recent FDBase writeback, without polluting upstream Markdown bodies.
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
