package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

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
	a.appKey = channelkit.StringFromConfig(cfg, "app_key")
	a.appSecret = channelkit.StringFromConfig(cfg, "app_secret")
	if base := channelkit.StringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://api.dingtalk.com"
	}
	a.robotWebhookURL = channelkit.StringFromConfig(cfg, "robot_webhook_url", "webhook_url")
	a.robotSignSecret = channelkit.StringFromConfig(cfg, "robot_sign_secret")
	a.pwaBaseURL = channelkit.StringFromConfig(cfg, "pwa_base_url")
	a.dryRun = channelkit.BoolFromConfig(cfg, "dry_run")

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
	_, respBody, err := channelkit.PostJSONSecure(ctx, client, endpoint, "", reqBody, appSecret)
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

func (a *dingtalkAdapter) RenderCard(card *extsdk.AbstractCardIR) (*channelkit.RenderCardResult, error) {
	if err := card.Validate(); err != nil {
		return nil, err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	if pwaBase == "" {
		pwaBase = "https://fdbase.local"
	}
	pwaURL := channelkit.ResolveFallbackURL(card, pwaBase)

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
		for _, k := range channelkit.SortedKeys(sec.Fields) {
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
	return &channelkit.RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  channelkit.TierNativeCard,
		Dialect:               "dingtalk_action_card",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *dingtalkAdapter) Send(ctx context.Context, client *http.Client, params channelkit.OutboundParams) (*channelkit.OutboundResult, error) {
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
	updateMsgID := channelkit.ResolveUpdateMessageID(params)
	isUpdate := updateMsgID != ""

	var rendered *channelkit.RenderCardResult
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
	if channelkit.EffectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("dingtalk:dryrun:%d", now.UnixNano())
		if isUpdate {
			extID = updateMsgID
		}
		return &channelkit.OutboundResult{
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
		status, respBody, reqErr := channelkit.DoJSONSecure(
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
				return nil, fmt.Errorf("dingtalk api error %d: %s", dtUpdResp.ErrCode, channelkit.TruncateErrorSnippet([]byte(dtUpdResp.ErrMsg), channelkit.MaxErrorBodySnippetBytes, appSecret, accessToken))
			}
			if dtUpdResp.Code != "" {
				return nil, fmt.Errorf("dingtalk card update error %s: %s", dtUpdResp.Code, channelkit.TruncateErrorSnippet([]byte(dtUpdResp.Message), channelkit.MaxErrorBodySnippetBytes, appSecret, accessToken))
			}
		}
		return &channelkit.OutboundResult{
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

	status, respBody, err := channelkit.PostJSONSecure(ctx, client, targetURL, "", payload, signSecret, webhookURL)
	if err != nil {
		return nil, err
	}
	var dtResp struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if json.Unmarshal(respBody, &dtResp) == nil && dtResp.ErrCode != 0 {
		return nil, fmt.Errorf("dingtalk api error %d: %s", dtResp.ErrCode, channelkit.TruncateErrorSnippet([]byte(dtResp.ErrMsg), channelkit.MaxErrorBodySnippetBytes, signSecret, webhookURL))
	}
	return &channelkit.OutboundResult{
		OK:                true,
		ExternalMessageID: fmt.Sprintf("dingtalk:%d", now.UnixNano()),
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *dingtalkAdapter) ParseWebhook(headers map[string]string, body []byte) (*channelkit.InboundParams, error) {
	a.mu.RLock()
	secret := a.robotSignSecret
	if secret == "" {
		secret = a.appSecret
	}
	a.mu.RUnlock()
	if channelkit.ShouldVerifyProviderSig(headers, secret, "sign", "timestamp") {
		tsStr := channelkit.HeaderCI(headers, "timestamp")
		sig := channelkit.HeaderCI(headers, "sign")
		tsMillis, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil || sig == "" {
			return nil, fmt.Errorf("%w: missing or invalid dingtalk timestamp/sign headers", channelkit.ErrUnauthorizedWebhook)
		}
		if !channelkit.WithinReplayWindow(time.Now().UTC().UnixMilli(), tsMillis, int64(time.Hour/time.Millisecond)) {
			return nil, fmt.Errorf("%w: dingtalk timestamp outside allowed window", channelkit.ErrUnauthorizedWebhook)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(tsStr + "\n" + secret))
		expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return nil, fmt.Errorf("%w: invalid dingtalk sign header", channelkit.ErrUnauthorizedWebhook)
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
		if err := channelkit.ValidateCallbackToken(cbToken); err != nil {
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
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: raw.ConversationID,
			ExternalUserID:   "dingtalk:" + actor,
			SenderName:       raw.SenderNick,
			Text:             cbToken,
			RawEvent:         channelkit.BuildRawEventWithMsgID("card_action", a.AdapterKey(), cbToken, raw.OutTrackID, actionID, raw.MsgID, extMsgID, body),
		}, nil
	}

	if raw.MsgType == "text" && raw.Text != nil && strings.TrimSpace(raw.Text.Content) != "" {
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: raw.ConversationID,
			ExternalUserID:   "dingtalk:" + raw.SenderStaffID,
			SenderName:       raw.SenderNick,
			Text:             strings.TrimSpace(raw.Text.Content),
			RawEvent:         channelkit.BuildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", raw.MsgID, raw.MsgID, body),
		}, nil
	}

	return nil, errors.New("dingtalk webhook contains neither card action callback nor text message")
}
