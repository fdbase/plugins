package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// Version is the semantic version of fdbase-channel-plugin; override via -ldflags "-X main.Version=0.8.1".
var Version = "0.8.1"

const (
	// JSONRPCVersion is the wire protocol version for Reverse WebSocket communication.
	JSONRPCVersion      = "2.0"
	WireProtocolVersion = "fdbase.wire/v2"

	// Canonical ext/wire v2 methods + backward-compatible channel.* methods.
	MethodPluginRegister  = "plugin.register"
	MethodPluginHealth    = "plugin.health"
	MethodRPCCancel       = "rpc.cancel"
	MethodChannelRegister = "channel.register"
	MethodChannelInbound  = "channel.inbound"
	MethodChannelPing     = "channel.ping"
	MethodChannelOutbound = "channel.outbound"
	MethodChannelUpdate   = "channel.update"
	MethodChannelHealth   = "channel.health"

	// Plugin Reverse WS auth headers accepted by GET /api/v1/ext/channels/{slug}/ws.
	HeaderPluginToken = "X-FDBase-Plugin-Token"

	// Mode B HMAC Webhook headers.
	HeaderFDBaseSignature  = "X-FDBase-Signature"
	HeaderFDBaseTimestamp  = "X-FDBase-Timestamp"
	HeaderFDBaseDeliveryID = "X-FDBase-Delivery-Id"
	ModeBSignaturePrefix   = "sha256="
	DefaultReplayWindow    = 300 * time.Second

	// JSON-RPC 2.0 standard error codes + wire v2 cancellation code.
	rpcCodeParseError     = -32700
	rpcCodeInvalidRequest = -32600
	rpcCodeMethodNotFound = -32601
	rpcCodeInvalidParams  = -32602
	rpcCodeInternalError  = -32603
	rpcCodeCanceled       = -32800

	// Card degradation tiers.
	tierNativeCard       = "native_card"
	tierInlineButtons    = "inline_buttons"
	tierPlaintextCommand = "plaintext_command"
)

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

// RPCFrame models a bidirectional JSON-RPC 2.0 frame exchanged over Reverse WebSocket.
type RPCFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RegisterParams is sent by the plugin via `plugin.register` (wire v2) or `channel.register` (legacy).
type RegisterParams struct {
	PluginSlug          string              `json:"plugin_slug,omitempty"`
	Slug                string              `json:"slug"`
	Version             string              `json:"version"`
	Transport           string              `json:"transport,omitempty"`
	Capabilities        []string            `json:"capabilities"`
	Adapters            []string            `json:"adapters"`
	AdapterCapabilities map[string][]string `json:"adapter_capabilities,omitempty"`
	Manifest            *extsdk.ManifestV2  `json:"manifest,omitempty"`
	LegacyManifest      *extsdk.Manifest    `json:"legacy_manifest,omitempty"`
	Metadata            map[string]string   `json:"metadata,omitempty"`
}

// PluginHealthReport is sent by the plugin for `plugin.health` heartbeats on wire v2.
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

// PingParams is sent by the plugin to control plane via `channel.ping`.
type PingParams struct {
	TS int64 `json:"ts"`
}

// PongResult is returned by control plane for `channel.ping`.
type PongResult struct {
	Pong bool  `json:"pong"`
	TS   int64 `json:"ts"`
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

// resolveUpdateMessageID returns the target platform message ID when params requests
// an in-place message/card update, or "" for a normal new message / threaded reply.
func resolveUpdateMessageID(params OutboundParams) string {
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

// HealthResult is returned by the plugin for `channel.health` and `/healthz`.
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

// withinReplayWindow checks |nowVal - tsVal| <= maxDelta using unsigned modular
// arithmetic so extreme int64 values (e.g. math.MinInt64) can never overflow or lose precision.
func withinReplayWindow(nowVal, tsVal, maxDelta int64) bool {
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
	if !withinReplayWindow(now.UTC().Unix(), tsUnix, int64(window/time.Second)) {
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

// validateCallbackToken enforces the extsdk <=32B callback_token invariant on inbound callbacks.
func validateCallbackToken(token string) error {
	if len(token) == 0 || len(token) > extsdk.MaxCallbackTokenBytes {
		return fmt.Errorf("callback_token length %d must be between 1 and %d bytes", len(token), extsdk.MaxCallbackTokenBytes)
	}
	return nil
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
	// Fast path: every UTF-8 rune is at least 1 byte, so len(s) <= maxRunes guarantees <= maxRunes runes.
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

func buildRawEvent(eventType, adapter, callbackToken, cardID, actionID, deliveryID string, original []byte) json.RawMessage {
	return buildRawEventWithMsgID(eventType, adapter, callbackToken, cardID, actionID, deliveryID, "", original)
}

func buildRawEventWithMsgID(eventType, adapter, callbackToken, cardID, actionID, deliveryID, externalMsgID string, original []byte) json.RawMessage {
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
