package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"encoding/xml"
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
	defaultWeComSlug            = "channel-wecom"
	defaultWeComAPIBase         = "https://qyapi.weixin.qq.com"
	wecomTokenRefreshMargin     = 60 * time.Second
	defaultWeComReplayWindowSec = int64(300) // ±5 minutes

	MethodChannelInbound  = "channel.inbound"
	MethodChannelOutbound = "channel.outbound"
	MethodChannelUpdate   = "channel.update"
	MethodChannelHealth   = "channel.health"
)

// Config configures the standalone Enterprise WeChat (WeCom) IM channel sidecar.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	WebhookListen     string
	HeartbeatInterval time.Duration

	CorpID         string
	AgentID        string
	Secret         string
	CallbackToken  string
	EncodingAESKey string
	APIBaseURL     string
	DefaultTarget  string
	PWABaseURL     string
	DryRun         bool

	HTTPClient      *http.Client
	AllowCustomBase bool // test seam for httptest loopback servers
	Now             func() time.Time
}

// OutboundParams is dispatched by control plane via `channel.outbound` or `channel.update`.
type OutboundParams struct {
	DeliveryID        string                 `json:"delivery_id,omitempty"`
	ChannelID         string                 `json:"channel_id,omitempty"`
	Target            string                 `json:"target,omitempty"`
	MsgType           string                 `json:"msg_type,omitempty"` // "text" | "markdown" | "textcard" | "template_card"
	Text              string                 `json:"text,omitempty"`
	Card              *extsdk.AbstractCardIR `json:"card,omitempty"`
	ReplyTo           string                 `json:"reply_to,omitempty"`
	UpdateMessageID   string                 `json:"update_message_id,omitempty"`
	ExternalMessageID string                 `json:"external_message_id,omitempty"`
	Update            bool                   `json:"update,omitempty"`
	DryRun            *bool                  `json:"dry_run,omitempty"`
}

// RenderCardResult holds the WeCom template_card rendered payload.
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
	ResponseCode      string          `json:"response_code,omitempty"`
	Payload           json.RawMessage `json:"payload,omitempty"`
}

// Plugin implements the standalone WeCom IM channel sidecar over ext/wire v2.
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

// NewPlugin validates the embedded manifest and constructs a WeCom channel sidecar.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifest(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded channel-wecom manifest: %w", err)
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
		cfg.APIBaseURL = defaultWeComAPIBase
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
			"driver": "wecom",
		},
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "channel-wecom sidecar ready",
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

	if strings.TrimSpace(p.cfg.WebhookListen) != "" {
		srv := &http.Server{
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

// InvalidateToken clears the cached WeCom access_token.
func (p *Plugin) InvalidateToken() {
	p.tokenMu.Lock()
	p.cachedToken = ""
	p.tokenExpiresAt = time.Time{}
	p.tokenMu.Unlock()
}

func (p *Plugin) secretsLocked() []string {
	return []string{p.cfg.Secret, p.cfg.CallbackToken, p.cfg.EncodingAESKey, p.cfg.Token, p.cachedToken}
}

func (p *Plugin) secrets() []string {
	p.tokenMu.Lock()
	tok := p.cachedToken
	p.tokenMu.Unlock()
	return []string{p.cfg.Secret, p.cfg.CallbackToken, p.cfg.EncodingAESKey, p.cfg.Token, tok}
}

func (p *Plugin) apiURL(subpath string) (string, error) {
	base, err := validateBaseURL(p.cfg.APIBaseURL, p.cfg.AllowCustomBase, p.manifest.Permissions.EgressDomains, "wecom api_base_url")
	if err != nil {
		return "", err
	}
	return base + "/" + strings.TrimPrefix(subpath, "/"), nil
}

// AccessToken fetches and caches a WeCom corp access_token via GET /cgi-bin/gettoken.
func (p *Plugin) AccessToken(ctx context.Context) (string, error) {
	p.tokenMu.Lock()
	defer p.tokenMu.Unlock()

	now := p.nowFn()
	if p.cachedToken != "" && now.Add(wecomTokenRefreshMargin).Before(p.tokenExpiresAt) {
		return p.cachedToken, nil
	}
	if strings.TrimSpace(p.cfg.CorpID) == "" || strings.TrimSpace(p.cfg.Secret) == "" {
		return "", errors.New("channel-wecom: corp_id and secret are required")
	}

	baseURL, err := p.apiURL("cgi-bin/gettoken")
	if err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("corpid", strings.TrimSpace(p.cfg.CorpID))
	q.Set("corpsecret", strings.TrimSpace(p.cfg.Secret))
	endpoint := baseURL + "?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", errors.New(scrubSecrets(err.Error(), p.secretsLocked()...))
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("wecom gettoken request: %s", scrubSecrets(err.Error(), p.secretsLocked()...))
	}
	defer resp.Body.Close()

	raw, err := readBoundedBody(resp.Body, maxWeComRespBytes)
	if err != nil {
		return "", fmt.Errorf("wecom read gettoken response: %s", scrubSecrets(err.Error(), p.secretsLocked()...))
	}
	var out struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("wecom decode gettoken: %s", scrubSecrets(err.Error(), p.secretsLocked()...))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.ErrCode != 0 || strings.TrimSpace(out.AccessToken) == "" {
		return "", fmt.Errorf("wecom gettoken failed (http=%d errcode=%d errmsg=%s)", resp.StatusCode, out.ErrCode, scrubSecrets(out.ErrMsg, p.secretsLocked()...))
	}

	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 7200 * time.Second
	}
	p.cachedToken = out.AccessToken
	p.tokenExpiresAt = now.Add(ttl)
	return p.cachedToken, nil
}

// RenderCard renders an AbstractCardIR into a WeCom button_interaction template_card JSON payload.
func (p *Plugin) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	if card == nil {
		return nil, errors.New("channel-wecom: card is nil")
	}
	if err := card.Validate(); err != nil {
		return nil, err
	}
	pwaURL := resolveFallbackURL(card, p.cfg.PWABaseURL)

	horiz := make([]map[string]any, 0)
	for _, sec := range card.Sections {
		for _, k := range sortedKeys(sec.Fields) {
			horiz = append(horiz, map[string]any{"keyname": k, "value": sec.Fields[k]})
		}
	}
	buttons := make([]map[string]any, 0, len(card.Actions))
	for _, act := range card.Actions {
		if err := validateCallbackToken(act.CallbackToken); err != nil {
			return nil, err
		}
		style := 2
		switch act.Style {
		case "primary":
			style = 1
		case "danger":
			style = 3
		}
		buttons = append(buttons, map[string]any{
			"text":  act.Label,
			"style": style,
			"key":   act.CallbackToken,
		})
	}
	templateCard := map[string]any{
		"card_type":               "button_interaction",
		"task_id":                 card.CardID,
		"main_title":              map[string]any{"title": card.Title, "desc": card.Summary},
		"horizontal_content_list": horiz,
		"button_list":             buttons,
	}
	if pwaURL != "" {
		templateCard["card_action"] = map[string]any{"type": 1, "url": pwaURL}
	}
	raw, err := json.Marshal(templateCard)
	if err != nil {
		return nil, fmt.Errorf("channel-wecom: marshal template_card: %w", err)
	}
	return &RenderCardResult{
		Adapter:               "wecom",
		Tier:                  "native_card",
		Dialect:               "wecom",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

// Send dispatches an application message (text, markdown, textcard, template_card) or updates a card.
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
			msgID = "wecom_dryrun_" + firstNonEmpty(params.DeliveryID, "msg")
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: msgID,
			DeliveryID:        params.DeliveryID,
			Adapter:           "wecom",
			DryRun:            true,
			Updated:           updateID != "",
			Rendered:          rendered,
		}, nil
	}

	if updateID != "" {
		if rendered == nil {
			return nil, errors.New("channel-wecom: card is required for update_template_card")
		}
		if err := p.UpdateTemplateCard(ctx, updateID, rendered.NativePayload); err != nil {
			return nil, err
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: updateID,
			DeliveryID:        params.DeliveryID,
			Adapter:           "wecom",
			Updated:           true,
			Rendered:          rendered,
		}, nil
	}

	target := firstNonEmpty(params.Target, params.ChannelID, p.cfg.DefaultTarget, "@all")
	var (
		msgID string
		err   error
	)
	if rendered != nil {
		var cardObj any
		_ = json.Unmarshal(rendered.NativePayload, &cardObj)
		msgID, err = p.SendAppMessage(ctx, target, "template_card", map[string]any{"template_card": cardObj})
	} else {
		msgType := strings.ToLower(strings.TrimSpace(params.MsgType))
		if msgType == "" {
			msgType = "text"
		}
		text := strings.TrimSpace(params.Text)
		if text == "" {
			return nil, errors.New("channel-wecom: text or card is required")
		}
		switch msgType {
		case "markdown":
			msgID, err = p.SendAppMessage(ctx, target, "markdown", map[string]any{"markdown": map[string]string{"content": text}})
		default:
			msgID, err = p.SendAppMessage(ctx, target, "text", map[string]any{"text": map[string]string{"content": text}})
		}
	}
	if err != nil {
		return nil, err
	}

	return &OutboundResult{
		OK:                true,
		ExternalMessageID: msgID,
		DeliveryID:        params.DeliveryID,
		Adapter:           "wecom",
		Rendered:          rendered,
	}, nil
}

// SendAppMessage sends an application message via POST /cgi-bin/message/send?access_token=...
func (p *Plugin) SendAppMessage(ctx context.Context, target, msgType string, extraFields map[string]any) (string, error) {
	bodyMap := map[string]any{"msgtype": msgType}
	if agentID, err := strconv.Atoi(strings.TrimSpace(p.cfg.AgentID)); err == nil && agentID > 0 {
		bodyMap["agentid"] = agentID
	}
	switch {
	case strings.HasPrefix(target, "party:"):
		bodyMap["toparty"] = strings.TrimPrefix(target, "party:")
	case strings.HasPrefix(target, "tag:"):
		bodyMap["totag"] = strings.TrimPrefix(target, "tag:")
	default:
		bodyMap["touser"] = target
	}
	for k, v := range extraFields {
		bodyMap[k] = v
	}
	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		return "", err
	}
	baseEndpoint, err := p.apiURL("cgi-bin/message/send")
	if err != nil {
		return "", err
	}

	for attempt := 0; attempt < 2; attempt++ {
		token, err := p.AccessToken(ctx)
		if err != nil {
			return "", err
		}
		endpoint := baseEndpoint + "?access_token=" + url.QueryEscape(token)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if err != nil {
			return "", errors.New(scrubSecrets(err.Error(), p.secrets()...))
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")

		resp, err := p.httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("wecom message/send: %s", scrubSecrets(err.Error(), p.secrets()...))
		}
		raw, readErr := readBoundedBody(resp.Body, maxWeComRespBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return "", fmt.Errorf("wecom read message/send: %s", scrubSecrets(readErr.Error(), p.secrets()...))
		}
		var out struct {
			ErrCode      int    `json:"errcode"`
			ErrMsg       string `json:"errmsg"`
			MsgID        string `json:"msgid"`
			ResponseCode string `json:"response_code"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", fmt.Errorf("wecom decode message/send (http=%d): %s", resp.StatusCode, scrubSecrets(err.Error(), p.secrets()...))
		}
		if isWeComTokenExpiredCode(out.ErrCode) && attempt == 0 {
			p.InvalidateToken()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.ErrCode != 0 {
			return "", fmt.Errorf("wecom message/send failed (http=%d errcode=%d errmsg=%s)", resp.StatusCode, out.ErrCode, scrubSecrets(out.ErrMsg, p.secrets()...))
		}
		return firstNonEmpty(out.MsgID, out.ResponseCode), nil
	}
	return "", errors.New("wecom message/send failed after token refresh retry")
}

// UpdateTemplateCard updates an existing card via POST /cgi-bin/message/update_template_card.
func (p *Plugin) UpdateTemplateCard(ctx context.Context, responseCode string, cardJSON json.RawMessage) error {
	responseCode = strings.TrimSpace(responseCode)
	if responseCode == "" {
		return errors.New("channel-wecom: response_code is required")
	}
	var cardObj any
	if err := json.Unmarshal(cardJSON, &cardObj); err != nil {
		return fmt.Errorf("channel-wecom: invalid template_card JSON: %w", err)
	}
	bodyMap := map[string]any{
		"response_code": responseCode,
		"template_card": cardObj,
	}
	if agentID, err := strconv.Atoi(strings.TrimSpace(p.cfg.AgentID)); err == nil && agentID > 0 {
		bodyMap["agentid"] = agentID
	}
	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		return err
	}
	baseEndpoint, err := p.apiURL("cgi-bin/message/update_template_card")
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 2; attempt++ {
		token, err := p.AccessToken(ctx)
		if err != nil {
			return err
		}
		endpoint := baseEndpoint + "?access_token=" + url.QueryEscape(token)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if err != nil {
			return errors.New(scrubSecrets(err.Error(), p.secrets()...))
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")

		resp, err := p.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("wecom update_template_card: %s", scrubSecrets(err.Error(), p.secrets()...))
		}
		raw, readErr := readBoundedBody(resp.Body, maxWeComRespBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("wecom read update_template_card: %s", scrubSecrets(readErr.Error(), p.secrets()...))
		}
		var out struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
		}
		_ = json.Unmarshal(raw, &out)
		if isWeComTokenExpiredCode(out.ErrCode) && attempt == 0 {
			p.InvalidateToken()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.ErrCode != 0 {
			return fmt.Errorf("wecom update_template_card failed (http=%d errcode=%d errmsg=%s)", resp.StatusCode, out.ErrCode, scrubSecrets(out.ErrMsg, p.secrets()...))
		}
		return nil
	}
	return errors.New("wecom update_template_card failed after token refresh retry")
}

func verifyWeComReplayTimestamp(tsStr string, now time.Time, windowSec int64) error {
	tsStr = strings.TrimSpace(tsStr)
	if tsStr == "" {
		return fmt.Errorf("%w: missing timestamp", ErrWeComSignatureInvalid)
	}
	tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: invalid timestamp", ErrWeComSignatureInvalid)
	}
	if windowSec < 0 {
		return fmt.Errorf("%w: invalid replay window", ErrWeComSignatureInvalid)
	}
	nowUnix := now.Unix()
	var diff uint64
	if tsUnix < nowUnix {
		diff = uint64(nowUnix) - uint64(tsUnix)
	} else {
		diff = uint64(tsUnix) - uint64(nowUnix)
	}
	if diff > uint64(windowSec) {
		return fmt.Errorf("%w: timestamp outside replay window", ErrWeComSignatureInvalid)
	}
	return nil
}

// VerifyURLChallenge validates GET callback msg_signature and decrypts echostr.
func (p *Plugin) VerifyURLChallenge(msgSignature, timestamp, nonce, echoStr string) ([]byte, error) {
	if err := verifyWeComReplayTimestamp(timestamp, p.now(), defaultWeComReplayWindowSec); err != nil {
		return nil, err
	}
	if err := VerifyWeComSignature(p.cfg.CallbackToken, timestamp, nonce, echoStr, msgSignature); err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.cfg.EncodingAESKey) == "" {
		return nil, fmt.Errorf("%w: encoding_aes_key is required", ErrWeComCryptoInvalid)
	}
	plain, _, err := DecryptWeComPayload(p.cfg.EncodingAESKey, p.cfg.CorpID, echoStr)
	if err != nil {
		return nil, err
	}
	return plain, nil
}

// ParseCallback verifies msg_signature, decrypts AES-256-CBC XML or JSON envelopes, and parses
// text messages or template_card_event approval button callbacks into InboundParams.
func (p *Plugin) ParseCallback(msgSignature, timestamp, nonce string, body []byte) (*InboundParams, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("channel-wecom: empty callback body")
	}
	if strings.TrimSpace(p.cfg.CallbackToken) == "" {
		return nil, fmt.Errorf("%w: callback token must be configured", ErrWeComSignatureInvalid)
	}
	if strings.TrimSpace(p.cfg.EncodingAESKey) == "" {
		return nil, fmt.Errorf("%w: encoding_aes_key must be configured", ErrWeComCryptoInvalid)
	}
	if err := verifyWeComReplayTimestamp(timestamp, p.now(), defaultWeComReplayWindowSec); err != nil {
		return nil, err
	}

	var encrypted string
	if bytes.HasPrefix(trimmed, []byte("<")) {
		var env struct {
			Encrypt string `xml:"Encrypt"`
		}
		if err := xml.Unmarshal(trimmed, &env); err == nil && strings.TrimSpace(env.Encrypt) != "" {
			encrypted = strings.TrimSpace(env.Encrypt)
		}
	} else {
		var env struct {
			Encrypt string `json:"encrypt"`
		}
		if err := json.Unmarshal(trimmed, &env); err == nil && strings.TrimSpace(env.Encrypt) != "" {
			encrypted = strings.TrimSpace(env.Encrypt)
		}
	}
	if encrypted == "" {
		return nil, fmt.Errorf("%w: encrypted envelope is required", ErrWeComCryptoInvalid)
	}

	if err := VerifyWeComSignature(p.cfg.CallbackToken, timestamp, nonce, encrypted, msgSignature); err != nil {
		return nil, err
	}

	dec, _, err := DecryptWeComPayload(p.cfg.EncodingAESKey, p.cfg.CorpID, encrypted)
	if err != nil {
		return nil, err
	}
	plain := bytes.TrimSpace(dec)

	if bytes.HasPrefix(plain, []byte("<")) {
		return p.parseWeComXML(plain)
	}
	return p.parseWeComJSON(plain)
}

func (p *Plugin) parseWeComXML(raw []byte) (*InboundParams, error) {
	var msg struct {
		FromUserName string `xml:"FromUserName"`
		MsgType      string `xml:"MsgType"`
		MsgID        string `xml:"MsgId"`
		Content      string `xml:"Content"`
		Event        string `xml:"Event"`
		EventKey     string `xml:"EventKey"`
		TaskID       string `xml:"TaskId"`
		ResponseCode string `xml:"ResponseCode"`
		ChatID       string `xml:"ChatId"`
	}
	if err := xml.Unmarshal(raw, &msg); err != nil {
		return nil, fmt.Errorf("channel-wecom: unmarshal xml message: %w", err)
	}
	return p.buildInbound(msg.MsgType, msg.Event, msg.EventKey, msg.TaskID, msg.ResponseCode, msg.MsgID, msg.FromUserName, msg.ChatID, msg.Content, nil)
}

func (p *Plugin) parseWeComJSON(raw []byte) (*InboundParams, error) {
	var msg struct {
		MsgID        string `json:"msgid"`
		MsgType      string `json:"msgtype"`
		Event        string `json:"event"`
		EventKey     string `json:"event_key"`
		TaskID       string `json:"task_id"`
		FromUser     string `json:"from_user"`
		ChatID       string `json:"chat_id"`
		Content      string `json:"content"`
		ResponseCode string `json:"response_code"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, fmt.Errorf("channel-wecom: unmarshal json message: %w", err)
	}
	return p.buildInbound(msg.MsgType, msg.Event, msg.EventKey, msg.TaskID, msg.ResponseCode, msg.MsgID, msg.FromUser, msg.ChatID, msg.Content, raw)
}

func (p *Plugin) buildInbound(msgType, event, eventKey, taskID, responseCode, msgID, fromUser, chatID, content string, originalJSON []byte) (*InboundParams, error) {
	threadID := firstNonEmpty(chatID, fromUser)
	if strings.EqualFold(msgType, "event") && (strings.EqualFold(event, "template_card_event") || strings.TrimSpace(eventKey) != "") {
		cbTok := strings.TrimSpace(eventKey)
		if err := validateCallbackToken(cbTok); err != nil {
			return nil, err
		}
		rawEv, _ := json.Marshal(rawEventEnvelope{
			EventType:         "card.action",
			Adapter:           "wecom",
			CallbackToken:     cbTok,
			CardID:            strings.TrimSpace(taskID),
			ActionID:          cbTok,
			DeliveryID:        firstNonEmpty(msgID, responseCode, taskID+":"+cbTok),
			ExternalMessageID: firstNonEmpty(responseCode, taskID),
			ResponseCode:      strings.TrimSpace(responseCode),
			Payload:           originalJSON,
		})
		return &InboundParams{
			ChannelID:        p.cfg.Slug,
			ExternalThreadID: threadID,
			ExternalUserID:   strings.TrimSpace(fromUser),
			Text:             cbTok,
			RawEvent:         rawEv,
		}, nil
	}

	rawEv, _ := json.Marshal(rawEventEnvelope{
		EventType:         "message.received",
		Adapter:           "wecom",
		DeliveryID:        strings.TrimSpace(msgID),
		ExternalMessageID: strings.TrimSpace(msgID),
		Payload:           originalJSON,
	})
	return &InboundParams{
		ChannelID:        p.cfg.Slug,
		ExternalThreadID: threadID,
		ExternalUserID:   strings.TrimSpace(fromUser),
		Text:             strings.TrimSpace(content),
		RawEvent:         rawEv,
	}, nil
}

// WebhookHandler returns an http.Handler serving /healthz and /webhook for WeCom GET/POST callbacks.
func (p *Plugin) WebhookHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"slug":    p.cfg.Slug,
			"version": p.cfg.Version,
			"driver":  "wecom",
		})
	})
	mux.HandleFunc("/webhook", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		msgSig := q.Get("msg_signature")
		ts := q.Get("timestamp")
		nonce := q.Get("nonce")

		if r.Method == http.MethodGet {
			echoStr := q.Get("echostr")
			plain, err := p.VerifyURLChallenge(msgSig, ts, nonce, echoStr)
			if err != nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(plain)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := readBoundedBody(r.Body, maxWebhookBodyBytes)
		if err != nil {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		inbound, err := p.ParseCallback(msgSig, ts, nonce, body)
		if err != nil {
			if errors.Is(err, ErrWeComSignatureInvalid) || errors.Is(err, ErrWeComCryptoInvalid) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			http.Error(w, scrubSecrets(err.Error(), p.secrets()...), http.StatusBadRequest)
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
		"driver":    "wecom",
		"connected": true,
	})
	return b, nil
}

func isWeComTokenExpiredCode(errCode int) bool {
	return errCode == 40014 || errCode == 42001 || errCode == 40001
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
