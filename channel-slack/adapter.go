package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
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
	a.botToken = channelkit.StringFromConfig(cfg, "bot_token")
	a.signingSecret = channelkit.StringFromConfig(cfg, "signing_secret")
	a.appToken = channelkit.StringFromConfig(cfg, "app_token")
	a.webhookURL = channelkit.StringFromConfig(cfg, "webhook_url")
	if base := channelkit.StringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://slack.com"
	}
	a.defaultChannel = channelkit.StringFromConfig(cfg, "default_channel")
	a.pwaBaseURL = channelkit.StringFromConfig(cfg, "pwa_base_url")
	a.dryRun = channelkit.BoolFromConfig(cfg, "dry_run")
	a.socketInitialBackoff = channelkit.DurationMSFromConfig(cfg, "socket_mode_initial_backoff_ms")
	a.socketMaxBackoff = channelkit.DurationMSFromConfig(cfg, "socket_mode_max_backoff_ms")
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
	pwaURL := channelkit.ResolveFallbackURL(card, pwaBase)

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
			for _, k := range channelkit.SortedKeys(sec.Fields) {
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

func (a *slackAdapter) RenderCard(card *extsdk.AbstractCardIR) (*channelkit.RenderCardResult, error) {
	payload, pwaURL, err := a.buildCardPayload(card)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal slack block kit payload: %w", err)
	}
	return &channelkit.RenderCardResult{
		Adapter:               a.AdapterKey(),
		Tier:                  channelkit.TierNativeCard,
		Dialect:               "slack_block_kit",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  card.FallbackText,
		FallbackURL:           pwaURL,
	}, nil
}

func (a *slackAdapter) Send(ctx context.Context, client *http.Client, params channelkit.OutboundParams) (*channelkit.OutboundResult, error) {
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
			return nil, fmt.Errorf("marshal slack block kit payload: %w", err)
		}
		rendered = &channelkit.RenderCardResult{
			Adapter:               a.AdapterKey(),
			Tier:                  channelkit.TierNativeCard,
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
	if channelkit.EffectiveDryRun(params.DryRun, cfgDryRun) {
		extID := fmt.Sprintf("slack:dryrun:%d", now.UnixNano())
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

	status, respBody, err := channelkit.PostJSONSecure(ctx, client, endpoint, channelkit.BearerTokenToHeader(token), payload, token, webhookURL, appToken)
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
			errMsg := channelkit.TruncateErrorSnippet([]byte(parsed.Error), channelkit.MaxErrorBodySnippetBytes, token, webhookURL, appToken)
			if errMsg == "" {
				errMsg = "unknown error"
			}
			return nil, fmt.Errorf("slack api error: %s", errMsg)
		}
		if parsed.TS != "" {
			extID = parsed.TS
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

func (a *slackAdapter) ParseWebhook(headers map[string]string, body []byte) (*channelkit.InboundParams, error) {
	a.mu.RLock()
	signingSecret := a.signingSecret
	a.mu.RUnlock()
	if channelkit.ShouldVerifyProviderSig(headers, signingSecret, "X-Slack-Signature", "X-Slack-Request-Timestamp") {
		tsStr := channelkit.HeaderCI(headers, "X-Slack-Request-Timestamp")
		sig := channelkit.HeaderCI(headers, "X-Slack-Signature")
		tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil || sig == "" {
			return nil, fmt.Errorf("%w: missing or invalid X-Slack-Request-Timestamp/X-Slack-Signature", channelkit.ErrUnauthorizedWebhook)
		}
		if !channelkit.WithinReplayWindow(time.Now().UTC().Unix(), tsUnix, int64(channelkit.DefaultReplayWindow/time.Second)) {
			return nil, fmt.Errorf("%w: X-Slack-Request-Timestamp outside replay window", channelkit.ErrUnauthorizedWebhook)
		}
		mac := hmac.New(sha256.New, []byte(signingSecret))
		mac.Write([]byte("v0:" + tsStr + ":"))
		mac.Write(body)
		expected := "v0=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return nil, fmt.Errorf("%w: invalid X-Slack-Signature", channelkit.ErrUnauthorizedWebhook)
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

func (a *slackAdapter) parseSlackPayload(trimmed []byte) (*channelkit.InboundParams, error) {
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
		return nil, &channelkit.WebhookChallengeError{
			StatusCode:  http.StatusOK,
			ContentType: "application/json",
			Body:        chalBody,
		}

	case "block_actions":
		if len(envelope.Actions) == 0 {
			return nil, errors.New("slack block_actions missing actions")
		}
		act := envelope.Actions[0]
		if err := channelkit.ValidateCallbackToken(act.Value); err != nil {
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
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: envelope.Channel.ID,
			ExternalUserID:   "slack:" + envelope.User.ID,
			SenderName:       actorName,
			Text:             act.Value,
			RawEvent:         channelkit.BuildRawEventWithMsgID("card_action", a.AdapterKey(), act.Value, act.BlockID, act.ActionID, dlvID, envelope.Message.TS, trimmed),
		}, nil

	case "event_callback":
		if envelope.Event.SubType == "bot_message" || (envelope.Event.BotID != "" && envelope.Event.User == "") {
			return nil, fmt.Errorf("%w: slack bot message ignored", errSlackEventIgnored)
		}
		if (envelope.Event.Type != "message" && envelope.Event.Type != "app_mention") || strings.TrimSpace(envelope.Event.Text) == "" {
			return nil, fmt.Errorf("%w: unsupported slack event_callback event.type=%q", errSlackEventIgnored, envelope.Event.Type)
		}
		return &channelkit.InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: envelope.Event.Channel,
			ExternalUserID:   "slack:" + envelope.Event.User,
			Text:             envelope.Event.Text,
			RawEvent:         channelkit.BuildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", envelope.EventID, envelope.Event.TS, trimmed),
		}, nil

	default:
		return nil, fmt.Errorf("unsupported slack webhook type %q", envelope.Type)
	}
}
