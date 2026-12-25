package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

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
	a.accessToken = channelkit.StringFromConfig(cfg, "access_token")
	a.appSecret = channelkit.StringFromConfig(cfg, "app_secret")
	a.verifyToken = channelkit.StringFromConfig(cfg, "verify_token")
	a.phoneNumberID = channelkit.StringFromConfig(cfg, "phone_number_id")
	if base := channelkit.StringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://graph.facebook.com/v21.0"
	}
	a.defaultRecipient = channelkit.StringFromConfig(cfg, "default_recipient")
	a.pwaBaseURL = channelkit.StringFromConfig(cfg, "pwa_base_url")
	a.dryRun = channelkit.BoolFromConfig(cfg, "dry_run")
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
	pwaURL := channelkit.ResolveFallbackURL(card, pwaBase)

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
				"title": channelkit.TruncateRunes(act.Label, 20),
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
				"text": channelkit.TruncateRunes(card.Title, 60),
			},
			"body": map[string]any{
				"text": channelkit.TruncateRunes(card.FallbackText, 1024),
			},
			"footer": map[string]any{
				"text": channelkit.TruncateRunes(footerText, 60),
			},
			"action": map[string]any{
				"buttons": buttons,
			},
		},
	}, pwaURL, nil
}

func (a *whatsappCloudAdapter) RenderCard(card *extsdk.AbstractCardIR) (*channelkit.RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal whatsapp interactive buttons payload: %w", err)
	}
	return &channelkit.RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  channelkit.TierInlineButtons,
		Dialect:               "whatsapp_interactive_buttons",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *whatsappCloudAdapter) Send(ctx context.Context, client *http.Client, params channelkit.OutboundParams) (*channelkit.OutboundResult, error) {
	if channelkit.ResolveUpdateMessageID(params) != "" {
		return nil, fmt.Errorf("%w: whatsapp-cloud does not support in-place message update", channelkit.ErrInvalidOutbound)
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
			return nil, fmt.Errorf("marshal whatsapp interactive buttons payload: %w", err)
		}
		rendered = &channelkit.RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  channelkit.TierInlineButtons,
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
	if channelkit.EffectiveDryRun(params.DryRun, cfgDryRun) {
		return &channelkit.OutboundResult{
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
	status, respBody, err := channelkit.PostJSON(ctx, client, endpoint, accessToken, payload)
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
			return nil, fmt.Errorf("whatsapp-cloud api error %d: %s", resp.Error.Code, channelkit.TruncateErrorSnippet([]byte(resp.Error.Message), channelkit.MaxErrorBodySnippetBytes, accessToken))
		}
		if len(resp.Messages) > 0 && resp.Messages[0].ID != "" {
			extID = resp.Messages[0].ID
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

func (a *whatsappCloudAdapter) ParseWebhook(headers map[string]string, body []byte) (*channelkit.InboundParams, error) {
	items, err := a.ParseWebhookBatch(headers, body)
	if err != nil {
		return nil, err
	}
	return &items[0], nil
}

func (a *whatsappCloudAdapter) ParseWebhookBatch(headers map[string]string, body []byte) ([]channelkit.InboundParams, error) {
	a.mu.RLock()
	appSecret := a.appSecret
	a.mu.RUnlock()
	if channelkit.ShouldVerifyProviderSig(headers, appSecret, "X-Hub-Signature-256") {
		sig := channelkit.HeaderCI(headers, "X-Hub-Signature-256")
		if !strings.HasPrefix(sig, "sha256=") {
			return nil, fmt.Errorf("%w: missing or invalid X-Hub-Signature-256", channelkit.ErrUnauthorizedWebhook)
		}
		mac := hmac.New(sha256.New, []byte(appSecret))
		mac.Write(body)
		expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return nil, fmt.Errorf("%w: invalid X-Hub-Signature-256", channelkit.ErrUnauthorizedWebhook)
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

	var items []channelkit.InboundParams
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
					if err := channelkit.ValidateCallbackToken(replyID); err != nil {
						return nil, err
					}
					items = append(items, channelkit.InboundParams{
						ChannelID:        a.AdapterKey(),
						ExternalThreadID: msg.From,
						ExternalUserID:   "whatsapp_cloud:" + msg.From,
						SenderName:       contactName,
						Text:             replyID,
						RawEvent:         channelkit.BuildRawEventWithMsgID("card_action", a.AdapterKey(), replyID, "", "", msg.ID, msg.ID, trimmed),
					})
					continue
				}

				if msg.Type == "text" && msg.Text != nil && strings.TrimSpace(msg.Text.Body) != "" {
					items = append(items, channelkit.InboundParams{
						ChannelID:        a.AdapterKey(),
						ExternalThreadID: msg.From,
						ExternalUserID:   "whatsapp_cloud:" + msg.From,
						SenderName:       contactName,
						Text:             strings.TrimSpace(msg.Text.Body),
						RawEvent:         channelkit.BuildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", msg.ID, msg.ID, trimmed),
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
