package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

const (
	// Version is the semantic version of the official fdbase-channel-plugin sidecar binary.
	Version = "1.0.0"

	// ProtocolVersion identifies FDBase Channel Plugin Protocol v1.0.
	ProtocolVersion = "fdbase.channel/v1"

	// JSON-RPC 2.0 standard error codes.
	rpcCodeParseError     = -32700
	rpcCodeInvalidRequest = -32600
	rpcCodeMethodNotFound = -32601
	rpcCodeInvalidParams  = -32602
	rpcCodeInternalError  = -32603

	// Card degradation tiers aligned with server/internal/ext/bridge/card_degrade.go.
	tierNativeCard       = "native_card"
	tierInlineButtons    = "inline_buttons"
	tierPlaintextCommand = "plaintext_command"
)

// RPCRequest models a JSON-RPC 2.0 request frame read from stdin.
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError models a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// RPCResponse models a JSON-RPC 2.0 response frame written to stdout.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// ProviderCapabilities declares Channel Plugin Protocol v1.0 rendering & token invariants.
type ProviderCapabilities struct {
	Tier                  string `json:"tier"`
	Dialect               string `json:"dialect"`
	SupportsCards         bool   `json:"supports_cards"`
	SupportsButtons       bool   `json:"supports_buttons"`
	SupportsUpdate        bool   `json:"supports_update"`
	MaxCallbackTokenBytes int    `json:"max_callback_token_bytes"`
	Unofficial            bool   `json:"unofficial"`
}

// InitParams configures the sidecar provider adapter via `channel.init`.
type InitParams struct {
	Provider string         `json:"provider,omitempty"`
	Config   map[string]any `json:"config,omitempty"`
}

// InitResult acknowledges `channel.init` with protocol version and provider capabilities.
type InitResult struct {
	OK              bool                 `json:"ok"`
	Provider        string               `json:"provider"`
	ProtocolVersion string               `json:"protocol_version"`
	Version         string               `json:"version"`
	Capabilities    ProviderCapabilities `json:"capabilities"`
}

// HealthResult reports runtime health via `channel.health`.
type HealthResult struct {
	extsdk.HealthStatus
	Provider        string `json:"provider"`
	Version         string `json:"version"`
	ProtocolVersion string `json:"protocol_version"`
	Initialized     bool   `json:"initialized"`
	UptimeMS        int64  `json:"uptime_ms"`
}

// RenderCardParams carries an extsdk.AbstractCardIR for `channel.render_card`.
type RenderCardParams struct {
	Card       *extsdk.AbstractCardIR `json:"card,omitempty"`
	ThreadKey  string                 `json:"thread_key,omitempty"`
	PWABaseURL string                 `json:"pwa_base_url,omitempty"`
}

// RenderCardResult carries the platform-native rendered card payload and fallback metadata.
type RenderCardResult struct {
	Provider              string          `json:"provider"`
	Tier                  string          `json:"tier"`
	Dialect               string          `json:"dialect"`
	CardID                string          `json:"card_id"`
	ShortID               string          `json:"short_id,omitempty"`
	MaxCallbackTokenBytes int             `json:"max_callback_token_bytes"`
	NativePayload         json.RawMessage `json:"native_payload"`
	Text                  string          `json:"text"`
	Commands              []string        `json:"commands,omitempty"`
	SignedPWAURL          string          `json:"signed_pwa_url,omitempty"`
}

// SendParams carries an outbound message or card dispatch request via `channel.send`.
type SendParams struct {
	ThreadKey string                 `json:"thread_key,omitempty"`
	Card      *extsdk.AbstractCardIR `json:"card,omitempty"`
	Text      string                 `json:"text,omitempty"`
	DryRun    *bool                  `json:"dry_run,omitempty"`
}

// SendResult reports outbound delivery receipt for `channel.send`.
type SendResult struct {
	OK                bool              `json:"ok"`
	Provider          string            `json:"provider"`
	ThreadKey         string            `json:"thread_key,omitempty"`
	ExternalMessageID string            `json:"external_message_id"`
	DryRun            bool              `json:"dry_run"`
	HTTPStatus        int               `json:"http_status,omitempty"`
	Rendered          *RenderCardResult `json:"rendered,omitempty"`
	SentAt            time.Time         `json:"sent_at"`
}

// ParseWebhookParams carries an inbound webhook or callback payload for `channel.parse_webhook`.
type ParseWebhookParams struct {
	Headers map[string]string `json:"headers,omitempty"`
	Body    json.RawMessage   `json:"body,omitempty"`
	RawBody string            `json:"raw_body,omitempty"`
}

// ParsedCardAction normalizes an interactive card click or plaintext approval command.
type ParsedCardAction struct {
	DeliveryID        string    `json:"delivery_id,omitempty"`
	CardID            string    `json:"card_id,omitempty"`
	ActionID          string    `json:"action_id,omitempty"`
	CallbackToken     string    `json:"callback_token"`
	ActorHandle       string    `json:"actor_handle"`
	ActorName         string    `json:"actor_name,omitempty"`
	ExternalThreadKey string    `json:"external_thread_key,omitempty"`
	ExternalMessageID string    `json:"external_message_id,omitempty"`
	Decision          string    `json:"decision,omitempty"` // "approved" | "rejected"
	ShortID           string    `json:"short_id,omitempty"`
	Note              string    `json:"note,omitempty"`
	OccurredAt        time.Time `json:"occurred_at"`
}

// ParseWebhookResult carries the normalized InboundMessage or ParsedCardAction.
type ParseWebhookResult struct {
	EventType      string                 `json:"event_type"` // "inbound_message" | "card_action"
	Provider       string                 `json:"provider"`
	InboundMessage *extsdk.InboundMessage `json:"inbound_message,omitempty"`
	CardAction     *ParsedCardAction      `json:"card_action,omitempty"`
}

// ShutdownParams carries optional shutdown metadata for `channel.shutdown`.
type ShutdownParams struct {
	Reason string `json:"reason,omitempty"`
}

// ShutdownResult acknowledges graceful shutdown via `channel.shutdown`.
type ShutdownResult struct {
	OK       bool   `json:"ok"`
	Provider string `json:"provider"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
}

// validateCardAndTokens enforces extsdk.AbstractCardIR.Validate() and the <=32B callback_token limit.
func validateCardAndTokens(card *extsdk.AbstractCardIR) error {
	if card == nil {
		return errors.New("card is required")
	}
	if err := card.Validate(); err != nil {
		return err
	}
	for i, act := range card.Actions {
		if len(act.CallbackToken) == 0 || len(act.CallbackToken) > extsdk.MaxCallbackTokenBytes {
			return fmt.Errorf("card action[%d] %q callback_token length %d exceeds %d-byte protocol limit",
				i, act.ID, len(act.CallbackToken), extsdk.MaxCallbackTokenBytes)
		}
	}
	return nil
}

// validateCallbackToken enforces the Channel Protocol v1.0 <=32B callback_token invariant on inbound callbacks.
func validateCallbackToken(token string) error {
	if len(token) == 0 || len(token) > extsdk.MaxCallbackTokenBytes {
		return fmt.Errorf("callback_token length %d must be between 1 and %d bytes", len(token), extsdk.MaxCallbackTokenBytes)
	}
	return nil
}

func extractCardShortID(card *extsdk.AbstractCardIR) string {
	for _, act := range card.Actions {
		tok := strings.TrimSpace(act.CallbackToken)
		if idx := strings.LastIndex(tok, ":"); idx >= 0 && idx < len(tok)-1 {
			return tok[idx+1:]
		}
	}
	return strings.TrimPrefix(strings.TrimSpace(card.CardID), "apv_")
}

func buildStructuredText(card *extsdk.AbstractCardIR) string {
	var b strings.Builder
	b.WriteString(card.Title)
	if strings.TrimSpace(card.Summary) != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(card.Summary))
	}
	for _, sec := range card.Sections {
		if strings.TrimSpace(sec.Heading) != "" {
			b.WriteString("\n\n")
			b.WriteString(strings.TrimSpace(sec.Heading))
		}
		if strings.TrimSpace(sec.Markdown) != "" && strings.TrimSpace(sec.Markdown) != strings.TrimSpace(card.Summary) {
			b.WriteString("\n")
			b.WriteString(strings.TrimSpace(sec.Markdown))
		}
		if len(sec.Fields) > 0 {
			for _, k := range sortedKeys(sec.Fields) {
				b.WriteString("\n- ")
				b.WriteString(k)
				b.WriteString(": ")
				b.WriteString(sec.Fields[k])
			}
		}
	}
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// signPWALink matches server/internal/ext/bridge/card_degrade.go SignPWALink exactly.
func signPWALink(secret, rawURL, id string, now time.Time, ttl time.Duration) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	if strings.TrimSpace(secret) == "" {
		return rawURL
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	exp := strconv.FormatInt(now.UTC().Add(ttl).Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("fdbase:pwa-approval:v1:"))
	mac.Write([]byte(id))
	mac.Write([]byte(":"))
	mac.Write([]byte(exp))
	sig := hex.EncodeToString(mac.Sum(nil)[:16])

	q := parsed.Query()
	if id != "" {
		q.Set("aid", id)
	}
	q.Set("exp", exp)
	q.Set("sig", sig)
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func resolvePWAURL(card *extsdk.AbstractCardIR, shortID, pwaBaseURL, signSecret string) string {
	rawURL := strings.TrimSpace(card.FallbackURL)
	base := strings.TrimRight(strings.TrimSpace(pwaBaseURL), "/")
	if rawURL == "" && base != "" && shortID != "" {
		rawURL = base + "/approvals/" + shortID
	} else if strings.HasPrefix(rawURL, "/") && base != "" {
		rawURL = base + rawURL
	}
	if rawURL == "" {
		return ""
	}
	if strings.TrimSpace(signSecret) != "" {
		return signPWALink(signSecret, rawURL, shortID, time.Now().UTC(), 24*time.Hour)
	}
	return rawURL
}

// parsePlaintextCommand matches server/internal/ext/bridge/card_degrade.go ParsePlaintextCommand.
func parsePlaintextCommand(text string) (decision, shortID, note string, ok bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", "", "", false
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return "", "", "", false
	}
	switch strings.ToLower(fields[0]) {
	case "/批准", "/同意", "/approve", "/ok":
		decision = "approved"
	case "/驳回", "/拒绝", "/reject", "/deny":
		decision = "rejected"
	default:
		return "", "", "", false
	}
	shortID = strings.TrimPrefix(strings.TrimSpace(fields[1]), "apv_")
	if shortID == "" {
		return "", "", "", false
	}
	if len(fields) > 2 {
		note = strings.TrimSpace(strings.Join(fields[2:], " "))
	}
	return decision, shortID, note, true
}

func parseCallbackTokenMeta(token string) (decision, shortID string) {
	parts := strings.Split(strings.TrimSpace(token), ":")
	if len(parts) == 3 && parts[0] == "apv" {
		switch parts[1] {
		case "ok", "approve", "approved":
			decision = "approved"
		case "no", "reject", "rejected":
			decision = "rejected"
		}
		shortID = parts[2]
	}
	return decision, shortID
}

func stringFromConfig(cfg map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := cfg[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func boolFromConfig(cfg map[string]any, key string) bool {
	if v, ok := cfg[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func stripTeamsAtMentions(s string) string {
	for {
		start := strings.Index(s, "<at>")
		if start < 0 {
			break
		}
		end := strings.Index(s[start:], "</at>")
		if end < 0 {
			break
		}
		s = s[:start] + s[start+end+len("</at>"):]
	}
	return strings.TrimSpace(s)
}
