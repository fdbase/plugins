package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// errUnauthorizedWebhook indicates a failed provider-native webhook signature verification.
var errUnauthorizedWebhook = errors.New("unauthorized provider webhook signature")

// webhookChallengeError signals a verified provider handshake response (e.g. Slack url_verification, Discord PING)
// that handleWebhookHTTP should answer directly without forwarding as channel.inbound.
type webhookChallengeError struct {
	StatusCode  int
	ContentType string
	Body        []byte
}

func (e *webhookChallengeError) Error() string {
	return "provider webhook verification challenge"
}

// WebhookChallengeHandler is optionally implemented by adapters that support HTTP GET webhook verification
// handshakes (e.g. Meta WhatsApp Cloud hub.verify_token).
type WebhookChallengeHandler interface {
	VerifyChallenge(r *http.Request) (status int, contentType string, body []byte, handled bool)
}

// BatchWebhookParser is optionally implemented by adapters whose webhook payloads can carry multiple
// inbound messages in a single delivery (e.g. Meta WhatsApp Cloud entry/changes/messages batches).
type BatchWebhookParser interface {
	ParseWebhookBatch(headers map[string]string, body []byte) ([]InboundParams, error)
}

// internalModeBVerifiedKey is an internal-only map key (containing a NUL byte, impossible in
// HTTP headers) set exclusively by handleWebhookHTTP AFTER Mode B HMAC verification succeeds.
const internalModeBVerifiedKey = "\x00fdbase-mode-b-verified"

func headerCI(headers map[string]string, name string) string {
	if len(headers) == 0 {
		return ""
	}
	if v, ok := headers[name]; ok {
		return strings.TrimSpace(v)
	}
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func shouldVerifyProviderSig(headers map[string]string, secret string, nativeHeaders ...string) bool {
	if strings.TrimSpace(secret) == "" {
		return false
	}
	for _, h := range nativeHeaders {
		if headerCI(headers, h) != "" {
			return true
		}
	}
	// Only skip provider-native verification when handleWebhookHTTP cryptographically
	// verified Mode B HMAC and explicitly stamped the unspoofable internal marker.
	if headers != nil && headers[internalModeBVerifiedKey] == "1" {
		return false
	}
	return true
}

// allAdapterKeys lists all 7 official IM channel adapters in canonical CLI order.
var allAdapterKeys = []string{
	"dingtalk",
	"discord",
	"slack",
	"teams",
	"telegram",
	"wechat-clawbot",
	"whatsapp-cloud",
}

// ProviderAdapter implements outbound delivery, card rendering, and inbound webhook normalization
// for one official IM platform over Reverse WebSocket JSON-RPC 2.0.
type ProviderAdapter interface {
	AdapterKey() string
	Slug() string
	Driver() string
	Capabilities() []string
	Init(cfg map[string]any) error
	HasWebhookSecret() bool
	RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error)
	Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error)
	ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error)
}

func normalizeAdapterKey(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "channel-")
	switch s {
	case "dingtalk":
		return "dingtalk"
	case "discord":
		return "discord"
	case "slack":
		return "slack"
	case "teams", "ms_teams", "ms-teams", "msteams":
		return "teams"
	case "telegram":
		return "telegram"
	case "wechat-clawbot", "wechat_clawbot":
		return "wechat-clawbot"
	case "whatsapp-cloud", "whatsapp_cloud":
		return "whatsapp-cloud"
	case "all":
		return "all"
	default:
		return s
	}
}

func newProviderAdapter(name string) (ProviderAdapter, error) {
	switch normalizeAdapterKey(name) {
	case "dingtalk":
		return &dingtalkAdapter{}, nil
	case "discord":
		return &discordAdapter{apiBaseURL: "https://discord.com/api/v10"}, nil
	case "slack":
		return &slackAdapter{apiBaseURL: "https://slack.com"}, nil
	case "teams":
		return &teamsAdapter{serviceURL: "https://smba.trafficmanager.net/teams"}, nil
	case "telegram":
		return &telegramAdapter{apiBaseURL: "https://api.telegram.org", parseMode: "Markdown"}, nil
	case "wechat-clawbot":
		return &wechatClawBotAdapter{pwaBaseURL: "https://fdbase.local"}, nil
	case "whatsapp-cloud":
		return &whatsappCloudAdapter{apiBaseURL: "https://graph.facebook.com/v21.0"}, nil
	default:
		return nil, fmt.Errorf("unsupported adapter %q (supported: %s, all)", name, strings.Join(allAdapterKeys, ", "))
	}
}

func effectiveDryRun(paramDryRun *bool, cfgDryRun bool) bool {
	if paramDryRun != nil {
		return *paramDryRun
	}
	return cfgDryRun
}

const (
	defaultOutboundHTTPTimeout = 10 * time.Second
	maxUpstreamRespBytes       = 1 << 20 // 1 MiB bounded upstream response read
	maxErrorBodySnippetBytes   = 512     // Bounded upstream error snippet in RPC/log messages
)

// errOutboundRedirectBlocked is returned when an upstream IM API/webhook attempts an HTTP redirect.
var errOutboundRedirectBlocked = errors.New("outbound HTTP redirects are disabled")

// defaultSafeHTTPClient is a process-wide pooled HTTP client with strict timeouts,
// TLS >= 1.2, and redirect blocking so callers passing nil never leak per-call transports.
var defaultSafeHTTPClient = newDefaultHTTPClient()

func rejectOutboundRedirect(_ *http.Request, _ []*http.Request) error {
	return errOutboundRedirectBlocked
}

func newDefaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       defaultOutboundHTTPTimeout,
		CheckRedirect: rejectOutboundRedirect,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: defaultOutboundHTTPTimeout,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		},
	}
}

func ensureSafeHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return defaultSafeHTTPClient
	}
	if client.CheckRedirect != nil && client.Timeout > 0 {
		return client
	}
	cp := *client
	if cp.Timeout <= 0 {
		cp.Timeout = defaultOutboundHTTPTimeout
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = rejectOutboundRedirect
	}
	return &cp
}

type sanitizedError struct {
	msg string
	err error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.err }

// sanitizeURLForError strips userinfo, query parameters, fragments, and known
// secret-bearing path segments (Telegram /bot<token>/, Slack /services/...,
// Discord /webhooks/..., Teams /triggers/...) before surfacing URLs in errors or logs.
func sanitizeURLForError(rawURL string) string {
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

func scrubSecrets(text string, secrets ...string) string {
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

func sanitizeHTTPError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		safeURL := scrubSecrets(sanitizeURLForError(urlErr.URL), secrets...)
		inner := ""
		if urlErr.Err != nil {
			inner = scrubSecrets(urlErr.Err.Error(), secrets...)
		}
		return &sanitizedError{
			msg: fmt.Sprintf("%s %q: %s", urlErr.Op, safeURL, inner),
			err: urlErr.Err,
		}
	}
	cleaned := scrubSecrets(err.Error(), secrets...)
	if cleaned != err.Error() {
		return &sanitizedError{msg: cleaned, err: err}
	}
	return err
}

func truncateErrorSnippet(body []byte, maxBytes int, secrets ...string) string {
	s := strings.TrimSpace(string(body))
	s = scrubSecrets(s, secrets...)
	if maxBytes > 0 && len(s) > maxBytes {
		s = strings.TrimSpace(s[:maxBytes]) + "...[truncated]"
	}
	return s
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, bearerToken string, payload []byte) (int, []byte, error) {
	return postJSONSecure(ctx, client, endpoint, bearerTokenToHeader(bearerToken), payload, bearerToken)
}

func bearerTokenToHeader(bearerToken string) string {
	if strings.TrimSpace(bearerToken) != "" {
		return "Bearer " + strings.TrimSpace(bearerToken)
	}
	return ""
}

func postJSONWithAuth(ctx context.Context, client *http.Client, endpoint string, authHeader string, payload []byte) (int, []byte, error) {
	return postJSONSecure(ctx, client, endpoint, authHeader, payload)
}

func postJSONSecure(ctx context.Context, client *http.Client, endpoint string, authHeader string, payload []byte, secrets ...string) (int, []byte, error) {
	return doJSONSecure(ctx, client, http.MethodPost, endpoint, authHeader, nil, payload, secrets...)
}

func doJSONSecure(ctx context.Context, client *http.Client, method, endpoint, authHeader string, extraHeaders map[string]string, payload []byte, secrets ...string) (int, []byte, error) {
	safeClient := ensureSafeHTTPClient(client)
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
		return 0, nil, sanitizeHTTPError(err, allSecrets...)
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
		return 0, nil, sanitizeHTTPError(err, allSecrets...)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamRespBytes))
	if err != nil {
		return resp.StatusCode, nil, sanitizeHTTPError(err, allSecrets...)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, respBody, fmt.Errorf("upstream returned HTTP %d: %s", resp.StatusCode, truncateErrorSnippet(respBody, maxErrorBodySnippetBytes, allSecrets...))
	}
	return resp.StatusCode, respBody, nil
}

// signPWALink appends an HMAC-SHA256 signature and expiration timestamp to an unsigned
// mobile PWA approval URL, matching FDBase control-plane imcard.SignPWALink byte-for-byte.
func signPWALink(secret, rawURL, id string, now time.Time, ttl time.Duration) string {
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

func appendWebhookMessagePath(webhookURL, msgID string) string {
	u, err := url.Parse(strings.TrimSpace(webhookURL))
	if err != nil {
		return strings.TrimRight(webhookURL, "/") + "/messages/" + url.PathEscape(msgID)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/messages/" + url.PathEscape(msgID)
	u.RawPath = ""
	return u.String()
}

func durationMSFromConfig(cfg map[string]any, key string) time.Duration {
	v, ok := cfg[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case int:
		if n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	case int64:
		if n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	case float64:
		if n > 0 {
			return time.Duration(int64(n)) * time.Millisecond
		}
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil && parsed > 0 {
			return time.Duration(parsed) * time.Millisecond
		}
	}
	return 0
}

// ============================================================================
// 1. Slack Adapter (Block Kit + chat.update + Socket Mode)
// ============================================================================

var errSlackEventIgnored = errors.New("slack event ignored")

type slackAdapter struct {
	mu                   sync.RWMutex
	botToken             string
	signingSecret        string
	appToken             string
	webhookURL           string
	apiBaseURL           string
	defaultChannel       string
	pwaBaseURL           string
	dryRun               bool
	socketInitialBackoff time.Duration
	socketMaxBackoff     time.Duration
}

func (a *slackAdapter) AdapterKey() string { return "slack" }
func (a *slackAdapter) Slug() string       { return "channel-slack" }
func (a *slackAdapter) Driver() string     { return "slack" }
func (a *slackAdapter) Capabilities() []string {
	return []string{"reverse_ws", "jsonrpc_2_0", "native_card", "slack_block_kit", "buttons", "update", "callback_token_32b"}
}

func (a *slackAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.botToken = stringFromConfig(cfg, "bot_token")
	a.signingSecret = stringFromConfig(cfg, "signing_secret")
	a.appToken = stringFromConfig(cfg, "app_token")
	a.webhookURL = stringFromConfig(cfg, "webhook_url")
	if base := stringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://slack.com"
	}
	a.defaultChannel = stringFromConfig(cfg, "default_channel")
	a.pwaBaseURL = stringFromConfig(cfg, "pwa_base_url")
	a.dryRun = boolFromConfig(cfg, "dry_run")
	a.socketInitialBackoff = durationMSFromConfig(cfg, "socket_mode_initial_backoff_ms")
	a.socketMaxBackoff = durationMSFromConfig(cfg, "socket_mode_max_backoff_ms")
	return nil
}

func (a *slackAdapter) HasWebhookSecret() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.signingSecret != ""
}

func (a *slackAdapter) buildCardPayload(card *extsdk.AbstractCardIR) (map[string]any, string, error) {
	if err := card.Validate(); err != nil {
		return nil, "", err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	pwaURL := resolveFallbackURL(card, pwaBase)

	blocks := make([]map[string]any, 0, len(card.Sections)+4)
	blocks = append(blocks, map[string]any{
		"type": "header",
		"text": map[string]any{
			"type":  "plain_text",
			"text":  card.Title,
			"emoji": true,
		},
	})
	summaryTrim := strings.TrimSpace(card.Summary)
	if summaryTrim != "" {
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": card.Summary,
			},
		})
	}
	for _, sec := range card.Sections {
		secBlock := map[string]any{"type": "section"}
		var textLines []string
		if heading := strings.TrimSpace(sec.Heading); heading != "" {
			textLines = append(textLines, "*"+heading+"*")
		}
		if md := strings.TrimSpace(sec.Markdown); md != "" && md != summaryTrim {
			textLines = append(textLines, md)
		}
		if len(textLines) > 0 {
			secBlock["text"] = map[string]any{
				"type": "mrkdwn",
				"text": strings.Join(textLines, "\n"),
			}
		}
		if len(sec.Fields) > 0 {
			fields := make([]map[string]any, 0, len(sec.Fields))
			for _, k := range sortedKeys(sec.Fields) {
				fields = append(fields, map[string]any{
					"type": "mrkdwn",
					"text": "*" + k + "*\n" + sec.Fields[k],
				})
			}
			secBlock["fields"] = fields
		}
		if len(secBlock) > 1 {
			blocks = append(blocks, secBlock)
		}
	}

	if len(card.Actions) > 0 {
		elements := make([]map[string]any, 0, len(card.Actions))
		for _, act := range card.Actions {
			btn := map[string]any{
				"type":      "button",
				"action_id": act.ID,
				"value":     act.CallbackToken,
				"text": map[string]any{
					"type":  "plain_text",
					"text":  act.Label,
					"emoji": true,
				},
			}
			if act.Style == "primary" || act.Style == "danger" {
				btn["style"] = act.Style
			}
			elements = append(elements, btn)
		}
		blocks = append(blocks, map[string]any{
			"type":     "actions",
			"block_id": card.CardID,
			"elements": elements,
		})
	}

	if pwaURL != "" {
		blocks = append(blocks, map[string]any{
			"type": "context",
			"elements": []map[string]any{
				{
					"type": "mrkdwn",
					"text": "<" + pwaURL + "|Open in FDBase PWA>",
				},
			},
		})
	}

	return map[string]any{
		"text":   card.FallbackText,
		"blocks": blocks,
	}, pwaURL, nil
}

func (a *slackAdapter) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal slack block kit payload: %w", err)
	}
	return &RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  tierNativeCard,
		Dialect:               "slack_block_kit",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *slackAdapter) Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error) {
	a.mu.RLock()
	webhookURL := a.webhookURL
	apiBase := a.apiBaseURL
	botToken := a.botToken
	appToken := a.appToken
	defaultCh := a.defaultChannel
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	target := strings.TrimSpace(params.Target)
	if target == "" {
		target = defaultCh
	}
	updateMsgID := resolveUpdateMessageID(params)
	isUpdate := updateMsgID != ""

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var pwaURL string
		var err error
		bodyMap, pwaURL, err = a.buildCardPayload(params.Card)
		if err != nil {
			return nil, err
		}
		rawCard, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, fmt.Errorf("marshal slack block kit payload: %w", err)
		}
		rendered = &RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  tierNativeCard,
			Dialect:               "slack_block_kit",
			CardID:                params.Card.CardID,
			MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
			NativePayload:         rawCard,
			Text:                  params.Card.FallbackText,
			FallbackURL:           pwaURL,
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.outbound")
		}
		bodyMap = map[string]any{"text": params.Text}
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("slack:dryrun:%d", now.UnixNano())
		if isUpdate {
			extID = updateMsgID
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: extID,
			DeliveryID:        params.DeliveryID,
			Adapter:           a.AdapterKey(),
			DryRun:            true,
			Updated:           isUpdate,
			Rendered:          rendered,
		}, nil
	}

	if target != "" {
		bodyMap["channel"] = target
	}
	var endpoint, token string
	if isUpdate {
		if botToken == "" {
			return nil, errors.New("slack chat.update requires bot_token (or dry_run)")
		}
		if target == "" {
			return nil, errors.New("slack chat.update requires target channel or default_channel")
		}
		bodyMap["ts"] = updateMsgID
		endpoint = strings.TrimRight(apiBase, "/") + "/api/chat.update"
		token = botToken
	} else {
		if strings.TrimSpace(params.ReplyTo) != "" {
			bodyMap["thread_ts"] = strings.TrimSpace(params.ReplyTo)
		}
		endpoint = webhookURL
		if endpoint == "" {
			if botToken == "" {
				return nil, errors.New("slack send requires webhook_url or bot_token (or dry_run)")
			}
			endpoint = strings.TrimRight(apiBase, "/") + "/api/chat.postMessage"
			token = botToken
		}
	}

	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}

	status, respBody, err := postJSONSecure(ctx, client, endpoint, bearerTokenToHeader(token), payload, token, webhookURL, appToken)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("slack:%d", now.UnixNano())
	if isUpdate {
		extID = updateMsgID
	}
	var parsed struct {
		OK    *bool  `json:"ok"`
		Error string `json:"error"`
		TS    string `json:"ts"`
	}
	if json.Unmarshal(respBody, &parsed) == nil {
		if parsed.OK != nil && !*parsed.OK {
			errMsg := truncateErrorSnippet([]byte(parsed.Error), maxErrorBodySnippetBytes, token, webhookURL, appToken)
			if errMsg == "" {
				errMsg = "unknown error"
			}
			return nil, fmt.Errorf("slack api error: %s", errMsg)
		}
		if parsed.TS != "" {
			extID = parsed.TS
		}
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: extID,
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		Updated:           isUpdate,
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *slackAdapter) ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error) {
	a.mu.RLock()
	signingSecret := a.signingSecret
	a.mu.RUnlock()
	if shouldVerifyProviderSig(headers, signingSecret, "X-Slack-Signature", "X-Slack-Request-Timestamp") {
		tsStr := headerCI(headers, "X-Slack-Request-Timestamp")
		sig := headerCI(headers, "X-Slack-Signature")
		tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil || sig == "" {
			return nil, fmt.Errorf("%w: missing or invalid X-Slack-Request-Timestamp/X-Slack-Signature", errUnauthorizedWebhook)
		}
		if !withinReplayWindow(time.Now().UTC().Unix(), tsUnix, int64(DefaultReplayWindow/time.Second)) {
			return nil, fmt.Errorf("%w: X-Slack-Request-Timestamp outside replay window", errUnauthorizedWebhook)
		}
		mac := hmac.New(sha256.New, []byte(signingSecret))
		mac.Write([]byte("v0:" + tsStr + ":"))
		mac.Write(body)
		expected := "v0=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return nil, fmt.Errorf("%w: invalid X-Slack-Signature", errUnauthorizedWebhook)
		}
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty slack webhook body")
	}
	if bytes.HasPrefix(trimmed, []byte("payload=")) {
		vals, err := url.ParseQuery(string(trimmed))
		if err == nil && vals.Get("payload") != "" {
			trimmed = []byte(vals.Get("payload"))
		}
	}
	return a.parseSlackPayload(trimmed)
}

func (a *slackAdapter) parseSlackPayload(trimmed []byte) (*InboundParams, error) {
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 {
		return nil, errors.New("empty slack webhook body")
	}
	var envelope struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		EventID   string `json:"event_id"`
		TriggerID string `json:"trigger_id"`
		User      struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"user"`
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
		Message struct {
			TS string `json:"ts"`
		} `json:"message"`
		Actions []struct {
			ActionID string `json:"action_id"`
			BlockID  string `json:"block_id"`
			Value    string `json:"value"`
		} `json:"actions"`
		Event struct {
			Type    string `json:"type"`
			SubType string `json:"subtype"`
			BotID   string `json:"bot_id"`
			User    string `json:"user"`
			Channel string `json:"channel"`
			Text    string `json:"text"`
			TS      string `json:"ts"`
		} `json:"event"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil, fmt.Errorf("parse slack webhook JSON: %w", err)
	}

	switch envelope.Type {
	case "url_verification":
		chal := strings.TrimSpace(envelope.Challenge)
		if chal == "" {
			return nil, errors.New("slack url_verification missing challenge")
		}
		chalBody, _ := json.Marshal(map[string]string{"challenge": chal})
		return nil, &webhookChallengeError{
			StatusCode:  http.StatusOK,
			ContentType: "application/json",
			Body:        chalBody,
		}

	case "block_actions":
		if len(envelope.Actions) == 0 {
			return nil, errors.New("slack block_actions missing actions")
		}
		act := envelope.Actions[0]
		if err := validateCallbackToken(act.Value); err != nil {
			return nil, err
		}
		actorName := envelope.User.Name
		if actorName == "" {
			actorName = envelope.User.Username
		}
		dlvID := envelope.EventID
		if dlvID == "" {
			dlvID = envelope.TriggerID
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: envelope.Channel.ID,
			ExternalUserID:   "slack:" + envelope.User.ID,
			SenderName:       actorName,
			Text:             act.Value,
			RawEvent:         buildRawEventWithMsgID("card_action", a.AdapterKey(), act.Value, act.BlockID, act.ActionID, dlvID, envelope.Message.TS, trimmed),
		}, nil

	case "event_callback":
		if envelope.Event.SubType == "bot_message" || (envelope.Event.BotID != "" && envelope.Event.User == "") {
			return nil, fmt.Errorf("%w: slack bot message ignored", errSlackEventIgnored)
		}
		if (envelope.Event.Type != "message" && envelope.Event.Type != "app_mention") || strings.TrimSpace(envelope.Event.Text) == "" {
			return nil, fmt.Errorf("%w: unsupported slack event_callback event.type=%q", errSlackEventIgnored, envelope.Event.Type)
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: envelope.Event.Channel,
			ExternalUserID:   "slack:" + envelope.Event.User,
			Text:             envelope.Event.Text,
			RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", envelope.EventID, envelope.Event.TS, trimmed),
		}, nil

	default:
		return nil, fmt.Errorf("unsupported slack webhook type %q", envelope.Type)
	}
}

// ============================================================================
// 2. Telegram Adapter (InlineKeyboard)
// ============================================================================

type telegramAdapter struct {
	mu            sync.RWMutex
	botToken      string
	webhookSecret string
	apiBaseURL    string
	defaultChatID string
	parseMode     string
	dryRun        bool
}

func (a *telegramAdapter) AdapterKey() string { return "telegram" }
func (a *telegramAdapter) Slug() string       { return "channel-telegram" }
func (a *telegramAdapter) Driver() string     { return "telegram" }
func (a *telegramAdapter) Capabilities() []string {
	return []string{"reverse_ws", "jsonrpc_2_0", "inline_buttons", "telegram_inline_keyboard", "buttons", "update", "callback_token_32b"}
}

func (a *telegramAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.botToken = stringFromConfig(cfg, "bot_token")
	a.webhookSecret = stringFromConfig(cfg, "webhook_secret_token")
	if base := stringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://api.telegram.org"
	}
	a.defaultChatID = stringFromConfig(cfg, "default_chat_id")
	if pm := stringFromConfig(cfg, "parse_mode"); pm != "" {
		a.parseMode = pm
	}
	a.dryRun = boolFromConfig(cfg, "dry_run")
	return nil
}

func (a *telegramAdapter) HasWebhookSecret() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.webhookSecret != ""
}

func (a *telegramAdapter) buildCardPayload(card *extsdk.AbstractCardIR) (map[string]any, string, error) {
	if err := card.Validate(); err != nil {
		return nil, "", err
	}
	a.mu.RLock()
	parseMode := a.parseMode
	a.mu.RUnlock()
	if parseMode == "" {
		parseMode = "Markdown"
	}

	pwaURL := resolveFallbackURL(card, "")
	var rows [][]map[string]any
	if len(card.Actions) > 0 {
		btnRow := make([]map[string]any, 0, len(card.Actions))
		for _, act := range card.Actions {
			btnRow = append(btnRow, map[string]any{
				"text":          act.Label,
				"callback_data": act.CallbackToken,
			})
		}
		rows = append(rows, btnRow)
	}
	if pwaURL != "" {
		rows = append(rows, []map[string]any{
			{
				"text": "Open in FDBase PWA",
				"url":  pwaURL,
			},
		})
	}

	return map[string]any{
		"text":       card.FallbackText,
		"parse_mode": parseMode,
		"reply_markup": map[string]any{
			"inline_keyboard": rows,
		},
	}, pwaURL, nil
}

func (a *telegramAdapter) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal telegram inline keyboard payload: %w", err)
	}
	return &RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  tierInlineButtons,
		Dialect:               "telegram_inline_keyboard",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *telegramAdapter) Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error) {
	a.mu.RLock()
	botToken := a.botToken
	apiBase := a.apiBaseURL
	defaultChat := a.defaultChatID
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	chatID := strings.TrimSpace(params.Target)
	if chatID == "" {
		chatID = defaultChat
	}
	updateMsgID := resolveUpdateMessageID(params)
	isUpdate := updateMsgID != ""

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var pwaURL string
		var err error
		bodyMap, pwaURL, err = a.buildCardPayload(params.Card)
		if err != nil {
			return nil, err
		}
		rawCard, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, fmt.Errorf("marshal telegram inline keyboard payload: %w", err)
		}
		rendered = &RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  tierInlineButtons,
			Dialect:               "telegram_inline_keyboard",
			CardID:                params.Card.CardID,
			MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
			NativePayload:         rawCard,
			Text:                  params.Card.FallbackText,
			FallbackURL:           pwaURL,
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.outbound")
		}
		bodyMap = map[string]any{"text": params.Text}
	}
	if chatID != "" {
		bodyMap["chat_id"] = chatID
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("tg:dryrun:%d", now.UnixNano())
		if isUpdate {
			extID = updateMsgID
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: extID,
			DeliveryID:        params.DeliveryID,
			Adapter:           a.AdapterKey(),
			DryRun:            true,
			Updated:           isUpdate,
			Rendered:          rendered,
		}, nil
	}
	if botToken == "" {
		return nil, errors.New("telegram send requires bot_token (or dry_run)")
	}
	var endpoint string
	if isUpdate {
		if chatID == "" {
			return nil, errors.New("telegram editMessageText requires target chat_id or default_chat_id")
		}
		if numID, parseErr := strconv.ParseInt(updateMsgID, 10, 64); parseErr == nil {
			bodyMap["message_id"] = numID
		} else {
			bodyMap["message_id"] = updateMsgID
		}
		endpoint = strings.TrimRight(apiBase, "/") + "/bot" + botToken + "/editMessageText"
	} else {
		if strings.TrimSpace(params.ReplyTo) != "" {
			bodyMap["reply_to_message_id"] = strings.TrimSpace(params.ReplyTo)
		}
		endpoint = strings.TrimRight(apiBase, "/") + "/bot" + botToken + "/sendMessage"
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	status, respBody, err := postJSONSecure(ctx, client, endpoint, "", payload, botToken)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("tg:%d", now.UnixNano())
	if isUpdate {
		extID = updateMsgID
	}
	var resp struct {
		OK          *bool  `json:"ok"`
		ErrorCode   int    `json:"error_code"`
		Description string `json:"description"`
		Result      struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
	}
	if json.Unmarshal(respBody, &resp) == nil {
		if resp.OK != nil && !*resp.OK {
			return nil, fmt.Errorf("telegram api error %d: %s", resp.ErrorCode, truncateErrorSnippet([]byte(resp.Description), maxErrorBodySnippetBytes, botToken))
		}
		if resp.Result.MessageID != 0 {
			extID = strconv.FormatInt(resp.Result.MessageID, 10)
		}
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: extID,
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		Updated:           isUpdate,
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *telegramAdapter) ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error) {
	a.mu.RLock()
	secret := a.webhookSecret
	a.mu.RUnlock()
	if shouldVerifyProviderSig(headers, secret, "X-Telegram-Bot-Api-Secret-Token") {
		got := headerCI(headers, "X-Telegram-Bot-Api-Secret-Token")
		if got == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(got)) != 1 {
			return nil, fmt.Errorf("%w: invalid X-Telegram-Bot-Api-Secret-Token", errUnauthorizedWebhook)
		}
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty telegram webhook body")
	}

	var update struct {
		UpdateID      int64 `json:"update_id"`
		CallbackQuery *struct {
			ID   string `json:"id"`
			Data string `json:"data"`
			From struct {
				ID        int64  `json:"id"`
				Username  string `json:"username"`
				FirstName string `json:"first_name"`
			} `json:"from"`
			Message struct {
				MessageID int64 `json:"message_id"`
				Chat      struct {
					ID int64 `json:"id"`
				} `json:"chat"`
			} `json:"message"`
		} `json:"callback_query"`
		Message *struct {
			MessageID int64  `json:"message_id"`
			Date      int64  `json:"date"`
			Text      string `json:"text"`
			From      struct {
				ID        int64  `json:"id"`
				Username  string `json:"username"`
				FirstName string `json:"first_name"`
			} `json:"from"`
			Chat struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	}
	if err := json.Unmarshal(trimmed, &update); err != nil {
		return nil, fmt.Errorf("parse telegram update JSON: %w", err)
	}

	if update.CallbackQuery != nil {
		cq := update.CallbackQuery
		if err := validateCallbackToken(cq.Data); err != nil {
			return nil, err
		}
		actorName := cq.From.Username
		if actorName == "" {
			actorName = cq.From.FirstName
		}
		msgID := ""
		if cq.Message.MessageID != 0 {
			msgID = strconv.FormatInt(cq.Message.MessageID, 10)
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: strconv.FormatInt(cq.Message.Chat.ID, 10),
			ExternalUserID:   fmt.Sprintf("telegram:%d", cq.From.ID),
			SenderName:       actorName,
			Text:             cq.Data,
			RawEvent:         buildRawEventWithMsgID("card_action", a.AdapterKey(), cq.Data, "", "", cq.ID, msgID, body),
		}, nil
	}

	if update.Message != nil && strings.TrimSpace(update.Message.Text) != "" {
		msg := update.Message
		senderName := msg.From.Username
		if senderName == "" {
			senderName = msg.From.FirstName
		}
		msgID := strconv.FormatInt(msg.MessageID, 10)
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: strconv.FormatInt(msg.Chat.ID, 10),
			ExternalUserID:   fmt.Sprintf("telegram:%d", msg.From.ID),
			SenderName:       senderName,
			Text:             msg.Text,
			RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", msgID, msgID, body),
		}, nil
	}

	return nil, errors.New("telegram update contains neither callback_query nor text message")
}

// ============================================================================
// 3. DingTalk Adapter (ActionCard)
// ============================================================================

type dingtalkAdapter struct {
	mu              sync.RWMutex
	appKey          string
	appSecret       string
	apiBaseURL      string
	robotWebhookURL string
	robotSignSecret string
	pwaBaseURL      string
	dryRun          bool

	tokenMu           sync.Mutex
	cachedToken       string
	cachedTokenExpiry time.Time
}

func (a *dingtalkAdapter) AdapterKey() string { return "dingtalk" }
func (a *dingtalkAdapter) Slug() string       { return "channel-dingtalk" }
func (a *dingtalkAdapter) Driver() string     { return "dingtalk" }
func (a *dingtalkAdapter) Capabilities() []string {
	return []string{"reverse_ws", "jsonrpc_2_0", "native_card", "dingtalk_action_card", "buttons", "update", "callback_token_32b"}
}

func (a *dingtalkAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appKey = stringFromConfig(cfg, "app_key")
	a.appSecret = stringFromConfig(cfg, "app_secret")
	if base := stringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://api.dingtalk.com"
	}
	a.robotWebhookURL = stringFromConfig(cfg, "robot_webhook_url", "webhook_url")
	a.robotSignSecret = stringFromConfig(cfg, "robot_sign_secret")
	a.pwaBaseURL = stringFromConfig(cfg, "pwa_base_url")
	a.dryRun = boolFromConfig(cfg, "dry_run")

	a.tokenMu.Lock()
	a.cachedToken = ""
	a.cachedTokenExpiry = time.Time{}
	a.tokenMu.Unlock()
	return nil
}

func (a *dingtalkAdapter) fetchAccessToken(ctx context.Context, client *http.Client, apiBase, appKey, appSecret string) (string, error) {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()
	now := time.Now().UTC()
	if a.cachedToken != "" && now.Before(a.cachedTokenExpiry) {
		return a.cachedToken, nil
	}
	endpoint := strings.TrimRight(apiBase, "/") + "/v1.0/oauth2/accessToken"
	reqBody, err := json.Marshal(map[string]string{
		"appKey":    appKey,
		"appSecret": appSecret,
	})
	if err != nil {
		return "", err
	}
	_, respBody, err := postJSONSecure(ctx, client, endpoint, "", reqBody, appSecret)
	if err != nil {
		return "", fmt.Errorf("dingtalk oauth2 token exchange: %w", err)
	}
	var tokResp struct {
		AccessToken string `json:"accessToken"`
		ExpireIn    int64  `json:"expireIn"`
	}
	if err := json.Unmarshal(respBody, &tokResp); err != nil || strings.TrimSpace(tokResp.AccessToken) == "" {
		return "", errors.New("dingtalk oauth2 response missing accessToken")
	}
	ttl := time.Duration(tokResp.ExpireIn) * time.Second
	if ttl > 60*time.Second {
		ttl -= 60 * time.Second
	} else if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	a.cachedToken = strings.TrimSpace(tokResp.AccessToken)
	a.cachedTokenExpiry = now.Add(ttl)
	return a.cachedToken, nil
}

func (a *dingtalkAdapter) HasWebhookSecret() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.robotSignSecret != "" || a.appSecret != ""
}

func (a *dingtalkAdapter) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	if err := card.Validate(); err != nil {
		return nil, err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	if pwaBase == "" {
		pwaBase = "https://fdbase.local"
	}
	pwaURL := resolveFallbackURL(card, pwaBase)

	var md strings.Builder
	md.WriteString("### ")
	md.WriteString(card.Title)
	if strings.TrimSpace(card.Summary) != "" {
		md.WriteString("\n\n")
		md.WriteString(strings.TrimSpace(card.Summary))
	}
	for _, sec := range card.Sections {
		if strings.TrimSpace(sec.Heading) != "" {
			md.WriteString("\n\n#### ")
			md.WriteString(strings.TrimSpace(sec.Heading))
		}
		if strings.TrimSpace(sec.Markdown) != "" && strings.TrimSpace(sec.Markdown) != strings.TrimSpace(card.Summary) {
			md.WriteString("\n\n")
			md.WriteString(strings.TrimSpace(sec.Markdown))
		}
		for _, k := range sortedKeys(sec.Fields) {
			md.WriteString(fmt.Sprintf("\n- **%s**: %s", k, sec.Fields[k]))
		}
	}

	btns := make([]map[string]any, 0, len(card.Actions))
	callbackMap := make(map[string]string, len(card.Actions))
	for _, act := range card.Actions {
		actionURL := fmt.Sprintf("%s/api/v1/ext/channels/channel-dingtalk/callback?token=%s",
			strings.TrimRight(pwaBase, "/"), url.QueryEscape(act.CallbackToken))
		btns = append(btns, map[string]any{
			"title":     act.Label,
			"actionURL": actionURL,
		})
		callbackMap[act.ID] = act.CallbackToken
	}

	payload := map[string]any{
		"msgtype": "actionCard",
		"actionCard": map[string]any{
			"title":          card.Title,
			"text":           md.String(),
			"btnOrientation": "1",
			"btns":           btns,
		},
		"fdbase_meta": map[string]any{
			"card_id":         card.CardID,
			"callback_tokens": callbackMap,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal dingtalk actionCard payload: %w", err)
	}
	return &RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  tierNativeCard,
		Dialect:               "dingtalk_action_card",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *dingtalkAdapter) Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error) {
	a.mu.RLock()
	appKey := a.appKey
	appSecret := a.appSecret
	apiBase := a.apiBaseURL
	webhookURL := a.robotWebhookURL
	signSecret := a.robotSignSecret
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	if apiBase == "" {
		apiBase = "https://api.dingtalk.com"
	}
	updateMsgID := resolveUpdateMessageID(params)
	isUpdate := updateMsgID != ""

	var rendered *RenderCardResult
	var payload []byte
	var err error
	if params.Card != nil {
		rendered, err = a.RenderCard(params.Card)
		if err != nil {
			return nil, err
		}
		payload = rendered.NativePayload
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.outbound")
		}
		payload, err = json.Marshal(map[string]any{
			"msgtype": "text",
			"text":    map[string]any{"content": params.Text},
		})
		if err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("dingtalk:dryrun:%d", now.UnixNano())
		if isUpdate {
			extID = updateMsgID
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: extID,
			DeliveryID:        params.DeliveryID,
			Adapter:           a.AdapterKey(),
			DryRun:            true,
			Updated:           isUpdate,
			Rendered:          rendered,
		}, nil
	}

	if isUpdate {
		if appKey == "" || appSecret == "" {
			return nil, errors.New("dingtalk card update requires app_key and app_secret (or dry_run)")
		}
		accessToken, tokErr := a.fetchAccessToken(ctx, client, apiBase, appKey, appSecret)
		if tokErr != nil {
			return nil, tokErr
		}
		cardParamMap := map[string]string{
			"text": params.Text,
		}
		if params.Card != nil {
			cardParamMap["title"] = params.Card.Title
			cardParamMap["summary"] = params.Card.Summary
			cardParamMap["text"] = params.Card.FallbackText
			cardParamMap["card_id"] = params.Card.CardID
		}
		updPayload, mErr := json.Marshal(map[string]any{
			"outTrackId": updateMsgID,
			"cardData": map[string]any{
				"cardParamMap": cardParamMap,
			},
			"cardUpdateOptions": map[string]any{
				"updateCardDataByKey": true,
			},
		})
		if mErr != nil {
			return nil, mErr
		}
		updEndpoint := strings.TrimRight(apiBase, "/") + "/v1.0/card/instances"
		status, respBody, reqErr := doJSONSecure(
			ctx, client, http.MethodPut, updEndpoint, "",
			map[string]string{"x-acs-dingtalk-access-token": accessToken},
			updPayload, appSecret, accessToken,
		)
		if reqErr != nil {
			return nil, reqErr
		}
		var dtUpdResp struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(respBody, &dtUpdResp) == nil {
			if dtUpdResp.ErrCode != 0 {
				return nil, fmt.Errorf("dingtalk api error %d: %s", dtUpdResp.ErrCode, truncateErrorSnippet([]byte(dtUpdResp.ErrMsg), maxErrorBodySnippetBytes, appSecret, accessToken))
			}
			if dtUpdResp.Code != "" {
				return nil, fmt.Errorf("dingtalk card update error %s: %s", dtUpdResp.Code, truncateErrorSnippet([]byte(dtUpdResp.Message), maxErrorBodySnippetBytes, appSecret, accessToken))
			}
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: updateMsgID,
			DeliveryID:        params.DeliveryID,
			Adapter:           a.AdapterKey(),
			Updated:           true,
			HTTPStatus:        status,
			Rendered:          rendered,
		}, nil
	}

	if webhookURL == "" {
		return nil, errors.New("dingtalk send requires robot_webhook_url (or dry_run)")
	}
	targetURL := webhookURL
	if signSecret != "" {
		tsMillis := strconv.FormatInt(now.UnixMilli(), 10)
		mac := hmac.New(sha256.New, []byte(signSecret))
		mac.Write([]byte(tsMillis + "\n" + signSecret))
		sign := url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		sep := "?"
		if strings.Contains(targetURL, "?") {
			sep = "&"
		}
		targetURL = fmt.Sprintf("%s%stimestamp=%s&sign=%s", targetURL, sep, tsMillis, sign)
	}

	status, respBody, err := postJSONSecure(ctx, client, targetURL, "", payload, signSecret, webhookURL)
	if err != nil {
		return nil, err
	}
	var dtResp struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if json.Unmarshal(respBody, &dtResp) == nil && dtResp.ErrCode != 0 {
		return nil, fmt.Errorf("dingtalk api error %d: %s", dtResp.ErrCode, truncateErrorSnippet([]byte(dtResp.ErrMsg), maxErrorBodySnippetBytes, signSecret, webhookURL))
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: fmt.Sprintf("dingtalk:%d", now.UnixNano()),
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *dingtalkAdapter) ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error) {
	a.mu.RLock()
	secret := a.robotSignSecret
	if secret == "" {
		secret = a.appSecret
	}
	a.mu.RUnlock()
	if shouldVerifyProviderSig(headers, secret, "sign", "timestamp") {
		tsStr := headerCI(headers, "timestamp")
		sig := headerCI(headers, "sign")
		tsMillis, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil || sig == "" {
			return nil, fmt.Errorf("%w: missing or invalid dingtalk timestamp/sign headers", errUnauthorizedWebhook)
		}
		if !withinReplayWindow(time.Now().UTC().UnixMilli(), tsMillis, int64(time.Hour/time.Millisecond)) {
			return nil, fmt.Errorf("%w: dingtalk timestamp outside allowed window", errUnauthorizedWebhook)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(tsStr + "\n" + secret))
		expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return nil, fmt.Errorf("%w: invalid dingtalk sign header", errUnauthorizedWebhook)
		}
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty dingtalk webhook body")
	}

	var raw struct {
		MsgType        string `json:"msgtype"`
		MsgID          string `json:"msgId"`
		ConversationID string `json:"conversationId"`
		SenderStaffID  string `json:"senderStaffId"`
		SenderNick     string `json:"senderNick"`
		UserID         string `json:"userId"`
		OutTrackID     string `json:"outTrackId"`
		ActionID       string `json:"action_id"`
		CallbackToken  string `json:"callback_token"`
		Text           *struct {
			Content string `json:"content"`
		} `json:"text"`
		Content *struct {
			CardPrivateData struct {
				Params struct {
					ActionID      string `json:"action_id"`
					CallbackToken string `json:"callback_token"`
				} `json:"params"`
			} `json:"cardPrivateData"`
		} `json:"content"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, fmt.Errorf("parse dingtalk webhook JSON: %w", err)
	}

	cbToken := strings.TrimSpace(raw.CallbackToken)
	actionID := strings.TrimSpace(raw.ActionID)
	if cbToken == "" && raw.Content != nil {
		cbToken = strings.TrimSpace(raw.Content.CardPrivateData.Params.CallbackToken)
		if actionID == "" {
			actionID = strings.TrimSpace(raw.Content.CardPrivateData.Params.ActionID)
		}
	}
	if cbToken != "" {
		if err := validateCallbackToken(cbToken); err != nil {
			return nil, err
		}
		actor := raw.UserID
		if actor == "" {
			actor = raw.SenderStaffID
		}
		extMsgID := raw.OutTrackID
		if extMsgID == "" {
			extMsgID = raw.MsgID
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: raw.ConversationID,
			ExternalUserID:   "dingtalk:" + actor,
			SenderName:       raw.SenderNick,
			Text:             cbToken,
			RawEvent:         buildRawEventWithMsgID("card_action", a.AdapterKey(), cbToken, raw.OutTrackID, actionID, raw.MsgID, extMsgID, body),
		}, nil
	}

	if raw.MsgType == "text" && raw.Text != nil && strings.TrimSpace(raw.Text.Content) != "" {
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: raw.ConversationID,
			ExternalUserID:   "dingtalk:" + raw.SenderStaffID,
			SenderName:       raw.SenderNick,
			Text:             strings.TrimSpace(raw.Text.Content),
			RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", raw.MsgID, raw.MsgID, body),
		}, nil
	}

	return nil, errors.New("dingtalk webhook contains neither card action callback nor text message")
}

// ============================================================================
// 4. WeChat ClawBot Official 1v1 Adapter (100% Official API, Tier 3 Degradation)
// ============================================================================

type wechatClawBotAdapter struct {
	mu            sync.RWMutex
	appID         string
	apiToken      string
	webhookSecret string
	pwaSignSecret string
	pwaBaseURL    string
	apiEndpoint   string
	dryRun        bool
}

func (a *wechatClawBotAdapter) AdapterKey() string { return "wechat-clawbot" }
func (a *wechatClawBotAdapter) Slug() string       { return "channel-wechat-clawbot" }
func (a *wechatClawBotAdapter) Driver() string     { return "wechat_clawbot" }
func (a *wechatClawBotAdapter) Capabilities() []string {
	return []string{"reverse_ws", "jsonrpc_2_0", "plaintext_command", "wechat_clawbot_1v1", "callback_token_32b"}
}

func (a *wechatClawBotAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appID = stringFromConfig(cfg, "clawbot_app_id")
	a.apiToken = stringFromConfig(cfg, "clawbot_api_token")
	a.webhookSecret = stringFromConfig(cfg, "webhook_signing_secret")
	a.pwaSignSecret = stringFromConfig(cfg, "pwa_sign_secret")
	if base := stringFromConfig(cfg, "pwa_base_url"); base != "" {
		a.pwaBaseURL = base
	}
	a.apiEndpoint = stringFromConfig(cfg, "api_endpoint", "webhook_url")
	a.dryRun = boolFromConfig(cfg, "dry_run")
	return nil
}

func (a *wechatClawBotAdapter) HasWebhookSecret() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.webhookSecret != ""
}

func (a *wechatClawBotAdapter) buildCardPayload(card *extsdk.AbstractCardIR) (map[string]any, string, string, error) {
	if err := card.Validate(); err != nil {
		return nil, "", "", err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	pwaSignSecret := a.pwaSignSecret
	a.mu.RUnlock()

	// Control plane signs FallbackURL when available; if unsigned and pwa_sign_secret is configured,
	// sign the Mobile PWA approval direct link locally with matching HMAC-SHA256 format.
	fallbackURL := resolveFallbackURL(card, pwaBase)
	if fallbackURL != "" && pwaSignSecret != "" {
		shortID := strings.TrimPrefix(strings.TrimSpace(card.CardID), "apv_")
		fallbackURL = signPWALink(pwaSignSecret, fallbackURL, shortID, time.Now().UTC(), 24*time.Hour)
	}

	var body strings.Builder
	body.WriteString(card.FallbackText)
	if fallbackURL != "" && !strings.Contains(card.FallbackText, fallbackURL) {
		body.WriteString("\n")
		body.WriteString(fallbackURL)
	}
	bodyText := body.String()

	tokens := make(map[string]string, len(card.Actions))
	for _, act := range card.Actions {
		tokens[act.ID] = act.CallbackToken
	}

	payload := map[string]any{
		"msgtype": "text",
		"text": map[string]any{
			"content": bodyText,
		},
		"clawbot_card": map[string]any{
			"mode":              "official_1v1",
			"unofficial_hook":   false,
			"card_id":           card.CardID,
			"fallback_url":      fallbackURL,
			"callback_tokens":   tokens,
			"max_callback_byte": extsdk.MaxCallbackTokenBytes,
		},
	}
	return payload, bodyText, fallbackURL, nil
}

func (a *wechatClawBotAdapter) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	payload, bodyText, fallbackURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal wechat clawbot 1v1 payload: %w", err)
	}
	return &RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  tierPlaintextCommand,
		Dialect:               "wechat_clawbot_1v1",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  bodyText,
		FallbackURL:           fallbackURL,
	}, nil
}

func (a *wechatClawBotAdapter) Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error) {
	if resolveUpdateMessageID(params) != "" {
		return nil, fmt.Errorf("%w: wechat-clawbot does not support in-place message update", errInvalidOutbound)
	}
	a.mu.RLock()
	appID := a.appID
	endpoint := a.apiEndpoint
	apiToken := a.apiToken
	pwaSignSecret := a.pwaSignSecret
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var bodyText, fallbackURL string
		var err error
		bodyMap, bodyText, fallbackURL, err = a.buildCardPayload(params.Card)
		if err != nil {
			return nil, err
		}
		rawCard, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, fmt.Errorf("marshal wechat clawbot 1v1 payload: %w", err)
		}
		rendered = &RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  tierPlaintextCommand,
			Dialect:               "wechat_clawbot_1v1",
			CardID:                params.Card.CardID,
			MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
			NativePayload:         rawCard,
			Text:                  bodyText,
			FallbackURL:           fallbackURL,
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.outbound")
		}
		bodyMap = map[string]any{
			"msgtype": "text",
			"text":    map[string]any{"content": params.Text},
		}
	}
	if appID != "" {
		bodyMap["app_id"] = appID
	}
	if strings.TrimSpace(params.Target) != "" {
		bodyMap["to_user"] = strings.TrimSpace(params.Target)
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: fmt.Sprintf("clawbot:dryrun:%d", now.UnixNano()),
			DeliveryID:        params.DeliveryID,
			Adapter:           a.AdapterKey(),
			DryRun:            true,
			Rendered:          rendered,
		}, nil
	}

	if endpoint == "" {
		return nil, errors.New("wechat-clawbot send requires api_endpoint (or dry_run)")
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	status, respBody, err := postJSONSecure(ctx, client, endpoint, bearerTokenToHeader(apiToken), payload, apiToken, endpoint, pwaSignSecret)
	if err != nil {
		return nil, err
	}
	var cbResp struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		MsgID   string `json:"msgid"`
	}
	extID := fmt.Sprintf("clawbot:%d", now.UnixNano())
	if json.Unmarshal(respBody, &cbResp) == nil {
		if cbResp.ErrCode != 0 {
			return nil, fmt.Errorf("wechat-clawbot api error %d: %s", cbResp.ErrCode, truncateErrorSnippet([]byte(cbResp.ErrMsg), maxErrorBodySnippetBytes, apiToken, endpoint, pwaSignSecret))
		}
		if strings.TrimSpace(cbResp.MsgID) != "" {
			extID = strings.TrimSpace(cbResp.MsgID)
		}
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: extID,
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *wechatClawBotAdapter) ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error) {
	a.mu.RLock()
	secret := a.webhookSecret
	a.mu.RUnlock()
	if shouldVerifyProviderSig(headers, secret, "X-ClawBot-Signature", "X-ClawBot-Timestamp") {
		if err := VerifyModeBWebhook(
			secret,
			headerCI(headers, "X-ClawBot-Timestamp"),
			headerCI(headers, "X-ClawBot-Signature"),
			body,
			time.Now().UTC(),
			DefaultReplayWindow,
		); err != nil {
			return nil, fmt.Errorf("%w: %v", errUnauthorizedWebhook, err)
		}
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty wechat-clawbot webhook body")
	}

	var raw struct {
		MsgType       string `json:"msgtype"`
		MsgID         string `json:"msg_id"`
		SessionID     string `json:"session_id"`
		FromUser      string `json:"from_user"`
		OpenID        string `json:"openid"`
		SenderName    string `json:"sender_name"`
		Content       string `json:"content"`
		CardID        string `json:"card_id"`
		ActionID      string `json:"action_id"`
		CallbackToken string `json:"callback_token"`
		Text          *struct {
			Content string `json:"content"`
		} `json:"text"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, fmt.Errorf("parse wechat-clawbot webhook JSON: %w", err)
	}

	userID := strings.TrimSpace(raw.FromUser)
	if userID == "" {
		userID = strings.TrimSpace(raw.OpenID)
	}
	threadID := strings.TrimSpace(raw.SessionID)
	if threadID == "" {
		threadID = userID
	}

	if cbToken := strings.TrimSpace(raw.CallbackToken); cbToken != "" {
		if err := validateCallbackToken(cbToken); err != nil {
			return nil, err
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: threadID,
			ExternalUserID:   "wechat_clawbot:" + userID,
			SenderName:       raw.SenderName,
			Text:             cbToken,
			RawEvent:         buildRawEventWithMsgID("card_action", a.AdapterKey(), cbToken, raw.CardID, raw.ActionID, raw.MsgID, raw.MsgID, body),
		}, nil
	}

	content := strings.TrimSpace(raw.Content)
	if content == "" && raw.Text != nil {
		content = strings.TrimSpace(raw.Text.Content)
	}
	if content == "" {
		return nil, errors.New("wechat-clawbot webhook missing text content or callback_token")
	}

	return &InboundParams{
		ChannelID:        a.AdapterKey(),
		ExternalThreadID: threadID,
		ExternalUserID:   "wechat_clawbot:" + userID,
		SenderName:       raw.SenderName,
		Text:             content,
		RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", raw.MsgID, raw.MsgID, body),
	}, nil
}

// ============================================================================
// 5. Discord Adapter (Embed + ActionRow Buttons, Interactions Webhook)
// ============================================================================

type discordAdapter struct {
	mu               sync.RWMutex
	botToken         string
	publicKey        string
	applicationID    string
	webhookURL       string
	apiBaseURL       string
	defaultChannelID string
	pwaBaseURL       string
	dryRun           bool
}

func (a *discordAdapter) AdapterKey() string { return "discord" }
func (a *discordAdapter) Slug() string       { return "channel-discord" }
func (a *discordAdapter) Driver() string     { return "discord" }
func (a *discordAdapter) Capabilities() []string {
	return []string{"reverse_ws", "jsonrpc_2_0", "native_card", "discord_embed_components", "buttons", "update", "callback_token_32b"}
}

func (a *discordAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.botToken = stringFromConfig(cfg, "bot_token")
	a.publicKey = stringFromConfig(cfg, "public_key")
	a.applicationID = stringFromConfig(cfg, "application_id")
	a.webhookURL = stringFromConfig(cfg, "webhook_url")
	if base := stringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://discord.com/api/v10"
	}
	a.defaultChannelID = stringFromConfig(cfg, "default_channel_id", "default_channel")
	a.pwaBaseURL = stringFromConfig(cfg, "pwa_base_url")
	a.dryRun = boolFromConfig(cfg, "dry_run")
	return nil
}

func (a *discordAdapter) HasWebhookSecret() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.publicKey != ""
}

func (a *discordAdapter) buildCardPayload(card *extsdk.AbstractCardIR) (map[string]any, string, error) {
	if err := card.Validate(); err != nil {
		return nil, "", err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	pwaURL := resolveFallbackURL(card, pwaBase)

	embedFields := make([]map[string]any, 0)
	summaryTrim := strings.TrimSpace(card.Summary)
	for _, sec := range card.Sections {
		if md := strings.TrimSpace(sec.Markdown); md != "" && md != summaryTrim {
			name := strings.TrimSpace(sec.Heading)
			if name == "" {
				name = "Details"
			}
			embedFields = append(embedFields, map[string]any{
				"name":   truncateRunes(name, 256),
				"value":  truncateRunes(md, 1024),
				"inline": false,
			})
		}
		for _, k := range sortedKeys(sec.Fields) {
			embedFields = append(embedFields, map[string]any{
				"name":   truncateRunes(k, 256),
				"value":  truncateRunes(sec.Fields[k], 1024),
				"inline": true,
			})
		}
	}

	embed := map[string]any{
		"title": truncateRunes(card.Title, 256),
		"color": 0x2563EB,
		"footer": map[string]any{
			"text": "FDBase Card · " + card.CardID,
		},
	}
	if summaryTrim != "" {
		embed["description"] = truncateRunes(card.Summary, 4096)
	}
	if len(embedFields) > 0 {
		embed["fields"] = embedFields
	}
	if pwaURL != "" {
		embed["url"] = pwaURL
	}

	components := make([]map[string]any, 0, 2)
	if len(card.Actions) > 0 {
		buttons := make([]map[string]any, 0, len(card.Actions))
		for _, act := range card.Actions {
			style := 2
			switch act.Style {
			case "primary":
				style = 1
			case "danger":
				style = 4
			}
			buttons = append(buttons, map[string]any{
				"type":      2,
				"style":     style,
				"label":     truncateRunes(act.Label, 80),
				"custom_id": act.CallbackToken,
			})
		}
		components = append(components, map[string]any{
			"type":       1,
			"components": buttons,
		})
	}
	if pwaURL != "" {
		components = append(components, map[string]any{
			"type": 1,
			"components": []map[string]any{
				{
					"type":  2,
					"style": 5,
					"label": "Open in FDBase PWA",
					"url":   pwaURL,
				},
			},
		})
	}

	return map[string]any{
		"content":    card.FallbackText,
		"embeds":     []map[string]any{embed},
		"components": components,
	}, pwaURL, nil
}

func (a *discordAdapter) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal discord embed components payload: %w", err)
	}
	return &RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  tierNativeCard,
		Dialect:               "discord_embed_components",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *discordAdapter) Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error) {
	a.mu.RLock()
	webhookURL := a.webhookURL
	apiBase := a.apiBaseURL
	botToken := a.botToken
	defaultCh := a.defaultChannelID
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	channelID := strings.TrimSpace(params.Target)
	if channelID == "" {
		channelID = defaultCh
	}
	updateMsgID := resolveUpdateMessageID(params)
	isUpdate := updateMsgID != ""

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var pwaURL string
		var err error
		bodyMap, pwaURL, err = a.buildCardPayload(params.Card)
		if err != nil {
			return nil, err
		}
		rawCard, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, fmt.Errorf("marshal discord embed components payload: %w", err)
		}
		rendered = &RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  tierNativeCard,
			Dialect:               "discord_embed_components",
			CardID:                params.Card.CardID,
			MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
			NativePayload:         rawCard,
			Text:                  params.Card.FallbackText,
			FallbackURL:           pwaURL,
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.outbound")
		}
		bodyMap = map[string]any{"content": params.Text}
	}
	if !isUpdate && strings.TrimSpace(params.ReplyTo) != "" {
		bodyMap["message_reference"] = map[string]any{"message_id": strings.TrimSpace(params.ReplyTo)}
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("discord:dryrun:%d", now.UnixNano())
		if isUpdate {
			extID = updateMsgID
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: extID,
			DeliveryID:        params.DeliveryID,
			Adapter:           a.AdapterKey(),
			DryRun:            true,
			Updated:           isUpdate,
			Rendered:          rendered,
		}, nil
	}

	method := http.MethodPost
	endpoint := webhookURL
	authHeader := ""
	if isUpdate {
		method = http.MethodPatch
		if endpoint != "" {
			endpoint = appendWebhookMessagePath(endpoint, updateMsgID)
		} else {
			if botToken == "" || channelID == "" {
				return nil, errors.New("discord update requires webhook_url or bot_token + target channel (or dry_run)")
			}
			endpoint = strings.TrimRight(apiBase, "/") + "/channels/" + url.PathEscape(channelID) + "/messages/" + url.PathEscape(updateMsgID)
			authHeader = "Bot " + botToken
		}
	} else if endpoint == "" {
		if botToken == "" || channelID == "" {
			return nil, errors.New("discord send requires webhook_url or bot_token + target channel (or dry_run)")
		}
		endpoint = strings.TrimRight(apiBase, "/") + "/channels/" + url.PathEscape(channelID) + "/messages"
		authHeader = "Bot " + botToken
	}

	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	status, respBody, err := doJSONSecure(ctx, client, method, endpoint, authHeader, nil, payload, botToken, webhookURL)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("discord:%d", now.UnixNano())
	if isUpdate {
		extID = updateMsgID
	}
	var parsed struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(respBody, &parsed) == nil && parsed.ID != "" {
		extID = parsed.ID
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: extID,
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		Updated:           isUpdate,
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *discordAdapter) ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error) {
	a.mu.RLock()
	pubHex := a.publicKey
	a.mu.RUnlock()
	if shouldVerifyProviderSig(headers, pubHex, "X-Signature-Ed25519", "X-Signature-Timestamp") {
		sigHex := headerCI(headers, "X-Signature-Ed25519")
		ts := headerCI(headers, "X-Signature-Timestamp")
		pubBytes, err1 := hex.DecodeString(pubHex)
		sigBytes, err2 := hex.DecodeString(sigHex)
		if err1 != nil || len(pubBytes) != ed25519.PublicKeySize || err2 != nil || len(sigBytes) != ed25519.SignatureSize || ts == "" {
			return nil, fmt.Errorf("%w: missing or malformed Discord Ed25519 signature headers", errUnauthorizedWebhook)
		}
		tsUnix, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid Discord X-Signature-Timestamp", errUnauthorizedWebhook)
		}
		if !withinReplayWindow(time.Now().UTC().Unix(), tsUnix, int64(DefaultReplayWindow/time.Second)) {
			return nil, fmt.Errorf("%w: Discord X-Signature-Timestamp outside replay window", errUnauthorizedWebhook)
		}
		msg := make([]byte, len(ts)+len(body))
		copy(msg, ts)
		copy(msg[len(ts):], body)
		if !ed25519.Verify(ed25519.PublicKey(pubBytes), msg, sigBytes) {
			return nil, fmt.Errorf("%w: invalid Discord Ed25519 signature", errUnauthorizedWebhook)
		}
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty discord webhook body")
	}

	type discordUser struct {
		ID         string `json:"id"`
		Username   string `json:"username"`
		GlobalName string `json:"global_name"`
	}
	type discordMessage struct {
		ID        string      `json:"id"`
		ChannelID string      `json:"channel_id"`
		Content   string      `json:"content"`
		Author    discordUser `json:"author"`
	}
	var envelope struct {
		Type      int             `json:"type"`
		ID        string          `json:"id"`
		ChannelID string          `json:"channel_id"`
		EventType string          `json:"t"`
		EventData *discordMessage `json:"d"`
		Member    *struct {
			User discordUser `json:"user"`
		} `json:"member"`
		User    *discordUser `json:"user"`
		Message *struct {
			ID string `json:"id"`
		} `json:"message"`
		Data *struct {
			ComponentType int    `json:"component_type"`
			CustomID      string `json:"custom_id"`
		} `json:"data"`
		Content string       `json:"content"`
		Author  *discordUser `json:"author"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil, fmt.Errorf("parse discord webhook JSON: %w", err)
	}

	if envelope.Type == 1 {
		return nil, &webhookChallengeError{
			StatusCode:  http.StatusOK,
			ContentType: "application/json",
			Body:        []byte(`{"type":1}`),
		}
	}

	if envelope.Type == 3 {
		if envelope.Data == nil || strings.TrimSpace(envelope.Data.CustomID) == "" {
			return nil, errors.New("discord MESSAGE_COMPONENT interaction missing data.custom_id")
		}
		customID := strings.TrimSpace(envelope.Data.CustomID)
		if err := validateCallbackToken(customID); err != nil {
			return nil, err
		}
		var actor discordUser
		if envelope.Member != nil && envelope.Member.User.ID != "" {
			actor = envelope.Member.User
		} else if envelope.User != nil {
			actor = *envelope.User
		}
		actorName := actor.GlobalName
		if actorName == "" {
			actorName = actor.Username
		}
		msgID := ""
		if envelope.Message != nil {
			msgID = envelope.Message.ID
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: envelope.ChannelID,
			ExternalUserID:   "discord:" + actor.ID,
			SenderName:       actorName,
			Text:             customID,
			RawEvent:         buildRawEventWithMsgID("card_action", a.AdapterKey(), customID, "", "", envelope.ID, msgID, trimmed),
		}, nil
	}

	if strings.EqualFold(envelope.EventType, "MESSAGE_CREATE") && envelope.EventData != nil && strings.TrimSpace(envelope.EventData.Content) != "" {
		msg := envelope.EventData
		senderName := msg.Author.GlobalName
		if senderName == "" {
			senderName = msg.Author.Username
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: msg.ChannelID,
			ExternalUserID:   "discord:" + msg.Author.ID,
			SenderName:       senderName,
			Text:             strings.TrimSpace(msg.Content),
			RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", msg.ID, msg.ID, trimmed),
		}, nil
	}

	if strings.TrimSpace(envelope.Content) != "" && envelope.Author != nil {
		senderName := envelope.Author.GlobalName
		if senderName == "" {
			senderName = envelope.Author.Username
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: envelope.ChannelID,
			ExternalUserID:   "discord:" + envelope.Author.ID,
			SenderName:       senderName,
			Text:             strings.TrimSpace(envelope.Content),
			RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", envelope.ID, envelope.ID, trimmed),
		}, nil
	}

	return nil, errors.New("discord webhook contains neither MESSAGE_COMPONENT interaction nor text message")
}

// ============================================================================
// 6. WhatsApp Business Cloud Adapter (Official Meta Graph API, Interactive Buttons)
// ============================================================================

type whatsappCloudAdapter struct {
	mu               sync.RWMutex
	accessToken      string
	appSecret        string
	verifyToken      string
	phoneNumberID    string
	apiBaseURL       string
	defaultRecipient string
	pwaBaseURL       string
	dryRun           bool
}

func (a *whatsappCloudAdapter) AdapterKey() string { return "whatsapp-cloud" }
func (a *whatsappCloudAdapter) Slug() string       { return "channel-whatsapp-cloud" }
func (a *whatsappCloudAdapter) Driver() string     { return "whatsapp_cloud" }
func (a *whatsappCloudAdapter) Capabilities() []string {
	return []string{"reverse_ws", "jsonrpc_2_0", "inline_buttons", "whatsapp_interactive_buttons", "buttons", "callback_token_32b"}
}

func (a *whatsappCloudAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.accessToken = stringFromConfig(cfg, "access_token")
	a.appSecret = stringFromConfig(cfg, "app_secret")
	a.verifyToken = stringFromConfig(cfg, "verify_token")
	a.phoneNumberID = stringFromConfig(cfg, "phone_number_id")
	if base := stringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://graph.facebook.com/v21.0"
	}
	a.defaultRecipient = stringFromConfig(cfg, "default_recipient")
	a.pwaBaseURL = stringFromConfig(cfg, "pwa_base_url")
	a.dryRun = boolFromConfig(cfg, "dry_run")
	return nil
}

func (a *whatsappCloudAdapter) HasWebhookSecret() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.appSecret != ""
}

func (a *whatsappCloudAdapter) VerifyChallenge(r *http.Request) (int, string, []byte, bool) {
	if r == nil || r.Method != http.MethodGet {
		return 0, "", nil, false
	}
	q := r.URL.Query()
	mode := strings.TrimSpace(q.Get("hub.mode"))
	token := strings.TrimSpace(q.Get("hub.verify_token"))
	challenge := q.Get("hub.challenge")
	if mode == "" && token == "" && challenge == "" {
		return 0, "", nil, false
	}
	a.mu.RLock()
	expected := a.verifyToken
	a.mu.RUnlock()
	if mode != "subscribe" || expected == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(token)) != 1 {
		return http.StatusForbidden, "text/plain; charset=utf-8", []byte("forbidden"), true
	}
	return http.StatusOK, "text/plain; charset=utf-8", []byte(challenge), true
}

func (a *whatsappCloudAdapter) buildCardPayload(card *extsdk.AbstractCardIR) (map[string]any, string, error) {
	if err := card.Validate(); err != nil {
		return nil, "", err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	pwaURL := resolveFallbackURL(card, pwaBase)

	maxButtons := len(card.Actions)
	if maxButtons > 3 {
		maxButtons = 3
	}
	buttons := make([]map[string]any, 0, maxButtons)
	for i := 0; i < maxButtons; i++ {
		act := card.Actions[i]
		buttons = append(buttons, map[string]any{
			"type": "reply",
			"reply": map[string]any{
				"id":    act.CallbackToken,
				"title": truncateRunes(act.Label, 20),
			},
		})
	}

	footerText := "FDBase Official Approval"
	if pwaURL != "" {
		footerText = pwaURL
	}

	return map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"type":              "interactive",
		"interactive": map[string]any{
			"type": "button",
			"header": map[string]any{
				"type": "text",
				"text": truncateRunes(card.Title, 60),
			},
			"body": map[string]any{
				"text": truncateRunes(card.FallbackText, 1024),
			},
			"footer": map[string]any{
				"text": truncateRunes(footerText, 60),
			},
			"action": map[string]any{
				"buttons": buttons,
			},
		},
	}, pwaURL, nil
}

func (a *whatsappCloudAdapter) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal whatsapp interactive buttons payload: %w", err)
	}
	return &RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  tierInlineButtons,
		Dialect:               "whatsapp_interactive_buttons",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *whatsappCloudAdapter) Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error) {
	if resolveUpdateMessageID(params) != "" {
		return nil, fmt.Errorf("%w: whatsapp-cloud does not support in-place message update", errInvalidOutbound)
	}
	a.mu.RLock()
	accessToken := a.accessToken
	phoneNumberID := a.phoneNumberID
	apiBase := a.apiBaseURL
	defaultTo := a.defaultRecipient
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	recipient := strings.TrimSpace(params.Target)
	if recipient == "" {
		recipient = defaultTo
	}

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var pwaURL string
		var err error
		bodyMap, pwaURL, err = a.buildCardPayload(params.Card)
		if err != nil {
			return nil, err
		}
		rawCard, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, fmt.Errorf("marshal whatsapp interactive buttons payload: %w", err)
		}
		rendered = &RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  tierInlineButtons,
			Dialect:               "whatsapp_interactive_buttons",
			CardID:                params.Card.CardID,
			MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
			NativePayload:         rawCard,
			Text:                  params.Card.FallbackText,
			FallbackURL:           pwaURL,
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.outbound")
		}
		bodyMap = map[string]any{
			"messaging_product": "whatsapp",
			"recipient_type":    "individual",
			"type":              "text",
			"text":              map[string]any{"body": params.Text},
		}
	}
	if recipient != "" {
		bodyMap["to"] = recipient
	}
	if strings.TrimSpace(params.ReplyTo) != "" {
		bodyMap["context"] = map[string]any{"message_id": strings.TrimSpace(params.ReplyTo)}
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: fmt.Sprintf("wamid:dryrun:%d", now.UnixNano()),
			DeliveryID:        params.DeliveryID,
			Adapter:           a.AdapterKey(),
			DryRun:            true,
			Rendered:          rendered,
		}, nil
	}

	if accessToken == "" || phoneNumberID == "" {
		return nil, errors.New("whatsapp-cloud send requires access_token and phone_number_id (or dry_run)")
	}
	endpoint := strings.TrimRight(apiBase, "/") + "/" + url.PathEscape(phoneNumberID) + "/messages"
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	status, respBody, err := postJSON(ctx, client, endpoint, accessToken, payload)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("wamid:%d", now.UnixNano())
	var resp struct {
		Error *struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if json.Unmarshal(respBody, &resp) == nil {
		if resp.Error != nil && (resp.Error.Code != 0 || strings.TrimSpace(resp.Error.Message) != "") {
			return nil, fmt.Errorf("whatsapp-cloud api error %d: %s", resp.Error.Code, truncateErrorSnippet([]byte(resp.Error.Message), maxErrorBodySnippetBytes, accessToken))
		}
		if len(resp.Messages) > 0 && resp.Messages[0].ID != "" {
			extID = resp.Messages[0].ID
		}
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: extID,
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *whatsappCloudAdapter) ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error) {
	items, err := a.ParseWebhookBatch(headers, body)
	if err != nil {
		return nil, err
	}
	return &items[0], nil
}

func (a *whatsappCloudAdapter) ParseWebhookBatch(headers map[string]string, body []byte) ([]InboundParams, error) {
	a.mu.RLock()
	appSecret := a.appSecret
	a.mu.RUnlock()
	if shouldVerifyProviderSig(headers, appSecret, "X-Hub-Signature-256") {
		sig := headerCI(headers, "X-Hub-Signature-256")
		if !strings.HasPrefix(sig, "sha256=") {
			return nil, fmt.Errorf("%w: missing or invalid X-Hub-Signature-256", errUnauthorizedWebhook)
		}
		mac := hmac.New(sha256.New, []byte(appSecret))
		mac.Write(body)
		expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return nil, fmt.Errorf("%w: invalid X-Hub-Signature-256", errUnauthorizedWebhook)
		}
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty whatsapp-cloud webhook body")
	}

	var webhook struct {
		Object string `json:"object"`
		Entry  []struct {
			ID      string `json:"id"`
			Changes []struct {
				Field string `json:"field"`
				Value struct {
					Contacts []struct {
						WaID    string `json:"wa_id"`
						Profile struct {
							Name string `json:"name"`
						} `json:"profile"`
					} `json:"contacts"`
					Messages []struct {
						From      string `json:"from"`
						ID        string `json:"id"`
						Timestamp string `json:"timestamp"`
						Type      string `json:"type"`
						Text      *struct {
							Body string `json:"body"`
						} `json:"text"`
						Interactive *struct {
							Type        string `json:"type"`
							ButtonReply *struct {
								ID    string `json:"id"`
								Title string `json:"title"`
							} `json:"button_reply"`
							ListReply *struct {
								ID    string `json:"id"`
								Title string `json:"title"`
							} `json:"list_reply"`
						} `json:"interactive"`
					} `json:"messages"`
				} `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(trimmed, &webhook); err != nil {
		return nil, fmt.Errorf("parse whatsapp-cloud webhook JSON: %w", err)
	}

	var items []InboundParams
	for _, entry := range webhook.Entry {
		for _, ch := range entry.Changes {
			for _, msg := range ch.Value.Messages {
				contactName := ""
				for _, c := range ch.Value.Contacts {
					if c.WaID == msg.From || contactName == "" {
						contactName = c.Profile.Name
						if c.WaID == msg.From {
							break
						}
					}
				}

				if msg.Type == "interactive" && msg.Interactive != nil {
					var replyID string
					if msg.Interactive.ButtonReply != nil {
						replyID = strings.TrimSpace(msg.Interactive.ButtonReply.ID)
					} else if msg.Interactive.ListReply != nil {
						replyID = strings.TrimSpace(msg.Interactive.ListReply.ID)
					}
					if err := validateCallbackToken(replyID); err != nil {
						return nil, err
					}
					items = append(items, InboundParams{
						ChannelID:        a.AdapterKey(),
						ExternalThreadID: msg.From,
						ExternalUserID:   "whatsapp_cloud:" + msg.From,
						SenderName:       contactName,
						Text:             replyID,
						RawEvent:         buildRawEventWithMsgID("card_action", a.AdapterKey(), replyID, "", "", msg.ID, msg.ID, trimmed),
					})
					continue
				}

				if msg.Type == "text" && msg.Text != nil && strings.TrimSpace(msg.Text.Body) != "" {
					items = append(items, InboundParams{
						ChannelID:        a.AdapterKey(),
						ExternalThreadID: msg.From,
						ExternalUserID:   "whatsapp_cloud:" + msg.From,
						SenderName:       contactName,
						Text:             strings.TrimSpace(msg.Text.Body),
						RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", msg.ID, msg.ID, trimmed),
					})
				}
			}
		}
	}

	if len(items) == 0 {
		return nil, errors.New("whatsapp-cloud webhook contains neither interactive reply nor text message")
	}
	return items, nil
}

// ============================================================================
// 7. Microsoft Teams Adapter (Bot Framework + Adaptive Cards 1.5)
// ============================================================================

type teamsAdapter struct {
	mu                    sync.RWMutex
	appID                 string
	appPassword           string
	tenantID              string
	tokenURL              string
	accessToken           string
	outgoingWebhookSecret string
	webhookURL            string
	serviceURL            string
	defaultConversationID string
	pwaBaseURL            string
	dryRun                bool

	tokenMu           sync.Mutex
	cachedToken       string
	cachedTokenExpiry time.Time
}

func (a *teamsAdapter) AdapterKey() string { return "teams" }
func (a *teamsAdapter) Slug() string       { return "channel-teams" }
func (a *teamsAdapter) Driver() string     { return "teams" }
func (a *teamsAdapter) Capabilities() []string {
	return []string{"reverse_ws", "jsonrpc_2_0", "native_card", "teams_adaptive_card_1_5", "buttons", "update", "callback_token_32b"}
}

func (a *teamsAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appID = stringFromConfig(cfg, "app_id")
	a.appPassword = stringFromConfig(cfg, "app_password")
	a.tenantID = stringFromConfig(cfg, "tenant_id")
	a.tokenURL = stringFromConfig(cfg, "token_url")
	a.accessToken = stringFromConfig(cfg, "access_token")
	a.outgoingWebhookSecret = stringFromConfig(cfg, "outgoing_webhook_secret", "webhook_secret")
	a.webhookURL = stringFromConfig(cfg, "webhook_url")
	if svc := stringFromConfig(cfg, "service_url"); svc != "" {
		a.serviceURL = svc
	}
	if a.serviceURL == "" {
		a.serviceURL = "https://smba.trafficmanager.net/teams"
	}
	a.defaultConversationID = stringFromConfig(cfg, "default_conversation_id")
	a.pwaBaseURL = stringFromConfig(cfg, "pwa_base_url")
	a.dryRun = boolFromConfig(cfg, "dry_run")

	a.tokenMu.Lock()
	a.cachedToken = ""
	a.cachedTokenExpiry = time.Time{}
	a.tokenMu.Unlock()
	return nil
}

func (a *teamsAdapter) HasWebhookSecret() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.outgoingWebhookSecret != ""
}

func (a *teamsAdapter) fetchBotFrameworkToken(ctx context.Context, client *http.Client, appID, appPassword, tenantID, tokenURL string) (string, error) {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()
	now := time.Now().UTC()
	if a.cachedToken != "" && now.Before(a.cachedTokenExpiry) {
		return a.cachedToken, nil
	}
	safeClient := ensureSafeHTTPClient(client)
	endpoint := strings.TrimSpace(tokenURL)
	if endpoint == "" {
		tenant := strings.TrimSpace(tenantID)
		if tenant == "" {
			tenant = "botframework.com"
		}
		endpoint = fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", url.PathEscape(tenant))
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {appID},
		"client_secret": {appPassword},
		"scope":         {"https://api.botframework.com/.default"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("teams oauth2 build request: %w", sanitizeHTTPError(err, appPassword))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := safeClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("teams oauth2 token exchange: %w", sanitizeHTTPError(err, appPassword))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamRespBytes))
	if err != nil {
		return "", fmt.Errorf("teams oauth2 read response: %w", sanitizeHTTPError(err, appPassword))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("teams oauth2 token endpoint returned HTTP %d: %s", resp.StatusCode, truncateErrorSnippet(body, maxErrorBodySnippetBytes, appPassword))
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tokResp); err != nil || strings.TrimSpace(tokResp.AccessToken) == "" {
		return "", fmt.Errorf("teams oauth2 response missing access_token")
	}
	ttl := time.Duration(tokResp.ExpiresIn) * time.Second
	if ttl > 60*time.Second {
		ttl -= 60 * time.Second
	} else if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	a.cachedToken = strings.TrimSpace(tokResp.AccessToken)
	a.cachedTokenExpiry = now.Add(ttl)
	return a.cachedToken, nil
}

func (a *teamsAdapter) buildCardPayload(card *extsdk.AbstractCardIR) (map[string]any, string, error) {
	if err := card.Validate(); err != nil {
		return nil, "", err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	pwaURL := resolveFallbackURL(card, pwaBase)

	bodyItems := make([]map[string]any, 0, len(card.Sections)*2+2)
	bodyItems = append(bodyItems, map[string]any{
		"type":   "TextBlock",
		"text":   card.Title,
		"weight": "Bolder",
		"size":   "Medium",
		"wrap":   true,
	})
	summaryTrim := strings.TrimSpace(card.Summary)
	if summaryTrim != "" {
		bodyItems = append(bodyItems, map[string]any{
			"type": "TextBlock",
			"text": summaryTrim,
			"wrap": true,
		})
	}
	for _, sec := range card.Sections {
		if heading := strings.TrimSpace(sec.Heading); heading != "" {
			bodyItems = append(bodyItems, map[string]any{
				"type":    "TextBlock",
				"text":    heading,
				"weight":  "Bolder",
				"spacing": "Medium",
				"wrap":    true,
			})
		}
		if md := strings.TrimSpace(sec.Markdown); md != "" && md != summaryTrim {
			bodyItems = append(bodyItems, map[string]any{
				"type": "TextBlock",
				"text": md,
				"wrap": true,
			})
		}
		if len(sec.Fields) > 0 {
			facts := make([]map[string]any, 0, len(sec.Fields))
			for _, k := range sortedKeys(sec.Fields) {
				facts = append(facts, map[string]any{
					"title": k,
					"value": sec.Fields[k],
				})
			}
			bodyItems = append(bodyItems, map[string]any{
				"type":  "FactSet",
				"facts": facts,
			})
		}
	}

	actions := make([]map[string]any, 0, len(card.Actions)+1)
	for _, act := range card.Actions {
		btn := map[string]any{
			"type":  "Action.Submit",
			"title": act.Label,
			"data": map[string]any{
				"action_id":      act.ID,
				"card_id":        card.CardID,
				"callback_token": act.CallbackToken,
			},
		}
		switch act.Style {
		case "primary":
			btn["style"] = "positive"
		case "danger":
			btn["style"] = "destructive"
		}
		actions = append(actions, btn)
	}
	if pwaURL != "" {
		actions = append(actions, map[string]any{
			"type":  "Action.OpenUrl",
			"title": "Open in FDBase PWA",
			"url":   pwaURL,
		})
	}

	adaptiveCard := map[string]any{
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"type":    "AdaptiveCard",
		"version": "1.5",
		"body":    bodyItems,
		"actions": actions,
	}

	return map[string]any{
		"type": "message",
		"text": card.FallbackText,
		"attachments": []map[string]any{
			{
				"contentType": "application/vnd.microsoft.card.adaptive",
				"contentUrl":  nil,
				"content":     adaptiveCard,
			},
		},
	}, pwaURL, nil
}

func (a *teamsAdapter) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal teams adaptive card payload: %w", err)
	}
	return &RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  tierNativeCard,
		Dialect:               "teams_adaptive_card_1_5",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *teamsAdapter) Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error) {
	a.mu.RLock()
	webhookURL := a.webhookURL
	serviceURL := a.serviceURL
	appID := a.appID
	appPassword := a.appPassword
	tenantID := a.tenantID
	tokenURL := a.tokenURL
	accessToken := a.accessToken
	defaultConv := a.defaultConversationID
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	convID := strings.TrimSpace(params.Target)
	if convID == "" {
		convID = defaultConv
	}
	updateMsgID := resolveUpdateMessageID(params)
	isUpdate := updateMsgID != ""

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var pwaURL string
		var err error
		bodyMap, pwaURL, err = a.buildCardPayload(params.Card)
		if err != nil {
			return nil, err
		}
		rawCard, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, fmt.Errorf("marshal teams adaptive card payload: %w", err)
		}
		rendered = &RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  tierNativeCard,
			Dialect:               "teams_adaptive_card_1_5",
			CardID:                params.Card.CardID,
			MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
			NativePayload:         rawCard,
			Text:                  params.Card.FallbackText,
			FallbackURL:           pwaURL,
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.outbound")
		}
		bodyMap = map[string]any{
			"type": "message",
			"text": params.Text,
		}
	}
	if isUpdate {
		bodyMap["id"] = updateMsgID
	} else if strings.TrimSpace(params.ReplyTo) != "" {
		bodyMap["replyToId"] = strings.TrimSpace(params.ReplyTo)
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("teams:dryrun:%d", now.UnixNano())
		if isUpdate {
			extID = updateMsgID
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: extID,
			DeliveryID:        params.DeliveryID,
			Adapter:           a.AdapterKey(),
			DryRun:            true,
			Updated:           isUpdate,
			Rendered:          rendered,
		}, nil
	}

	method := http.MethodPost
	endpoint := webhookURL
	token := ""
	if isUpdate {
		method = http.MethodPut
		if serviceURL == "" || convID == "" {
			return nil, errors.New("teams update requires service_url + target conversation (or dry_run)")
		}
		switch {
		case accessToken != "":
			token = accessToken
		case appID != "" && appPassword != "":
			var err error
			token, err = a.fetchBotFrameworkToken(ctx, client, appID, appPassword, tenantID, tokenURL)
			if err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("teams update requires access_token or app_id + app_password for Entra OAuth2 token exchange (or dry_run)")
		}
		endpoint = strings.TrimRight(serviceURL, "/") + "/v3/conversations/" + url.PathEscape(convID) + "/activities/" + url.PathEscape(updateMsgID)
	} else if endpoint == "" {
		if serviceURL == "" || convID == "" {
			return nil, errors.New("teams send requires webhook_url or service_url + target conversation (or dry_run)")
		}
		switch {
		case accessToken != "":
			token = accessToken
		case appID != "" && appPassword != "":
			var err error
			token, err = a.fetchBotFrameworkToken(ctx, client, appID, appPassword, tenantID, tokenURL)
			if err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("teams send requires webhook_url, access_token, or app_id + app_password for Entra OAuth2 token exchange (or dry_run)")
		}
		endpoint = strings.TrimRight(serviceURL, "/") + "/v3/conversations/" + url.PathEscape(convID) + "/activities"
	}

	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	status, respBody, err := doJSONSecure(ctx, client, method, endpoint, bearerTokenToHeader(token), nil, payload, token, webhookURL)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("teams:%d", now.UnixNano())
	if isUpdate {
		extID = updateMsgID
	}
	var parsed struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(respBody, &parsed) == nil && parsed.ID != "" {
		extID = parsed.ID
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: extID,
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		Updated:           isUpdate,
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *teamsAdapter) ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error) {
	a.mu.RLock()
	webhookSecret := a.outgoingWebhookSecret
	hasAppPassword := a.appPassword != ""
	a.mu.RUnlock()
	if webhookSecret == "" && hasAppPassword && (headers == nil || headers[internalModeBVerifiedKey] != "1") {
		return nil, fmt.Errorf("%w: teams inbound webhook requires outgoing_webhook_secret/webhook_secret (not raw app_password) or Mode B HMAC", errUnauthorizedWebhook)
	}
	if shouldVerifyProviderSig(headers, webhookSecret, "Authorization", "X-Teams-Signature") {
		authHdr := headerCI(headers, "Authorization")
		teamsSig := headerCI(headers, "X-Teams-Signature")
		verified := false
		if len(authHdr) > 5 && strings.EqualFold(authHdr[:5], "HMAC ") {
			// Microsoft Teams Outgoing Webhooks base64-encode the shared secret; decode it to obtain the raw HMAC-SHA256 key bytes.
			keyBytes, decErr := base64.StdEncoding.DecodeString(webhookSecret)
			if decErr == nil && len(keyBytes) > 0 {
				mac := hmac.New(sha256.New, keyBytes)
				mac.Write(body)
				expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
				verified = hmac.Equal([]byte(expected), []byte(strings.TrimSpace(authHdr[5:])))
			}
		} else if strings.HasPrefix(teamsSig, "sha256=") {
			mac := hmac.New(sha256.New, []byte(webhookSecret))
			mac.Write(body)
			expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
			verified = hmac.Equal([]byte(expected), []byte(teamsSig))
		}
		if !verified {
			return nil, fmt.Errorf("%w: invalid Teams HMAC signature", errUnauthorizedWebhook)
		}
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty teams activity body")
	}

	var activity struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		ReplyToID string `json:"replyToId"`
		Name      string `json:"name"`
		Text      string `json:"text"`
		From      struct {
			ID          string `json:"id"`
			AADObjectID string `json:"aadObjectId"`
			Name        string `json:"name"`
		} `json:"from"`
		Conversation struct {
			ID string `json:"id"`
		} `json:"conversation"`
		Value *struct {
			ActionID      string `json:"action_id"`
			CardID        string `json:"card_id"`
			CallbackToken string `json:"callback_token"`
			Action        *struct {
				Data struct {
					ActionID      string `json:"action_id"`
					CardID        string `json:"card_id"`
					CallbackToken string `json:"callback_token"`
				} `json:"data"`
			} `json:"action"`
		} `json:"value"`
	}
	if err := json.Unmarshal(trimmed, &activity); err != nil {
		return nil, fmt.Errorf("parse teams activity JSON: %w", err)
	}

	actorID := strings.TrimSpace(activity.From.AADObjectID)
	if actorID == "" {
		actorID = strings.TrimSpace(activity.From.ID)
	}

	if activity.Value != nil {
		cbToken := strings.TrimSpace(activity.Value.CallbackToken)
		actionID := strings.TrimSpace(activity.Value.ActionID)
		cardID := strings.TrimSpace(activity.Value.CardID)
		if cbToken == "" && activity.Value.Action != nil {
			cbToken = strings.TrimSpace(activity.Value.Action.Data.CallbackToken)
			if actionID == "" {
				actionID = strings.TrimSpace(activity.Value.Action.Data.ActionID)
			}
			if cardID == "" {
				cardID = strings.TrimSpace(activity.Value.Action.Data.CardID)
			}
		}
		if cbToken != "" {
			if err := validateCallbackToken(cbToken); err != nil {
				return nil, err
			}
			extMsgID := strings.TrimSpace(activity.ReplyToID)
			if extMsgID == "" {
				extMsgID = activity.ID
			}
			return &InboundParams{
				ChannelID:        a.AdapterKey(),
				ExternalThreadID: activity.Conversation.ID,
				ExternalUserID:   "teams:" + actorID,
				SenderName:       activity.From.Name,
				Text:             cbToken,
				RawEvent:         buildRawEventWithMsgID("card_action", a.AdapterKey(), cbToken, cardID, actionID, activity.ID, extMsgID, trimmed),
			}, nil
		}
	}

	if strings.EqualFold(activity.Type, "message") {
		cleanText := stripTeamsAtMentions(activity.Text)
		if cleanText != "" {
			return &InboundParams{
				ChannelID:        a.AdapterKey(),
				ExternalThreadID: activity.Conversation.ID,
				ExternalUserID:   "teams:" + actorID,
				SenderName:       activity.From.Name,
				Text:             cleanText,
				RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", activity.ID, activity.ID, trimmed),
			}, nil
		}
	}

	return nil, errors.New("teams activity contains neither Adaptive Card Action.Submit nor text message")
}
