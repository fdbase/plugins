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
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

// ProviderAdapter implements Channel Plugin Protocol v1.0 for one messaging platform.
type ProviderAdapter interface {
	Name() string
	Capabilities() ProviderCapabilities
	Init(cfg map[string]any) error
	RenderCard(card *extsdk.AbstractCardIR, pwaBaseOverride string) (*RenderCardResult, error)
	Send(ctx context.Context, client *http.Client, params SendParams) (*SendResult, error)
	ParseWebhook(headers map[string]string, body []byte) (*ParseWebhookResult, error)
}

func newProviderAdapter(provider string) (ProviderAdapter, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "slack":
		return &slackAdapter{}, nil
	case "telegram":
		return &telegramAdapter{apiBaseURL: "https://api.telegram.org", parseMode: "Markdown"}, nil
	case "dingtalk":
		return &dingtalkAdapter{}, nil
	case "wechat_clawbot", "wechat-clawbot":
		return &wechatClawBotAdapter{pwaBaseURL: "https://fdbase.local"}, nil
	case "discord":
		return &discordAdapter{apiBaseURL: "https://discord.com/api/v10"}, nil
	case "whatsapp_cloud", "whatsapp-cloud":
		return &whatsappCloudAdapter{apiBaseURL: "https://graph.facebook.com/v21.0"}, nil
	case "teams", "ms_teams", "msteams":
		return &teamsAdapter{serviceURL: "https://smba.trafficmanager.net/teams"}, nil
	default:
		return nil, fmt.Errorf("unsupported provider %q (supported: slack, telegram, dingtalk, wechat_clawbot, discord, whatsapp_cloud, teams)", provider)
	}
}

func effectiveDryRun(paramDryRun *bool, cfgDryRun bool) bool {
	if paramDryRun != nil {
		return *paramDryRun
	}
	return cfgDryRun
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, bearerToken string, payload []byte) (int, []byte, error) {
	authHeader := ""
	if strings.TrimSpace(bearerToken) != "" {
		authHeader = "Bearer " + strings.TrimSpace(bearerToken)
	}
	return postJSONWithAuth(ctx, client, endpoint, authHeader, payload)
}

func postJSONWithAuth(ctx context.Context, client *http.Client, endpoint string, authHeader string, payload []byte) (int, []byte, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if strings.TrimSpace(authHeader) != "" {
		req.Header.Set("Authorization", strings.TrimSpace(authHeader))
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, respBody, fmt.Errorf("upstream returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return resp.StatusCode, respBody, nil
}

// ============================================================================
// 1. Slack Adapter (Block Kit)
// ============================================================================

type slackAdapter struct {
	mu             sync.RWMutex
	botToken       string
	signingSecret  string
	webhookURL     string
	apiBaseURL     string
	defaultChannel string
	pwaBaseURL     string
	dryRun         bool
}

func (a *slackAdapter) Name() string { return "slack" }

func (a *slackAdapter) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Tier:                  tierNativeCard,
		Dialect:               "slack_block_kit",
		SupportsCards:         true,
		SupportsButtons:       true,
		SupportsUpdate:        true,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		Unofficial:            false,
	}
}

func (a *slackAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.botToken = stringFromConfig(cfg, "bot_token")
	a.signingSecret = stringFromConfig(cfg, "signing_secret")
	a.webhookURL = stringFromConfig(cfg, "webhook_url")
	a.apiBaseURL = stringFromConfig(cfg, "api_base_url")
	if a.apiBaseURL == "" {
		a.apiBaseURL = "https://slack.com"
	}
	a.defaultChannel = stringFromConfig(cfg, "default_channel")
	a.pwaBaseURL = stringFromConfig(cfg, "pwa_base_url")
	a.dryRun = boolFromConfig(cfg, "dry_run")
	return nil
}

func (a *slackAdapter) RenderCard(card *extsdk.AbstractCardIR, pwaBaseOverride string) (*RenderCardResult, error) {
	if err := validateCardAndTokens(card); err != nil {
		return nil, err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	if strings.TrimSpace(pwaBaseOverride) != "" {
		pwaBase = strings.TrimSpace(pwaBaseOverride)
	}
	shortID := extractCardShortID(card)
	pwaURL := resolvePWAURL(card, shortID, pwaBase, "")

	blocks := make([]map[string]any, 0, len(card.Sections)+4)
	blocks = append(blocks, map[string]any{
		"type": "header",
		"text": map[string]any{
			"type":  "plain_text",
			"text":  card.Title,
			"emoji": true,
		},
	})
	if strings.TrimSpace(card.Summary) != "" {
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
		if strings.TrimSpace(sec.Heading) != "" {
			textLines = append(textLines, "*"+strings.TrimSpace(sec.Heading)+"*")
		}
		if strings.TrimSpace(sec.Markdown) != "" && strings.TrimSpace(sec.Markdown) != strings.TrimSpace(card.Summary) {
			textLines = append(textLines, strings.TrimSpace(sec.Markdown))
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
					"text": fmt.Sprintf("*%s*\n%s", k, sec.Fields[k]),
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
					"text": fmt.Sprintf("<%s|Open in FDBase PWA>", pwaURL),
				},
			},
		})
	}

	payload := map[string]any{
		"text":   card.FallbackText,
		"blocks": blocks,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal slack block kit payload: %w", err)
	}
	return &RenderCardResult{
		Provider:              a.Name(),
		Tier:                  tierNativeCard,
		Dialect:               "slack_block_kit",
		CardID:                card.CardID,
		ShortID:               shortID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  buildStructuredText(card),
		SignedPWAURL:          pwaURL,
	}, nil
}

func (a *slackAdapter) Send(ctx context.Context, client *http.Client, params SendParams) (*SendResult, error) {
	a.mu.RLock()
	webhookURL := a.webhookURL
	apiBase := a.apiBaseURL
	botToken := a.botToken
	defaultCh := a.defaultChannel
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	threadKey := strings.TrimSpace(params.ThreadKey)
	if threadKey == "" {
		threadKey = defaultCh
	}

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var err error
		rendered, err = a.RenderCard(params.Card, "")
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rendered.NativePayload, &bodyMap); err != nil {
			return nil, err
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.send")
		}
		bodyMap = map[string]any{"text": params.Text}
	}
	if threadKey != "" {
		bodyMap["channel"] = threadKey
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		return &SendResult{
			OK:                true,
			Provider:          a.Name(),
			ThreadKey:         threadKey,
			ExternalMessageID: fmt.Sprintf("slack:dryrun:%d", now.UnixNano()),
			DryRun:            true,
			Rendered:          rendered,
			SentAt:            now,
		}, nil
	}

	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}

	endpoint := webhookURL
	token := ""
	if endpoint == "" {
		if botToken == "" {
			return nil, errors.New("slack send requires webhook_url or bot_token (or set dry_run=true)")
		}
		endpoint = strings.TrimRight(apiBase, "/") + "/api/chat.postMessage"
		token = botToken
	}

	status, respBody, err := postJSON(ctx, client, endpoint, token, payload)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("slack:%d", now.UnixNano())
	var parsed struct {
		TS string `json:"ts"`
	}
	if json.Unmarshal(respBody, &parsed) == nil && parsed.TS != "" {
		extID = parsed.TS
	}
	return &SendResult{
		OK:                true,
		Provider:          a.Name(),
		ThreadKey:         threadKey,
		ExternalMessageID: extID,
		DryRun:            false,
		HTTPStatus:        status,
		Rendered:          rendered,
		SentAt:            now,
	}, nil
}

func (a *slackAdapter) ParseWebhook(_ map[string]string, body []byte) (*ParseWebhookResult, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty slack webhook body")
	}
	// Support Slack form-encoded `payload=<json>` if passed as raw string.
	if bytes.HasPrefix(trimmed, []byte("payload=")) {
		vals, err := url.ParseQuery(string(trimmed))
		if err == nil && vals.Get("payload") != "" {
			trimmed = []byte(vals.Get("payload"))
		}
	}

	var envelope struct {
		Type    string `json:"type"`
		EventID string `json:"event_id"`
		User    struct {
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
			User    string `json:"user"`
			Channel string `json:"channel"`
			Text    string `json:"text"`
			TS      string `json:"ts"`
		} `json:"event"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil, fmt.Errorf("parse slack webhook JSON: %w", err)
	}

	now := time.Now().UTC()
	switch envelope.Type {
	case "block_actions":
		if len(envelope.Actions) == 0 {
			return nil, errors.New("slack block_actions missing actions")
		}
		act := envelope.Actions[0]
		if err := validateCallbackToken(act.Value); err != nil {
			return nil, err
		}
		dec, shortID := parseCallbackTokenMeta(act.Value)
		actorName := envelope.User.Name
		if actorName == "" {
			actorName = envelope.User.Username
		}
		return &ParseWebhookResult{
			EventType: "card_action",
			Provider:  a.Name(),
			CardAction: &ParsedCardAction{
				DeliveryID:        envelope.EventID,
				CardID:            act.BlockID,
				ActionID:          act.ActionID,
				CallbackToken:     act.Value,
				ActorHandle:       "slack:" + envelope.User.ID,
				ActorName:         actorName,
				ExternalThreadKey: envelope.Channel.ID,
				ExternalMessageID: envelope.Message.TS,
				Decision:          dec,
				ShortID:           shortID,
				OccurredAt:        now,
			},
		}, nil

	case "event_callback":
		if envelope.Event.Type != "message" || strings.TrimSpace(envelope.Event.Text) == "" {
			return nil, fmt.Errorf("unsupported slack event_callback event.type=%q", envelope.Event.Type)
		}
		return &ParseWebhookResult{
			EventType: "inbound_message",
			Provider:  a.Name(),
			InboundMessage: &extsdk.InboundMessage{
				SourceDriver:      "slack",
				ExternalThreadKey: envelope.Event.Channel,
				ExternalMessageID: envelope.Event.TS,
				SenderHandle:      "slack:" + envelope.Event.User,
				ContentMarkdown:   envelope.Event.Text,
				SentAt:            now,
			},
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

func (a *telegramAdapter) Name() string { return "telegram" }

func (a *telegramAdapter) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Tier:                  tierInlineButtons,
		Dialect:               "telegram_inline_keyboard",
		SupportsCards:         false,
		SupportsButtons:       true,
		SupportsUpdate:        true,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		Unofficial:            false,
	}
}

func (a *telegramAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.botToken = stringFromConfig(cfg, "bot_token")
	a.webhookSecret = stringFromConfig(cfg, "webhook_secret_token")
	if base := stringFromConfig(cfg, "api_base_url"); base != "" {
		a.apiBaseURL = base
	}
	a.defaultChatID = stringFromConfig(cfg, "default_chat_id")
	if pm := stringFromConfig(cfg, "parse_mode"); pm != "" {
		a.parseMode = pm
	}
	a.dryRun = boolFromConfig(cfg, "dry_run")
	return nil
}

func (a *telegramAdapter) RenderCard(card *extsdk.AbstractCardIR, pwaBaseOverride string) (*RenderCardResult, error) {
	if err := validateCardAndTokens(card); err != nil {
		return nil, err
	}
	a.mu.RLock()
	parseMode := a.parseMode
	a.mu.RUnlock()
	if parseMode == "" {
		parseMode = "Markdown"
	}

	shortID := extractCardShortID(card)
	pwaURL := resolvePWAURL(card, shortID, pwaBaseOverride, "")
	text := buildStructuredText(card)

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

	payload := map[string]any{
		"text":       text,
		"parse_mode": parseMode,
		"reply_markup": map[string]any{
			"inline_keyboard": rows,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal telegram inline keyboard payload: %w", err)
	}
	return &RenderCardResult{
		Provider:              a.Name(),
		Tier:                  tierInlineButtons,
		Dialect:               "telegram_inline_keyboard",
		CardID:                card.CardID,
		ShortID:               shortID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  text,
		SignedPWAURL:          pwaURL,
	}, nil
}

func (a *telegramAdapter) Send(ctx context.Context, client *http.Client, params SendParams) (*SendResult, error) {
	a.mu.RLock()
	botToken := a.botToken
	apiBase := a.apiBaseURL
	defaultChat := a.defaultChatID
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	chatID := strings.TrimSpace(params.ThreadKey)
	if chatID == "" {
		chatID = defaultChat
	}

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var err error
		rendered, err = a.RenderCard(params.Card, "")
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rendered.NativePayload, &bodyMap); err != nil {
			return nil, err
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.send")
		}
		bodyMap = map[string]any{"text": params.Text}
	}
	if chatID != "" {
		bodyMap["chat_id"] = chatID
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		return &SendResult{
			OK:                true,
			Provider:          a.Name(),
			ThreadKey:         chatID,
			ExternalMessageID: fmt.Sprintf("tg:dryrun:%d", now.UnixNano()),
			DryRun:            true,
			Rendered:          rendered,
			SentAt:            now,
		}, nil
	}
	if botToken == "" {
		return nil, errors.New("telegram send requires bot_token (or set dry_run=true)")
	}
	endpoint := strings.TrimRight(apiBase, "/") + "/bot" + botToken + "/sendMessage"
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	status, respBody, err := postJSON(ctx, client, endpoint, "", payload)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("tg:%d", now.UnixNano())
	var resp struct {
		OK     bool `json:"ok"`
		Result struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
	}
	if json.Unmarshal(respBody, &resp) == nil && resp.Result.MessageID != 0 {
		extID = strconv.FormatInt(resp.Result.MessageID, 10)
	}
	return &SendResult{
		OK:                true,
		Provider:          a.Name(),
		ThreadKey:         chatID,
		ExternalMessageID: extID,
		DryRun:            false,
		HTTPStatus:        status,
		Rendered:          rendered,
		SentAt:            now,
	}, nil
}

func (a *telegramAdapter) ParseWebhook(_ map[string]string, body []byte) (*ParseWebhookResult, error) {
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
	if err := json.Unmarshal(body, &update); err != nil {
		return nil, fmt.Errorf("parse telegram update JSON: %w", err)
	}

	now := time.Now().UTC()
	if update.CallbackQuery != nil {
		cq := update.CallbackQuery
		if err := validateCallbackToken(cq.Data); err != nil {
			return nil, err
		}
		dec, shortID := parseCallbackTokenMeta(cq.Data)
		actorName := cq.From.Username
		if actorName == "" {
			actorName = cq.From.FirstName
		}
		return &ParseWebhookResult{
			EventType: "card_action",
			Provider:  a.Name(),
			CardAction: &ParsedCardAction{
				DeliveryID:        cq.ID,
				CallbackToken:     cq.Data,
				ActorHandle:       fmt.Sprintf("telegram:%d", cq.From.ID),
				ActorName:         actorName,
				ExternalThreadKey: strconv.FormatInt(cq.Message.Chat.ID, 10),
				ExternalMessageID: strconv.FormatInt(cq.Message.MessageID, 10),
				Decision:          dec,
				ShortID:           shortID,
				OccurredAt:        now,
			},
		}, nil
	}

	if update.Message != nil && strings.TrimSpace(update.Message.Text) != "" {
		msg := update.Message
		sentAt := now
		if msg.Date > 0 {
			sentAt = time.Unix(msg.Date, 0).UTC()
		}
		senderName := msg.From.Username
		if senderName == "" {
			senderName = msg.From.FirstName
		}
		return &ParseWebhookResult{
			EventType: "inbound_message",
			Provider:  a.Name(),
			InboundMessage: &extsdk.InboundMessage{
				SourceDriver:      "telegram",
				ExternalThreadKey: strconv.FormatInt(msg.Chat.ID, 10),
				ExternalMessageID: strconv.FormatInt(msg.MessageID, 10),
				SenderHandle:      fmt.Sprintf("telegram:%d", msg.From.ID),
				SenderName:        senderName,
				ContentMarkdown:   msg.Text,
				SentAt:            sentAt,
			},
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
	robotWebhookURL string
	robotSignSecret string
	pwaBaseURL      string
	dryRun          bool
}

func (a *dingtalkAdapter) Name() string { return "dingtalk" }

func (a *dingtalkAdapter) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Tier:                  tierNativeCard,
		Dialect:               "dingtalk_action_card",
		SupportsCards:         true,
		SupportsButtons:       true,
		SupportsUpdate:        true,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		Unofficial:            false,
	}
}

func (a *dingtalkAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appKey = stringFromConfig(cfg, "app_key")
	a.appSecret = stringFromConfig(cfg, "app_secret")
	a.robotWebhookURL = stringFromConfig(cfg, "robot_webhook_url", "webhook_url")
	a.robotSignSecret = stringFromConfig(cfg, "robot_sign_secret")
	a.pwaBaseURL = stringFromConfig(cfg, "pwa_base_url")
	a.dryRun = boolFromConfig(cfg, "dry_run")
	return nil
}

func (a *dingtalkAdapter) RenderCard(card *extsdk.AbstractCardIR, pwaBaseOverride string) (*RenderCardResult, error) {
	if err := validateCardAndTokens(card); err != nil {
		return nil, err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	if strings.TrimSpace(pwaBaseOverride) != "" {
		pwaBase = strings.TrimSpace(pwaBaseOverride)
	}
	if pwaBase == "" {
		pwaBase = "https://fdbase.local"
	}

	shortID := extractCardShortID(card)
	pwaURL := resolvePWAURL(card, shortID, pwaBase, "")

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
		actionURL := fmt.Sprintf("%s/api/v1/channels/plugins/channel-dingtalk/callback?token=%s",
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
		Provider:              a.Name(),
		Tier:                  tierNativeCard,
		Dialect:               "dingtalk_action_card",
		CardID:                card.CardID,
		ShortID:               shortID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  buildStructuredText(card),
		SignedPWAURL:          pwaURL,
	}, nil
}

func (a *dingtalkAdapter) Send(ctx context.Context, client *http.Client, params SendParams) (*SendResult, error) {
	a.mu.RLock()
	webhookURL := a.robotWebhookURL
	signSecret := a.robotSignSecret
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	var rendered *RenderCardResult
	var payload []byte
	var err error
	if params.Card != nil {
		rendered, err = a.RenderCard(params.Card, "")
		if err != nil {
			return nil, err
		}
		payload = rendered.NativePayload
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.send")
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
		return &SendResult{
			OK:                true,
			Provider:          a.Name(),
			ThreadKey:         params.ThreadKey,
			ExternalMessageID: fmt.Sprintf("dingtalk:dryrun:%d", now.UnixNano()),
			DryRun:            true,
			Rendered:          rendered,
			SentAt:            now,
		}, nil
	}

	if webhookURL == "" {
		return nil, errors.New("dingtalk send requires robot_webhook_url (or set dry_run=true)")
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

	status, _, err := postJSON(ctx, client, targetURL, "", payload)
	if err != nil {
		return nil, err
	}
	return &SendResult{
		OK:                true,
		Provider:          a.Name(),
		ThreadKey:         params.ThreadKey,
		ExternalMessageID: fmt.Sprintf("dingtalk:%d", now.UnixNano()),
		DryRun:            false,
		HTTPStatus:        status,
		Rendered:          rendered,
		SentAt:            now,
	}, nil
}

func (a *dingtalkAdapter) ParseWebhook(_ map[string]string, body []byte) (*ParseWebhookResult, error) {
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
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse dingtalk webhook JSON: %w", err)
	}

	now := time.Now().UTC()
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
		dec, shortID := parseCallbackTokenMeta(cbToken)
		return &ParseWebhookResult{
			EventType: "card_action",
			Provider:  a.Name(),
			CardAction: &ParsedCardAction{
				DeliveryID:        raw.MsgID,
				CardID:            raw.OutTrackID,
				ActionID:          actionID,
				CallbackToken:     cbToken,
				ActorHandle:       "dingtalk:" + actor,
				ActorName:         raw.SenderNick,
				ExternalThreadKey: raw.ConversationID,
				ExternalMessageID: raw.MsgID,
				Decision:          dec,
				ShortID:           shortID,
				OccurredAt:        now,
			},
		}, nil
	}

	if raw.MsgType == "text" && raw.Text != nil && strings.TrimSpace(raw.Text.Content) != "" {
		return &ParseWebhookResult{
			EventType: "inbound_message",
			Provider:  a.Name(),
			InboundMessage: &extsdk.InboundMessage{
				SourceDriver:      "dingtalk",
				ExternalThreadKey: raw.ConversationID,
				ExternalMessageID: raw.MsgID,
				SenderHandle:      "dingtalk:" + raw.SenderStaffID,
				SenderName:        raw.SenderNick,
				ContentMarkdown:   strings.TrimSpace(raw.Text.Content),
				SentAt:            now,
			},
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

func (a *wechatClawBotAdapter) Name() string { return "wechat_clawbot" }

func (a *wechatClawBotAdapter) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Tier:                  tierPlaintextCommand,
		Dialect:               "wechat_clawbot_1v1",
		SupportsCards:         true,
		SupportsButtons:       false,
		SupportsUpdate:        false,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		Unofficial:            false,
	}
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

func (a *wechatClawBotAdapter) RenderCard(card *extsdk.AbstractCardIR, pwaBaseOverride string) (*RenderCardResult, error) {
	if err := validateCardAndTokens(card); err != nil {
		return nil, err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	pwaSecret := a.pwaSignSecret
	a.mu.RUnlock()
	if strings.TrimSpace(pwaBaseOverride) != "" {
		pwaBase = strings.TrimSpace(pwaBaseOverride)
	}
	if pwaSecret == "" {
		pwaSecret = "fdbase-clawbot-default-pwa-secret"
	}

	shortID := extractCardShortID(card)
	signedPWA := resolvePWAURL(card, shortID, pwaBase, pwaSecret)

	var cmds []string
	if len(card.Actions) > 0 && shortID != "" {
		cmds = []string{
			"/批准 " + shortID,
			"/驳回 " + shortID,
		}
	}

	var body strings.Builder
	body.WriteString(buildStructuredText(card))
	if len(cmds) > 0 {
		body.WriteString("\n\n回复口令 / Reply command:\n")
		body.WriteString(strings.Join(cmds, "  |  "))
	}
	if signedPWA != "" {
		body.WriteString("\n移动端审批直链 / Mobile PWA: ")
		body.WriteString(signedPWA)
	}

	tokens := make(map[string]string, len(card.Actions))
	for _, act := range card.Actions {
		tokens[act.ID] = act.CallbackToken
	}

	payload := map[string]any{
		"msgtype": "text",
		"text": map[string]any{
			"content": body.String(),
		},
		"clawbot_card": map[string]any{
			"mode":              "official_1v1",
			"unofficial_hook":   false,
			"card_id":           card.CardID,
			"short_id":          shortID,
			"commands":          cmds,
			"signed_pwa_url":    signedPWA,
			"callback_tokens":   tokens,
			"max_callback_byte": extsdk.MaxCallbackTokenBytes,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal wechat clawbot 1v1 payload: %w", err)
	}
	return &RenderCardResult{
		Provider:              a.Name(),
		Tier:                  tierPlaintextCommand,
		Dialect:               "wechat_clawbot_1v1",
		CardID:                card.CardID,
		ShortID:               shortID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  body.String(),
		Commands:              cmds,
		SignedPWAURL:          signedPWA,
	}, nil
}

func (a *wechatClawBotAdapter) Send(ctx context.Context, client *http.Client, params SendParams) (*SendResult, error) {
	a.mu.RLock()
	endpoint := a.apiEndpoint
	apiToken := a.apiToken
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var err error
		rendered, err = a.RenderCard(params.Card, "")
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rendered.NativePayload, &bodyMap); err != nil {
			return nil, err
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.send")
		}
		bodyMap = map[string]any{
			"msgtype": "text",
			"text":    map[string]any{"content": params.Text},
		}
	}
	if strings.TrimSpace(params.ThreadKey) != "" {
		bodyMap["to_user"] = strings.TrimSpace(params.ThreadKey)
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		return &SendResult{
			OK:                true,
			Provider:          a.Name(),
			ThreadKey:         params.ThreadKey,
			ExternalMessageID: fmt.Sprintf("clawbot:dryrun:%d", now.UnixNano()),
			DryRun:            true,
			Rendered:          rendered,
			SentAt:            now,
		}, nil
	}

	if endpoint == "" {
		return nil, errors.New("wechat_clawbot send requires api_endpoint (or set dry_run=true)")
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	status, _, err := postJSON(ctx, client, endpoint, apiToken, payload)
	if err != nil {
		return nil, err
	}
	return &SendResult{
		OK:                true,
		Provider:          a.Name(),
		ThreadKey:         params.ThreadKey,
		ExternalMessageID: fmt.Sprintf("clawbot:%d", now.UnixNano()),
		DryRun:            false,
		HTTPStatus:        status,
		Rendered:          rendered,
		SentAt:            now,
	}, nil
}

func (a *wechatClawBotAdapter) ParseWebhook(_ map[string]string, body []byte) (*ParseWebhookResult, error) {
	var raw struct {
		EventType     string `json:"event_type"`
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
		Note          string `json:"note"`
		Text          *struct {
			Content string `json:"content"`
		} `json:"text"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse wechat_clawbot webhook JSON: %w", err)
	}

	now := time.Now().UTC()
	userID := strings.TrimSpace(raw.FromUser)
	if userID == "" {
		userID = strings.TrimSpace(raw.OpenID)
	}
	threadKey := strings.TrimSpace(raw.SessionID)
	if threadKey == "" {
		threadKey = userID
	}

	// Explicit card_action callback (e.g. from signed Mobile PWA direct link).
	if strings.TrimSpace(raw.CallbackToken) != "" {
		if err := validateCallbackToken(raw.CallbackToken); err != nil {
			return nil, err
		}
		dec, shortID := parseCallbackTokenMeta(raw.CallbackToken)
		return &ParseWebhookResult{
			EventType: "card_action",
			Provider:  a.Name(),
			CardAction: &ParsedCardAction{
				DeliveryID:        raw.MsgID,
				CardID:            raw.CardID,
				ActionID:          raw.ActionID,
				CallbackToken:     raw.CallbackToken,
				ActorHandle:       "wechat_clawbot:" + userID,
				ActorName:         raw.SenderName,
				ExternalThreadKey: threadKey,
				ExternalMessageID: raw.MsgID,
				Decision:          dec,
				ShortID:           shortID,
				Note:              raw.Note,
				OccurredAt:        now,
			},
		}, nil
	}

	content := strings.TrimSpace(raw.Content)
	if content == "" && raw.Text != nil {
		content = strings.TrimSpace(raw.Text.Content)
	}
	if content == "" {
		return nil, errors.New("wechat_clawbot webhook missing text content or callback_token")
	}

	// Tier 3 plaintext approval command parsing ("/批准 <shortID> [note]" / "/驳回 <shortID> [note]").
	if decision, shortID, note, ok := parsePlaintextCommand(content); ok {
		actionID := "approve"
		token := "apv:ok:" + shortID
		if decision == "rejected" {
			actionID = "reject"
			token = "apv:no:" + shortID
		}
		if err := validateCallbackToken(token); err != nil {
			return nil, err
		}
		return &ParseWebhookResult{
			EventType: "card_action",
			Provider:  a.Name(),
			CardAction: &ParsedCardAction{
				DeliveryID:        raw.MsgID,
				CardID:            "apv_" + shortID,
				ActionID:          actionID,
				CallbackToken:     token,
				ActorHandle:       "wechat_clawbot:" + userID,
				ActorName:         raw.SenderName,
				ExternalThreadKey: threadKey,
				ExternalMessageID: raw.MsgID,
				Decision:          decision,
				ShortID:           shortID,
				Note:              note,
				OccurredAt:        now,
			},
		}, nil
	}

	return &ParseWebhookResult{
		EventType: "inbound_message",
		Provider:  a.Name(),
		InboundMessage: &extsdk.InboundMessage{
			SourceDriver:      "wechat_clawbot",
			ExternalThreadKey: threadKey,
			ExternalMessageID: raw.MsgID,
			SenderHandle:      "wechat_clawbot:" + userID,
			SenderName:        raw.SenderName,
			ContentMarkdown:   content,
			SentAt:            now,
		},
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

func (a *discordAdapter) Name() string { return "discord" }

func (a *discordAdapter) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Tier:                  tierNativeCard,
		Dialect:               "discord_embed_components",
		SupportsCards:         true,
		SupportsButtons:       true,
		SupportsUpdate:        true,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		Unofficial:            false,
	}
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

func (a *discordAdapter) RenderCard(card *extsdk.AbstractCardIR, pwaBaseOverride string) (*RenderCardResult, error) {
	if err := validateCardAndTokens(card); err != nil {
		return nil, err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	if strings.TrimSpace(pwaBaseOverride) != "" {
		pwaBase = strings.TrimSpace(pwaBaseOverride)
	}
	shortID := extractCardShortID(card)
	pwaURL := resolvePWAURL(card, shortID, pwaBase, "")

	embedFields := make([]map[string]any, 0)
	for _, sec := range card.Sections {
		if strings.TrimSpace(sec.Markdown) != "" && strings.TrimSpace(sec.Markdown) != strings.TrimSpace(card.Summary) {
			name := strings.TrimSpace(sec.Heading)
			if name == "" {
				name = "Details"
			}
			embedFields = append(embedFields, map[string]any{
				"name":   truncateRunes(name, 256),
				"value":  truncateRunes(sec.Markdown, 1024),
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
	if strings.TrimSpace(card.Summary) != "" {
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
			style := 2 // Secondary
			switch act.Style {
			case "primary":
				style = 1 // Primary
			case "danger":
				style = 4 // Danger
			}
			buttons = append(buttons, map[string]any{
				"type":      2, // Button component
				"style":     style,
				"label":     truncateRunes(act.Label, 80),
				"custom_id": act.CallbackToken,
			})
		}
		components = append(components, map[string]any{
			"type":       1, // ActionRow
			"components": buttons,
		})
	}
	if pwaURL != "" {
		components = append(components, map[string]any{
			"type": 1, // ActionRow
			"components": []map[string]any{
				{
					"type":  2, // Link Button
					"style": 5, // Link style
					"label": "Open in FDBase PWA",
					"url":   pwaURL,
				},
			},
		})
	}

	payload := map[string]any{
		"content":    card.FallbackText,
		"embeds":     []map[string]any{embed},
		"components": components,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal discord embed components payload: %w", err)
	}
	return &RenderCardResult{
		Provider:              a.Name(),
		Tier:                  tierNativeCard,
		Dialect:               "discord_embed_components",
		CardID:                card.CardID,
		ShortID:               shortID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  buildStructuredText(card),
		SignedPWAURL:          pwaURL,
	}, nil
}

func (a *discordAdapter) Send(ctx context.Context, client *http.Client, params SendParams) (*SendResult, error) {
	a.mu.RLock()
	webhookURL := a.webhookURL
	apiBase := a.apiBaseURL
	botToken := a.botToken
	defaultCh := a.defaultChannelID
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	channelID := strings.TrimSpace(params.ThreadKey)
	if channelID == "" {
		channelID = defaultCh
	}

	var rendered *RenderCardResult
	var payload []byte
	var err error
	if params.Card != nil {
		rendered, err = a.RenderCard(params.Card, "")
		if err != nil {
			return nil, err
		}
		payload = rendered.NativePayload
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.send")
		}
		payload, err = json.Marshal(map[string]any{"content": params.Text})
		if err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		return &SendResult{
			OK:                true,
			Provider:          a.Name(),
			ThreadKey:         channelID,
			ExternalMessageID: fmt.Sprintf("discord:dryrun:%d", now.UnixNano()),
			DryRun:            true,
			Rendered:          rendered,
			SentAt:            now,
		}, nil
	}

	endpoint := webhookURL
	authHeader := ""
	if endpoint == "" {
		if botToken == "" || channelID == "" {
			return nil, errors.New("discord send requires webhook_url or bot_token + channel thread_key (or set dry_run=true)")
		}
		endpoint = strings.TrimRight(apiBase, "/") + "/channels/" + url.PathEscape(channelID) + "/messages"
		authHeader = "Bot " + botToken
	}

	status, respBody, err := postJSONWithAuth(ctx, client, endpoint, authHeader, payload)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("discord:%d", now.UnixNano())
	var parsed struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(respBody, &parsed) == nil && parsed.ID != "" {
		extID = parsed.ID
	}
	return &SendResult{
		OK:                true,
		Provider:          a.Name(),
		ThreadKey:         channelID,
		ExternalMessageID: extID,
		DryRun:            false,
		HTTPStatus:        status,
		Rendered:          rendered,
		SentAt:            now,
	}, nil
}

func (a *discordAdapter) ParseWebhook(_ map[string]string, body []byte) (*ParseWebhookResult, error) {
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
		Type      int    `json:"type"`
		ID        string `json:"id"`
		ChannelID string `json:"channel_id"`
		EventType string `json:"t"`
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
		// Direct MESSAGE_CREATE payload fields
		Content string       `json:"content"`
		Author  *discordUser `json:"author"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil, fmt.Errorf("parse discord webhook JSON: %w", err)
	}

	now := time.Now().UTC()
	// Discord Interaction Type 3 = MESSAGE_COMPONENT (Button click).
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
		dec, shortID := parseCallbackTokenMeta(customID)
		actionID := customID
		cardID := ""
		if shortID != "" {
			cardID = "apv_" + shortID
		}
		switch dec {
		case "approved":
			actionID = "approve"
		case "rejected":
			actionID = "reject"
		}
		return &ParseWebhookResult{
			EventType: "card_action",
			Provider:  a.Name(),
			CardAction: &ParsedCardAction{
				DeliveryID:        envelope.ID,
				CardID:            cardID,
				ActionID:          actionID,
				CallbackToken:     customID,
				ActorHandle:       "discord:" + actor.ID,
				ActorName:         actorName,
				ExternalThreadKey: envelope.ChannelID,
				ExternalMessageID: msgID,
				Decision:          dec,
				ShortID:           shortID,
				OccurredAt:        now,
			},
		}, nil
	}

	// Discord Gateway MESSAGE_CREATE envelope (`{"t":"MESSAGE_CREATE","d":{...}}`)
	if strings.EqualFold(envelope.EventType, "MESSAGE_CREATE") && envelope.EventData != nil && strings.TrimSpace(envelope.EventData.Content) != "" {
		msg := envelope.EventData
		senderName := msg.Author.GlobalName
		if senderName == "" {
			senderName = msg.Author.Username
		}
		return &ParseWebhookResult{
			EventType: "inbound_message",
			Provider:  a.Name(),
			InboundMessage: &extsdk.InboundMessage{
				SourceDriver:      "discord",
				ExternalThreadKey: msg.ChannelID,
				ExternalMessageID: msg.ID,
				SenderHandle:      "discord:" + msg.Author.ID,
				SenderName:        senderName,
				ContentMarkdown:   strings.TrimSpace(msg.Content),
				SentAt:            now,
			},
		}, nil
	}

	// Flat Discord message payload
	if strings.TrimSpace(envelope.Content) != "" && envelope.Author != nil {
		senderName := envelope.Author.GlobalName
		if senderName == "" {
			senderName = envelope.Author.Username
		}
		return &ParseWebhookResult{
			EventType: "inbound_message",
			Provider:  a.Name(),
			InboundMessage: &extsdk.InboundMessage{
				SourceDriver:      "discord",
				ExternalThreadKey: envelope.ChannelID,
				ExternalMessageID: envelope.ID,
				SenderHandle:      "discord:" + envelope.Author.ID,
				SenderName:        senderName,
				ContentMarkdown:   strings.TrimSpace(envelope.Content),
				SentAt:            now,
			},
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

func (a *whatsappCloudAdapter) Name() string { return "whatsapp_cloud" }

func (a *whatsappCloudAdapter) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Tier:                  tierInlineButtons,
		Dialect:               "whatsapp_interactive_buttons",
		SupportsCards:         true,
		SupportsButtons:       true,
		SupportsUpdate:        false,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		Unofficial:            false,
	}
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

func (a *whatsappCloudAdapter) RenderCard(card *extsdk.AbstractCardIR, pwaBaseOverride string) (*RenderCardResult, error) {
	if err := validateCardAndTokens(card); err != nil {
		return nil, err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	if strings.TrimSpace(pwaBaseOverride) != "" {
		pwaBase = strings.TrimSpace(pwaBaseOverride)
	}
	shortID := extractCardShortID(card)
	pwaURL := resolvePWAURL(card, shortID, pwaBase, "")
	text := buildStructuredText(card)

	// Official Meta WhatsApp Business Cloud Interactive Reply Buttons allow up to 3 buttons,
	// each with a <=20-char title and an id strictly constrained to <=32B by FDBase protocol.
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

	payload := map[string]any{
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
				"text": truncateRunes(text, 1024),
			},
			"footer": map[string]any{
				"text": truncateRunes(footerText, 60),
			},
			"action": map[string]any{
				"buttons": buttons,
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal whatsapp interactive buttons payload: %w", err)
	}
	return &RenderCardResult{
		Provider:              a.Name(),
		Tier:                  tierInlineButtons,
		Dialect:               "whatsapp_interactive_buttons",
		CardID:                card.CardID,
		ShortID:               shortID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  text,
		SignedPWAURL:          pwaURL,
	}, nil
}

func (a *whatsappCloudAdapter) Send(ctx context.Context, client *http.Client, params SendParams) (*SendResult, error) {
	a.mu.RLock()
	accessToken := a.accessToken
	phoneNumberID := a.phoneNumberID
	apiBase := a.apiBaseURL
	defaultTo := a.defaultRecipient
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	recipient := strings.TrimSpace(params.ThreadKey)
	if recipient == "" {
		recipient = defaultTo
	}

	var rendered *RenderCardResult
	var bodyMap map[string]any
	if params.Card != nil {
		var err error
		rendered, err = a.RenderCard(params.Card, "")
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rendered.NativePayload, &bodyMap); err != nil {
			return nil, err
		}
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.send")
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

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		return &SendResult{
			OK:                true,
			Provider:          a.Name(),
			ThreadKey:         recipient,
			ExternalMessageID: fmt.Sprintf("wamid:dryrun:%d", now.UnixNano()),
			DryRun:            true,
			Rendered:          rendered,
			SentAt:            now,
		}, nil
	}

	if accessToken == "" || phoneNumberID == "" {
		return nil, errors.New("whatsapp_cloud send requires access_token and phone_number_id (or set dry_run=true)")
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
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if json.Unmarshal(respBody, &resp) == nil && len(resp.Messages) > 0 && resp.Messages[0].ID != "" {
		extID = resp.Messages[0].ID
	}
	return &SendResult{
		OK:                true,
		Provider:          a.Name(),
		ThreadKey:         recipient,
		ExternalMessageID: extID,
		DryRun:            false,
		HTTPStatus:        status,
		Rendered:          rendered,
		SentAt:            now,
	}, nil
}

func (a *whatsappCloudAdapter) ParseWebhook(_ map[string]string, body []byte) (*ParseWebhookResult, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty whatsapp_cloud webhook body")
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
		return nil, fmt.Errorf("parse whatsapp_cloud webhook JSON: %w", err)
	}

	now := time.Now().UTC()
	for _, entry := range webhook.Entry {
		for _, ch := range entry.Changes {
			if len(ch.Value.Messages) == 0 {
				continue
			}
			msg := ch.Value.Messages[0]
			contactName := ""
			for _, c := range ch.Value.Contacts {
				if c.WaID == msg.From || contactName == "" {
					contactName = c.Profile.Name
					if c.WaID == msg.From {
						break
					}
				}
			}
			sentAt := now
			if ts, err := strconv.ParseInt(strings.TrimSpace(msg.Timestamp), 10, 64); err == nil && ts > 0 {
				sentAt = time.Unix(ts, 0).UTC()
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
				dec, shortID := parseCallbackTokenMeta(replyID)
				actionID := replyID
				cardID := ""
				if shortID != "" {
					cardID = "apv_" + shortID
				}
				switch dec {
				case "approved":
					actionID = "approve"
				case "rejected":
					actionID = "reject"
				}
				return &ParseWebhookResult{
					EventType: "card_action",
					Provider:  a.Name(),
					CardAction: &ParsedCardAction{
						DeliveryID:        msg.ID,
						CardID:            cardID,
						ActionID:          actionID,
						CallbackToken:     replyID,
						ActorHandle:       "whatsapp_cloud:" + msg.From,
						ActorName:         contactName,
						ExternalThreadKey: msg.From,
						ExternalMessageID: msg.ID,
						Decision:          dec,
						ShortID:           shortID,
						OccurredAt:        sentAt,
					},
				}, nil
			}

			if msg.Type == "text" && msg.Text != nil && strings.TrimSpace(msg.Text.Body) != "" {
				return &ParseWebhookResult{
					EventType: "inbound_message",
					Provider:  a.Name(),
					InboundMessage: &extsdk.InboundMessage{
						SourceDriver:      "whatsapp_cloud",
						ExternalThreadKey: msg.From,
						ExternalMessageID: msg.ID,
						SenderHandle:      "whatsapp_cloud:" + msg.From,
						SenderName:        contactName,
						ContentMarkdown:   strings.TrimSpace(msg.Text.Body),
						SentAt:            sentAt,
					},
				}, nil
			}
		}
	}

	return nil, errors.New("whatsapp_cloud webhook contains neither interactive reply nor text message")
}

// ============================================================================
// 7. Microsoft Teams Adapter (Bot Framework + Adaptive Cards 1.5)
// ============================================================================

type teamsAdapter struct {
	mu                    sync.RWMutex
	appID                 string
	appPassword           string
	tenantID              string
	webhookURL            string
	serviceURL            string
	defaultConversationID string
	pwaBaseURL            string
	dryRun                bool
}

func (a *teamsAdapter) Name() string { return "teams" }

func (a *teamsAdapter) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Tier:                  tierNativeCard,
		Dialect:               "teams_adaptive_card_1_5",
		SupportsCards:         true,
		SupportsButtons:       true,
		SupportsUpdate:        true,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		Unofficial:            false,
	}
}

func (a *teamsAdapter) Init(cfg map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appID = stringFromConfig(cfg, "app_id")
	a.appPassword = stringFromConfig(cfg, "app_password")
	a.tenantID = stringFromConfig(cfg, "tenant_id")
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
	return nil
}

func (a *teamsAdapter) RenderCard(card *extsdk.AbstractCardIR, pwaBaseOverride string) (*RenderCardResult, error) {
	if err := validateCardAndTokens(card); err != nil {
		return nil, err
	}
	a.mu.RLock()
	pwaBase := a.pwaBaseURL
	a.mu.RUnlock()
	if strings.TrimSpace(pwaBaseOverride) != "" {
		pwaBase = strings.TrimSpace(pwaBaseOverride)
	}
	shortID := extractCardShortID(card)
	pwaURL := resolvePWAURL(card, shortID, pwaBase, "")

	bodyItems := make([]map[string]any, 0, len(card.Sections)*2+2)
	bodyItems = append(bodyItems, map[string]any{
		"type":   "TextBlock",
		"text":   card.Title,
		"weight": "Bolder",
		"size":   "Medium",
		"wrap":   true,
	})
	if strings.TrimSpace(card.Summary) != "" {
		bodyItems = append(bodyItems, map[string]any{
			"type": "TextBlock",
			"text": strings.TrimSpace(card.Summary),
			"wrap": true,
		})
	}
	for _, sec := range card.Sections {
		if strings.TrimSpace(sec.Heading) != "" {
			bodyItems = append(bodyItems, map[string]any{
				"type":    "TextBlock",
				"text":    strings.TrimSpace(sec.Heading),
				"weight":  "Bolder",
				"spacing": "Medium",
				"wrap":    true,
			})
		}
		if strings.TrimSpace(sec.Markdown) != "" && strings.TrimSpace(sec.Markdown) != strings.TrimSpace(card.Summary) {
			bodyItems = append(bodyItems, map[string]any{
				"type": "TextBlock",
				"text": strings.TrimSpace(sec.Markdown),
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

	payload := map[string]any{
		"type": "message",
		"text": card.FallbackText,
		"attachments": []map[string]any{
			{
				"contentType": "application/vnd.microsoft.card.adaptive",
				"contentUrl":  nil,
				"content":     adaptiveCard,
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal teams adaptive card payload: %w", err)
	}
	return &RenderCardResult{
		Provider:              a.Name(),
		Tier:                  tierNativeCard,
		Dialect:               "teams_adaptive_card_1_5",
		CardID:                card.CardID,
		ShortID:               shortID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         raw,
		Text:                  buildStructuredText(card),
		SignedPWAURL:          pwaURL,
	}, nil
}

func (a *teamsAdapter) Send(ctx context.Context, client *http.Client, params SendParams) (*SendResult, error) {
	a.mu.RLock()
	webhookURL := a.webhookURL
	serviceURL := a.serviceURL
	appPassword := a.appPassword
	defaultConv := a.defaultConversationID
	cfgDryRun := a.dryRun
	a.mu.RUnlock()

	convID := strings.TrimSpace(params.ThreadKey)
	if convID == "" {
		convID = defaultConv
	}

	var rendered *RenderCardResult
	var payload []byte
	var err error
	if params.Card != nil {
		rendered, err = a.RenderCard(params.Card, "")
		if err != nil {
			return nil, err
		}
		payload = rendered.NativePayload
	} else {
		if strings.TrimSpace(params.Text) == "" {
			return nil, errors.New("either card or text is required for channel.send")
		}
		payload, err = json.Marshal(map[string]any{
			"type": "message",
			"text": params.Text,
		})
		if err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	if effectiveDryRun(params.DryRun, cfgDryRun) {
		return &SendResult{
			OK:                true,
			Provider:          a.Name(),
			ThreadKey:         convID,
			ExternalMessageID: fmt.Sprintf("teams:dryrun:%d", now.UnixNano()),
			DryRun:            true,
			Rendered:          rendered,
			SentAt:            now,
		}, nil
	}

	endpoint := webhookURL
	token := ""
	if endpoint == "" {
		if serviceURL == "" || convID == "" {
			return nil, errors.New("teams send requires webhook_url or service_url + conversation thread_key (or set dry_run=true)")
		}
		endpoint = strings.TrimRight(serviceURL, "/") + "/v3/conversations/" + url.PathEscape(convID) + "/activities"
		token = appPassword
	}

	status, respBody, err := postJSON(ctx, client, endpoint, token, payload)
	if err != nil {
		return nil, err
	}
	extID := fmt.Sprintf("teams:%d", now.UnixNano())
	var parsed struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(respBody, &parsed) == nil && parsed.ID != "" {
		extID = parsed.ID
	}
	return &SendResult{
		OK:                true,
		Provider:          a.Name(),
		ThreadKey:         convID,
		ExternalMessageID: extID,
		DryRun:            false,
		HTTPStatus:        status,
		Rendered:          rendered,
		SentAt:            now,
	}, nil
}

func (a *teamsAdapter) ParseWebhook(_ map[string]string, body []byte) (*ParseWebhookResult, error) {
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

	now := time.Now().UTC()
	actorID := strings.TrimSpace(activity.From.AADObjectID)
	if actorID == "" {
		actorID = strings.TrimSpace(activity.From.ID)
	}

	// Adaptive Card Action.Submit (`type: "message"` with `value`) or Adaptive Card Universal Action (`type: "invoke"`, `name: "adaptiveCard/action"`).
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
			dec, shortID := parseCallbackTokenMeta(cbToken)
			if cardID == "" && shortID != "" {
				cardID = "apv_" + shortID
			}
			msgID := activity.ReplyToID
			if msgID == "" {
				msgID = activity.ID
			}
			return &ParseWebhookResult{
				EventType: "card_action",
				Provider:  a.Name(),
				CardAction: &ParsedCardAction{
					DeliveryID:        activity.ID,
					CardID:            cardID,
					ActionID:          actionID,
					CallbackToken:     cbToken,
					ActorHandle:       "teams:" + actorID,
					ActorName:         activity.From.Name,
					ExternalThreadKey: activity.Conversation.ID,
					ExternalMessageID: msgID,
					Decision:          dec,
					ShortID:           shortID,
					OccurredAt:        now,
				},
			}, nil
		}
	}

	if strings.EqualFold(activity.Type, "message") {
		cleanText := stripTeamsAtMentions(activity.Text)
		if cleanText != "" {
			return &ParseWebhookResult{
				EventType: "inbound_message",
				Provider:  a.Name(),
				InboundMessage: &extsdk.InboundMessage{
					SourceDriver:      "teams",
					ExternalThreadKey: activity.Conversation.ID,
					ExternalMessageID: activity.ID,
					SenderHandle:      "teams:" + actorID,
					SenderName:        activity.From.Name,
					ContentMarkdown:   cleanText,
					SentAt:            now,
				},
			}, nil
		}
	}

	return nil, errors.New("teams activity contains neither Adaptive Card Action.Submit nor text message")
}
