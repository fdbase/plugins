package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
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
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	internalchannelkit "github.com/fdbase/plugins/internal/channelkit"
	"github.com/fdbase/plugins/internal/netsecutil"
)

// ChannelSpec defines immutable metadata, egress allowlist, and protocol traits
// for one official stateless Go IM channel adapter hosted by fdbase-channel-worker.
type ChannelSpec struct {
	Slug          string
	Driver        string
	DisplayNameEN string
	DisplayNameZH string
	DescriptionEN string
	DescriptionZH string
	EgressDomains []string
	DefaultTier   string
	Dialect       string
	APIBaseURL    string
}

var channelScopes = []string{
	"channel:send",
	"channel:receive",
	"approval:decide",
	"conv:write",
}

var officialChannels = []ChannelSpec{
	{
		Slug:          "channel-slack",
		Driver:        "slack",
		DisplayNameEN: "Slack",
		DisplayNameZH: "Slack",
		DescriptionEN: "Slack IM channel adapter (Block Kit cards, webhooks, and Socket Mode).",
		DescriptionZH: "Slack 即时通讯频道适配器（Block Kit 卡片、Webhook 与 Socket Mode）。",
		EgressDomains: []string{"slack.com", "hooks.slack.com", "files.slack.com", "wss-primary.slack.com", "wss-backup.slack.com"},
		DefaultTier:   internalchannelkit.TierNativeCard,
		Dialect:       "slack.block_kit.v1",
		APIBaseURL:    "https://slack.com",
	},
	{
		Slug:          "channel-telegram",
		Driver:        "telegram",
		DisplayNameEN: "Telegram",
		DisplayNameZH: "Telegram",
		DescriptionEN: "Telegram Bot API IM channel adapter with inline keyboards.",
		DescriptionZH: "Telegram Bot API 即时通讯频道适配器，支持内联按钮键盘。",
		EgressDomains: []string{"api.telegram.org"},
		DefaultTier:   internalchannelkit.TierInlineButtons,
		Dialect:       "telegram.inline_keyboard.v1",
		APIBaseURL:    "https://api.telegram.org",
	},
	{
		Slug:          "channel-dingtalk",
		Driver:        "dingtalk",
		DisplayNameEN: "DingTalk",
		DisplayNameZH: "钉钉",
		DescriptionEN: "DingTalk enterprise IM channel adapter with ActionCard support.",
		DescriptionZH: "钉钉企业即时通讯频道适配器，支持 ActionCard 交互卡片。",
		EgressDomains: []string{"oapi.dingtalk.com", "api.dingtalk.com"},
		DefaultTier:   internalchannelkit.TierNativeCard,
		Dialect:       "dingtalk.action_card.v1",
		APIBaseURL:    "https://api.dingtalk.com",
	},
	{
		Slug:          "channel-wechat-clawbot",
		Driver:        "wechat-clawbot",
		DisplayNameEN: "WeChat",
		DisplayNameZH: "微信",
		DescriptionEN: "WeChat Clawbot IM channel adapter with plaintext command fallback.",
		DescriptionZH: "微信 Clawbot 即时通讯频道适配器，支持纯文本指令降级。",
		EgressDomains: []string{"api.weixin.qq.com", "qyapi.weixin.qq.com"},
		DefaultTier:   internalchannelkit.TierPlaintextCommand,
		Dialect:       "wechat.plaintext.v1",
		APIBaseURL:    "https://api.weixin.qq.com",
	},
	{
		Slug:          "channel-discord",
		Driver:        "discord",
		DisplayNameEN: "Discord",
		DisplayNameZH: "Discord",
		DescriptionEN: "Discord IM channel adapter with embeds and message components.",
		DescriptionZH: "Discord 即时通讯频道适配器，支持 Embed 与交互组件。",
		EgressDomains: []string{"discord.com", "gateway.discord.gg", "cdn.discordapp.com"},
		DefaultTier:   internalchannelkit.TierNativeCard,
		Dialect:       "discord.components.v1",
		APIBaseURL:    "https://discord.com",
	},
	{
		Slug:          "channel-whatsapp-cloud",
		Driver:        "whatsapp-cloud",
		DisplayNameEN: "WhatsApp",
		DisplayNameZH: "WhatsApp",
		DescriptionEN: "Meta WhatsApp Cloud API IM channel adapter with interactive buttons.",
		DescriptionZH: "Meta WhatsApp Cloud API 即时通讯频道适配器，支持交互按钮。",
		EgressDomains: []string{"graph.facebook.com"},
		DefaultTier:   internalchannelkit.TierInlineButtons,
		Dialect:       "whatsapp.interactive.v1",
		APIBaseURL:    "https://graph.facebook.com",
	},
	{
		Slug:          "channel-teams",
		Driver:        "teams",
		DisplayNameEN: "Microsoft Teams",
		DisplayNameZH: "Microsoft Teams",
		DescriptionEN: "Microsoft Teams Bot Framework IM channel adapter with Adaptive Cards.",
		DescriptionZH: "Microsoft Teams Bot Framework 即时通讯频道适配器，支持 Adaptive Cards。",
		EgressDomains: []string{"login.microsoftonline.com", "smba.trafficmanager.net", "api.botframework.com"},
		DefaultTier:   internalchannelkit.TierNativeCard,
		Dialect:       "teams.adaptive_card.v1",
		APIBaseURL:    "https://api.botframework.com",
	},
	{
		Slug:          "channel-feishu",
		Driver:        "feishu",
		DisplayNameEN: "Feishu / Lark",
		DisplayNameZH: "飞书",
		DescriptionEN: "Feishu / Lark IM channel adapter with interactive Card JSON v2.",
		DescriptionZH: "飞书 / Lark 即时通讯频道适配器，支持交互式卡片。",
		EgressDomains: []string{"open.feishu.cn", "open.larksuite.com"},
		DefaultTier:   internalchannelkit.TierNativeCard,
		Dialect:       "feishu.interactive.v2",
		APIBaseURL:    "https://open.feishu.cn",
	},
	{
		Slug:          "channel-wecom",
		Driver:        "wecom",
		DisplayNameEN: "WeCom (Enterprise WeChat)",
		DisplayNameZH: "企业微信",
		DescriptionEN: "WeCom enterprise IM channel adapter with template cards.",
		DescriptionZH: "企业微信即时通讯频道适配器，支持模板卡片。",
		EgressDomains: []string{"qyapi.weixin.qq.com"},
		DefaultTier:   internalchannelkit.TierNativeCard,
		Dialect:       "wecom.template_card.v1",
		APIBaseURL:    "https://qyapi.weixin.qq.com",
	},
	{
		Slug:          "channel-email",
		Driver:        "email",
		DisplayNameEN: "Enterprise Email (SMTP/IMAP & XOAUTH2)",
		DisplayNameZH: "企业邮箱（SMTP/IMAP & XOAUTH2）",
		DescriptionEN: "Enterprise Email channel adapter supporting SMTP/IMAP and XOAUTH2.",
		DescriptionZH: "企业邮箱频道适配器，支持 SMTP/IMAP 与 XOAUTH2。",
		EgressDomains: []string{"oauth2.googleapis.com", "login.microsoftonline.com", "smtp.gmail.com", "imap.gmail.com", "smtp.office365.com", "outlook.office365.com"},
		DefaultTier:   internalchannelkit.TierPlaintextCommand,
		Dialect:       "email.multipart.v1",
		APIBaseURL:    "https://oauth2.googleapis.com",
	},
}

var channelCatalogBySlug = func() map[string]ChannelSpec {
	m := make(map[string]ChannelSpec, len(officialChannels))
	for _, spec := range officialChannels {
		m[spec.Slug] = spec
	}
	return m
}()

// AllChannelSlugs returns a fresh slice of all 10 official channel slugs in canonical order.
func AllChannelSlugs() []string {
	out := make([]string, len(officialChannels))
	for i, spec := range officialChannels {
		out[i] = spec.Slug
	}
	return out
}

// LookupChannelSpec returns a copy of the ChannelSpec for slug if it is one of the 10 official channels.
func LookupChannelSpec(slug string) (ChannelSpec, bool) {
	spec, ok := channelCatalogBySlug[strings.TrimSpace(slug)]
	if !ok {
		return ChannelSpec{}, false
	}
	spec.EgressDomains = slices.Clone(spec.EgressDomains)
	return spec, true
}

// SelectChannelSpecs parses --plugins / FDBASE_WORKER_PLUGINS ("all" or comma-separated slugs).
// Unknown, empty, or duplicate slugs fail closed.
func SelectChannelSpecs(raw string) ([]ChannelSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		out := make([]ChannelSpec, len(officialChannels))
		for i, spec := range officialChannels {
			spec.EgressDomains = slices.Clone(spec.EgressDomains)
			out[i] = spec
		}
		return out, nil
	}

	parts := strings.Split(trimmed, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]ChannelSpec, 0, len(parts))
	for _, part := range parts {
		slug := strings.TrimSpace(part)
		if slug == "" {
			return nil, fmt.Errorf("channel-worker: invalid empty plugin slug in %q", raw)
		}
		if _, dup := seen[slug]; dup {
			return nil, fmt.Errorf("channel-worker: duplicate plugin slug %q", slug)
		}
		spec, ok := LookupChannelSpec(slug)
		if !ok {
			return nil, fmt.Errorf("channel-worker: unknown channel plugin slug %q (allowed: %s)", slug, strings.Join(AllChannelSlugs(), ", "))
		}
		seen[slug] = struct{}{}
		out = append(out, spec)
	}
	if len(out) == 0 {
		return nil, errors.New("channel-worker: at least one channel plugin must be selected")
	}
	return out, nil
}

// BuildChannelManifest builds and validates an isolated extsdk.ManifestV2 for spec.
func BuildChannelManifest(spec ChannelSpec, version, transport, endpoint, socketPath string) (*extsdk.ManifestV2, error) {
	ver := strings.TrimSpace(version)
	if ver == "" {
		ver = Version
	}
	rtEndpoint := ""
	switch transport {
	case "unix_socket":
		if sp := strings.TrimSpace(socketPath); sp != "" && !strings.Contains(sp, "..") {
			rtEndpoint = "unix://" + sp
		}
	default:
		rtEndpoint = strings.TrimSpace(endpoint)
	}

	manifest := &extsdk.ManifestV2{
		SchemaVersion: extsdk.SchemaVersionV2,
		ID:            "fdbase." + spec.Slug,
		Slug:          spec.Slug,
		Version:       ver,
		Name: map[string]string{
			"en":    spec.DisplayNameEN,
			"zh-CN": spec.DisplayNameZH,
		},
		Description: map[string]string{
			"en":    spec.DescriptionEN,
			"zh-CN": spec.DescriptionZH,
		},
		License: "Apache-2.0",
		Runtime: extsdk.RuntimeSpec{
			Tier:        extsdk.TierSidecar,
			Transport:   extsdk.TransportType(transport),
			Endpoint:    rtEndpoint,
			Healthcheck: "/healthz",
		},
		Provides: []string{
			"cap.channel.driver/v1",
			"ext.channel." + spec.Slug,
			"ext.channel.adapter." + spec.Driver,
		},
		DeclaredScopes: slices.Clone(channelScopes),
		Permissions: extsdk.Permissions{
			RequiredRole:  "member",
			Scopes:        slices.Clone(channelScopes),
			EgressDomains: slices.Clone(spec.EgressDomains),
		},
	}
	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("channel-worker: manifest validation failed for %s: %w", spec.Slug, err)
	}
	return manifest, nil
}

// ValidateCardIR validates an AbstractCardIR and strictly enforces the <=32B callback token invariant.
func ValidateCardIR(card *extsdk.AbstractCardIR) error {
	if err := card.Validate(); err != nil {
		return err
	}
	for i, act := range card.Actions {
		if len(act.CallbackToken) == 0 || len(act.CallbackToken) > extsdk.MaxCallbackTokenBytes {
			return fmt.Errorf("card action[%d].callback_token length %d exceeds max %d bytes", i, len(act.CallbackToken), extsdk.MaxCallbackTokenBytes)
		}
	}
	return nil
}

// RenderChannelCard validates card and renders a channel-specific native payload + fallback text.
func RenderChannelCard(spec ChannelSpec, card *extsdk.AbstractCardIR) (*internalchannelkit.RenderCardResult, error) {
	if err := ValidateCardIR(card); err != nil {
		return nil, err
	}
	actions := make([]map[string]string, 0, len(card.Actions))
	for _, act := range card.Actions {
		actions = append(actions, map[string]string{
			"id":             act.ID,
			"label":          act.Label,
			"style":          act.Style,
			"callback_token": act.CallbackToken,
		})
	}
	sections := make([]map[string]any, 0, len(card.Sections))
	for _, sec := range card.Sections {
		item := map[string]any{}
		if sec.Heading != "" {
			item["heading"] = sec.Heading
		}
		if sec.Markdown != "" {
			item["markdown"] = sec.Markdown
		}
		if len(sec.Fields) > 0 {
			keys := internalchannelkit.SortedKeys(sec.Fields)
			ordered := make([]map[string]string, 0, len(keys))
			for _, k := range keys {
				ordered = append(ordered, map[string]string{"key": k, "value": sec.Fields[k]})
			}
			item["fields"] = ordered
		}
		sections = append(sections, item)
	}

	nativeObj := map[string]any{
		"adapter":       spec.Driver,
		"dialect":       spec.Dialect,
		"card_id":       card.CardID,
		"title":         card.Title,
		"summary":       card.Summary,
		"sections":      sections,
		"actions":       actions,
		"fallback_text": card.FallbackText,
	}
	if card.FallbackURL != "" {
		nativeObj["fallback_url"] = card.FallbackURL
	}
	rawNative, err := json.Marshal(nativeObj)
	if err != nil {
		return nil, fmt.Errorf("marshal native card payload: %w", err)
	}

	text := strings.TrimSpace(card.FallbackText)
	if card.FallbackURL != "" && !strings.Contains(text, card.FallbackURL) {
		text = text + "\n" + card.FallbackURL
	}

	return &internalchannelkit.RenderCardResult{
		Adapter:               spec.Driver,
		Tier:                  spec.DefaultTier,
		Dialect:               spec.Dialect,
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         rawNative,
		Text:                  text,
		FallbackURL:           card.FallbackURL,
	}, nil
}

// VerifyChannelWebhook performs fail-closed webhook signature verification using a transient per-call secret.
// Secrets are never persisted in slot state.
func VerifyChannelWebhook(spec ChannelSpec, req wireclient.HTTPInvokeParams, secret string, now time.Time) (wireclient.HTTPInvokeResult, error) {
	secret = strings.TrimSpace(secret)
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// Mode B unified FDBase HMAC signature check when Mode B headers are supplied.
	modeBSig := internalchannelkit.HeaderCI(req.Headers, internalchannelkit.HeaderFDBaseSignature)
	modeBTS := internalchannelkit.HeaderCI(req.Headers, internalchannelkit.HeaderFDBaseTimestamp)
	if modeBSig != "" || modeBTS != "" {
		if secret == "" {
			return wireclient.JSONResponse(http.StatusUnauthorized, map[string]any{
				"ok":    false,
				"error": "missing transient webhook secret for Mode B verification",
			}), nil
		}
		if err := internalchannelkit.VerifyModeBWebhook(secret, modeBTS, modeBSig, req.Body, now, internalchannelkit.DefaultReplayWindow); err != nil {
			return wireclient.JSONResponse(http.StatusUnauthorized, map[string]any{
				"ok":    false,
				"error": netsecutil.ScrubSecrets(err.Error(), secret),
			}), nil
		}
		return finalizeVerifiedWebhook(spec, req, secret)
	}

	// Provider-native fail-closed verification.
	if secret == "" {
		return wireclient.JSONResponse(http.StatusUnauthorized, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("%s: missing transient webhook verification secret", spec.Slug),
		}), nil
	}

	if err := verifyProviderSignature(spec.Driver, req, secret, now); err != nil {
		return wireclient.JSONResponse(http.StatusUnauthorized, map[string]any{
			"ok":    false,
			"error": netsecutil.ScrubSecrets(err.Error(), secret),
		}), nil
	}
	return finalizeVerifiedWebhook(spec, req, secret)
}

func finalizeVerifiedWebhook(spec ChannelSpec, req wireclient.HTTPInvokeParams, secret string) (wireclient.HTTPInvokeResult, error) {
	// Parse optional JSON payload to detect provider challenges or validate callback_token <= 32B.
	var payload map[string]any
	if len(req.Body) > 0 {
		_ = json.Unmarshal(req.Body, &payload)
	}

	// Slack/Feishu URL verification challenge after signature verification.
	if challenge, ok := payload["challenge"].(string); ok && strings.TrimSpace(challenge) != "" {
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"challenge": challenge,
		}), nil
	}

	// Enforce <=32B callback_token invariant on any inbound callback payload.
	if tok, ok := payload["callback_token"].(string); ok && tok != "" {
		if len(tok) > extsdk.MaxCallbackTokenBytes {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": fmt.Sprintf("callback_token exceeds max %d bytes", extsdk.MaxCallbackTokenBytes),
			}), nil
		}
	}

	return wireclient.JSONResponse(http.StatusOK, map[string]any{
		"ok":       true,
		"verified": true,
		"slug":     spec.Slug,
		"driver":   spec.Driver,
		"path":     req.Path,
	}), nil
}

func verifyProviderSignature(driver string, req wireclient.HTTPInvokeParams, secret string, now time.Time) error {
	switch driver {
	case "slack":
		ts := internalchannelkit.HeaderCI(req.Headers, "X-Slack-Request-Timestamp")
		sig := internalchannelkit.HeaderCI(req.Headers, "X-Slack-Signature")
		if ts == "" || sig == "" {
			return errors.New("slack webhook missing X-Slack-Request-Timestamp or X-Slack-Signature")
		}
		tsVal, err := strconv.ParseInt(ts, 10, 64)
		if err != nil || !internalchannelkit.WithinReplayWindow(now.Unix(), tsVal, int64(internalchannelkit.DefaultReplayWindow/time.Second)) {
			return errors.New("slack webhook timestamp outside replay window")
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte("v0:" + ts + ":"))
		mac.Write(req.Body)
		expected := "v0=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return errors.New("slack webhook signature mismatch")
		}
		return nil

	case "telegram":
		got := internalchannelkit.HeaderCI(req.Headers, "X-Telegram-Bot-Api-Secret-Token")
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
			return errors.New("telegram webhook secret token mismatch")
		}
		return nil

	case "whatsapp-cloud":
		sig := internalchannelkit.HeaderCI(req.Headers, "X-Hub-Signature-256")
		if !strings.HasPrefix(sig, "sha256=") {
			return errors.New("whatsapp webhook missing X-Hub-Signature-256")
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(req.Body)
		expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return errors.New("whatsapp webhook signature mismatch")
		}
		return nil

	case "dingtalk":
		ts := internalchannelkit.HeaderCI(req.Headers, "timestamp")
		sign := internalchannelkit.HeaderCI(req.Headers, "sign")
		if ts == "" || sign == "" {
			return errors.New("dingtalk webhook missing timestamp or sign header")
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(ts + "\n" + secret))
		expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(expected), []byte(sign)) != 1 {
			return errors.New("dingtalk webhook signature mismatch")
		}
		return nil

	case "feishu":
		sig := internalchannelkit.HeaderCI(req.Headers, "X-Lark-Signature")
		ts := internalchannelkit.HeaderCI(req.Headers, "X-Lark-Request-Timestamp")
		nonce := internalchannelkit.HeaderCI(req.Headers, "X-Lark-Request-Nonce")
		if sig != "" && ts != "" {
			h := sha256.New()
			h.Write([]byte(ts))
			h.Write([]byte(nonce))
			h.Write([]byte(secret))
			h.Write(req.Body)
			expected := hex.EncodeToString(h.Sum(nil))
			if !hmac.Equal([]byte(expected), []byte(sig)) {
				return errors.New("feishu webhook signature mismatch")
			}
			return nil
		}
		var bodyObj struct {
			Token  string `json:"token"`
			Header struct {
				Token string `json:"token"`
			} `json:"header"`
		}
		if err := json.Unmarshal(req.Body, &bodyObj); err == nil {
			tok := bodyObj.Header.Token
			if tok == "" {
				tok = bodyObj.Token
			}
			if tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(secret)) == 1 {
				return nil
			}
		}
		return errors.New("feishu webhook signature/token verification failed")

	case "wecom", "wechat-clawbot":
		q, _ := url.ParseQuery(req.Query)
		sig := q.Get("msg_signature")
		if sig == "" {
			sig = q.Get("signature")
		}
		ts := q.Get("timestamp")
		nonce := q.Get("nonce")
		if sig == "" || ts == "" || nonce == "" {
			return fmt.Errorf("%s webhook missing signature query parameters", driver)
		}
		parts := []string{secret, ts, nonce}
		if len(req.Body) > 0 && q.Get("msg_signature") != "" {
			parts = append(parts, string(req.Body))
		}
		slices.Sort(parts)
		sum := sha256.Sum256([]byte(strings.Join(parts, "")))
		expected := hex.EncodeToString(sum[:])
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return fmt.Errorf("%s webhook signature mismatch", driver)
		}
		return nil

	default:
		// Discord, Teams, Email: require HMAC-SHA256 bearer/signature header matching transient secret.
		sig := internalchannelkit.HeaderCI(req.Headers, "X-Channel-Signature")
		if sig == "" {
			sig = internalchannelkit.HeaderCI(req.Headers, "X-Hub-Signature-256")
		}
		if !strings.HasPrefix(sig, "sha256=") {
			return fmt.Errorf("%s webhook missing sha256 signature header", driver)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(req.Body)
		expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return fmt.Errorf("%s webhook signature mismatch", driver)
		}
		return nil
	}
}
