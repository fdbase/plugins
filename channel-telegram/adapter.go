package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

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
	a.botToken = channelkit.StringFromConfig(cfg, "bot_token")
	a.webhookSecret = channelkit.StringFromConfig(cfg, "webhook_secret_token")
	if base := channelkit.StringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://api.telegram.org"
	}
	a.defaultChatID = channelkit.StringFromConfig(cfg, "default_chat_id")
	if pm := channelkit.StringFromConfig(cfg, "parse_mode"); pm != "" {
		a.parseMode = pm
	}
	a.dryRun = channelkit.BoolFromConfig(cfg, "dry_run")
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

	pwaURL := channelkit.ResolveFallbackURL(card, "")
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

func (a *telegramAdapter) RenderCard(card *extsdk.AbstractCardIR) (*channelkit.RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal telegram inline keyboard payload: %w", err)
	}
	return &channelkit.RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  channelkit.TierInlineButtons,
		Dialect:               "telegram_inline_keyboard",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *telegramAdapter) Send(ctx context.Context, client *http.Client, params channelkit.OutboundParams) (*channelkit.OutboundResult, error) {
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
			return nil, fmt.Errorf("marshal telegram inline keyboard payload: %w", err)
		}
		rendered = &channelkit.RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  channelkit.TierInlineButtons,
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
	if channelkit.EffectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("tg:dryrun:%d", now.UnixNano())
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
	status, respBody, err := channelkit.PostJSONSecure(ctx, client, endpoint, "", payload, botToken)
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
			return nil, fmt.Errorf("telegram api error %d: %s", resp.ErrorCode, channelkit.TruncateErrorSnippet([]byte(resp.Description), channelkit.MaxErrorBodySnippetBytes, botToken))
		}
		if resp.Result.MessageID != 0 {
			extID = strconv.FormatInt(resp.Result.MessageID, 10)
		}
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

func (a *telegramAdapter) ParseWebhook(headers map[string]string, body []byte) (*channelkit.InboundParams, error) {
	a.mu.RLock()
	secret := a.webhookSecret
	a.mu.RUnlock()
	if channelkit.ShouldVerifyProviderSig(headers, secret, "X-Telegram-Bot-Api-Secret-Token") {
		got := channelkit.HeaderCI(headers, "X-Telegram-Bot-Api-Secret-Token")
		if got == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(got)) != 1 {
			return nil, fmt.Errorf("%w: invalid X-Telegram-Bot-Api-Secret-Token", channelkit.ErrUnauthorizedWebhook)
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
		if err := channelkit.ValidateCallbackToken(cq.Data); err != nil {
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
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: strconv.FormatInt(cq.Message.Chat.ID, 10),
			ExternalUserID:   fmt.Sprintf("telegram:%d", cq.From.ID),
			SenderName:       actorName,
			Text:             cq.Data,
			RawEvent:         channelkit.BuildRawEventWithMsgID("card_action", a.AdapterKey(), cq.Data, "", "", cq.ID, msgID, body),
		}, nil
	}

	if update.Message != nil && strings.TrimSpace(update.Message.Text) != "" {
		msg := update.Message
		senderName := msg.From.Username
		if senderName == "" {
			senderName = msg.From.FirstName
		}
		msgID := strconv.FormatInt(msg.MessageID, 10)
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: strconv.FormatInt(msg.Chat.ID, 10),
			ExternalUserID:   fmt.Sprintf("telegram:%d", msg.From.ID),
			SenderName:       senderName,
			Text:             msg.Text,
			RawEvent:         channelkit.BuildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", msgID, msgID, body),
		}, nil
	}

	return nil, errors.New("telegram update contains neither callback_query nor text message")
}
