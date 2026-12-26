package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

// Config configures the ext-atomic-handover sidecar plugin.
type Config struct {
	Slug                    string
	Version                 string
	Transport               string // "unix_socket" | "reverse_ws" | "streamable_http"
	Endpoint                string
	SocketPath              string
	Token                   string
	DatabaseURL             string
	HeartbeatInterval       time.Duration
	StateFile               string
	HighValueThresholdCents int64
	MaxAssetsPerPlan        int
	MaxPlaybookTodos        int
	Now                     func() time.Time
	Store                   HandoverStorage
	Dialer                  func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the 5 employee handover tools, REST API routes, mobile Tone IR summary,
// ontology provider hooks, and embedded Tone UI over FDBase ext/wire v2.
type Plugin struct {
	cfg        Config
	manifestV1 *extsdk.Manifest
	manifestV2 *extsdk.ManifestV2
	client     *wireclient.Client
	store      HandoverStorage
	engine     *HandoverEngine
	now        func() time.Time
	closeOnce  sync.Once
}

func loadEmbeddedManifest() (*extsdk.Manifest, *extsdk.ManifestV2, error) {
	m2, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, nil, fmt.Errorf("parse embedded handover manifest v2: %w", err)
	}
	return m2.ToManifestV1(), m2, nil
}

// NewPlugin validates the embedded manifest, initializes dual-mode storage & engine,
// and wires ext/wire v2 handlers (tools, HTTP API, mobile Tone IR, ontology provider, and static web assets).
func NewPlugin(cfg Config) (*Plugin, error) {
	m1, m2, err := loadEmbeddedManifest()
	if err != nil {
		return nil, err
	}
	if len(m2.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-atomic-handover must declare empty egressDomains (offline plugin)")
	}

	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m2.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m2.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportUnixSocket)
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	store := cfg.Store
	if store == nil {
		if strings.TrimSpace(cfg.DatabaseURL) != "" {
			initCtx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
			pgStore, pgErr := NewPGStore(initCtx, cfg.DatabaseURL)
			cancel()
			if pgErr != nil {
				return nil, fmt.Errorf("init %s pg17 store: %w", AppHandoverSchemaName, pgErr)
			}
			store = pgStore
		} else {
			localStore, localErr := NewHandoverStore(cfg.StateFile)
			if localErr != nil {
				return nil, localErr
			}
			store = localStore
		}
	}

	engineCfg := EngineConfig{
		HighValueThresholdCents: cfg.HighValueThresholdCents,
		MaxAssetsPerPlan:        cfg.MaxAssetsPerPlan,
		MaxPlaybookTodos:        cfg.MaxPlaybookTodos,
		Now:                     cfg.Now,
	}.normalized()
	cfg.HighValueThresholdCents = engineCfg.HighValueThresholdCents
	cfg.MaxAssetsPerPlan = engineCfg.MaxAssetsPerPlan
	cfg.MaxPlaybookTodos = engineCfg.MaxPlaybookTodos

	engine := NewHandoverEngine(store, engineCfg)

	mCopy := *m2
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
		cfg:        cfg,
		manifestV1: m1,
		manifestV2: &mCopy,
		store:      store,
		engine:     engine,
		now:        cfg.Now,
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
			"cap.handover.atomic/v1",
			"cap.wire.ontology_provider/v1",
			"http.assets",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			wireclient.MethodOntologyQuery,
			wireclient.MethodOntologyGet,
			wireclient.MethodOntologyMutate,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "ext-atomic-handover ready",
			CheckedAt: p.now().UTC(),
			Details: map[string]string{
				"slug":         p.cfg.Slug,
				"version":      p.cfg.Version,
				"schema":       AppHandoverSchemaName,
				"storage_mode": p.store.Mode(),
			},
		}
	}).HandleTools(HandoverToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP).
		HandleOntologyQuery(p.handleOntologyQuery).
		HandleOntologyGet(p.handleOntologyGet).
		HandleOntologyMutate(p.handleOntologyMutate)

	return p, nil
}

// HandoverToolSpecs returns the 5 standardized ToolSpecs exposed by ext-atomic-handover.
func HandoverToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultHandoverSlug
	}
	employeeSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id":         map[string]any{"type": "string", "description": "Employee unique identifier."},
			"name":       map[string]any{"type": "string", "description": "Employee full name."},
			"email":      map[string]any{"type": "string", "description": "Employee email address."},
			"department": map[string]any{"type": "string", "description": "Department name."},
			"title":      map[string]any{"type": "string", "description": "Job title."},
			"status":     map[string]any{"type": "string", "description": "Employment status (leaving, transferring, active)."},
		},
	}

	return []extsdk.ToolSpec{
		{
			Name:           ToolCreatePlan,
			Title:          "创建员工交接预演计划",
			Description:    "Inventory a departing or transferring employee's business assets (customers, active orders, open receivables, external reconciliation pages, pending approvals, AI assistants), detect handover blockers/warnings, and create a dry-run handover plan without mutating live ownership.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"from_employee", "assets"},
				"properties": map[string]any{
					"plan_id":            map[string]any{"type": "string", "description": "Optional custom plan ID."},
					"handover_type":      map[string]any{"type": "string", "enum": []string{"offboarding", "transfer"}, "default": "offboarding"},
					"reason":             map[string]any{"type": "string", "description": "Reason for offboarding or role transfer."},
					"effective_date":     map[string]any{"type": "string", "description": "Planned effective date (YYYY-MM-DD)."},
					"created_by":         map[string]any{"type": "string", "description": "Operator creating the plan."},
					"from_employee":      employeeSchema,
					"to_employee":        employeeSchema,
					"fallback_assignees": map[string]any{"type": "object", "description": "Optional map of asset_type -> recipient employee ID."},
					"assets": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"id", "type"},
							"properties": map[string]any{
								"id":                     map[string]any{"type": "string"},
								"type":                   map[string]any{"type": "string", "enum": []string{"customer", "order", "receivable", "reconciliation_page", "approval", "ai_assistant"}},
								"title":                  map[string]any{"type": "string"},
								"owner_id":               map[string]any{"type": "string"},
								"assignee_id":            map[string]any{"type": "string"},
								"customer_id":            map[string]any{"type": "string"},
								"customer_name":          map[string]any{"type": "string"},
								"status":                 map[string]any{"type": "string"},
								"amount_cents":           map[string]any{"type": "integer"},
								"currency":               map[string]any{"type": "string"},
								"overdue_days":           map[string]any{"type": "integer"},
								"due_date":               map[string]any{"type": "string"},
								"priority":               map[string]any{"type": "string"},
								"external_url":           map[string]any{"type": "string"},
								"external_access_policy": map[string]any{"type": "string"},
								"metadata":               map[string]any{"type": "object"},
							},
						},
					},
				},
			},
		},
		{
			Name:           ToolExecute,
			Title:          "一键执行原子交接",
			Description:    "Idempotently execute a validated dry-run handover plan, capturing immutable pre-handover snapshots, recording item-by-item changes, and issuing a SHA-256 handover receipt.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL2,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"plan_id"},
				"properties": map[string]any{
					"plan_id":              map[string]any{"type": "string", "description": "Handover plan ID created by handover.create_plan."},
					"executor":             map[string]any{"type": "string", "description": "Operator executing the handover."},
					"idempotency_key":      map[string]any{"type": "string", "description": "Idempotency key so retries safely return the original receipt."},
					"note":                 map[string]any{"type": "string", "description": "Optional approval or execution remark."},
					"expected_plan_hash":   map[string]any{"type": "string", "description": "Optional optimistic-lock plan_hash check."},
					"require_warning_ack":  map[string]any{"type": "boolean", "description": "Require acknowledge_warnings=true when warnings exist."},
					"acknowledge_warnings": map[string]any{"type": "boolean", "description": "Explicitly acknowledge non-blocking warnings."},
				},
			},
		},
		{
			Name:           ToolRollback,
			Title:          "误操作一键原子回滚",
			Description:    "Atomically roll back an executed handover plan to its immutable pre-handover snapshot state while preserving the full execution and rollback audit chain.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL2,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"plan_id", "reason"},
				"properties": map[string]any{
					"plan_id":         map[string]any{"type": "string", "description": "Executed handover plan ID to roll back."},
					"operator":        map[string]any{"type": "string", "description": "Operator triggering the rollback."},
					"reason":          map[string]any{"type": "string", "description": "Mandatory reason for rolling back."},
					"idempotency_key": map[string]any{"type": "string", "description": "Optional idempotency key for safe rollback retries."},
				},
			},
		},
		{
			Name:           ToolGeneratePlaybook,
			Title:          "自动汇编《客户交接手册》",
			Description:    "Compile historical emails, meeting notes, order remarks, open promises, and receivables into a prioritized Markdown customer handover playbook with source citations and next-week top urgent todos.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"plan_id":        map[string]any{"type": "string", "description": "Optional handover plan ID to hydrate employee and asset records automatically."},
					"reference_date": map[string]any{"type": "string", "description": "Reference date (YYYY-MM-DD) for urgency and next-week calculations."},
					"from_employee":  employeeSchema,
					"to_employee":    employeeSchema,
					"customers":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"interactions":   map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"promises":       map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"receivables":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"top_todo_limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
				},
			},
		},
		{
			Name:           ToolGetAuditReport,
			Title:          "查询交接审计报告",
			Description:    "Retrieve a handover plan's complete audit report, SHA-256 execution/rollback receipts, live asset ownership states, and tamper-evident hash-chain verification (or list all plans if plan_id is omitted).",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"plan_id":      map[string]any{"type": "string", "description": "Optional plan ID; omit to list summary records of all handover plans."},
					"verify_chain": map[string]any{"type": "boolean", "default": true, "description": "Verify the SHA-256 audit hash chain integrity."},
				},
			},
		},
	}
}

// Run starts the ext/wire v2 sidecar session until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()
	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases the wire client and backing storage pool cleanly (safe to call multiple times).
func (p *Plugin) Close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		if p.client != nil {
			_ = p.client.Close()
		}
		if p.store != nil {
			p.store.Close()
		}
	})
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV1 returns the validated v1 manifest parsed from fdbase-extension.json.
func (p *Plugin) ManifestV1() *extsdk.Manifest { return p.manifestV1 }

// ManifestV2 returns the validated ManifestV2 used on ext/wire v2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifestV2 }

// StorageMode reports the active persistence backend ("pg17", "file", or "memory").
func (p *Plugin) StorageMode() string {
	if p == nil || p.store == nil {
		return StorageModeMemory
	}
	return p.store.Mode()
}

// Dispatch exposes direct wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func resolveHandoverToolPrincipal(inv extsdk.ToolInvocation) extsdk.Principal {
	principal := inv.Principal
	if extsdk.IsPublicChannelVisibility(inv.ConversationVisibility) && !principal.IsPublicChannelPrincipal() {
		principal = extsdk.DerivePublicChannelPrincipal(principal, inv.SpaceSlug, nil)
	}
	if principal.SpaceSlug == "" && strings.TrimSpace(inv.SpaceSlug) != "" {
		principal.SpaceSlug = strings.TrimSpace(inv.SpaceSlug)
	}
	return principal
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	principal := resolveHandoverToolPrincipal(inv)

	switch inv.ToolName {
	case ToolCreatePlan:
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		var req CreatePlanRequest
		if err := json.Unmarshal(inv.Arguments, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		if req.CreatedBy == "" && principal.UserID != "" {
			req.CreatedBy = principal.UserID
		}
		plan, err := p.engine.CreatePlan(txCtx, req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		raw, _ := json.Marshal(plan)
		summary := fmt.Sprintf("已生成交接预演计划 %s：共盘点 %d 项资产（阻断项 %d，提醒项 %d，可执行：%v）。",
			plan.PlanID, plan.Summary.TotalAssets, plan.Summary.BlockerCount, plan.Summary.WarningCount, plan.Summary.CanExecute)
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolExecute:
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		var req ExecutePlanRequest
		if err := json.Unmarshal(inv.Arguments, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		if req.Executor == "" && principal.UserID != "" {
			req.Executor = principal.UserID
		}
		res, err := p.engine.ExecutePlan(txCtx, req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		raw, _ := json.Marshal(res)
		prefix := "已完成原子交接"
		if res.IdempotentReplay {
			prefix = "命中幂等重放，返回原交接凭证"
		}
		summary := fmt.Sprintf("%s（计划 %s，移交 %d 项资产，凭证 %s）。",
			prefix, res.PlanID, res.Execution.TransferredCount, res.Execution.ReceiptSHA256[:16])
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolRollback:
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		var req RollbackPlanRequest
		if err := json.Unmarshal(inv.Arguments, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		if req.Operator == "" && principal.UserID != "" {
			req.Operator = principal.UserID
		}
		res, err := p.engine.RollbackPlan(txCtx, req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		raw, _ := json.Marshal(res)
		prefix := "已完成一键原子回滚"
		if res.IdempotentReplay {
			prefix = "命中幂等重放，返回原回滚凭证"
		}
		summary := fmt.Sprintf("%s（计划 %s，已恢复 %d 项资产，回滚凭证 %s）。",
			prefix, res.PlanID, res.Rollback.RestoredCount, res.Rollback.ReceiptSHA256[:16])
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolGeneratePlaybook:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		var req PlaybookRequest
		if err := json.Unmarshal(inv.Arguments, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		res, err := p.engine.GeneratePlaybook(txCtx, req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		raw, _ := json.Marshal(res)
		summary := fmt.Sprintf("已汇编《客户交接手册》%s：覆盖 %d 家客户、%d 条下周最紧迫待办，引用 %d 处原文来源。",
			res.PlaybookID, res.CustomerCount, len(res.TopNextWeekTodos), res.TotalSourcesCited)
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolGetAuditReport:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		var req AuditReportRequest
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &req); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
			}
		}
		res, err := p.engine.GetAuditReport(txCtx, req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		raw, _ := json.Marshal(res)
		summary := res.ChainCheckMessage
		if res.PlanID != "" {
			summary = fmt.Sprintf("审计报告 %s（状态：%s）：%s", res.PlanID, res.Status, res.ChainCheckMessage)
		}
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown handover tool %q", inv.ToolName),
		}
	}
}

func handoverAuthErrorResponse(err error) wireclient.HTTPInvokeResult {
	status := http.StatusForbidden
	if errors.Is(err, appstorekit.ErrUnauthenticated) {
		status = http.StatusUnauthorized
	}
	return wireclient.JSONResponse(status, map[string]string{"error": err.Error()})
}

func (p *Plugin) httpErrorResponse(err error) wireclient.HTTPInvokeResult {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, appstorekit.ErrUnauthenticated):
		status = http.StatusUnauthorized
	case errors.Is(err, appstorekit.ErrForbidden),
		errors.Is(err, appstorekit.ErrPublicChannelWriteDenied),
		errors.Is(err, appstorekit.ErrMissingTenantScope):
		status = http.StatusForbidden
	case errors.Is(err, ErrPlanNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrInvalidInput):
		status = http.StatusBadRequest
	case errors.Is(err, ErrPlanBlocked),
		errors.Is(err, ErrPlanAlreadyExecuted),
		errors.Is(err, ErrPlanNotExecuted),
		errors.Is(err, ErrPlanAlreadyRolledBack):
		status = http.StatusConflict
	}
	return wireclient.JSONResponse(status, map[string]string{
		"error": scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL),
	})
}
