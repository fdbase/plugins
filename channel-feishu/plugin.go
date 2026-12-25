package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultFeishuSlug            = "channel-feishu"
	defaultFeishuOpenAPIBase     = "https://open.feishu.cn/open-apis"
	feishuTokenRefreshMargin     = 60 * time.Second
	defaultFeishuReplayWindowSec = int64(300) // ±5 minutes

	MethodChannelInbound  = "channel.inbound"
	MethodChannelOutbound = "channel.outbound"
	MethodChannelUpdate   = "channel.update"
	MethodChannelHealth   = "channel.health"
)

// ErrFeishuSignatureInvalid is returned when X-Lark-Signature or verification_token check fails.
var ErrFeishuSignatureInvalid = errors.New("channel-feishu: invalid feishu callback signature")

// Config configures the standalone Feishu/Lark IM channel sidecar.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	WebhookListen     string
	HeartbeatInterval time.Duration

	AppID             string
	AppSecret         string
	VerificationToken string
	EncryptKey        string
	APIBaseURL        string
	DefaultReceiveID  string
	PWABaseURL        string
	DryRun            bool

	HTTPClient      *http.Client
	AllowCustomBase bool // test seam for httptest loopback servers
	Now             func() time.Time
}

// OutboundParams is dispatched by control plane via `channel.outbound` or `channel.update`.
type OutboundParams struct {
	DeliveryID        string                 `json:"delivery_id,omitempty"`
	ChannelID         string                 `json:"channel_id,omitempty"`
	Target            string                 `json:"target,omitempty"`
	Text              string                 `json:"text,omitempty"`
	RichPost          map[string]any         `json:"rich_post,omitempty"`
	Card              *extsdk.AbstractCardIR `json:"card,omitempty"`
	ReplyTo           string                 `json:"reply_to,omitempty"`
	UpdateMessageID   string                 `json:"update_message_id,omitempty"`
	ExternalMessageID string                 `json:"external_message_id,omitempty"`
	Update            bool                   `json:"update,omitempty"`
	DryRun            *bool                  `json:"dry_run,omitempty"`
}

// RenderCardResult holds the Feishu Interactive Card 2.0 rendered payload.
type RenderCardResult struct {
	Adapter               string          `json:"adapter"`
	Tier                  string          `json:"tier"`
	Dialect               string          `json:"dialect"`
	CardID                string          `json:"card_id"`
	MaxCallbackTokenBytes int             `json:"max_callback_token_bytes"`
	NativePayload         json.RawMessage `json:"native_payload"`
	Text                  string          `json:"text"`
	FallbackURL           string          `json:"fallback_url,omitempty"`
}

// OutboundResult is returned for `channel.outbound` and `channel.update`.
type OutboundResult struct {
	OK                bool              `json:"ok"`
	ExternalMessageID string            `json:"external_message_id"`
	DeliveryID        string            `json:"delivery_id,omitempty"`
	Adapter           string            `json:"adapter,omitempty"`
	DryRun            bool              `json:"dry_run,omitempty"`
	Updated           bool              `json:"updated,omitempty"`
	Rendered          *RenderCardResult `json:"rendered,omitempty"`
}

// InboundParams is forwarded to control plane via `channel.inbound`.
type InboundParams struct {
	ChannelID        string          `json:"channel_id"`
	ExternalThreadID string          `json:"external_thread_id"`
	ExternalUserID   string          `json:"external_user_id"`
	SenderName       string          `json:"sender_name,omitempty"`
	Text             string          `json:"text"`
	RawEvent         json.RawMessage `json:"raw_event,omitempty"`
}

type rawEventEnvelope struct {
	EventType         string          `json:"event_type"`
	Adapter           string          `json:"adapter"`
	CallbackToken     string          `json:"callback_token,omitempty"`
	CardID            string          `json:"card_id,omitempty"`
	ActionID          string          `json:"action_id,omitempty"`
	DeliveryID        string          `json:"delivery_id,omitempty"`
	ExternalMessageID string          `json:"external_message_id,omitempty"`
	IsGroup           bool            `json:"is_group,omitempty"`
	Payload           json.RawMessage `json:"payload,omitempty"`
}

// ChallengeResponse represents a Feishu url_verification handshake response.
type ChallengeResponse struct {
	Challenge string `json:"challenge"`
}

// Plugin implements the standalone Feishu/Lark IM channel sidecar over ext/wire v2.
type Plugin struct {
	cfg        Config
	manifest   *extsdk.Manifest
	manifestV2 *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	nowFn      func() time.Time

	tokenMu        sync.Mutex
	cachedToken    string
	tokenExpiresAt time.Time
}

// NewPlugin validates the embedded manifest and constructs a Feishu channel sidecar.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifest(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded channel-feishu manifest: %w", err)
	}
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportReverseWS)
	}
	if strings.TrimSpace(cfg.APIBaseURL) == "" {
		cfg.APIBaseURL = defaultFeishuOpenAPIBase
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}

	mCopy := *m
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	if cfg.Endpoint != "" {
		mCopy.Runtime.Endpoint = cfg.Endpoint
	}
	mv2 := extsdk.FromManifestV1(&mCopy)
	switch cfg.Transport {
	case string(extsdk.TransportUnixSocket):
		mv2.Runtime.Transport = extsdk.TransportUnixSocket
	case string(extsdk.TransportStreamableHTTP):
		mv2.Runtime.Transport = extsdk.TransportStreamableHTTP
	default:
		mv2.Runtime.Transport = extsdk.TransportReverseWS
	}

	hc := newHardenedHTTPClient(cfg.AllowCustomBase, mCopy.Permissions.EgressDomains, cfg.HTTPClient)

	p := &Plugin{
		cfg:        cfg,
		manifest:   &mCopy,
		manifestV2: mv2,
		httpClient: hc,
		nowFn:      cfg.Now,
	}

	p.client = wireclient.New(wireclient.Config{
		Slug:              cfg.Slug,
		Version:           cfg.Version,
		Transport:         cfg.Transport,
		Endpoint:          cfg.Endpoint,
		SocketPath:        cfg.SocketPath,
		Token:             cfg.Token,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Manifest:          mv2,
		Capabilities: []string{
			MethodChannelOutbound,
			MethodChannelUpdate,
			MethodChannelHealth,
			MethodChannelInbound,
			wireclient.MethodPluginHealth,
		},
		Metadata: map[string]string{
			"driver": "feishu",
		},
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "channel-feishu sidecar ready",
			CheckedAt: p.now(),
		}
	}).HandleMethod(MethodChannelOutbound, p.handleOutboundRPC).
		HandleMethod(MethodChannelUpdate, p.handleUpdateRPC).
		HandleMethod(MethodChannelHealth, p.handleChannelHealthRPC)

	return p, nil
}

// Run starts the ext/wire v2 sidecar session and optional webhook HTTP server.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()

	var srv *http.Server
	if strings.TrimSpace(p.cfg.WebhookListen) != "" {
		srv = &http.Server{
			Addr:              strings.TrimSpace(p.cfg.WebhookListen),
			Handler:           p.WebhookHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
		go func() {
			_ = srv.ListenAndServe()
		}()
	}

	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases idle HTTP connections.
func (p *Plugin) Close() {
	if p.httpClient != nil {
		p.httpClient.CloseIdleConnections()
	}
}

// Dispatch exposes direct JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

// SetClock overrides the clock used for token cache expiration and webhook replay checks.
func (p *Plugin) SetClock(nowFn func() time.Time) {
	if nowFn != nil {
		p.tokenMu.Lock()
		p.nowFn = nowFn
		p.tokenMu.Unlock()
	}
}

func (p *Plugin) now() time.Time {
	p.tokenMu.Lock()
	fn := p.nowFn
	p.tokenMu.Unlock()
	if fn == nil {
		return time.Now().UTC()
	}
	return fn()
}

// InvalidateToken clears the cached tenant_access_token.
func (p *Plugin) InvalidateToken() {
	p.tokenMu.Lock()
	p.cachedToken = ""
	p.tokenExpiresAt = time.Time{}
	p.tokenMu.Unlock()
}

func (p *Plugin) secretsLocked() []string {
	return []string{p.cfg.AppSecret, p.cfg.VerificationToken, p.cfg.EncryptKey, p.cfg.Token, p.cachedToken}
}

func (p *Plugin) secrets() []string {
	p.tokenMu.Lock()
	tok := p.cachedToken
	p.tokenMu.Unlock()
	return []string{p.cfg.AppSecret, p.cfg.VerificationToken, p.cfg.EncryptKey, p.cfg.Token, tok}
}

func (p *Plugin) apiURL(subpath string) (string, error) {
	base, err := validateBaseURL(p.cfg.APIBaseURL, p.cfg.AllowCustomBase, p.manifest.Permissions.EgressDomains, "feishu api_base_url")
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(base, "/open-apis") {
		base += "/open-apis"
	}
	return base + "/" + strings.TrimPrefix(subpath, "/"), nil
}

// TenantAccessToken fetches and caches a Feishu tenant_access_token via
// POST /open-apis/auth/v3/tenant_access_token/internal.
func (p *Plugin) TenantAccessToken(ctx context.Context) (string, error) {
	p.tokenMu.Lock()
	defer p.tokenMu.Unlock()

	now := p.nowFn()
	if p.cachedToken != "" && now.Add(feishuTokenRefreshMargin).Before(p.tokenExpiresAt) {
		return p.cachedToken, nil
	}
	if strings.TrimSpace(p.cfg.AppID) == "" || strings.TrimSpace(p.cfg.AppSecret) == "" {
		return "", errors.New("channel-feishu: app_id and app_secret are required")
	}

	endpoint, err := p.apiURL("auth/v3/tenant_access_token/internal")
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]string{
		"app_id":     strings.TrimSpace(p.cfg.AppID),
		"app_secret": strings.TrimSpace(p.cfg.AppSecret),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", errors.New(scrubSecrets(err.Error(), p.secretsLocked()...))
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("feishu request tenant_access_token: %s", scrubSecrets(err.Error(), p.secretsLocked()...))
	}
	defer resp.Body.Close()

	raw, err := readBoundedBody(resp.Body, maxFeishuRespBytes)
	if err != nil {
		return "", fmt.Errorf("feishu read tenant_access_token: %s", scrubSecrets(err.Error(), p.secretsLocked()...))
	}
	var out struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int64  `json:"expire"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("feishu decode tenant_access_token: %s", scrubSecrets(err.Error(), p.secretsLocked()...))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.Code != 0 || strings.TrimSpace(out.TenantAccessToken) == "" {
		return "", fmt.Errorf("feishu auth failed (http=%d code=%d msg=%s)", resp.StatusCode, out.Code, scrubSecrets(out.Msg, p.secretsLocked()...))
	}

	ttl := time.Duration(out.Expire) * time.Second
	if ttl <= 0 {
		ttl = 7200 * time.Second
	}
	p.cachedToken = out.TenantAccessToken
	p.tokenExpiresAt = now.Add(ttl)
	return p.cachedToken, nil
}

// RenderCard renders an AbstractCardIR into a Feishu Interactive Card 2.0 JSON payload.
func (p *Plugin) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	if card == nil {
		return nil, errors.New("channel-feishu: card is nil")
	}
	if err := card.Validate(); err != nil {
		return nil, err
	}
	pwaURL := resolveFallbackURL(card, p.cfg.PWABaseURL)

	elements := make([]map[string]any, 0, len(card.Sections)*2+3)
	if strings.TrimSpace(card.Summary) != "" {
		elements = append(elements, map[string]any{"tag": "markdown", "content": card.Summary})
	}
	for _, sec := range card.Sections {
		var secLines []string
		if h := strings.TrimSpace(sec.Heading); h != "" {
			secLines = append(secLines, "**"+h+"**")
		}
		if md := strings.TrimSpace(sec.Markdown); md != "" && md != strings.TrimSpace(card.Summary) {
			secLines = append(secLines, md)
		}
		for _, k := range sortedKeys(sec.Fields) {
			secLines = append(secLines, fmt.Sprintf("- **%s**: %s", k, sec.Fields[k]))
		}
		if len(secLines) > 0 {
			elements = append(elements, map[string]any{"tag": "markdown", "content": strings.Join(secLines, "\n")})
		}
	}
	if len(card.Actions) > 0 {
		btns := make([]map[string]any, 0, len(card.Actions))
		for _, act := range card.Actions {
			if err := validateCallbackToken(act.CallbackToken); err != nil {
				return nil, err
			}
			btnType := "default"
			if act.Style == "primary" || act.Style == "danger" {
				btnType = act.Style
			}
			btns = append(btns, map[string]any{
				"tag":  "button",
				"type": btnType,
				"text": map[string]any{"tag": "plain_text", "content": act.Label},
				"value": map[string]any{
					"card_id":        card.CardID,
					"action_id":      act.ID,
					"callback_token": act.CallbackToken,
				},
			})
		}
		elements = append(elements, map[string]any{"tag": "action", "actions": btns})
	}
	if pwaURL != "" {
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": fmt.Sprintf("[Open in FDBase PWA](%s)", pwaURL),
		})
	}

	template := "blue"
	if len(card.Actions) == 0 {
		template = "grey"
	}
	raw, err := json.Marshal(map[string]any{
		"schema": "2.0",
		"config": map[string]any{"wide_screen_mode": true, "update_multi": true},
		"header": map[string]any{
			"template": template,
			"title":    map[string]any{"tag": "plain_text", "content": card.Title},
		},
		"body": map[string]any{"elements": elements},
	})
	if err != nil {
		return nil, fmt.Errorf("channel-feishu: marshal card: %w", err)
	}
	return &RenderCardResult{
		Adapter:               "feishu",
		Tier:                  "native_card",
		Dialect:               "feishu",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

// Send dispatches a text, rich-text (post), or interactive card message (or patches an existing card).
func (p *Plugin) Send(ctx context.Context, params OutboundParams) (*OutboundResult, error) {
	dryRun := p.cfg.DryRun
	if params.DryRun != nil {
		dryRun = *params.DryRun
	}

	var rendered *RenderCardResult
	if params.Card != nil {
		var err error
		rendered, err = p.RenderCard(params.Card)
		if err != nil {
			return nil, err
		}
	}

	updateID := resolveUpdateMessageID(params)
	if dryRun {
		msgID := updateID
		if msgID == "" {
			msgID = "om_dryrun_" + firstNonEmpty(params.DeliveryID, "feishu")
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: msgID,
			DeliveryID:        params.DeliveryID,
			Adapter:           "feishu",
			DryRun:            true,
			Updated:           updateID != "",
			Rendered:          rendered,
		}, nil
	}

	if updateID != "" {
		if rendered == nil {
			return nil, errors.New("channel-feishu: card is required for update")
		}
		if err := p.PatchInteractiveCard(ctx, updateID, rendered.NativePayload); err != nil {
			return nil, err
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: updateID,
			DeliveryID:        params.DeliveryID,
			Adapter:           "feishu",
			Updated:           true,
			Rendered:          rendered,
		}, nil
	}

	target := firstNonEmpty(params.Target, params.ChannelID, p.cfg.DefaultReceiveID)
	if target == "" {
		return nil, errors.New("channel-feishu: receive_id is required")
	}

	var (
		msgID string
		err   error
	)
	switch {
	case rendered != nil:
		msgID, err = p.sendMessage(ctx, target, "interactive", string(rendered.NativePayload))
	case len(params.RichPost) > 0:
		rawPost, mErr := json.Marshal(params.RichPost)
		if mErr != nil {
			return nil, mErr
		}
		msgID, err = p.sendMessage(ctx, target, "post", string(rawPost))
	default:
		text := strings.TrimSpace(params.Text)
		if text == "" {
			return nil, errors.New("channel-feishu: text, rich_post, or card is required")
		}
		rawText, _ := json.Marshal(map[string]string{"text": text})
		msgID, err = p.sendMessage(ctx, target, "text", string(rawText))
	}
	if err != nil {
		return nil, err
	}

	return &OutboundResult{
		OK:                true,
		ExternalMessageID: msgID,
		DeliveryID:        params.DeliveryID,
		Adapter:           "feishu",
		Rendered:          rendered,
	}, nil
}

func (p *Plugin) sendMessage(ctx context.Context, receiveID, msgType, content string) (string, error) {
	receiveIDType := inferFeishuReceiveIDType(receiveID)
	baseEndpoint, err := p.apiURL("im/v1/messages")
	if err != nil {
		return "", err
	}
	endpoint := baseEndpoint + "?receive_id_type=" + url.QueryEscape(receiveIDType)
	payload, _ := json.Marshal(map[string]any{
		"receive_id": receiveID,
		"msg_type":   msgType,
		"content":    content,
	})

	for attempt := 0; attempt < 2; attempt++ {
		token, err := p.TenantAccessToken(ctx)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return "", errors.New(scrubSecrets(err.Error(), p.secrets()...))
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json; charset=utf-8")

		resp, err := p.httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("feishu send message: %s", scrubSecrets(err.Error(), p.secrets()...))
		}
		raw, readErr := readBoundedBody(resp.Body, maxFeishuRespBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return "", fmt.Errorf("feishu read send response: %s", scrubSecrets(readErr.Error(), p.secrets()...))
		}

		var out struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				MessageID string `json:"message_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", fmt.Errorf("feishu decode send response (http=%d): %s", resp.StatusCode, scrubSecrets(err.Error(), p.secrets()...))
		}
		if isFeishuTokenExpiredCode(out.Code) && attempt == 0 {
			p.InvalidateToken()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.Code != 0 {
			return "", fmt.Errorf("feishu send message failed (http=%d code=%d msg=%s)", resp.StatusCode, out.Code, scrubSecrets(out.Msg, p.secrets()...))
		}
		return out.Data.MessageID, nil
	}
	return "", errors.New("feishu send message failed after token refresh retry")
}

// PatchInteractiveCard updates an existing Interactive Card via PATCH /open-apis/im/v1/messages/<messageID>.
func (p *Plugin) PatchInteractiveCard(ctx context.Context, messageID string, cardJSON json.RawMessage) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return errors.New("channel-feishu: message_id is required")
	}
	endpoint, err := p.apiURL("im/v1/messages/" + url.PathEscape(messageID))
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{"content": string(cardJSON)})

	for attempt := 0; attempt < 2; attempt++ {
		token, err := p.TenantAccessToken(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
		if err != nil {
			return errors.New(scrubSecrets(err.Error(), p.secrets()...))
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json; charset=utf-8")

		resp, err := p.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("feishu patch card: %s", scrubSecrets(err.Error(), p.secrets()...))
		}
		raw, readErr := readBoundedBody(resp.Body, maxFeishuRespBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("feishu read patch response: %s", scrubSecrets(readErr.Error(), p.secrets()...))
		}
		var out struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		_ = json.Unmarshal(raw, &out)
		if isFeishuTokenExpiredCode(out.Code) && attempt == 0 {
			p.InvalidateToken()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.Code != 0 {
			return fmt.Errorf("feishu patch card failed (http=%d code=%d msg=%s)", resp.StatusCode, out.Code, scrubSecrets(out.Msg, p.secrets()...))
		}
		return nil
	}
	return errors.New("feishu patch card failed after token refresh retry")
}

// ComputeFeishuSignature computes hex(SHA256(timestamp + nonce + encryptKey + body)).
func ComputeFeishuSignature(timestamp, nonce, encryptKey string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(timestamp))
	h.Write([]byte(nonce))
	h.Write([]byte(encryptKey))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// VerifyFeishuSignature validates X-Lark-Signature in constant time.
func VerifyFeishuSignature(timestamp, nonce, encryptKey string, body []byte, signature string) error {
	if strings.TrimSpace(encryptKey) == "" {
		return fmt.Errorf("%w: encrypt_key is required", ErrFeishuSignatureInvalid)
	}
	sig := strings.ToLower(strings.TrimSpace(signature))
	if sig == "" || strings.TrimSpace(timestamp) == "" || strings.TrimSpace(nonce) == "" {
		return fmt.Errorf("%w: missing timestamp, nonce, or signature", ErrFeishuSignatureInvalid)
	}
	expected := ComputeFeishuSignature(timestamp, nonce, encryptKey, body)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return fmt.Errorf("%w: signature mismatch", ErrFeishuSignatureInvalid)
	}
	return nil
}

// DecryptFeishuEvent decrypts a Feishu AES-256-CBC base64 encrypted event payload.
func DecryptFeishuEvent(encryptKey, cipherB64 string) ([]byte, error) {
	if strings.TrimSpace(encryptKey) == "" {
		return nil, errors.New("channel-feishu: encrypt_key is required for decryption")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cipherB64))
	if err != nil {
		return nil, fmt.Errorf("channel-feishu: decode base64 encrypt payload: %w", err)
	}
	if len(raw) < aes.BlockSize*2 || len(raw)%aes.BlockSize != 0 {
		return nil, errors.New("channel-feishu: invalid encrypted payload length")
	}
	key := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	iv := raw[:aes.BlockSize]
	ciphertext := raw[aes.BlockSize:]
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)

	pad := int(plain[len(plain)-1])
	if pad <= 0 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errors.New("channel-feishu: invalid PKCS#7 padding")
	}
	for i := len(plain) - pad; i < len(plain); i++ {
		if int(plain[i]) != pad {
			return nil, errors.New("channel-feishu: corrupted PKCS#7 padding")
		}
	}
	return plain[:len(plain)-pad], nil
}

func verifyFeishuReplayTimestamp(tsStr string, now time.Time, windowSec int64) error {
	tsStr = strings.TrimSpace(tsStr)
	if tsStr == "" {
		return fmt.Errorf("%w: missing timestamp", ErrFeishuSignatureInvalid)
	}
	tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: invalid timestamp", ErrFeishuSignatureInvalid)
	}
	if windowSec < 0 {
		return fmt.Errorf("%w: invalid replay window", ErrFeishuSignatureInvalid)
	}
	nowUnix := now.Unix()
	var diff uint64
	if tsUnix < nowUnix {
		diff = uint64(nowUnix) - uint64(tsUnix)
	} else {
		diff = uint64(tsUnix) - uint64(nowUnix)
	}
	if diff > uint64(windowSec) {
		return fmt.Errorf("%w: timestamp outside replay window", ErrFeishuSignatureInvalid)
	}
	return nil
}

// ParseCallback verifies signatures, optionally decrypts encrypted payloads, handles
// url_verification challenges, and parses im.message.receive_v1 / card.action.trigger into InboundParams.
func (p *Plugin) ParseCallback(headers map[string]string, body []byte) (*InboundParams, *ChallengeResponse, error) {
	encKey := strings.TrimSpace(p.cfg.EncryptKey)
	verTok := strings.TrimSpace(p.cfg.VerificationToken)
	if encKey == "" && verTok == "" {
		return nil, nil, fmt.Errorf("%w: encrypt_key or verification_token must be configured", ErrFeishuSignatureInvalid)
	}

	reqTS := headerCI(headers, "X-Lark-Request-Timestamp")
	if encKey != "" {
		if err := verifyFeishuReplayTimestamp(reqTS, p.now(), defaultFeishuReplayWindowSec); err != nil {
			return nil, nil, err
		}
		if err := VerifyFeishuSignature(
			reqTS,
			headerCI(headers, "X-Lark-Request-Nonce"),
			p.cfg.EncryptKey,
			body,
			headerCI(headers, "X-Lark-Signature"),
		); err != nil {
			return nil, nil, err
		}
	} else if strings.TrimSpace(reqTS) != "" {
		if err := verifyFeishuReplayTimestamp(reqTS, p.now(), defaultFeishuReplayWindowSec); err != nil {
			return nil, nil, err
		}
	}

	effectiveBody := body
	var encProbe struct {
		Encrypt string `json:"encrypt"`
	}
	if err := json.Unmarshal(body, &encProbe); err == nil && strings.TrimSpace(encProbe.Encrypt) != "" {
		dec, err := DecryptFeishuEvent(p.cfg.EncryptKey, encProbe.Encrypt)
		if err != nil {
			return nil, nil, err
		}
		effectiveBody = dec
	}

	var env struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Token     string `json:"token"`
		Header    struct {
			EventID   string `json:"event_id"`
			EventType string `json:"event_type"`
			Token     string `json:"token"`
		} `json:"header"`
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(effectiveBody, &env); err != nil {
		return nil, nil, fmt.Errorf("channel-feishu: unmarshal callback: %w", err)
	}

	if expectedTok := strings.TrimSpace(p.cfg.VerificationToken); expectedTok != "" {
		gotTok := firstNonEmpty(env.Header.Token, env.Token)
		if subtle.ConstantTimeCompare([]byte(gotTok), []byte(expectedTok)) != 1 {
			return nil, nil, fmt.Errorf("%w: verification_token mismatch", ErrFeishuSignatureInvalid)
		}
	}

	if env.Type == "url_verification" && strings.TrimSpace(env.Challenge) != "" {
		return nil, &ChallengeResponse{Challenge: env.Challenge}, nil
	}

	switch env.Header.EventType {
	case "card.action.trigger":
		var payload struct {
			Operator struct {
				OpenID string `json:"open_id"`
			} `json:"operator"`
			Action struct {
				Value map[string]string `json:"value"`
			} `json:"action"`
			Context struct {
				OpenMessageID string `json:"open_message_id"`
				OpenChatID    string `json:"open_chat_id"`
			} `json:"context"`
		}
		if err := json.Unmarshal(env.Event, &payload); err != nil {
			return nil, nil, fmt.Errorf("channel-feishu: unmarshal card.action.trigger: %w", err)
		}
		cbTok := strings.TrimSpace(payload.Action.Value["callback_token"])
		if err := validateCallbackToken(cbTok); err != nil {
			return nil, nil, err
		}
		cardID := strings.TrimSpace(payload.Action.Value["card_id"])
		actionID := strings.TrimSpace(payload.Action.Value["action_id"])
		rawEv, _ := json.Marshal(rawEventEnvelope{
			EventType:         "card.action",
			Adapter:           "feishu",
			CallbackToken:     cbTok,
			CardID:            cardID,
			ActionID:          actionID,
			DeliveryID:        env.Header.EventID,
			ExternalMessageID: payload.Context.OpenMessageID,
			Payload:           effectiveBody,
		})
		return &InboundParams{
			ChannelID:        p.cfg.Slug,
			ExternalThreadID: payload.Context.OpenChatID,
			ExternalUserID:   payload.Operator.OpenID,
			Text:             actionID,
			RawEvent:         rawEv,
		}, nil, nil

	case "im.message.receive_v1":
		var payload struct {
			Sender struct {
				SenderID struct {
					OpenID string `json:"open_id"`
				} `json:"sender_id"`
			} `json:"sender"`
			Message struct {
				MessageID   string `json:"message_id"`
				ChatID      string `json:"chat_id"`
				ChatType    string `json:"chat_type"`
				MessageType string `json:"message_type"`
				Content     string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(env.Event, &payload); err != nil {
			return nil, nil, fmt.Errorf("channel-feishu: unmarshal im.message.receive_v1: %w", err)
		}
		text := extractFeishuMessageText(payload.Message.MessageType, payload.Message.Content)
		rawEv, _ := json.Marshal(rawEventEnvelope{
			EventType:         "message.received",
			Adapter:           "feishu",
			DeliveryID:        env.Header.EventID,
			ExternalMessageID: payload.Message.MessageID,
			IsGroup:           payload.Message.ChatType == "group",
			Payload:           effectiveBody,
		})
		return &InboundParams{
			ChannelID:        p.cfg.Slug,
			ExternalThreadID: payload.Message.ChatID,
			ExternalUserID:   payload.Sender.SenderID.OpenID,
			Text:             text,
			RawEvent:         rawEv,
		}, nil, nil

	default:
		return nil, nil, fmt.Errorf("channel-feishu: unsupported event_type %q", env.Header.EventType)
	}
}

// WebhookHandler returns an http.Handler serving /healthz and /webhook for Feishu callbacks.
func (p *Plugin) WebhookHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"slug":    p.cfg.Slug,
			"version": p.cfg.Version,
			"driver":  "feishu",
		})
	})
	mux.HandleFunc("/webhook", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := readBoundedBody(r.Body, maxWebhookBodyBytes)
		if err != nil {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		hdrs := make(map[string]string, len(r.Header))
		for k, v := range r.Header {
			if len(v) > 0 {
				hdrs[k] = v[0]
			}
		}
		inbound, challenge, err := p.ParseCallback(hdrs, body)
		if err != nil {
			if errors.Is(err, ErrFeishuSignatureInvalid) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			http.Error(w, scrubSecrets(err.Error(), p.secrets()...), http.StatusBadRequest)
			return
		}
		if challenge != nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(challenge)
			return
		}
		if inbound != nil && p.client != nil {
			_, _ = p.client.Call(r.Context(), MethodChannelInbound, inbound)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	return mux
}

func (p *Plugin) handleOutboundRPC(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var params OutboundParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.secrets()...)}
	}
	res, err := p.Send(ctx, params)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: scrubSecrets(err.Error(), p.secrets()...)}
	}
	b, _ := json.Marshal(res)
	return b, nil
}

func (p *Plugin) handleUpdateRPC(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var params OutboundParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.secrets()...)}
	}
	params.Update = true
	res, err := p.Send(ctx, params)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: scrubSecrets(err.Error(), p.secrets()...)}
	}
	b, _ := json.Marshal(res)
	return b, nil
}

func (p *Plugin) handleChannelHealthRPC(_ context.Context, _ json.RawMessage) (json.RawMessage, error) {
	b, _ := json.Marshal(map[string]any{
		"ok":        true,
		"slug":      p.cfg.Slug,
		"version":   p.cfg.Version,
		"driver":    "feishu",
		"connected": true,
	})
	return b, nil
}

func extractFeishuMessageText(msgType, content string) string {
	switch strings.ToLower(strings.TrimSpace(msgType)) {
	case "post":
		var postObj struct {
			Title   string `json:"title"`
			Content [][]struct {
				Tag  string `json:"tag"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal([]byte(content), &postObj); err == nil {
			var lines []string
			if t := strings.TrimSpace(postObj.Title); t != "" {
				lines = append(lines, t)
			}
			for _, para := range postObj.Content {
				var sb strings.Builder
				for _, el := range para {
					if el.Text != "" {
						sb.WriteString(el.Text)
					}
				}
				if line := strings.TrimSpace(sb.String()); line != "" {
					lines = append(lines, line)
				}
			}
			if len(lines) > 0 {
				return strings.Join(lines, "\n")
			}
		}
	default:
		var textObj struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(content), &textObj); err == nil && textObj.Text != "" {
			return textObj.Text
		}
	}
	return content
}

func inferFeishuReceiveIDType(receiveID string) string {
	switch {
	case strings.HasPrefix(receiveID, "ou_"):
		return "open_id"
	case strings.HasPrefix(receiveID, "on_"):
		return "union_id"
	case strings.HasPrefix(receiveID, "oc_"):
		return "chat_id"
	case strings.Contains(receiveID, "@"):
		return "email"
	default:
		return "chat_id"
	}
}

func isFeishuTokenExpiredCode(code int) bool {
	return code == 99991663 || code == 99991661 || code == 99991668
}

func validateCallbackToken(token string) error {
	if len(token) == 0 || len(token) > extsdk.MaxCallbackTokenBytes {
		return fmt.Errorf("callback_token length %d must be between 1 and %d bytes", len(token), extsdk.MaxCallbackTokenBytes)
	}
	return nil
}

func resolveUpdateMessageID(params OutboundParams) string {
	if id := strings.TrimSpace(params.UpdateMessageID); id != "" {
		return id
	}
	if id := strings.TrimSpace(params.ExternalMessageID); id != "" {
		return id
	}
	if params.Update {
		return strings.TrimSpace(params.ReplyTo)
	}
	return ""
}

func resolveFallbackURL(card *extsdk.AbstractCardIR, pwaBaseURL string) string {
	raw := strings.TrimSpace(card.FallbackURL)
	base := strings.TrimRight(strings.TrimSpace(pwaBaseURL), "/")
	if raw == "" && base != "" && strings.TrimSpace(card.CardID) != "" {
		return base + "/approvals/" + strings.TrimPrefix(strings.TrimSpace(card.CardID), "apv_")
	}
	if strings.HasPrefix(raw, "/") && base != "" {
		return base + raw
	}
	return raw
}

func headerCI(headers map[string]string, name string) string {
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

func sortedKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
