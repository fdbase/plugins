package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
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
	a.botToken = channelkit.StringFromConfig(cfg, "bot_token")
	a.publicKey = channelkit.StringFromConfig(cfg, "public_key")
	a.applicationID = channelkit.StringFromConfig(cfg, "application_id")
	a.webhookURL = channelkit.StringFromConfig(cfg, "webhook_url")
	if base := channelkit.StringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://discord.com/api/v10"
	}
	a.defaultChannelID = channelkit.StringFromConfig(cfg, "default_channel_id", "default_channel")
	a.pwaBaseURL = channelkit.StringFromConfig(cfg, "pwa_base_url")
	a.dryRun = channelkit.BoolFromConfig(cfg, "dry_run")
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
	pwaURL := channelkit.ResolveFallbackURL(card, pwaBase)

	embedFields := make([]map[string]any, 0)
	summaryTrim := strings.TrimSpace(card.Summary)
	for _, sec := range card.Sections {
		if md := strings.TrimSpace(sec.Markdown); md != "" && md != summaryTrim {
			name := strings.TrimSpace(sec.Heading)
			if name == "" {
				name = "Details"
			}
			embedFields = append(embedFields, map[string]any{
				"name":   channelkit.TruncateRunes(name, 256),
				"value":  channelkit.TruncateRunes(md, 1024),
				"inline": false,
			})
		}
		for _, k := range channelkit.SortedKeys(sec.Fields) {
			embedFields = append(embedFields, map[string]any{
				"name":   channelkit.TruncateRunes(k, 256),
				"value":  channelkit.TruncateRunes(sec.Fields[k], 1024),
				"inline": true,
			})
		}
	}

	embed := map[string]any{
		"title": channelkit.TruncateRunes(card.Title, 256),
		"color": 0x2563EB,
		"footer": map[string]any{
			"text": "FDBase Card · " + card.CardID,
		},
	}
	if summaryTrim != "" {
		embed["description"] = channelkit.TruncateRunes(card.Summary, 4096)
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
				"label":     channelkit.TruncateRunes(act.Label, 80),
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

func (a *discordAdapter) RenderCard(card *extsdk.AbstractCardIR) (*channelkit.RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal discord embed components payload: %w", err)
	}
	return &channelkit.RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  channelkit.TierNativeCard,
		Dialect:               "discord_embed_components",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *discordAdapter) Send(ctx context.Context, client *http.Client, params channelkit.OutboundParams) (*channelkit.OutboundResult, error) {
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
			return nil, fmt.Errorf("marshal discord embed components payload: %w", err)
		}
		rendered = &channelkit.RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  channelkit.TierNativeCard,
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
	if channelkit.EffectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("discord:dryrun:%d", now.UnixNano())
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
	authHeader := ""
	if isUpdate {
		method = http.MethodPatch
		if endpoint != "" {
			endpoint = channelkit.AppendWebhookMessagePath(endpoint, updateMsgID)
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
	status, respBody, err := channelkit.DoJSONSecure(ctx, client, method, endpoint, authHeader, nil, payload, botToken, webhookURL)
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

func (a *discordAdapter) ParseWebhook(headers map[string]string, body []byte) (*channelkit.InboundParams, error) {
	a.mu.RLock()
	pubHex := a.publicKey
	a.mu.RUnlock()
	if channelkit.ShouldVerifyProviderSig(headers, pubHex, "X-Signature-Ed25519", "X-Signature-Timestamp") {
		sigHex := channelkit.HeaderCI(headers, "X-Signature-Ed25519")
		ts := channelkit.HeaderCI(headers, "X-Signature-Timestamp")
		pubBytes, err1 := hex.DecodeString(pubHex)
		sigBytes, err2 := hex.DecodeString(sigHex)
		if err1 != nil || len(pubBytes) != ed25519.PublicKeySize || err2 != nil || len(sigBytes) != ed25519.SignatureSize || ts == "" {
			return nil, fmt.Errorf("%w: missing or malformed Discord Ed25519 signature headers", channelkit.ErrUnauthorizedWebhook)
		}
		tsUnix, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid Discord X-Signature-Timestamp", channelkit.ErrUnauthorizedWebhook)
		}
		if !channelkit.WithinReplayWindow(time.Now().UTC().Unix(), tsUnix, int64(channelkit.DefaultReplayWindow/time.Second)) {
			return nil, fmt.Errorf("%w: Discord X-Signature-Timestamp outside replay window", channelkit.ErrUnauthorizedWebhook)
		}
		msg := make([]byte, len(ts)+len(body))
		copy(msg, ts)
		copy(msg[len(ts):], body)
		if !ed25519.Verify(ed25519.PublicKey(pubBytes), msg, sigBytes) {
			return nil, fmt.Errorf("%w: invalid Discord Ed25519 signature", channelkit.ErrUnauthorizedWebhook)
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
		return nil, &channelkit.WebhookChallengeError{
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
		if err := channelkit.ValidateCallbackToken(customID); err != nil {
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
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: envelope.ChannelID,
			ExternalUserID:   "discord:" + actor.ID,
			SenderName:       actorName,
			Text:             customID,
			RawEvent:         channelkit.BuildRawEventWithMsgID("card_action", a.AdapterKey(), customID, "", "", envelope.ID, msgID, trimmed),
		}, nil
	}

	if strings.EqualFold(envelope.EventType, "MESSAGE_CREATE") && envelope.EventData != nil && strings.TrimSpace(envelope.EventData.Content) != "" {
		msg := envelope.EventData
		senderName := msg.Author.GlobalName
		if senderName == "" {
			senderName = msg.Author.Username
		}
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: msg.ChannelID,
			ExternalUserID:   "discord:" + msg.Author.ID,
			SenderName:       senderName,
			Text:             strings.TrimSpace(msg.Content),
			RawEvent:         channelkit.BuildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", msg.ID, msg.ID, trimmed),
		}, nil
	}

	if strings.TrimSpace(envelope.Content) != "" && envelope.Author != nil {
		senderName := envelope.Author.GlobalName
		if senderName == "" {
			senderName = envelope.Author.Username
		}
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: envelope.ChannelID,
			ExternalUserID:   "discord:" + envelope.Author.ID,
			SenderName:       senderName,
			Text:             strings.TrimSpace(envelope.Content),
			RawEvent:         channelkit.BuildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", envelope.ID, envelope.ID, trimmed),
		}, nil
	}

	return nil, errors.New("discord webhook contains neither MESSAGE_COMPONENT interaction nor text message")
}
