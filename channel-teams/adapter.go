package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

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
	a.appID = channelkit.StringFromConfig(cfg, "app_id")
	a.appPassword = channelkit.StringFromConfig(cfg, "app_password")
	a.tenantID = channelkit.StringFromConfig(cfg, "tenant_id")
	a.tokenURL = channelkit.StringFromConfig(cfg, "token_url")
	a.accessToken = channelkit.StringFromConfig(cfg, "access_token")
	a.outgoingWebhookSecret = channelkit.StringFromConfig(cfg, "outgoing_webhook_secret", "webhook_secret")
	a.webhookURL = channelkit.StringFromConfig(cfg, "webhook_url")
	if svc := channelkit.StringFromConfig(cfg, "service_url"); svc != "" {
		a.serviceURL = svc
	}
	if a.serviceURL == "" {
		a.serviceURL = "https://smba.trafficmanager.net/teams"
	}
	a.defaultConversationID = channelkit.StringFromConfig(cfg, "default_conversation_id")
	a.pwaBaseURL = channelkit.StringFromConfig(cfg, "pwa_base_url")
	a.dryRun = channelkit.BoolFromConfig(cfg, "dry_run")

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
	safeClient := channelkit.EnsureSafeHTTPClient(client)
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
		return "", fmt.Errorf("teams oauth2 build request: %w", channelkit.SanitizeHTTPError(err, appPassword))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := safeClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("teams oauth2 token exchange: %w", channelkit.SanitizeHTTPError(err, appPassword))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, channelkit.MaxUpstreamRespBytes))
	if err != nil {
		return "", fmt.Errorf("teams oauth2 read response: %w", channelkit.SanitizeHTTPError(err, appPassword))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("teams oauth2 token endpoint returned HTTP %d: %s", resp.StatusCode, channelkit.TruncateErrorSnippet(body, channelkit.MaxErrorBodySnippetBytes, appPassword))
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
	pwaURL := channelkit.ResolveFallbackURL(card, pwaBase)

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
			for _, k := range channelkit.SortedKeys(sec.Fields) {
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

func (a *teamsAdapter) RenderCard(card *extsdk.AbstractCardIR) (*channelkit.RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal teams adaptive card payload: %w", err)
	}
	return &channelkit.RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  channelkit.TierNativeCard,
		Dialect:               "teams_adaptive_card_1_5",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *teamsAdapter) Send(ctx context.Context, client *http.Client, params channelkit.OutboundParams) (*channelkit.OutboundResult, error) {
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
	updateMsgID := channelkit.ResolveUpdateMessageID(params)
	isUpdate := updateMsgID != ""

	var rendered *channelkit.RenderCardResult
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
		rendered = &channelkit.RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  channelkit.TierNativeCard,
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
	if channelkit.EffectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("teams:dryrun:%d", now.UnixNano())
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
	status, respBody, err := channelkit.DoJSONSecure(ctx, client, method, endpoint, channelkit.BearerTokenToHeader(token), nil, payload, token, webhookURL)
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
	return &channelkit.OutboundResult{
		OK:                true,
		ExternalMessageID: extID,
		DeliveryID:        params.DeliveryID,
		Adapter:           a.AdapterKey(),
		Updated:           isUpdate,
		HTTPStatus:        status,
		Rendered:          rendered,
	}, nil
}

func (a *teamsAdapter) ParseWebhook(headers map[string]string, body []byte) (*channelkit.InboundParams, error) {
	a.mu.RLock()
	webhookSecret := a.outgoingWebhookSecret
	hasAppPassword := a.appPassword != ""
	a.mu.RUnlock()
	if webhookSecret == "" && hasAppPassword && !channelkit.IsModeBVerified(headers) {
		return nil, fmt.Errorf("%w: teams inbound webhook requires outgoing_webhook_secret/webhook_secret (not raw app_password) or Mode B HMAC", channelkit.ErrUnauthorizedWebhook)
	}
	if channelkit.ShouldVerifyProviderSig(headers, webhookSecret, "Authorization", "X-Teams-Signature") {
		authHdr := channelkit.HeaderCI(headers, "Authorization")
		teamsSig := channelkit.HeaderCI(headers, "X-Teams-Signature")
		verified := false
		if len(authHdr) > 5 && strings.EqualFold(authHdr[:5], "HMAC ") {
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
			return nil, fmt.Errorf("%w: invalid Teams HMAC signature", channelkit.ErrUnauthorizedWebhook)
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
			if err := channelkit.ValidateCallbackToken(cbToken); err != nil {
				return nil, err
			}
			extMsgID := strings.TrimSpace(activity.ReplyToID)
			if extMsgID == "" {
				extMsgID = activity.ID
			}
			return &channelkit.InboundParams{
				ChannelID:        a.AdapterKey(),
				ExternalThreadID: activity.Conversation.ID,
				ExternalUserID:   "teams:" + actorID,
				SenderName:       activity.From.Name,
				Text:             cbToken,
				RawEvent:         channelkit.BuildRawEventWithMsgID("card_action", a.AdapterKey(), cbToken, cardID, actionID, activity.ID, extMsgID, trimmed),
			}, nil
		}
	}

	if strings.EqualFold(activity.Type, "message") {
		cleanText := channelkit.StripTeamsAtMentions(activity.Text)
		if cleanText != "" {
			return &channelkit.InboundParams{
				ChannelID:        a.AdapterKey(),
				ExternalThreadID: activity.Conversation.ID,
				ExternalUserID:   "teams:" + actorID,
				SenderName:       activity.From.Name,
				Text:             cleanText,
				RawEvent:         channelkit.BuildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", activity.ID, activity.ID, trimmed),
			}, nil
		}
	}

	return nil, errors.New("teams activity contains neither Adaptive Card Action.Submit nor text message")
}
