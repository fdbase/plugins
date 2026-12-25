package channelkit

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	// JSONRPCVersion is the JSON-RPC version for ext/wire v2 communication.
	JSONRPCVersion      = "2.0"
	WireProtocolVersion = "fdbase.wire/v2"

	// Canonical ext/wire v2 lifecycle methods and channel delivery RPC methods.
	MethodPluginRegister  = "plugin.register"
	MethodPluginHealth    = "plugin.health"
	MethodRPCCancel       = "rpc.cancel"
	MethodChannelInbound  = "channel.inbound"
	MethodChannelOutbound = "channel.outbound"
	MethodChannelUpdate   = "channel.update"

	// Plugin Reverse WS auth header accepted by GET /api/v1/ext/wire/ws.
	HeaderPluginToken = "X-FDBase-Plugin-Token"

	// Mode B HMAC Webhook headers.
	HeaderFDBaseSignature  = "X-FDBase-Signature"
	HeaderFDBaseTimestamp  = "X-FDBase-Timestamp"
	HeaderFDBaseDeliveryID = "X-FDBase-Delivery-Id"
	ModeBSignaturePrefix   = "sha256="
	DefaultReplayWindow    = 300 * time.Second

	// JSON-RPC 2.0 standard error codes + wire v2 cancellation code.
	RPCCodeParseError     = -32700
	RPCCodeInvalidRequest = -32600
	RPCCodeMethodNotFound = -32601
	RPCCodeInvalidParams  = -32602
	RPCCodeInternalError  = -32603
	RPCCodeCanceled       = -32800

	// Card degradation tiers.
	TierNativeCard       = "native_card"
	TierInlineButtons    = "inline_buttons"
	TierPlaintextCommand = "plaintext_command"
)

// ErrUnauthorizedWebhook indicates a failed provider-native webhook signature verification.
var ErrUnauthorizedWebhook = errors.New("unauthorized provider webhook signature")

// WebhookChallengeError signals a verified provider handshake response (e.g. Slack url_verification, Discord PING)
// that handleWebhookHTTP should answer directly without forwarding as channel.inbound.
type WebhookChallengeError struct {
	StatusCode  int
	ContentType string
	Body        []byte
}

func (e *WebhookChallengeError) Error() string {
	return "provider webhook verification challenge"
}

// WebhookChallengeHandler is optionally implemented by adapters that support HTTP GET webhook verification
// handshakes (e.g. Meta WhatsApp Cloud hub.verify_token).
type WebhookChallengeHandler interface {
	VerifyChallenge(r *http.Request) (status int, contentType string, body []byte, handled bool)
}

// BatchWebhookParser is optionally implemented by adapters whose webhook payloads can carry multiple
// inbound messages in a single delivery (e.g. Meta WhatsApp Cloud entry/changes/messages batches).
type BatchWebhookParser interface {
	ParseWebhookBatch(headers map[string]string, body []byte) ([]InboundParams, error)
}

// BackgroundIngressRunner is optionally implemented by channel adapters that maintain
// a persistent inbound connection directly to the IM provider (e.g. Slack Socket Mode).
type BackgroundIngressRunner interface {
	HasBackgroundIngress() bool
	RunIngress(ctx context.Context, client *http.Client, emit func(context.Context, InboundParams) error, logger *slog.Logger) error
}

// ProviderAdapter implements outbound delivery, card rendering, and inbound webhook normalization
// for one official IM platform over ext/wire v2 JSON-RPC 2.0.
type ProviderAdapter interface {
	AdapterKey() string
	Slug() string
	Driver() string
	Capabilities() []string
	Init(cfg map[string]any) error
	HasWebhookSecret() bool
	RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error)
	Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error)
	ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error)
}

// internalModeBVerifiedKey is an internal-only map key (containing a NUL byte, impossible in
// HTTP headers) set exclusively by handleWebhookHTTP AFTER Mode B HMAC verification succeeds.
const internalModeBVerifiedKey = "\x00fdbase-mode-b-verified"

// HeaderCI performs a case-insensitive lookup in a flat HTTP header map.
func HeaderCI(headers map[string]string, name string) string {
	if len(headers) == 0 {
		return ""
	}
	if v, ok := headers[name]; ok {
		return strings.TrimSpace(v)
	}
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// IsModeBVerified reports whether handleWebhookHTTP cryptographically verified Mode B HMAC
// on the request that produced headers.
func IsModeBVerified(headers map[string]string) bool {
	return headers != nil && headers[internalModeBVerifiedKey] == "1"
}

// ShouldVerifyProviderSig decides whether provider-native signature verification must run.
func ShouldVerifyProviderSig(headers map[string]string, secret string, nativeHeaders ...string) bool {
	if strings.TrimSpace(secret) == "" {
		return false
	}
	for _, h := range nativeHeaders {
		if HeaderCI(headers, h) != "" {
			return true
		}
	}
	// Only skip provider-native verification when handleWebhookHTTP cryptographically
	// verified Mode B HMAC and explicitly stamped the unspoofable internal marker.
	if IsModeBVerified(headers) {
		return false
	}
	return true
}

// EffectiveDryRun resolves per-call dry_run override over adapter configuration.
func EffectiveDryRun(paramDryRun *bool, cfgDryRun bool) bool {
	if paramDryRun != nil {
		return *paramDryRun
	}
	return cfgDryRun
}

// RPCError models a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

// RPCFrame models a bidirectional JSON-RPC 2.0 frame exchanged over ext/wire v2.
type RPCFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RegisterParams is sent by the plugin via `plugin.register` on ext/wire v2.
type RegisterParams struct {
	PluginSlug          string              `json:"plugin_slug"`
	Version             string              `json:"version"`
	Transport           string              `json:"transport,omitempty"`
	Capabilities        []string            `json:"capabilities"`
	Adapters            []string            `json:"adapters"`
	AdapterCapabilities map[string][]string `json:"adapter_capabilities,omitempty"`
	Manifest            *extsdk.ManifestV2  `json:"manifest,omitempty"`
	Metadata            map[string]string   `json:"metadata,omitempty"`
}

// PluginHealthReport is sent by the plugin for `plugin.health` heartbeats on ext/wire v2.
type PluginHealthReport struct {
	PluginSlug string            `json:"plugin_slug,omitempty"`
	Healthy    *bool             `json:"healthy,omitempty"`
	State      string            `json:"state,omitempty"`
	Message    string            `json:"message,omitempty"`
	Details    map[string]string `json:"details,omitempty"`
}

// CancelParams is received via `rpc.cancel` notifications to abort in-flight RPCs.
type CancelParams struct {
	ID     json.RawMessage `json:"id"`
	Reason string          `json:"reason,omitempty"`
}

// InboundAttachment carries an optional attachment on `channel.inbound`.
type InboundAttachment struct {
	FileName      string `json:"file_name,omitempty"`
	MimeType      string `json:"mime_type,omitempty"`
	ContentURL    string `json:"content_url,omitempty"`
	ContentBase64 string `json:"content_base64,omitempty"`
	SizeBytes     int64  `json:"size_bytes,omitempty"`
}

// InboundParams is sent by the plugin to control plane via `channel.inbound`.
type InboundParams struct {
	ChannelID        string              `json:"channel_id"`
	ExternalThreadID string              `json:"external_thread_id"`
	ExternalUserID   string              `json:"external_user_id"`
	SenderName       string              `json:"sender_name,omitempty"`
	Text             string              `json:"text"`
	Attachments      []InboundAttachment `json:"attachments,omitempty"`
	RawEvent         json.RawMessage     `json:"raw_event,omitempty"`
}

// OutboundParams is dispatched by control plane to the plugin via `channel.outbound` or `channel.update`.
type OutboundParams struct {
	DeliveryID        string                 `json:"delivery_id,omitempty"`
	ChannelID         string                 `json:"channel_id,omitempty"`
	Target            string                 `json:"target,omitempty"`
	Text              string                 `json:"text,omitempty"`
	Card              *extsdk.AbstractCardIR `json:"card,omitempty"`
	ReplyTo           string                 `json:"reply_to,omitempty"`
	UpdateMessageID   string                 `json:"update_message_id,omitempty"`
	ExternalMessageID string                 `json:"external_message_id,omitempty"`
	Update            bool                   `json:"update,omitempty"`
	DryRun            *bool                  `json:"dry_run,omitempty"`
}

// ResolveUpdateMessageID returns the target platform message ID when params requests
// an in-place message/card update, or "" for a normal new message / threaded reply.
func ResolveUpdateMessageID(params OutboundParams) string {
	if id := strings.TrimSpace(params.UpdateMessageID); id != "" {
		return id
	}
	if id := strings.TrimSpace(params.ExternalMessageID); id != "" {
		return id
	}
	if params.Update {
		return strings.TrimSpace(params.ReplyTo)
	}
	return ""
}

// OutboundResult is returned by the plugin for `channel.outbound` and `channel.update`.
type OutboundResult struct {
	OK                bool              `json:"ok"`
	ExternalMessageID string            `json:"external_message_id"`
	DeliveryID        string            `json:"delivery_id,omitempty"`
	Adapter           string            `json:"adapter,omitempty"`
	DryRun            bool              `json:"dry_run,omitempty"`
	Updated           bool              `json:"updated,omitempty"`
	HTTPStatus        int               `json:"http_status,omitempty"`
	Rendered          *RenderCardResult `json:"rendered,omitempty"`
}

// HealthResult is returned by `/healthz` and used to synthesize `plugin.health`.
type HealthResult struct {
	OK        bool     `json:"ok"`
	Slug      string   `json:"slug"`
	Version   string   `json:"version"`
	Adapters  []string `json:"adapters,omitempty"`
	Connected bool     `json:"connected"`
	UptimeMS  int64    `json:"uptime_ms,omitempty"`
	PingCount int64    `json:"ping_count,omitempty"`
}

// RenderCardResult carries the platform-native rendered card payload.
type RenderCardResult struct {
	Adapter               string          `json:"adapter"`
	Tier                  string          `json:"tier"`
	Dialect               string          `json:"dialect"`
	CardID                string          `json:"card_id"`
	MaxCallbackTokenBytes int             `json:"max_callback_token_bytes"`
	NativePayload         json.RawMessage `json:"native_payload"`
	Text                  string          `json:"text"`
	FallbackURL           string          `json:"fallback_url,omitempty"`
}

// SignModeBWebhook computes the Mode B HMAC-SHA256 signature header ("sha256=<hex>")
// over "<timestamp>.<body>".
func SignModeBWebhook(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return ModeBSignaturePrefix + hex.EncodeToString(mac.Sum(nil))
}

// WithinReplayWindow checks |nowVal - tsVal| <= maxDelta using unsigned modular
// arithmetic so extreme int64 values (e.g. math.MinInt64) can never overflow or lose precision.
func WithinReplayWindow(nowVal, tsVal, maxDelta int64) bool {
	if maxDelta < 0 {
		return false
	}
	var diff uint64
	if tsVal > nowVal {
		diff = uint64(tsVal) - uint64(nowVal)
	} else {
		diff = uint64(nowVal) - uint64(tsVal)
	}
	return diff <= uint64(maxDelta)
}

// VerifyModeBWebhook validates X-FDBase-Timestamp (within ±window) and X-FDBase-Signature ("sha256=<hex>").
func VerifyModeBWebhook(secret, timestampHeader, sigHeader string, body []byte, now time.Time, window time.Duration) error {
	if strings.TrimSpace(secret) == "" {
		return errors.New("mode B webhook secret is empty")
	}
	tsStr := strings.TrimSpace(timestampHeader)
	if tsStr == "" {
		return errors.New("missing X-FDBase-Timestamp header")
	}
	tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid X-FDBase-Timestamp header: %w", err)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if window <= 0 {
		window = DefaultReplayWindow
	}
	if !WithinReplayWindow(now.UTC().Unix(), tsUnix, int64(window/time.Second)) {
		return errors.New("X-FDBase-Timestamp outside allowed replay window")
	}
	sig := strings.TrimSpace(sigHeader)
	if sig == "" {
		return errors.New("missing X-FDBase-Signature header")
	}
	if !strings.HasPrefix(sig, ModeBSignaturePrefix) {
		return errors.New("X-FDBase-Signature must have sha256= prefix")
	}
	expected := SignModeBWebhook(secret, tsStr, body)
	if !hmac.Equal([]byte(expected), []byte(sig)) {
		return errors.New("invalid X-FDBase-Signature HMAC digest")
	}
	return nil
}

// ValidateCallbackToken enforces the extsdk <=32B callback_token invariant on inbound callbacks.
func ValidateCallbackToken(token string) error {
	if len(token) == 0 || len(token) > extsdk.MaxCallbackTokenBytes {
		return fmt.Errorf("callback_token length %d must be between 1 and %d bytes", len(token), extsdk.MaxCallbackTokenBytes)
	}
	return nil
}

// ResolveFallbackURL resolves a card's fallback URL against pwaBaseURL.
func ResolveFallbackURL(card *extsdk.AbstractCardIR, pwaBaseURL string) string {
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

// SortedKeys returns sorted map keys for deterministic rendering.
func SortedKeys(m map[string]string) []string {
	n := len(m)
	if n == 0 {
		return nil
	}
	keys := make([]string, 0, n)
	for k := range m {
		keys = append(keys, k)
	}
	if n > 1 {
		slices.Sort(keys)
	}
	return keys
}

// StringFromConfig returns the first non-empty trimmed string value found under keys.
func StringFromConfig(cfg map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := cfg[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// BoolFromConfig returns the boolean value for key or false.
func BoolFromConfig(cfg map[string]any, key string) bool {
	if v, ok := cfg[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

// DurationMSFromConfig parses a positive millisecond duration from cfg[key].
func DurationMSFromConfig(cfg map[string]any, key string) time.Duration {
	v, ok := cfg[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case int:
		if n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	case int64:
		if n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	case float64:
		if n > 0 {
			return time.Duration(int64(n)) * time.Millisecond
		}
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil && parsed > 0 {
			return time.Duration(parsed) * time.Millisecond
		}
	}
	return 0
}

// TruncateRunes truncates s to at most maxRunes UTF-8 runes, appending an ellipsis if shortened.
func TruncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		_, size := utf8.DecodeRuneInString(s)
		return s[:size]
	}
	count := 0
	for i := range s {
		if count == maxRunes-1 {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

// StripTeamsAtMentions strips Teams <at>...</at> XML tags from message text.
func StripTeamsAtMentions(s string) string {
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

type rawEventEnvelope struct {
	EventType         string          `json:"event_type"`
	Adapter           string          `json:"adapter"`
	CallbackToken     string          `json:"callback_token,omitempty"`
	CardID            string          `json:"card_id,omitempty"`
	ActionID          string          `json:"action_id,omitempty"`
	DeliveryID        string          `json:"delivery_id,omitempty"`
	ExternalMessageID string          `json:"external_message_id,omitempty"`
	Payload           json.RawMessage `json:"payload,omitempty"`
}

// BuildRawEvent builds a normalized raw_event JSON envelope.
func BuildRawEvent(eventType, adapter, callbackToken, cardID, actionID, deliveryID string, original []byte) json.RawMessage {
	return BuildRawEventWithMsgID(eventType, adapter, callbackToken, cardID, actionID, deliveryID, "", original)
}

// BuildRawEventWithMsgID builds a normalized raw_event JSON envelope carrying an external message ID.
func BuildRawEventWithMsgID(eventType, adapter, callbackToken, cardID, actionID, deliveryID, externalMsgID string, original []byte) json.RawMessage {
	env := rawEventEnvelope{
		EventType:         eventType,
		Adapter:           adapter,
		CallbackToken:     callbackToken,
		CardID:            cardID,
		ActionID:          actionID,
		DeliveryID:        deliveryID,
		ExternalMessageID: externalMsgID,
	}
	if len(original) > 0 && json.Valid(original) {
		env.Payload = json.RawMessage(original)
	}
	b, _ := json.Marshal(env)
	return b
}
