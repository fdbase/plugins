// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package wirebridge

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
)

const (
	JSONRPCVersion      = "2.0"
	WireProtocolVersion = "fdbase.wire/v2"
	HeaderPluginToken   = "X-FDBase-Plugin-Token"
	DefaultMaxFrameSize = 16 << 20 // 16 MiB
)

// FDBase ext/wire v2 canonical and Phase 2 ecosystem RPC methods.
const (
	MethodPluginRegister = "plugin.register"
	MethodPluginHealth   = "plugin.health"
	MethodHandshake      = "handshake"
	MethodHealth         = "health"

	MethodToolList    = "tool.list"
	MethodToolInvoke  = "tool.invoke"
	MethodToolCall    = "tool.call"
	MethodToolOptions = "tool.options"

	MethodTriggerEnable  = "trigger.enable"
	MethodTriggerDisable = "trigger.disable"
	MethodTriggerPoll    = "trigger.poll"

	MethodEventEmit = "event.emit"
	MethodRPCCancel = "rpc.cancel"
)

// Standard JSON-RPC 2.0 error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
	CodeServerBusy     = -32001
	CodeCanceled       = -32800
)

// RPCCancelParams is received on rpc.cancel to abort an in-flight RPC by request ID.
type RPCCancelParams struct {
	ID        uint64 `json:"id,omitempty"`
	RequestID uint64 `json:"request_id,omitempty"`
}

// TargetID returns the JSON-RPC request ID targeted for cancellation.
func (p RPCCancelParams) TargetID() uint64 {
	if p.ID != 0 {
		return p.ID
	}
	return p.RequestID
}

// RPCError is a JSON-RPC 2.0 structured error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("wire rpc error %d: %s", e.Code, e.Message)
}

// AttachmentRef describes an out-of-band binary payload reference.
type AttachmentRef struct {
	URI       string    `json:"uri,omitempty"`
	StreamURL string    `json:"stream_url,omitempty"`
	UDSPath   string    `json:"uds_path,omitempty"`
	MimeType  string    `json:"mime_type,omitempty"`
	SizeBytes int64     `json:"size_bytes,omitempty"`
	SHA256    string    `json:"sha256,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// Frame is the FDBase ext/wire v2 JSON-RPC 2.0 envelope.
type Frame struct {
	JSONRPC     string          `json:"jsonrpc"`
	ID          uint64          `json:"id,omitempty"`
	Method      string          `json:"method,omitempty"`
	Params      json.RawMessage `json:"params,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       *RPCError       `json:"error,omitempty"`
	Attachments []AttachmentRef `json:"attachments,omitempty"`
}

// RegisterParams is sent on plugin.register / handshake.
type RegisterParams struct {
	PluginSlug   string                   `json:"plugin_slug"`
	Version      string                   `json:"version"`
	Transport    string                   `json:"transport"`
	Capabilities []string                 `json:"capabilities,omitempty"`
	Tools        []difypkg.FDBaseToolSpec `json:"tools,omitempty"`
	Manifest     *extsdk.ManifestV2       `json:"manifest,omitempty"`
	Metadata     map[string]string        `json:"metadata,omitempty"`
}

// RegisterResult acknowledges a handshake.
type RegisterResult struct {
	Accepted        bool   `json:"accepted"`
	PluginSlug      string `json:"plugin_slug"`
	ProtocolVersion string `json:"protocol_version"`
}

// ToolListResult is returned for tool.list.
type ToolListResult struct {
	Tools    []difypkg.FDBaseToolSpec    `json:"tools"`
	Triggers []difypkg.FDBaseTriggerSpec `json:"triggers,omitempty"`
}

// ToolInvokeParams is received on tool.invoke.
type ToolInvokeParams struct {
	ToolName       string           `json:"tool_name"`
	Arguments      json.RawMessage  `json:"arguments,omitempty"`
	Credentials    map[string]any   `json:"credentials,omitempty"`
	CredentialID   string           `json:"credential_id,omitempty"`
	CredentialSlot string           `json:"credential_slot,omitempty"`
	RunToken       string           `json:"run_token,omitempty"`
	Principal      extsdk.Principal `json:"principal,omitempty"`
	OrgID          string           `json:"org_id,omitempty"`
	SpaceID        string           `json:"space_id,omitempty"`
	SpaceSlug      string           `json:"space_slug,omitempty"`
	TraceID        string           `json:"trace_id,omitempty"`
}

// ToolInvokeResult is returned for tool.invoke.
type ToolInvokeResult struct {
	Content string          `json:"content,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

// ToolOptionsParams is received on tool.options for dynamic cascading dropdowns.
// Mirrors fdbase/server/pkg/extsdk.WireToolOptionsParams.
type ToolOptionsParams struct {
	ToolName      string           `json:"tool_name"`
	FieldName     string           `json:"field_name"`
	CurrentParams map[string]any   `json:"current_params,omitempty"`
	Credentials   map[string]any   `json:"credentials,omitempty"`
	Search        string           `json:"search,omitempty"`
	Cursor        string           `json:"cursor,omitempty"`
	Principal     extsdk.Principal `json:"principal,omitempty"`
	RunToken      string           `json:"run_token,omitempty"`
	OrgID         string           `json:"org_id,omitempty"`
	SpaceID       string           `json:"space_id,omitempty"`
}

// OptionItem is a single selectable dropdown entry returned by tool.options.
// Mirrors fdbase/server/pkg/extsdk.WireToolOptionItem.
type OptionItem struct {
	Label       string `json:"label"`
	Value       string `json:"value"`
	Description string `json:"description,omitempty"`
	Icon        string `json:"icon,omitempty"`
}

// ToolOptionsResult is returned for tool.options.
// Mirrors fdbase/server/pkg/extsdk.WireToolOptionsResult.
type ToolOptionsResult struct {
	Options    []OptionItem `json:"options"`
	NextCursor string       `json:"next_cursor,omitempty"`
	HasMore    bool         `json:"has_more,omitempty"`
}

// TriggerLifecycleParams is received on trigger.enable and trigger.disable.
// Mirrors fdbase/server/pkg/extsdk.WireTriggerLifecycleParams.
type TriggerLifecycleParams struct {
	WorkflowID  string         `json:"workflow_id"`
	TriggerID   string         `json:"trigger_id"`
	TriggerName string         `json:"trigger_name,omitempty"`
	OrgID       string         `json:"org_id,omitempty"`
	SpaceID     string         `json:"space_id,omitempty"`
	Config      map[string]any `json:"config,omitempty"`
	WebhookURL  string         `json:"webhook_url,omitempty"`
	Credentials map[string]any `json:"credentials,omitempty"`
	RunToken    string         `json:"run_token,omitempty"`
}

// TriggerLifecycleResult acknowledges trigger.enable / trigger.disable.
// Mirrors fdbase/server/pkg/extsdk.WireTriggerLifecycleResult.
type TriggerLifecycleResult struct {
	OK             bool           `json:"ok"`
	TriggerID      string         `json:"trigger_id"`
	SubscriptionID string         `json:"subscription_id,omitempty"`
	State          map[string]any `json:"state,omitempty"`
	Message        string         `json:"message,omitempty"`
}

// TriggerPollParams is received on trigger.poll (driven by L1 HA scheduler).
// Mirrors fdbase/server/pkg/extsdk.WireTriggerPollParams.
type TriggerPollParams struct {
	WorkflowID  string         `json:"workflow_id"`
	TriggerID   string         `json:"trigger_id"`
	TriggerName string         `json:"trigger_name,omitempty"`
	OrgID       string         `json:"org_id,omitempty"`
	SpaceID     string         `json:"space_id,omitempty"`
	Config      map[string]any `json:"config,omitempty"`
	CursorState map[string]any `json:"cursor_state,omitempty"`
	Credentials map[string]any `json:"credentials,omitempty"`
	MaxEvents   int            `json:"max_events,omitempty"`
	RunToken    string         `json:"run_token,omitempty"`
}

// TriggerPollEvent is a single event produced by trigger.poll.
// Mirrors fdbase/server/pkg/extsdk.WireTriggerPollEvent.
type TriggerPollEvent struct {
	EventType  string          `json:"event_type"`
	DedupeKey  string          `json:"dedupe_key,omitempty"`
	SubjectURI string          `json:"subject_uri,omitempty"`
	OccurredAt *time.Time      `json:"occurred_at,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
}

// TriggerPollResult is returned for trigger.poll.
// Mirrors fdbase/server/pkg/extsdk.WireTriggerPollResult.
type TriggerPollResult struct {
	Events     []TriggerPollEvent `json:"events"`
	NextCursor map[string]any     `json:"next_cursor,omitempty"`
	HasMore    bool               `json:"has_more,omitempty"`
}

// EventEmitParams is sent from plugin to host via event.emit.
// Mirrors fdbase/server/pkg/extsdk.WireEventEmitParams.
type EventEmitParams struct {
	EventType  string          `json:"event_type"`
	OrgID      string          `json:"org_id,omitempty"`
	SpaceID    string          `json:"space_id,omitempty"`
	SubjectURI string          `json:"subject_uri,omitempty"`
	DedupeKey  string          `json:"dedupe_key,omitempty"`
	Depth      int             `json:"depth,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	RunToken   string          `json:"run_token,omitempty"`
}

// EventEmitResult acknowledges an accepted event.emit call.
// Mirrors fdbase/server/pkg/extsdk.WireEventEmitResult.
type EventEmitResult struct {
	Accepted  bool      `json:"accepted"`
	EventID   string    `json:"event_id"`
	EventType string    `json:"event_type"`
	EmittedAt time.Time `json:"emitted_at"`
}
