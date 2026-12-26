package channelkit

import (
	"bytes"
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
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/plugins/internal/netsecutil"
)

const (
	DefaultOutboundHTTPTimeout = 10 * time.Second
	MaxUpstreamRespBytes       = 1 << 20 // 1 MiB bounded upstream response read
	MaxErrorBodySnippetBytes   = 512     // Bounded upstream error snippet in RPC/log messages
	DefaultReadLimitBytes      = 16 << 20
	DefaultWriteTimeout        = 5 * time.Second
)

// ErrOutboundRedirectBlocked is returned when an upstream IM API/webhook attempts an HTTP redirect.
var ErrOutboundRedirectBlocked = errors.New("outbound HTTP redirects are disabled")

// defaultSafeHTTPClient is a process-wide pooled HTTP client with strict timeouts,
// TLS >= 1.2, and redirect blocking so callers passing nil never leak per-call transports.
var defaultSafeHTTPClient = NewDefaultHTTPClient()

// RejectOutboundRedirect blocks all outbound HTTP redirects.
func RejectOutboundRedirect(_ *http.Request, _ []*http.Request) error {
	return ErrOutboundRedirectBlocked
}

// NewDefaultHTTPClient builds a hardened HTTP client for outbound IM API calls
// with CONNECT-proxy-aware SSRF/private-IP/IMDS/DNS-rebinding protection.
func NewDefaultHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Client{
		Timeout:       DefaultOutboundHTTPTimeout,
		CheckRedirect: RejectOutboundRedirect,
		Transport: &http.Transport{
			Proxy:                 netsecutil.ProxyFunc(false),
			DialContext:           netsecutil.SafeDialContext(dialer, false),
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: DefaultOutboundHTTPTimeout,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		},
	}
}

// EnsureSafeHTTPClient wraps client (or returns the shared safe default) with strict timeouts and redirect blocking.
func EnsureSafeHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return defaultSafeHTTPClient
	}
	if client.CheckRedirect != nil && client.Timeout > 0 {
		return client
	}
	cp := *client
	if cp.Timeout <= 0 {
		cp.Timeout = DefaultOutboundHTTPTimeout
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = RejectOutboundRedirect
	}
	return &cp
}

type sanitizedError struct {
	msg string
	err error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.err }

// SanitizeURLForError strips userinfo, query parameters, fragments, and known
// secret-bearing path segments (Telegram /bot<token>/, Slack /services/...,
// Discord /webhooks/..., Teams /triggers/...) before surfacing URLs in errors or logs.
func SanitizeURLForError(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" {
		return "<redacted-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""

	segs := strings.Split(u.Path, "/")
	for i := 0; i < len(segs); i++ {
		seg := segs[i]
		lower := strings.ToLower(seg)
		if strings.HasPrefix(lower, "bot") && len(seg) > 3 && strings.Contains(seg, ":") {
			segs[i] = "botREDACTED"
			continue
		}
		if (lower == "services" || lower == "webhooks" || lower == "triggers" || lower == "webhookb2" || lower == "incomingwebhook") && i+1 < len(segs) {
			segs = append(segs[:i+1], "REDACTED")
			break
		}
	}
	u.Path = strings.Join(segs, "/")
	u.RawPath = ""
	return u.String()
}

// ScrubSecrets replaces any configured secret substrings (raw and query-escaped) with [REDACTED].
func ScrubSecrets(text string, secrets ...string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	out := text
	hasEscaped := strings.ContainsAny(out, "%+")
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) < 4 {
			continue
		}
		if strings.Contains(out, s) {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
		if hasEscaped {
			if esc := url.QueryEscape(s); esc != s && strings.Contains(out, esc) {
				out = strings.ReplaceAll(out, esc, "[REDACTED]")
			}
		}
	}
	return out
}

// SanitizeHTTPError scrubs URLs and secret strings from an HTTP error while preserving errors.Unwrap.
func SanitizeHTTPError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		safeURL := ScrubSecrets(SanitizeURLForError(urlErr.URL), secrets...)
		inner := ""
		if urlErr.Err != nil {
			inner = ScrubSecrets(urlErr.Err.Error(), secrets...)
		}
		return &sanitizedError{
			msg: fmt.Sprintf("%s %q: %s", urlErr.Op, safeURL, inner),
			err: urlErr.Err,
		}
	}
	cleaned := ScrubSecrets(err.Error(), secrets...)
	if cleaned != err.Error() {
		return &sanitizedError{msg: cleaned, err: err}
	}
	return err
}

// TruncateErrorSnippet scrubs secrets and truncates an upstream response snippet.
func TruncateErrorSnippet(body []byte, maxBytes int, secrets ...string) string {
	s := strings.TrimSpace(string(body))
	s = ScrubSecrets(s, secrets...)
	if maxBytes > 0 && len(s) > maxBytes {
		s = strings.TrimSpace(s[:maxBytes]) + "...[truncated]"
	}
	return s
}

// BearerTokenToHeader formats a bearer token into an Authorization header value.
func BearerTokenToHeader(bearerToken string) string {
	if strings.TrimSpace(bearerToken) != "" {
		return "Bearer " + strings.TrimSpace(bearerToken)
	}
	return ""
}

// PostJSON sends a JSON POST with optional Bearer token and secret scrubbing.
func PostJSON(ctx context.Context, client *http.Client, endpoint string, bearerToken string, payload []byte) (int, []byte, error) {
	return PostJSONSecure(ctx, client, endpoint, BearerTokenToHeader(bearerToken), payload, bearerToken)
}

// PostJSONWithAuth sends a JSON POST with a raw Authorization header.
func PostJSONWithAuth(ctx context.Context, client *http.Client, endpoint string, authHeader string, payload []byte) (int, []byte, error) {
	return PostJSONSecure(ctx, client, endpoint, authHeader, payload)
}

// PostJSONSecure sends a JSON POST with Authorization header and explicit extra secrets to scrub.
func PostJSONSecure(ctx context.Context, client *http.Client, endpoint string, authHeader string, payload []byte, secrets ...string) (int, []byte, error) {
	return DoJSONSecure(ctx, client, http.MethodPost, endpoint, authHeader, nil, payload, secrets...)
}

// DoJSONSecure sends a hardened JSON HTTP request with redirect blocking, bounded reads, and secret scrubbing.
func DoJSONSecure(ctx context.Context, client *http.Client, method, endpoint, authHeader string, extraHeaders map[string]string, payload []byte, secrets ...string) (int, []byte, error) {
	safeClient := EnsureSafeHTTPClient(client)
	allSecrets := make([]string, 0, len(secrets)+2)
	allSecrets = append(allSecrets, secrets...)
	if ah := strings.TrimSpace(authHeader); ah != "" {
		allSecrets = append(allSecrets, ah)
		if parts := strings.SplitN(ah, " ", 2); len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
			allSecrets = append(allSecrets, strings.TrimSpace(parts[1]))
		}
	}

	var bodyReader io.Reader
	if len(payload) > 0 {
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, nil, SanitizeHTTPError(err, allSecrets...)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if strings.TrimSpace(authHeader) != "" {
		req.Header.Set("Authorization", strings.TrimSpace(authHeader))
	}
	for k, v := range extraHeaders {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := safeClient.Do(req)
	if err != nil {
		return 0, nil, SanitizeHTTPError(err, allSecrets...)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, MaxUpstreamRespBytes))
	if err != nil {
		return resp.StatusCode, nil, SanitizeHTTPError(err, allSecrets...)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, respBody, fmt.Errorf("upstream returned HTTP %d: %s", resp.StatusCode, TruncateErrorSnippet(respBody, MaxErrorBodySnippetBytes, allSecrets...))
	}
	return resp.StatusCode, respBody, nil
}

// SignPWALink appends an HMAC-SHA256 signature and expiration timestamp to an unsigned
// mobile PWA approval URL, matching FDBase control-plane imcard.SignPWALink byte-for-byte.
func SignPWALink(secret, rawURL, id string, now time.Time, ttl time.Duration) string {
	rawURL = strings.TrimSpace(rawURL)
	secret = strings.TrimSpace(secret)
	if rawURL == "" || secret == "" {
		return rawURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := parsed.Query()
	if strings.TrimSpace(q.Get("sig")) != "" {
		return rawURL
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	exp := strconv.FormatInt(now.UTC().Add(ttl).Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("fdbase:pwa-approval:v1:"))
	mac.Write([]byte(id))
	mac.Write([]byte(":"))
	mac.Write([]byte(exp))
	sig := hex.EncodeToString(mac.Sum(nil)[:16])

	if id != "" {
		q.Set("aid", id)
	}
	q.Set("exp", exp)
	q.Set("sig", sig)
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

// AppendWebhookMessagePath appends /messages/<msgID> to a webhook URL preserving query params.
func AppendWebhookMessagePath(webhookURL, msgID string) string {
	u, err := url.Parse(strings.TrimSpace(webhookURL))
	if err != nil {
		return strings.TrimRight(webhookURL, "/") + "/messages/" + url.PathEscape(msgID)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/messages/" + url.PathEscape(msgID)
	u.RawPath = ""
	return u.String()
}
