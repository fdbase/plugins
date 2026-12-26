package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

// Config configures the ext-approval-flow sidecar plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "unix_socket" | "reverse_ws" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	DatabaseURL       string
	DevEphemeral      bool
	HeartbeatInterval time.Duration
	DefaultCurrency   string
	DefaultSLAHours   int
	Now               func() time.Time
	Store             ApprovalStorage
	Approvals         ApprovalClient
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the Enterprise Approval Flow tools, embedded Tone UI v1.3 workbench,
// Ontology wire_provider, L1 HITL approval bridge, and REST endpoints over FDBase ext/wire v2.
type Plugin struct {
	cfg       Config
	manifest  *extsdk.ManifestV2
	client    *wireclient.Client
	approvals ApprovalClient
	store     ApprovalStorage
	now       func() time.Time
	closeOnce sync.Once
}

// NewPlugin validates the embedded ManifestV2, initializes dual-mode storage
// (fail-closed PG17 `app_approval_flow` unless DevEphemeral or explicit Store is provided),
// and wires all 6 approval tools + HTTP/static assets + Mobile Tone IR + Ontology + L1 HITL onto ext/wire v2.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded approval-flow manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-approval-flow must declare empty egressDomains (offline plugin)")
	}

	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportUnixSocket)
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if strings.TrimSpace(cfg.DefaultCurrency) == "" {
		cfg.DefaultCurrency = DefaultCurrency
	}
	if cfg.DefaultSLAHours <= 0 {
		cfg.DefaultSLAHours = DefaultSLAHours
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	storeCfg := StoreConfig{
		DefaultCurrency: cfg.DefaultCurrency,
		DefaultSLAHours: cfg.DefaultSLAHours,
		Now:             cfg.Now,
	}

	store := cfg.Store
	if store == nil {
		if strings.TrimSpace(cfg.DatabaseURL) != "" {
			initCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			pgStore, err := NewPGStore(initCtx, cfg.DatabaseURL, storeCfg)
			if err != nil {
				return nil, fmt.Errorf("init app_approval_flow pg17 store: %s", scrubSecrets(err.Error(), cfg.DatabaseURL, cfg.Token))
			}
			store = pgStore
		} else if cfg.DevEphemeral {
			store = NewMemStore(storeCfg)
		} else {
			return nil, appstorekit.ErrDatabaseURLRequired
		}
	}

	mCopy := *m
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	switch cfg.Transport {
	case string(extsdk.TransportUnixSocket):
		mCopy.Runtime.Transport = extsdk.TransportUnixSocket
		mCopy.Runtime.Endpoint = ""
	case string(extsdk.TransportStreamableHTTP):
		mCopy.Runtime.Transport = extsdk.TransportStreamableHTTP
		if cfg.Endpoint != "" {
			mCopy.Runtime.Endpoint = cfg.Endpoint
		}
	default:
		mCopy.Runtime.Transport = extsdk.TransportReverseWS
		if cfg.Endpoint != "" {
			mCopy.Runtime.Endpoint = cfg.Endpoint
		}
	}

	p := &Plugin{
		cfg:      cfg,
		manifest: &mCopy,
		store:    store,
		now:      cfg.Now,
	}

	p.client = wireclient.New(wireclient.Config{
		Slug:              cfg.Slug,
		Version:           cfg.Version,
		Transport:         cfg.Transport,
		Endpoint:          cfg.Endpoint,
		SocketPath:        cfg.SocketPath,
		Token:             cfg.Token,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Manifest:          &mCopy,
		Capabilities: []string{
			"cap.approval.flow/v1",
			"cap.wire.ontology_provider/v1",
			"http.assets",
			wireclient.MethodHTTPInvoke,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			wireclient.MethodOntologyQuery,
			wireclient.MethodOntologyGet,
			wireclient.MethodOntologyMutate,
			wireclient.MethodApprovalDecided,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	if cfg.Approvals != nil {
		p.approvals = cfg.Approvals
	} else {
		p.approvals = p.client
	}

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		pending := p.store.PendingCount()
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-approval-flow ready (%d pending approval(s))", pending),
			CheckedAt: p.now().UTC(),
			Details: map[string]string{
				"slug":              p.cfg.Slug,
				"version":           p.cfg.Version,
				"schema":            AppApprovalFlowSchemaName,
				"storage_mode":      p.store.StorageMode(),
				"pending_approvals": strconv.Itoa(pending),
			},
		}
	}).HandleTools(ApprovalToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP).
		HandleOntologyQuery(p.handleOntologyQuery).
		HandleOntologyGet(p.handleOntologyGet).
		HandleOntologyMutate(p.handleOntologyMutate).
		HandleApprovalDecided(p.HandleApprovalDecided)

	return p, nil
}

// ApprovalToolSpecs returns the 6 standardized ext/wire v2 tool definitions.
func ApprovalToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = DefaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolUpsertTemplate,
			Title:          "Create or Update Approval Template",
			Description:    "Create or update a company approval template with structured form fields, conditional routing stages (amount_cents, margin_bps, category, department, urgency), stage modes (serial, all, any), CC recipients, SLA hours, and self-approval policy.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"code", "name", "stages"},
				"properties": map[string]any{
					"template_id":        map[string]any{"type": "string", "description": "Optional existing template_id to update."},
					"code":               map[string]any{"type": "string", "description": "Unique machine code for the template."},
					"name":               map[string]any{"type": "string", "description": "Plain display name (e.g. 超低毛利特批)."},
					"category":           map[string]any{"type": "string", "description": "Workflow category: discount | procurement | contract | expense | leave | high_risk | general."},
					"description":        map[string]any{"type": "string", "description": "Workflow purpose and usage guidance."},
					"allow_self_approve": map[string]any{"type": "boolean", "default": false, "description": "Whether the applicant may approve their own request (default false)."},
					"default_currency":   map[string]any{"type": "string", "default": "CNY"},
					"active":             map[string]any{"type": "boolean", "default": true},
					"fields":             map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"stages":             map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "Ordered stage definitions with mode (serial|all|any), approvers, cc, sla_hours, and conditions."},
				},
			},
		},
		{
			Name:           ToolSubmit,
			Title:          "Submit Approval Request",
			Description:    "Submit a new company approval request against a template, evaluating conditional routing rules with exact int64 cents/bps math and idempotency keys.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"title"},
				"properties": map[string]any{
					"template_id":     map[string]any{"type": "string", "description": "Template ID (e.g. tpl_low_margin)."},
					"template_code":   map[string]any{"type": "string", "description": "Template code alternative (e.g. low_margin_discount)."},
					"title":           map[string]any{"type": "string", "description": "Clear approval request title."},
					"applicant":       map[string]any{"type": "string", "description": "Ignored; server unconditionally binds applicant to authenticated principal."},
					"department":      map[string]any{"type": "string", "description": "Applicant department name."},
					"currency":        map[string]any{"type": "string", "default": "CNY"},
					"amount_cents":    map[string]any{"type": "integer", "minimum": 0, "description": "Exact monetary amount in integer cents (e.g. 100000 = 1000.00)."},
					"margin_bps":      map[string]any{"type": "integer", "description": "Optional gross margin in basis points (100 bps = 1%, e.g. 1250 = 12.50%)."},
					"urgency":         map[string]any{"type": "string", "enum": []string{UrgencyNormal, UrgencyHigh, UrgencyUrgent}, "default": UrgencyNormal},
					"summary":         map[string]any{"type": "string", "description": "Business background and reason for approval."},
					"form_data":       map[string]any{"type": "object"},
					"attachments":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"idempotency_key": map[string]any{"type": "string", "description": "Optional idempotency key to prevent duplicate submissions."},
				},
			},
		},
		{
			Name:           ToolDecide,
			Title:          "Act on Approval Request",
			Description:    "Execute approve, reject, return, delegate, cancel, remind, or resubmit on an approval request with strict anti-self-approval, assigned-approver, and duplicate-vote guards.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"request_id", "action"},
				"properties": map[string]any{
					"request_id":   map[string]any{"type": "string", "description": "Target approval request_id."},
					"action":       map[string]any{"type": "string", "enum": []string{ActionApprove, ActionReject, ActionReturn, ActionDelegate, ActionCancel, ActionRemind, ActionResubmit}},
					"actor":        map[string]any{"type": "string", "description": "Ignored; server unconditionally binds actor to authenticated principal."},
					"comment":      map[string]any{"type": "string", "description": "Decision comment, return guidance, or delegation note."},
					"delegate_to":  map[string]any{"type": "string", "description": "Required when action is delegate."},
					"title":        map[string]any{"type": "string", "description": "Optional updated title when action is resubmit."},
					"amount_cents": map[string]any{"type": "integer", "description": "Optional updated amount_cents when action is resubmit."},
					"margin_bps":   map[string]any{"type": "integer", "description": "Optional updated margin_bps when action is resubmit."},
					"summary":      map[string]any{"type": "string", "description": "Optional updated summary when action is resubmit."},
				},
			},
		},
		{
			Name:           ToolListInbox,
			Title:          "List Approval Inbox & Requests",
			Description:    "List pending inbox approvals, requests submitted by a user, or all workspace approvals with summary metrics.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"actor":    map[string]any{"type": "string", "description": "User ID for inbox/submitted filtering (defaults to authenticated principal)."},
					"scope":    map[string]any{"type": "string", "enum": []string{"inbox", "submitted", "all"}, "default": "inbox"},
					"status":   map[string]any{"type": "string", "enum": []string{"all", StatusPending, StatusApproved, StatusRejected, StatusReturned, StatusCancelled}},
					"category": map[string]any{"type": "string"},
					"q":        map[string]any{"type": "string", "description": "Keyword search across title, request_no, applicant, department, summary."},
				},
			},
		},
		{
			Name:           ToolGetDetail,
			Title:          "Get Approval Request Detail",
			Description:    "Get complete details of an approval request including stage progression timeline, votes, delegations, SLA status, and hash-chained audit trail.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"request_id"},
				"properties": map[string]any{
					"request_id": map[string]any{"type": "string", "description": "Target approval request_id."},
				},
			},
		},
		{
			Name:           ToolCheckSLAAndAudit,
			Title:          "Check SLA Overdue & Verify Audit Chain",
			Description:    "Detect SLA-overdue pending approvals (optionally auto-recording reminders) and cryptographically verify the entire SHA-256 hash-chained audit ledger.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"request_id":  map[string]any{"type": "string", "description": "Optional specific request_id to check for SLA overdue."},
					"auto_remind": map[string]any{"type": "boolean", "default": false, "description": "When true, append reminder audit entries for overdue pending requests."},
				},
			},
		},
	}
}

// Run starts the wire v2 client loop and blocks until ctx is cancelled.
func (p *Plugin) Run(ctx context.Context) error { return p.client.Run(ctx) }

// Close gracefully closes the wire client and underlying storage pool.
func (p *Plugin) Close() error {
	var err error
	p.closeOnce.Do(func() {
		if p.client != nil {
			err = p.client.Close()
		}
		if p.store != nil {
			p.store.Close()
		}
	})
	return err
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// StorageMode returns the active storage backend ("pg17" or "memory").
func (p *Plugin) StorageMode() string { return p.store.StorageMode() }

// Store returns the underlying ApprovalStorage (useful for unit tests).
func (p *Plugin) Store() ApprovalStorage { return p.store }

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func (p *Plugin) scrub(msg string) string {
	return scrubSecrets(msg, p.cfg.Token, p.cfg.DatabaseURL)
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	principal := inv.Principal
	if extsdk.IsPublicChannelVisibility(inv.ConversationVisibility) && !principal.IsPublicChannelPrincipal() {
		principal = extsdk.DerivePublicChannelPrincipal(principal, inv.SpaceSlug, nil)
	}
	principalUser := strings.TrimSpace(principal.UserID)

	tenantCtx, _, tenantErr := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if tenantErr != nil {
		return &extsdk.ToolResult{Content: p.scrub(tenantErr.Error()), IsError: true}, nil
	}

	switch inv.ToolName {
	case ToolUpsertTemplate:
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		var in UpsertTemplateInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
		}
		tpl, err := p.store.UpsertTemplate(tenantCtx, in, principalUser)
		if err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		data, _ := json.Marshal(tpl)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("Saved approval template %s (%s, v%d, %d stage(s)).", tpl.Name, tpl.Code, tpl.Version, len(tpl.Stages)),
			Data:    data,
		}, nil

	case ToolSubmit:
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		var in SubmitApprovalInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
		}
		// [P0-5] Unconditionally bind applicant to authenticated principal (ignore untrusted JSON applicant).
		in.Applicant = principalUser
		req, dedup, err := p.store.Submit(tenantCtx, in, principalUser)
		if err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		if !dedup {
			p.syncStageToL1Approval(tenantCtx, principal, req)
		}
		data, _ := json.Marshal(map[string]any{
			"request":      req,
			"deduplicated": dedup,
		})
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("Submitted approval %s (%s): %d stage(s), pending=%s (dedup=%v).",
				req.RequestNo, req.Title, len(req.Stages), strings.Join(req.PendingApprovers, ","), dedup),
			Data: data,
		}, nil

	case ToolDecide:
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		var in DecideApprovalInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
		}
		// [P0-5] Unconditionally bind actor to authenticated principal (prevents CFO approver impersonation).
		in.Actor = principalUser
		var prevStage int
		if det, err := p.store.GetDetail(tenantCtx, in.RequestID); err == nil && det != nil {
			prevStage = det.Request.CurrentStageIndex
		}
		req, entry, err := p.store.Decide(tenantCtx, in, principalUser)
		if err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		if req.Status == StatusPending && (req.CurrentStageIndex != prevStage || strings.EqualFold(strings.TrimSpace(in.Action), ActionResubmit)) {
			p.syncStageToL1Approval(tenantCtx, principal, req)
		}
		data, _ := json.Marshal(map[string]any{
			"request":     req,
			"audit_entry": entry,
		})
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("Applied %s on %s: status=%s, audit_seq=%d.", in.Action, req.RequestNo, req.Status, entry.Seq),
			Data:    data,
		}, nil

	case ToolListInbox:
		if err := requireInternalPrincipal(principal, false); err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		var in ListInboxFilter
		if len(bytes.TrimSpace(inv.Arguments)) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
			}
		}
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = principalUser
		}
		if strings.TrimSpace(in.Scope) == "" {
			in.Scope = "inbox"
		}
		res, err := p.store.ListInbox(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		data, _ := json.Marshal(res)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("Found %d approval request(s) (scope=%s, pending_my_action=%d, overdue=%d).",
				len(res.Requests), in.Scope, res.Summary.PendingMyAction, res.Summary.OverdueCount),
			Data: data,
		}, nil

	case ToolGetDetail:
		if err := requireInternalPrincipal(principal, false); err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		var in struct {
			RequestID string `json:"request_id"`
		}
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
		}
		det, err := p.store.GetDetail(tenantCtx, in.RequestID)
		if err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		data, _ := json.Marshal(det)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("Approval %s (%s): status=%s, stage=%d/%d, audit_verified=%v.",
				det.Request.RequestNo, det.Request.Title, det.Request.Status,
				det.Request.CurrentStageIndex+1, len(det.Request.Stages), det.AuditVerification.Verified),
			Data: data,
		}, nil

	case ToolCheckSLAAndAudit:
		var in CheckSLAAndAuditInput
		if len(bytes.TrimSpace(inv.Arguments)) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
			}
		}
		if in.AutoRemind {
			if err := appstorekit.RequireWriteAccess(principal); err != nil {
				return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
			}
			in.Actor = principalUser
		} else {
			if err := requireInternalPrincipal(principal, false); err != nil {
				return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
			}
			if strings.TrimSpace(in.Actor) == "" {
				in.Actor = principalUser
			}
		}
		rep, err := p.store.CheckSLAAndAudit(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		data, _ := json.Marshal(rep)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("SLA & audit check: overdue=%d, reminded=%d, audit_verified=%v (%d entries).",
				rep.OverdueCount, rep.RemindedCount, rep.AuditVerification.Verified, rep.AuditVerification.TotalEntries),
			Data: data,
		}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown approval-flow tool %q", inv.ToolName),
		}
	}
}

func requireInternalPrincipal(principal extsdk.Principal, write bool) error {
	if write {
		return appstorekit.RequireWriteAccess(principal)
	}
	if strings.TrimSpace(principal.UserID) == "" {
		return ErrUnauthorized
	}
	role := strings.ToLower(strings.TrimSpace(principal.Role))
	if principal.IsPublicChannelPrincipal() || role == "channel_public" || role == "guest" {
		return ErrForbidden
	}
	return appstorekit.RequireReadAccess(principal)
}

func (p *Plugin) jsonError(err error) wireclient.HTTPInvokeResult {
	var status int
	var code, msg string
	switch {
	case errors.Is(err, ErrUnauthorized), errors.Is(err, appstorekit.ErrUnauthenticated):
		status, code, msg = http.StatusUnauthorized, "UNAUTHORIZED", "登录状态已失效，请刷新工作台后重试"
	case errors.Is(err, ErrForbidden), errors.Is(err, appstorekit.ErrForbidden), errors.Is(err, appstorekit.ErrPublicChannelWriteDenied):
		status, code, msg = http.StatusForbidden, "FORBIDDEN", "当前账号没有执行该操作的权限"
	case errors.Is(err, appstorekit.ErrMissingTenantScope):
		status, code, msg = http.StatusBadRequest, "MISSING_TENANT_SCOPE", "缺少组织或空间上下文（org_id / space_id）"
	case errors.Is(err, ErrSelfApprovalForbidden):
		status, code, msg = http.StatusForbidden, "SELF_APPROVAL_FORBIDDEN", "根据公司风控规则，发起人禁止审批自己的申请单"
	case errors.Is(err, ErrNotAssignedApprover):
		status, code, msg = http.StatusForbidden, "NOT_ASSIGNED_APPROVER", "您不是当前审批节点的待办审批人，暂不可操作"
	case errors.Is(err, ErrDuplicateVote):
		status, code, msg = http.StatusConflict, "DUPLICATE_VOTE", "您已对当前节点提交过审批意见，请勿重复投票"
	case errors.Is(err, ErrInvalidTransition):
		status, code, msg = http.StatusConflict, "INVALID_TRANSITION", "当前审批单状态不允许此操作，请刷新后查看"
	case errors.Is(err, ErrTemplateNotFound), errors.Is(err, ErrRequestNotFound):
		status, code, msg = http.StatusNotFound, "NOT_FOUND", "未找到对应的审批单或流程模板"
	case errors.Is(err, ErrNoMatchingStage):
		status, code, msg = http.StatusUnprocessableEntity, "NO_MATCHING_STAGE", "当前表单条件未命中任何审批节点，请检查流程模板条件配置"
	case errors.Is(err, ErrInvalidInput):
		status, code, msg = http.StatusBadRequest, "INVALID_INPUT", p.scrub(err.Error())
	default:
		status, code, msg = http.StatusInternalServerError, "INTERNAL_ERROR", "服务处理失败，请稍后重试"
	}
	return wireclient.JSONResponse(status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
}

func normalizeHTTPPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}
	rawPathNoQuery := rawPath
	if idx := strings.IndexByte(rawPathNoQuery, '?'); idx >= 0 {
		rawPathNoQuery = rawPathNoQuery[:idx]
	}

	// 1. Static embedded Tone UI v1.3 workbench assets under /apps/ext-approval-flow/*
	if rawPathNoQuery == "/apps/ext-approval-flow" || strings.HasPrefix(rawPathNoQuery, "/apps/ext-approval-flow/") {
		if method != http.MethodGet && method != http.MethodHead {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		data, ct, ok := ReadEmbeddedWebAsset(rawPathNoQuery)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		cc := "public, max-age=300"
		if strings.HasPrefix(ct, "text/html") {
			cc = "no-cache"
		}
		if method == http.MethodHead {
			return transparentTextResponse(http.StatusOK, ct, "", map[string]string{"Cache-Control": cc}), nil
		}
		if strings.HasPrefix(ct, "text/") || ct == "image/svg+xml" || ct == "application/json" {
			return transparentTextResponse(http.StatusOK, ct, string(data), map[string]string{"Cache-Control": cc}), nil
		}
		return transparentBytesResponse(http.StatusOK, ct, data, map[string]string{"Cache-Control": cc}), nil
	}

	// 2. Strip host route prefix (/api/v1/ext/routes/ext-approval-flow)
	strippedPath := rawPathNoQuery
	for _, prefix := range []string{
		"/api/v1/ext/routes/ext-approval-flow",
		"/api/v1/ext/ext-approval-flow",
	} {
		if strippedPath == prefix || strings.HasPrefix(strippedPath, prefix+"/") {
			strippedPath = strings.TrimPrefix(strippedPath, prefix)
			break
		}
	}
	cleanPath := normalizeHTTPPath(strippedPath)
	segs := splitPathSegments(cleanPath)
	q, _ := url.ParseQuery(req.Query)

	switch {
	// --- Health ---
	case cleanPath == "/healthz" && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":           true,
			"state":             "ready",
			"plugin":            p.cfg.Slug,
			"version":           p.cfg.Version,
			"schema":            AppApprovalFlowSchemaName,
			"storage_mode":      p.store.StorageMode(),
			"pending_approvals": p.store.PendingCount(),
		}), nil

	// --- Mobile Tone IR Summary (`tone.blocks/v1` default, `?schema=v2` for `tone.blocks/v2`) ---
	case len(segs) == 2 && segs[0] == "mobile" && segs[1] == "summary":
		if method != http.MethodGet {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		return p.handleMobileSummary(ctx, req.Principal, req.Query), nil

	// --- Templates ---
	case len(segs) == 1 && segs[0] == "templates":
		if method == http.MethodGet {
			if err := requireInternalPrincipal(req.Principal, false); err != nil {
				return p.jsonError(err), nil
			}
			tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return p.jsonError(err), nil
			}
			activeOnly := q.Get("active_only") == "true"
			templates, err := p.store.ListTemplates(tenantCtx, activeOnly)
			if err != nil {
				return p.jsonError(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{
				"templates": templates,
			}), nil
		}
		if method == http.MethodPost {
			if err := requireInternalPrincipal(req.Principal, true); err != nil {
				return p.jsonError(err), nil
			}
			tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return p.jsonError(err), nil
			}
			var in UpsertTemplateInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return p.jsonError(fmt.Errorf("%w: invalid template payload", ErrInvalidInput)), nil
			}
			tpl, err := p.store.UpsertTemplate(tenantCtx, in, req.Principal.UserID)
			if err != nil {
				return p.jsonError(err), nil
			}
			return wireclient.JSONResponse(http.StatusCreated, map[string]any{
				"template": tpl,
			}), nil
		}

	// --- Requests Collection ---
	case len(segs) == 1 && segs[0] == "requests":
		if method == http.MethodGet {
			if err := requireInternalPrincipal(req.Principal, false); err != nil {
				return p.jsonError(err), nil
			}
			tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return p.jsonError(err), nil
			}
			scope := q.Get("scope")
			if scope == "" {
				scope = "inbox"
			}
			res, err := p.store.ListInbox(tenantCtx, ListInboxFilter{
				Actor:    req.Principal.UserID,
				Scope:    scope,
				Status:   q.Get("status"),
				Category: q.Get("category"),
				Query:    q.Get("q"),
			})
			if err != nil {
				return p.jsonError(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil
		}
		if method == http.MethodPost {
			if err := requireInternalPrincipal(req.Principal, true); err != nil {
				return p.jsonError(err), nil
			}
			tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return p.jsonError(err), nil
			}
			var in SubmitApprovalInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return p.jsonError(fmt.Errorf("%w: invalid approval submit payload", ErrInvalidInput)), nil
			}
			// [P0-5] Unconditionally enforce authenticated principal as applicant.
			in.Applicant = req.Principal.UserID
			created, dedup, err := p.store.Submit(tenantCtx, in, req.Principal.UserID)
			if err != nil {
				return p.jsonError(err), nil
			}
			if !dedup {
				p.syncStageToL1Approval(tenantCtx, req.Principal, created)
			}
			status := http.StatusCreated
			if dedup {
				status = http.StatusOK
			}
			return wireclient.JSONResponse(status, map[string]any{
				"request":      created,
				"deduplicated": dedup,
			}), nil
		}

	// --- Single Request Detail ---
	case len(segs) == 2 && segs[0] == "requests" && method == http.MethodGet:
		if err := requireInternalPrincipal(req.Principal, false); err != nil {
			return p.jsonError(err), nil
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.jsonError(err), nil
		}
		det, err := p.store.GetDetail(tenantCtx, segs[1])
		if err != nil {
			return p.jsonError(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, det), nil

	// --- Decide / Resubmit on a Request ---
	case len(segs) == 3 && segs[0] == "requests" && (segs[2] == "decide" || segs[2] == "resubmit") && method == http.MethodPost:
		if err := requireInternalPrincipal(req.Principal, true); err != nil {
			return p.jsonError(err), nil
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.jsonError(err), nil
		}
		var in DecideApprovalInput
		if len(bytes.TrimSpace(req.Body)) > 0 {
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return p.jsonError(fmt.Errorf("%w: invalid decision payload", ErrInvalidInput)), nil
			}
		}
		in.RequestID = segs[1]
		if segs[2] == "resubmit" {
			in.Action = ActionResubmit
		}
		// [P0-5] Unconditionally bind REST actor to authenticated principal (prevents approver impersonation).
		in.Actor = req.Principal.UserID
		var prevStage int
		if det, err := p.store.GetDetail(tenantCtx, in.RequestID); err == nil && det != nil {
			prevStage = det.Request.CurrentStageIndex
		}
		updated, entry, err := p.store.Decide(tenantCtx, in, req.Principal.UserID)
		if err != nil {
			return p.jsonError(err), nil
		}
		if updated.Status == StatusPending && (updated.CurrentStageIndex != prevStage || strings.EqualFold(strings.TrimSpace(in.Action), ActionResubmit)) {
			p.syncStageToL1Approval(tenantCtx, req.Principal, updated)
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"request":     updated,
			"audit_entry": entry,
		}), nil

	// --- SLA & Audit Chain Verification ---
	case ((len(segs) == 2 && segs[0] == "audit" && segs[1] == "verify") || (len(segs) == 1 && segs[0] == "sla")) && (method == http.MethodGet || method == http.MethodPost):
		if err := requireInternalPrincipal(req.Principal, method == http.MethodPost); err != nil {
			return p.jsonError(err), nil
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.jsonError(err), nil
		}
		autoRemind := q.Get("auto_remind") == "true"
		if method == http.MethodPost && len(bytes.TrimSpace(req.Body)) > 0 {
			var bodyIn CheckSLAAndAuditInput
			if err := json.Unmarshal(req.Body, &bodyIn); err == nil {
				autoRemind = bodyIn.AutoRemind
			}
		}
		rep, err := p.store.CheckSLAAndAudit(tenantCtx, CheckSLAAndAuditInput{
			RequestID:  q.Get("request_id"),
			AutoRemind: autoRemind,
			Actor:      req.Principal.UserID,
		})
		if err != nil {
			return p.jsonError(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, rep), nil
	}

	return wireclient.JSONResponse(http.StatusNotFound, map[string]any{
		"error": map[string]string{
			"code":    "NOT_FOUND",
			"message": "route not found",
		},
	}), nil
}

func scrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
			// Also scrub password portion of any postgres://user:pass@host DSN.
			if u, err := url.Parse(trimmed); err == nil && u.User != nil {
				if pass, ok := u.User.Password(); ok && pass != "" {
					out = strings.ReplaceAll(out, pass, "[REDACTED]")
				}
			}
		}
	}
	return out
}
