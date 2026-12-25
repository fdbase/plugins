package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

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
	a.appID = channelkit.StringFromConfig(cfg, "clawbot_app_id")
	a.apiToken = channelkit.StringFromConfig(cfg, "clawbot_api_token")
	a.webhookSecret = channelkit.StringFromConfig(cfg, "webhook_signing_secret")
	a.pwaSignSecret = channelkit.StringFromConfig(cfg, "pwa_sign_secret")
	if base := channelkit.StringFromConfig(cfg, "pwa_base_url"); base != "" {
		a.pwaBaseURL = base
	}
	a.apiEndpoint = channelkit.StringFromConfig(cfg, "api_endpoint", "webhook_url")
	a.dryRun = channelkit.BoolFromConfig(cfg, "dry_run")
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

	fallbackURL := channelkit.ResolveFallbackURL(card, pwaBase)
	if fallbackURL != "" && pwaSignSecret != "" {
		shortID := strings.TrimPrefix(strings.TrimSpace(card.CardID), "apv_")
		fallbackURL = channelkit.SignPWALink(pwaSignSecret, fallbackURL, shortID, time.Now().UTC(), 24*time.Hour)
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

func (a *wechatClawBotAdapter) RenderCard(card *extsdk.AbstractCardIR) (*channelkit.RenderCardResult, error) {
	payload, bodyText, fallbackURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal wechat clawbot 1v1 payload: %w", err)
	}
	return &channelkit.RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  channelkit.TierPlaintextCommand,
		Dialect:               "wechat_clawbot_1v1",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  bodyText,
		FallbackURL:           fallbackURL,
	}, nil
}

func (a *wechatClawBotAdapter) Send(ctx context.Context, client *http.Client, params channelkit.OutboundParams) (*channelkit.OutboundResult, error) {
	if channelkit.ResolveUpdateMessageID(params) != "" {
		return nil, fmt.Errorf("%w: wechat-clawbot does not support in-place message update", channelkit.ErrInvalidOutbound)
	}
	a.mu.RLock()
	appID := a.appID
	endpoint := a.apiEndpoint
	apiToken := a.apiToken
	pwaSignSecret := a.pwaSignSecret
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	var rendered *channelkit.RenderCardResult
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
		rendered = &channelkit.RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  channelkit.TierPlaintextCommand,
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
	if channelkit.EffectiveDryRun(params.DryRun, cfgDryRun) {
		return &channelkit.OutboundResult{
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
	status, respBody, err := channelkit.PostJSONSecure(ctx, client, endpoint, channelkit.BearerTokenToHeader(apiToken), payload, apiToken, endpoint, pwaSignSecret)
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
			return nil, fmt.Errorf("wechat-clawbot api error %d: %s", cbResp.ErrCode, channelkit.TruncateErrorSnippet([]byte(cbResp.ErrMsg), channelkit.MaxErrorBodySnippetBytes, apiToken, endpoint, pwaSignSecret))
		}
		if strings.TrimSpace(cbResp.MsgID) != "" {
			extID = strings.TrimSpace(cbResp.MsgID)
		}
	}
	return &channelkit.OutboundResult{
		OK:                true,
		ExternalMessageID: extID,
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *wechatClawBotAdapter) ParseWebhook(headers map[string]string, body []byte) (*channelkit.InboundParams, error) {
	a.mu.RLock()
	secret := a.webhookSecret
	a.mu.RUnlock()
	if channelkit.ShouldVerifyProviderSig(headers, secret, "X-ClawBot-Signature", "X-ClawBot-Timestamp") {
		if err := channelkit.VerifyModeBWebhook(
			secret,
			channelkit.HeaderCI(headers, "X-ClawBot-Timestamp"),
			channelkit.HeaderCI(headers, "X-ClawBot-Signature"),
			body,
			time.Now().UTC(),
			channelkit.DefaultReplayWindow,
		); err != nil {
			return nil, fmt.Errorf("%w: %v", channelkit.ErrUnauthorizedWebhook, err)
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
		if err := channelkit.ValidateCallbackToken(cbToken); err != nil {
			return nil, err
		}
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: threadID,
			ExternalUserID:   "wechat_clawbot:" + userID,
			SenderName:       raw.SenderName,
			Text:             cbToken,
			RawEvent:         channelkit.BuildRawEventWithMsgID("card_action", a.AdapterKey(), cbToken, raw.CardID, raw.ActionID, raw.MsgID, raw.MsgID, body),
		}, nil
	}

	content := strings.TrimSpace(raw.Content)
	if content == "" && raw.Text != nil {
		content = strings.TrimSpace(raw.Text.Content)
	}
	if content == "" {
		return nil, errors.New("wechat-clawbot webhook missing text content or callback_token")
	}

	return &channelkit.InboundParams{
		ChannelID:        a.AdapterKey(),
		ExternalThreadID: threadID,
		ExternalUserID:   "wechat_clawbot:" + userID,
		SenderName:       raw.SenderName,
		Text:             content,
		RawEvent:         channelkit.BuildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", raw.MsgID, raw.MsgID, body),
	}, nil
}
