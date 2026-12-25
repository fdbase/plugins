package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/mail"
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
	defaultEmailSlug = "channel-email"

	MethodChannelInbound  = "channel.inbound"
	MethodChannelOutbound = "channel.outbound"
	MethodChannelUpdate   = "channel.update"
	MethodChannelHealth   = "channel.health"
)

// Config configures the standalone Enterprise Email (SMTP/IMAP & XOAUTH2) channel sidecar.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	HeartbeatInterval time.Duration

	ProviderPreset    string // "generic" | "gmail" | "microsoft365"
	AuthMode          string // "xoauth2" | "password"
	IMAPHost          string
	IMAPPort          int
	SMTPHost          string
	SMTPPort          int
	Username          string
	Password          string
	OAuthTenantID     string
	OAuthEndpointURL  string
	OAuthClientID     string
	OAuthClientSecret string
	OAuthRefreshToken string
	OAuthAccessToken  string
	FromAddress       string
	DefaultRecipient  string
	PollInterval      time.Duration
	PWABaseURL         string
	PWASignSecret      string
	DryRun             bool
	DisableIMAPPolling bool

	// Governed outbound reply controls (ADR-0014 §5.4).
	HostAPIBaseURL          string
	AllowedRecipientDomains []string
	MaxOutboundPerWindow    int
	OutboundRateWindow      time.Duration
	MaxAttachmentBytes      int64

	HTTPClient        *http.Client
	TLSConfig         *tls.Config
	DialContext       func(ctx context.Context, network, addr string) (net.Conn, error)
	ImplicitSMTPTLS   bool
	AllowInsecureAuth bool
	AllowCustomBase   bool // test seam for local mock SMTP/IMAP/OAuth servers
	Now               func() time.Time

	ApprovalVerifier  ApprovalVerifier
	AttachmentFetcher AttachmentFetcher
	EventPublisher    func(ctx context.Context, req extsdk.EventPublishRequest) error
	InboundDispatcher func(ctx context.Context, in *InboundParams) error
}

// ApplyPresets fills standard Gmail / Microsoft 365 IMAP & SMTP endpoints when omitted.
func (c *Config) ApplyPresets() {
	switch strings.ToLower(strings.TrimSpace(c.ProviderPreset)) {
	case "gmail", "google":
		if c.IMAPHost == "" {
			c.IMAPHost = "imap.gmail.com"
		}
		if c.IMAPPort == 0 {
			c.IMAPPort = 993
		}
		if c.SMTPHost == "" {
			c.SMTPHost = "smtp.gmail.com"
		}
		if c.SMTPPort == 0 {
			c.SMTPPort = 587
		}
		if c.AuthMode == "" {
			c.AuthMode = "xoauth2"
		}
	case "microsoft365", "m365", "outlook":
		if c.IMAPHost == "" {
			c.IMAPHost = "outlook.office365.com"
		}
		if c.IMAPPort == 0 {
			c.IMAPPort = 993
		}
		if c.SMTPHost == "" {
			c.SMTPHost = "smtp.office365.com"
		}
		if c.SMTPPort == 0 {
			c.SMTPPort = 587
		}
		if c.AuthMode == "" {
			c.AuthMode = "xoauth2"
		}
	default:
		if c.AuthMode == "" {
			if strings.TrimSpace(c.OAuthRefreshToken) != "" || strings.TrimSpace(c.OAuthAccessToken) != "" {
				c.AuthMode = "xoauth2"
			} else {
				c.AuthMode = "password"
			}
		}
		if c.IMAPPort == 0 {
			c.IMAPPort = 993
		}
		if c.SMTPPort == 0 {
			c.SMTPPort = 587
		}
	}
	if strings.TrimSpace(c.FromAddress) == "" {
		c.FromAddress = strings.TrimSpace(c.Username)
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 30 * time.Second
	}
}

// OutboundParams is dispatched by control plane via `channel.outbound` or `channel.update`.
type OutboundParams struct {
	DeliveryID          string                  `json:"delivery_id,omitempty"`
	ChannelID           string                  `json:"channel_id,omitempty"`
	Target              string                  `json:"target,omitempty"`
	Cc                  []string                `json:"cc,omitempty"`
	Subject             string                  `json:"subject,omitempty"`
	Text                string                  `json:"text,omitempty"`
	HTML                string                  `json:"html,omitempty"`
	Card                *extsdk.AbstractCardIR  `json:"card,omitempty"`
	ReplyTo             string                  `json:"reply_to,omitempty"`
	InReplyTo           string                  `json:"in_reply_to,omitempty"`
	References          []string                `json:"references,omitempty"`
	OutboundID          string                  `json:"outbound_id,omitempty"`
	Attachments         []OutboundAttachmentRef `json:"attachments,omitempty"`
	ApprovalID          string                  `json:"approval_id,omitempty"`
	ApprovedPayloadHash string                  `json:"approved_payload_hash,omitempty"`
	UpdateMessageID     string                  `json:"update_message_id,omitempty"`
	ExternalMessageID   string                  `json:"external_message_id,omitempty"`
	Update              bool                    `json:"update,omitempty"`
	DryRun              *bool                   `json:"dry_run,omitempty"`
}

// RenderCardResult holds the rendered plaintext + HTML email approval card.
type RenderCardResult struct {
	Adapter               string          `json:"adapter"`
	Tier                  string          `json:"tier"`
	Dialect               string          `json:"dialect"`
	CardID                string          `json:"card_id"`
	MaxCallbackTokenBytes int             `json:"max_callback_token_bytes"`
	NativePayload         json.RawMessage `json:"native_payload"`
	Subject               string          `json:"subject"`
	Text                  string          `json:"text"`
	HTML                  string          `json:"html"`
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
	ChannelID        string              `json:"channel_id"`
	ExternalThreadID string              `json:"external_thread_id"`
	ExternalUserID   string              `json:"external_user_id"`
	SenderName       string              `json:"sender_name,omitempty"`
	Text             string              `json:"text"`
	Attachments      []InboundAttachment `json:"attachments,omitempty"`
	RawEvent         json.RawMessage     `json:"raw_event,omitempty"`
}

type rawEventEnvelope struct {
	EventType         string `json:"event_type"`
	Adapter           string `json:"adapter"`
	CallbackToken     string `json:"callback_token,omitempty"`
	ActionID          string `json:"action_id,omitempty"`
	Note              string `json:"note,omitempty"`
	DeliveryID        string `json:"delivery_id,omitempty"`
	ExternalMessageID string `json:"external_message_id,omitempty"`
	Subject           string `json:"subject,omitempty"`
}

// Plugin implements the standalone Enterprise Email sidecar over ext/wire v2.
type Plugin struct {
	cfg               Config
	manifest          *extsdk.Manifest
	manifestV2        *extsdk.ManifestV2
	client            *wireclient.Client
	httpClient        *http.Client
	tokenSource       *OAuth2TokenSource
	nowFn             func() time.Time
	rateLimiter       *OutboundRateLimiter
	approvalVerifier  ApprovalVerifier
	attachmentFetcher AttachmentFetcher

	seenMu    sync.Mutex
	seenKeys  map[string]struct{}
	seenOrder []string

	sentMu    sync.Mutex
	sentCache map[string]*SendReplyResult
	sentOrder []string
}

// NewPlugin validates the embedded manifest and constructs an Enterprise Email channel sidecar.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifest(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded channel-email manifest: %w", err)
	}
	cfg.ApplyPresets()
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportReverseWS)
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

	var ts *OAuth2TokenSource
	if strings.EqualFold(cfg.AuthMode, "xoauth2") &&
		(strings.TrimSpace(cfg.OAuthRefreshToken) != "" || strings.TrimSpace(cfg.OAuthAccessToken) != "") {
		ts, err = newOAuth2TokenSource(cfg, mCopy.Permissions.EgressDomains, hc)
		if err != nil {
			return nil, err
		}
	}

	approvalVerifier := cfg.ApprovalVerifier
	attachmentFetcher := cfg.AttachmentFetcher
	if strings.TrimSpace(cfg.HostAPIBaseURL) != "" {
		if _, baseErr := parseHostAPIBaseURL(cfg.HostAPIBaseURL); baseErr != nil {
			return nil, fmt.Errorf("channel-email: invalid host_api_base_url: %w", baseErr)
		}
		hostHTTP := &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return errors.New("redirects disabled for FDBase host control-plane requests")
			},
		}
		if approvalVerifier == nil {
			approvalVerifier = &HTTPApprovalVerifier{
				BaseURL: cfg.HostAPIBaseURL,
				Token:   cfg.Token,
				Client:  hostHTTP,
			}
		}
		if attachmentFetcher == nil {
			attachmentFetcher = &HTTPAttachmentFetcher{
				BaseURL: cfg.HostAPIBaseURL,
				Token:   cfg.Token,
				Client:  hostHTTP,
			}
		}
	}

	p := &Plugin{
		cfg:               cfg,
		manifest:          &mCopy,
		manifestV2:        mv2,
		httpClient:        hc,
		tokenSource:       ts,
		nowFn:             cfg.Now,
		rateLimiter:       NewOutboundRateLimiter(cfg.MaxOutboundPerWindow, cfg.OutboundRateWindow, cfg.Now),
		approvalVerifier:  approvalVerifier,
		attachmentFetcher: attachmentFetcher,
		seenKeys:          make(map[string]struct{}),
		sentCache:         make(map[string]*SendReplyResult),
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
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodActionExecute,
			wireclient.MethodEventDeliver,
			wireclient.MethodPluginHealth,
		},
		Metadata: map[string]string{
			"driver": "email",
		},
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "channel-email sidecar ready",
			CheckedAt: p.nowFn(),
		}
	}).HandleMethod(MethodChannelOutbound, p.handleOutboundRPC).
		HandleMethod(MethodChannelUpdate, p.handleUpdateRPC).
		HandleMethod(MethodChannelHealth, p.handleChannelHealthRPC).
		HandleTool(SendReplyToolSpec(), p.handleSendReplyTool).
		HandleActionExecute(p.handleActionExecute).
		HandleEvent(p.HandleDomainEvent)

	return p, nil
}

func (p *Plugin) isXOAUTH2() bool {
	return strings.EqualFold(strings.TrimSpace(p.cfg.AuthMode), "xoauth2")
}

func (p *Plugin) secrets() []string {
	return []string{
		p.cfg.Password,
		p.cfg.OAuthClientSecret,
		p.cfg.OAuthRefreshToken,
		p.cfg.OAuthAccessToken,
		p.cfg.PWASignSecret,
		p.cfg.Token,
	}
}

// Run starts the ext/wire v2 sidecar session and optional IMAP polling loop.
// When DisableIMAPPolling is true (e.g., when ext-mail-archive owns mailbox ingestion),
// IMAP polling is disabled and approval replies arrive via ext.ext-mail-archive.approval_command.detected.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()

	if !p.cfg.DisableIMAPPolling && !p.cfg.DryRun && strings.TrimSpace(p.cfg.IMAPHost) != "" && strings.TrimSpace(p.cfg.Username) != "" {
		go p.runIMAPPoller(ctx)
	}

	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (p *Plugin) runIMAPPoller(ctx context.Context) {
	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			emails, err := p.PollIMAPUnseen(ctx)
			if err != nil {
				continue
			}
			for _, em := range emails {
				in, fresh := p.NormalizeInboundEmail(em)
				if fresh && p.client != nil {
					_, _ = p.client.Call(ctx, MethodChannelInbound, in)
				}
			}
		}
	}
}

// NormalizeInboundEmail converts a parsed RFC 5322 email into InboundParams, deduplicating by MessageID/UID.
func (p *Plugin) NormalizeInboundEmail(em ParsedEmail) (*InboundParams, bool) {
	dedupKey := firstNonEmpty(em.MessageID, em.UID)
	if !p.markSeen(dedupKey) {
		return nil, false
	}

	bodyText := strings.TrimSpace(em.TextBody)
	if bodyText == "" {
		bodyText = strings.TrimSpace(em.HTMLBody)
	}

	ev := rawEventEnvelope{
		EventType:         "message.received",
		Adapter:           "email",
		DeliveryID:        dedupKey,
		ExternalMessageID: em.MessageID,
		Subject:           em.Subject,
	}
	if act, cbTok, note, ok := ParseApprovalReplyCommand(bodyText); ok {
		ev.EventType = "card.action"
		ev.ActionID = act
		ev.CallbackToken = cbTok
		ev.Note = note
	}
	rawEv, _ := json.Marshal(ev)

	content := bodyText
	if em.Subject != "" && ev.EventType == "message.received" {
		content = "[" + em.Subject + "]\n" + bodyText
	}
	return &InboundParams{
		ChannelID:        p.cfg.Slug,
		ExternalThreadID: firstNonEmpty(em.ThreadKey, em.FromAddress),
		ExternalUserID:   em.FromAddress,
		SenderName:       em.FromName,
		Text:             content,
		Attachments:      em.Attachments,
		RawEvent:         rawEv,
	}, true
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

// SignPWALink appends expires & HMAC-SHA256 sig parameters to rawURL.
func SignPWALink(secret, rawURL, id string, now time.Time, ttl time.Duration) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || strings.TrimSpace(secret) == "" {
		return rawURL
	}
	exp := strconv.FormatInt(now.UTC().Add(ttl).Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(id + ":" + exp))
	q := u.Query()
	q.Set("exp", exp)
	q.Set("sig", hex.EncodeToString(mac.Sum(nil)))
	u.RawQuery = q.Encode()
	return u.String()
}

// RenderCard renders an AbstractCardIR into email subject, plaintext commands, and HTML card body.
func (p *Plugin) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	if card == nil {
		return nil, errors.New("channel-email: card is nil")
	}
	if err := card.Validate(); err != nil {
		return nil, err
	}

	pwaURL := resolveFallbackURL(card, p.cfg.PWABaseURL)
	if pwaURL != "" && strings.TrimSpace(p.cfg.PWASignSecret) != "" {
		pwaURL = SignPWALink(p.cfg.PWASignSecret, pwaURL, card.CardID, p.nowFn(), 24*time.Hour)
	}

	var cmds []string
	for _, act := range card.Actions {
		if len(act.CallbackToken) == 0 || len(act.CallbackToken) > extsdk.MaxCallbackTokenBytes {
			return nil, fmt.Errorf("callback_token length %d must be between 1 and %d bytes", len(act.CallbackToken), extsdk.MaxCallbackTokenBytes)
		}
		if strings.EqualFold(act.ID, "reject") || act.Style == "danger" {
			cmds = append(cmds, "/驳回 "+act.CallbackToken)
		} else {
			cmds = append(cmds, "/批准 "+act.CallbackToken)
		}
	}

	var plain strings.Builder
	plain.WriteString(card.Title + "\n")
	if strings.TrimSpace(card.Summary) != "" {
		plain.WriteString(card.Summary + "\n")
	}
	for _, sec := range card.Sections {
		if sec.Heading != "" {
			plain.WriteString("\n" + sec.Heading + ":\n")
		}
		for _, k := range sortedKeys(sec.Fields) {
			plain.WriteString(fmt.Sprintf("- %s: %s\n", k, sec.Fields[k]))
		}
	}
	if len(cmds) > 0 {
		plain.WriteString("\nReply command: " + strings.Join(cmds, " | ") + "\n")
	}
	if pwaURL != "" {
		plain.WriteString("Open in FDBase PWA: " + pwaURL + "\n")
	}

	var hb strings.Builder
	hb.WriteString(`<!DOCTYPE html><html><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;color:#111;line-height:1.6;">`)
	hb.WriteString(`<div style="max-width:600px;margin:0 auto;border:1px solid #e5e5e5;border-radius:12px;padding:24px;">`)
	hb.WriteString(`<h2 style="margin:0 0 12px 0;font-size:18px;">` + html.EscapeString(card.Title) + `</h2>`)
	if strings.TrimSpace(card.Summary) != "" {
		hb.WriteString(`<p style="margin:0 0 16px 0;color:#444;">` + html.EscapeString(card.Summary) + `</p>`)
	}
	for _, sec := range card.Sections {
		if sec.Heading != "" {
			hb.WriteString(`<h3 style="margin:16px 0 8px 0;font-size:14px;color:#333;">` + html.EscapeString(sec.Heading) + `</h3>`)
		}
		if len(sec.Fields) > 0 {
			hb.WriteString(`<table style="width:100%;border-collapse:collapse;font-size:13px;">`)
			for _, k := range sortedKeys(sec.Fields) {
				hb.WriteString(`<tr><td style="padding:4px 8px 4px 0;color:#666;white-space:nowrap;">` + html.EscapeString(k) + `</td><td style="padding:4px 0;font-weight:500;">` + html.EscapeString(sec.Fields[k]) + `</td></tr>`)
			}
			hb.WriteString(`</table>`)
		}
	}
	if len(cmds) > 0 {
		hb.WriteString(`<div style="margin-top:16px;padding:12px;background:#f7f7f5;border-radius:8px;font-size:13px;">`)
		hb.WriteString(`<strong>Reply command / 邮件回复口令：</strong><br/><code>` + html.EscapeString(strings.Join(cmds, "  |  ")) + `</code>`)
		hb.WriteString(`</div>`)
	}
	if pwaURL != "" {
		hb.WriteString(`<p style="margin-top:20px;"><a href="` + html.EscapeString(pwaURL) + `" style="display:inline-block;padding:10px 18px;background:#111;color:#fff;text-decoration:none;border-radius:8px;font-weight:600;">Open Approval in FDBase PWA</a></p>`)
	}
	hb.WriteString(`</div></body></html>`)

	subject := "[FDBase Approval] " + card.Title
	payloadRaw, _ := json.Marshal(map[string]any{
		"subject": subject,
		"text":    plain.String(),
		"html":    hb.String(),
		"pwa_url": pwaURL,
	})
	return &RenderCardResult{
		Adapter:               "email",
		Tier:                  "plaintext_command",
		Dialect:               "email",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         payloadRaw,
		Subject:               subject,
		Text:                  plain.String(),
		HTML:                  hb.String(),
		FallbackURL:           pwaURL,
	}, nil
}

// Send dispatches an outbound reply or approval email over TLS SMTP (or dry-run).
func (p *Plugin) Send(ctx context.Context, params OutboundParams) (*OutboundResult, error) {
	dryRun := p.cfg.DryRun
	if params.DryRun != nil {
		dryRun = *params.DryRun
	}

	var (
		rendered  *RenderCardResult
		subject   = strings.TrimSpace(params.Subject)
		plainBody = params.Text
		htmlBody  = params.HTML
	)
	if params.Card != nil {
		var err error
		rendered, err = p.RenderCard(params.Card)
		if err != nil {
			return nil, err
		}
		if subject == "" {
			subject = rendered.Subject
		}
		plainBody = rendered.Text
		htmlBody = rendered.HTML
	}
	if subject == "" {
		subject = "[FDBase] Notification"
	}

	if dryRun {
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: "<dryrun-" + firstNonEmpty(params.DeliveryID, "email") + "@fdbase.local>",
			DeliveryID:        params.DeliveryID,
			Adapter:           "email",
			DryRun:            true,
			Updated:           params.Update,
			Rendered:          rendered,
		}, nil
	}

	to := firstNonEmpty(params.Target, params.ChannelID, p.cfg.DefaultRecipient)
	inReplyTo := firstNonEmpty(params.InReplyTo, params.ReplyTo)
	if len(params.Cc) > 0 || len(params.References) > 0 || len(params.Attachments) > 0 || strings.TrimSpace(params.OutboundID) != "" {
		from, err := sanitizeHeaderValue(firstNonEmpty(p.cfg.FromAddress, p.cfg.Username))
		if err != nil {
			return nil, fmt.Errorf("channel-email: invalid from_address: %w", err)
		}
		if parsedFrom, parseErr := mail.ParseAddress(from); parseErr == nil {
			from = parsedFrom.Address
		}
		toAddrs, ccAddrs, err := p.validateRecipients([]string{to}, params.Cc, nil, true)
		if err != nil {
			return nil, err
		}
		subject, err = sanitizeHeaderValue(subject)
		if err != nil {
			return nil, fmt.Errorf("channel-email: invalid subject: %w", err)
		}
		msgID := generateEmailMessageID(from)
		cleanInReplyTo, cleanRefs, err := SanitizeReferencesChain(inReplyTo, params.References, msgID)
		if err != nil {
			return nil, err
		}
		fetchedAtts, err := p.fetchAndVerifyAttachments(ctx, params.Attachments)
		if err != nil {
			return nil, err
		}
		outboundID, err := sanitizeHeaderValue(params.OutboundID)
		if err != nil {
			return nil, fmt.Errorf("channel-email: invalid outbound_id: %w", err)
		}
		if err := p.sendMailEnvelope(ctx, outboundMailEnvelope{
			From:        from,
			To:          toAddrs,
			Cc:          ccAddrs,
			Subject:     subject,
			MessageID:   msgID,
			InReplyTo:   cleanInReplyTo,
			References:  cleanRefs,
			OutboundID:  outboundID,
			PlainBody:   plainBody,
			HTMLBody:    htmlBody,
			Attachments: fetchedAtts,
			Now:         p.nowFn().UTC(),
		}); err != nil {
			return nil, err
		}
		return &OutboundResult{
			OK:                true,
			ExternalMessageID: msgID,
			DeliveryID:        params.DeliveryID,
			Adapter:           "email",
			Updated:           params.Update,
			Rendered:          rendered,
		}, nil
	}

	msgID, err := p.SendMail(ctx, to, subject, plainBody, htmlBody, inReplyTo)
	if err != nil {
		return nil, err
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: msgID,
		DeliveryID:        params.DeliveryID,
		Adapter:           "email",
		Updated:           params.Update,
		Rendered:          rendered,
	}, nil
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
		"driver":    "email",
		"connected": true,
	})
	return b, nil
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
