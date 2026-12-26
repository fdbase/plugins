// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package wirebridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/backcall"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
)

const (
	DefaultHeartbeatInterval = 15 * time.Second
	DefaultMaxConcurrentRPCs = 32
)

// Config configures the ext/wire v2 bridge for ext-dify-runtime.
type Config struct {
	Slug              string
	Version           string
	Transport         string
	Endpoint          string
	HostRPCEndpoint   string // Optional HTTP JSON-RPC endpoint for outbound host.* calls in streamable_http mode
	SocketPath        string
	Token             string
	HeartbeatInterval time.Duration // 0 => DefaultHeartbeatInterval; < 0 disables heartbeats
	MaxConcurrentRPCs int           // 0 => DefaultMaxConcurrentRPCs
	Manifest          *extsdk.ManifestV2
	Pool              *runner.Pool
	Backcall          *backcall.Bridge
	HostCaller        backcall.HostCaller
	Logger            *slog.Logger
}

type triggerRecord struct {
	WorkflowID  string
	TriggerID   string
	TriggerName string
	Spec        difypkg.FDBaseTriggerSpec
	Config      map[string]any
	WebhookURL  string
	EnabledAt   time.Time
}

// Bridge coordinates FDBase ext/wire v2 JSON-RPC methods with loaded Dify packages,
// the LRU Python runner pool, and Host-RPC backwards invocations.
type Bridge struct {
	cfg      Config
	mu       sync.RWMutex
	packages map[string]*difypkg.Package
	tools    map[string]difypkg.FDBaseToolSpec
	triggers map[string]difypkg.FDBaseTriggerSpec
	activeTr map[string]triggerRecord

	hostCallerMu sync.RWMutex
	hostCaller   backcall.HostCaller
	httpSem      chan struct{}
	httpCancelMu sync.Mutex
	httpInFlight map[uint64]context.CancelFunc
	logger       *slog.Logger
}

// NewBridge creates a new FDBase ext/wire v2 bridge.
func NewBridge(cfg Config) *Bridge {
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = difypkg.DefaultPluginSlug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = "0.1.0"
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if cfg.MaxConcurrentRPCs <= 0 {
		cfg.MaxConcurrentRPCs = DefaultMaxConcurrentRPCs
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	b := &Bridge{
		cfg:          cfg,
		packages:     make(map[string]*difypkg.Package),
		tools:        make(map[string]difypkg.FDBaseToolSpec),
		triggers:     make(map[string]difypkg.FDBaseTriggerSpec),
		activeTr:     make(map[string]triggerRecord),
		hostCaller:   cfg.HostCaller,
		httpSem:      make(chan struct{}, cfg.MaxConcurrentRPCs),
		httpInFlight: make(map[uint64]context.CancelFunc),
		logger:       cfg.Logger,
	}
	if b.hostCaller == nil && b.isHTTPTransport() {
		hostURL := strings.TrimSpace(cfg.HostRPCEndpoint)
		if hostURL == "" {
			ep := strings.TrimSpace(cfg.Endpoint)
			lower := strings.ToLower(ep)
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				hostURL = ep
			}
		}
		if hostURL != "" {
			b.hostCaller = NewHTTPHostCaller(hostURL, cfg.Token, nil)
		}
	}
	return b
}

// SetHostCaller updates the active outbound Host-RPC caller (e.g. active WS/UDS session).
func (b *Bridge) SetHostCaller(c backcall.HostCaller) {
	b.hostCallerMu.Lock()
	b.hostCaller = c
	b.hostCallerMu.Unlock()
}

// CallHost implements backcall.HostCaller by forwarding to the currently active transport caller.
func (b *Bridge) CallHost(ctx context.Context, method string, params any, result any) error {
	b.hostCallerMu.RLock()
	c := b.hostCaller
	b.hostCallerMu.RUnlock()
	if c == nil {
		if b.isHTTPTransport() {
			return errors.New("wirebridge: streamable_http mode requires host_rpc_endpoint (FDBASE_HOST_RPC_ENDPOINT) for outbound host.* backcalls")
		}
		return errors.New("wirebridge: no active host wire connection")
	}
	return c.CallHost(ctx, method, params, result)
}

// RegisterPackage indexes all tools, triggers, and datasources declared in a parsed Dify package.
func (b *Bridge) RegisterPackage(pkg *difypkg.Package) {
	if pkg == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.packages[pkg.Manifest.PluginID()] = pkg
	for _, ts := range pkg.ToolSpecs() {
		b.tools[ts.Name] = ts
	}
	for _, tr := range pkg.TriggerSpecs() {
		b.triggers[tr.Name] = tr
	}
}

// PermissionForPlugin implements backcall.PermissionLookup from registered packages.
func (b *Bridge) PermissionForPlugin(pluginID string) *difypkg.PermissionSpec {
	b.mu.RLock()
	pkg := b.packages[pluginID]
	b.mu.RUnlock()
	if pkg == nil {
		return nil
	}
	return pkg.Manifest.Resource.Permission
}

// ListTools returns a snapshot of all exposed FDBase ToolSpec entries.
func (b *Bridge) ListTools() []difypkg.FDBaseToolSpec {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]difypkg.FDBaseToolSpec, 0, len(b.tools))
	for _, t := range b.tools {
		out = append(out, t)
	}
	return out
}

// ListTriggers returns a snapshot of all exposed Dify trigger specifications.
func (b *Bridge) ListTriggers() []difypkg.FDBaseTriggerSpec {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]difypkg.FDBaseTriggerSpec, 0, len(b.triggers))
	for _, tr := range b.triggers {
		out = append(out, tr)
	}
	return out
}

// EmitEvent emits a plugin event upward to FDBase via event.emit, strictly enforcing
// the ext.<slug>.* namespace prefix.
func (b *Bridge) EmitEvent(ctx context.Context, evt EventEmitParams) error {
	prefix := "ext." + b.cfg.Slug + "."
	if !strings.HasPrefix(evt.EventType, prefix) {
		return fmt.Errorf("wirebridge: event_type %q must start with %q", evt.EventType, prefix)
	}
	var ack EventEmitResult
	return b.CallHost(ctx, MethodEventEmit, evt, &ack)
}

// RegisterPayload builds the plugin.register / handshake payload for ext/wire v2.
func (b *Bridge) RegisterPayload() RegisterParams {
	var manifestCopy *extsdk.ManifestV2
	if b.cfg.Manifest != nil {
		cp := *b.cfg.Manifest
		// Clone Events.Emits and include concrete event types of all loaded Dify triggers
		// so HostRPCGateway.handleEventEmit validates every trigger event cleanly.
		var emits []string
		seen := make(map[string]struct{})
		if cp.Events != nil {
			evCopy := *cp.Events
			for _, e := range cp.Events.Emits {
				if e != "" {
					seen[e] = struct{}{}
					emits = append(emits, e)
				}
			}
			for _, tr := range b.ListTriggers() {
				if tr.EventType != "" {
					if _, dup := seen[tr.EventType]; !dup {
						seen[tr.EventType] = struct{}{}
						emits = append(emits, tr.EventType)
					}
				}
			}
			evCopy.Emits = emits
			cp.Events = &evCopy
		}
		manifestCopy = &cp
	}

	return RegisterParams{
		PluginSlug: b.cfg.Slug,
		Version:    b.cfg.Version,
		Transport:  b.cfg.Transport,
		Capabilities: []string{
			"fdb.tool.provider",
			"cap.dify.runtime/v1",
			"cap.dify.trigger/v1",
			"cap.dify.datasource/v1",
			MethodToolList,
			MethodToolInvoke,
			MethodToolCall,
			MethodToolOptions,
			MethodTriggerEnable,
			MethodTriggerDisable,
			MethodTriggerPoll,
			MethodEventEmit,
			MethodPluginHealth,
			backcall.MethodHostLLMInvoke,
		},
		Tools:    b.ListTools(),
		Manifest: manifestCopy,
		Metadata: map[string]string{
			"ecosystem": difypkg.EcosystemDify,
			"runtime":   "python3.12-uv",
		},
	}
}

// Dispatch handles a single inbound Host -> Plugin JSON-RPC 2.0 request.
func (b *Bridge) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError) {
	switch method {
	case MethodHandshake, MethodPluginRegister:
		return marshalResult(RegisterResult{
			Accepted:        true,
			PluginSlug:      b.cfg.Slug,
			ProtocolVersion: WireProtocolVersion,
		})

	case MethodHealth, MethodPluginHealth:
		return b.handleHealth()

	case MethodToolList:
		return marshalResult(ToolListResult{
			Tools:    b.ListTools(),
			Triggers: b.ListTriggers(),
		})

	case MethodToolInvoke, MethodToolCall:
		return b.handleToolInvoke(ctx, params)

	case MethodToolOptions:
		return b.handleToolOptions(ctx, params)

	case MethodTriggerEnable:
		return b.handleTriggerEnable(ctx, params)

	case MethodTriggerDisable:
		return b.handleTriggerDisable(ctx, params)

	case MethodTriggerPoll:
		return b.handleTriggerPoll(ctx, params)

	case MethodRPCCancel:
		return b.handleRPCCancel(params)

	default:
		return nil, &RPCError{
			Code:    CodeMethodNotFound,
			Message: fmt.Sprintf("method %q not supported by %s", method, b.cfg.Slug),
		}
	}
}

func (b *Bridge) handleRPCCancel(raw json.RawMessage) (json.RawMessage, *RPCError) {
	var in RPCCancelParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("invalid rpc.cancel params: %v", err)}
		}
	}
	canceled := b.cancelHTTPRequest(in.TargetID())
	return marshalResult(map[string]any{"canceled": canceled})
}

func (b *Bridge) registerHTTPRequest(id uint64, cancel context.CancelFunc) {
	if id == 0 {
		return
	}
	b.httpCancelMu.Lock()
	b.httpInFlight[id] = cancel
	b.httpCancelMu.Unlock()
}

func (b *Bridge) clearHTTPRequest(id uint64) {
	if id == 0 {
		return
	}
	b.httpCancelMu.Lock()
	delete(b.httpInFlight, id)
	b.httpCancelMu.Unlock()
}

func (b *Bridge) cancelHTTPRequest(id uint64) bool {
	if id == 0 {
		return false
	}
	b.httpCancelMu.Lock()
	cancel, ok := b.httpInFlight[id]
	if ok {
		delete(b.httpInFlight, id)
	}
	b.httpCancelMu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
	return ok
}

// HealthStatus returns the structured health payload used by /healthz,
// inbound plugin.health requests, and outbound plugin.health heartbeats.
func (b *Bridge) HealthStatus() extsdk.HealthStatus {
	details := map[string]string{
		"slug":    b.cfg.Slug,
		"version": b.cfg.Version,
	}
	if b.cfg.Pool != nil {
		st := b.cfg.Pool.Stats()
		details["registered_plugins"] = fmt.Sprintf("%d", st.RegisteredPlugins)
		details["warm_processes"] = fmt.Sprintf("%d", st.WarmProcesses)
		details["hibernated_total"] = fmt.Sprintf("%d", st.HibernatedTotal)
		details["invocations_total"] = fmt.Sprintf("%d", st.InvocationsTotal)
	}
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "dify plugin runtime ready",
		CheckedAt: time.Now().UTC(),
		Details:   details,
	}
}

func (b *Bridge) handleHealth() (json.RawMessage, *RPCError) {
	return marshalResult(b.HealthStatus())
}

func (b *Bridge) handleToolInvoke(ctx context.Context, raw json.RawMessage) (json.RawMessage, *RPCError) {
	var in ToolInvokeParams
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("invalid tool.invoke params: %v", err)}
	}
	if strings.TrimSpace(in.ToolName) == "" {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "tool_name is required"}
	}

	b.mu.RLock()
	spec, ok := b.tools[in.ToolName]
	b.mu.RUnlock()
	if !ok {
		return nil, &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("unknown dify tool %q", in.ToolName)}
	}
	if b.cfg.Pool == nil {
		return nil, &RPCError{Code: CodeInternalError, Message: "runner pool is not initialized"}
	}

	var argsMap map[string]any
	if len(in.Arguments) > 0 {
		if err := json.Unmarshal(in.Arguments, &argsMap); err != nil {
			return nil, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("invalid tool arguments JSON: %v", err)}
		}
	}

	orgID := firstNonEmpty(in.OrgID, in.Principal.OrgID)
	// Never substitute human-readable space_slug for UUID space_id: L1 HostRPCGateway
	// validates space_id against the signed RunToken and derives SpaceID from RunToken when empty.
	spaceID := strings.TrimSpace(in.SpaceID)
	userID := in.Principal.UserID

	accessType := "tool"
	action := "invoke_tool"
	if spec.DifyKind == "datasource" {
		accessType = "datasource"
		action = "invoke_online_document_datasource_get_pages"
	}

	// Never leak client_secret or refresh_token into Python subprocesses.
	safeCreds := backcall.SanitizeCredentialsForSubprocess(in.Credentials)

	invokeReq := runner.InvocationRequest{
		RunToken:    in.RunToken,
		OrgID:       orgID,
		SpaceID:     spaceID,
		UserID:      userID,
		AccessType:  accessType,
		Action:      action,
		Provider:    spec.DifyProvider,
		Tool:        spec.DifyTool,
		Credentials: safeCreds,
		Parameters:  argsMap,
	}

	res, err := b.cfg.Pool.Invoke(ctx, spec.DifyPluginID, invokeReq)
	if err != nil && backcall.IsUnauthorizedError(err) && b.cfg.Backcall != nil && (in.CredentialID != "" || in.CredentialSlot != "") {
		// OAuth2 401 refresh via L1 Host-RPC (singleflight in host); retry once with new access_token.
		refreshed, refErr := b.cfg.Backcall.RefreshCredential(ctx, runner.BackcallContext{
			PluginID: spec.DifyPluginID,
			RunToken: in.RunToken,
			OrgID:    orgID,
			SpaceID:  spaceID,
			UserID:   userID,
		}, in.CredentialID, in.CredentialSlot)
		if refErr == nil && refreshed != nil {
			if invokeReq.Credentials == nil {
				invokeReq.Credentials = make(map[string]any)
			}
			field := refreshed.TokenField
			if field == "" {
				field = "access_token"
			}
			invokeReq.Credentials[field] = refreshed.AccessToken
			invokeReq.SessionID = ""
			res, err = b.cfg.Pool.Invoke(ctx, spec.DifyPluginID, invokeReq)
		}
	}

	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, &RPCError{Code: CodeCanceled, Message: "request canceled"}
		}
		return marshalResult(ToolInvokeResult{
			Content: err.Error(),
			IsError: true,
		})
	}

	return marshalResult(aggregateToolChunks(res.Chunks))
}

func (b *Bridge) handleToolOptions(ctx context.Context, raw json.RawMessage) (json.RawMessage, *RPCError) {
	var in ToolOptionsParams
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("invalid tool.options params: %v", err)}
	}
	if strings.TrimSpace(in.ToolName) == "" || strings.TrimSpace(in.FieldName) == "" {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "tool_name and field_name are required"}
	}
	b.mu.RLock()
	spec, ok := b.tools[in.ToolName]
	b.mu.RUnlock()
	if !ok {
		return nil, &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("unknown dify tool %q", in.ToolName)}
	}
	if b.cfg.Pool == nil {
		return nil, &RPCError{Code: CodeInternalError, Message: "runner pool is not initialized"}
	}

	extra := map[string]any{
		"parameter": in.FieldName,
	}
	if s := strings.TrimSpace(in.Search); s != "" {
		extra["search"] = s
	}
	if c := strings.TrimSpace(in.Cursor); c != "" {
		extra["cursor"] = c
	}

	res, err := b.cfg.Pool.Invoke(ctx, spec.DifyPluginID, runner.InvocationRequest{
		RunToken:    in.RunToken,
		OrgID:       firstNonEmpty(in.OrgID, in.Principal.OrgID),
		SpaceID:     strings.TrimSpace(in.SpaceID),
		UserID:      in.Principal.UserID,
		AccessType:  "dynamic_parameter",
		Action:      "fetch_parameter_options",
		Provider:    spec.DifyProvider,
		Tool:        spec.DifyTool,
		Credentials: backcall.SanitizeCredentialsForSubprocess(in.Credentials),
		Parameters:  in.CurrentParams,
		ExtraData:   extra,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, &RPCError{Code: CodeCanceled, Message: "request canceled"}
		}
		return nil, &RPCError{Code: CodeInternalError, Message: err.Error()}
	}

	opts := []OptionItem{}
	nextCursor := ""
	hasMore := false
	for _, chunk := range res.Chunks {
		var parsed struct {
			Options []struct {
				Label       string `json:"label"`
				Value       any    `json:"value"`
				Description string `json:"description,omitempty"`
				Icon        string `json:"icon,omitempty"`
			} `json:"options"`
			NextCursor string `json:"next_cursor,omitempty"`
			HasMore    bool   `json:"has_more,omitempty"`
		}
		if json.Unmarshal(chunk, &parsed) == nil {
			for _, item := range parsed.Options {
				valStr := ""
				if item.Value != nil {
					if s, ok := item.Value.(string); ok {
						valStr = s
					} else {
						valStr = fmt.Sprint(item.Value)
					}
				}
				opts = append(opts, OptionItem{
					Label:       item.Label,
					Value:       valStr,
					Description: item.Description,
					Icon:        item.Icon,
				})
			}
			if parsed.NextCursor != "" {
				nextCursor = parsed.NextCursor
			}
			if parsed.HasMore {
				hasMore = true
			}
		}
	}
	return marshalResult(ToolOptionsResult{
		Options:    opts,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	})
}

func aggregateToolChunks(chunks []json.RawMessage) ToolInvokeResult {
	var textParts []string
	var jsonItems []any
	var files []any
	variables := make(map[string]any)

	for _, raw := range chunks {
		var msg struct {
			Type    string          `json:"type"`
			Message json.RawMessage `json:"message"`
			Meta    map[string]any  `json:"meta,omitempty"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil || msg.Type == "" {
			var generic any
			if json.Unmarshal(raw, &generic) == nil {
				jsonItems = append(jsonItems, generic)
			}
			continue
		}
		switch msg.Type {
		case "text":
			var txt struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(msg.Message, &txt) == nil && txt.Text != "" {
				textParts = append(textParts, txt.Text)
			}
		case "json":
			var obj struct {
				JSONObject any `json:"json_object"`
			}
			if json.Unmarshal(msg.Message, &obj) == nil && obj.JSONObject != nil {
				jsonItems = append(jsonItems, obj.JSONObject)
			} else {
				var fallback any
				if json.Unmarshal(msg.Message, &fallback) == nil {
					jsonItems = append(jsonItems, fallback)
				}
			}
		case "variable":
			var v struct {
				Name  string `json:"variable_name"`
				Value any    `json:"variable_value"`
			}
			if json.Unmarshal(msg.Message, &v) == nil && v.Name != "" {
				variables[v.Name] = v.Value
			}
		case "file", "blob", "image":
			var f any
			if json.Unmarshal(msg.Message, &f) == nil {
				files = append(files, f)
			}
		default:
			var other any
			if json.Unmarshal(raw, &other) == nil {
				jsonItems = append(jsonItems, other)
			}
		}
	}

	dataObj := map[string]any{
		"chunks": len(chunks),
	}
	if len(textParts) > 0 {
		dataObj["text"] = strings.Join(textParts, "\n")
	}
	if len(jsonItems) == 1 {
		dataObj["json"] = jsonItems[0]
	} else if len(jsonItems) > 1 {
		dataObj["json"] = jsonItems
	}
	if len(variables) > 0 {
		dataObj["variables"] = variables
	}
	if len(files) > 0 {
		dataObj["files"] = files
	}
	rawData, _ := json.Marshal(dataObj)
	return ToolInvokeResult{
		Content: strings.Join(textParts, "\n"),
		Data:    rawData,
	}
}

func marshalResult(v any) (json.RawMessage, *RPCError) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, &RPCError{Code: CodeInternalError, Message: err.Error()}
	}
	return b, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
