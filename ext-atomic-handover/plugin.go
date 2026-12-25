package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

// Config configures the ext-atomic-handover sidecar plugin.
type Config struct {
	Slug                    string
	Version                 string
	Transport               string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint                string
	SocketPath              string
	Token                   string
	HeartbeatInterval       time.Duration
	StateFile               string
	HighValueThresholdCents int64
	MaxAssetsPerPlan        int
	MaxPlaybookTodos        int
	Now                     func() time.Time
}

// Plugin serves the 5 employee handover tools and HTTP routes over FDBase ext/wire v2.
type Plugin struct {
	cfg        Config
	manifestV1 *extsdk.Manifest
	manifestV2 *extsdk.ManifestV2
	client     *wireclient.Client
	store      *HandoverStore
	engine     *HandoverEngine
	now        func() time.Time
}

type manifestExtras struct {
	Provides       []string `json:"provides,omitempty"`
	DeclaredScopes []string `json:"declaredScopes,omitempty"`
}

func loadEmbeddedManifest() (*extsdk.Manifest, *extsdk.ManifestV2, error) {
	m1, err := extsdk.ParseManifest(embeddedManifest)
	if err != nil {
		// Fallback to v2 parser if embedded manifest uses schemaVersion v2 directly.
		m2, v2Err := extsdk.ParseManifestV2(embeddedManifest)
		if v2Err != nil {
			return nil, nil, fmt.Errorf("parse embedded handover manifest: v1=%v; v2=%v", err, v2Err)
		}
		return m2.ToManifestV1(), m2, nil
	}

	m2 := extsdk.FromManifestV1(m1)
	var extras manifestExtras
	if err := json.Unmarshal(embeddedManifest, &extras); err == nil {
		if len(extras.Provides) > 0 {
			m2.Provides = append([]string(nil), extras.Provides...)
		}
		if len(extras.DeclaredScopes) > 0 {
			m2.DeclaredScopes = append([]string(nil), extras.DeclaredScopes...)
		}
	}
	if err := m2.Validate(); err != nil {
		return nil, nil, fmt.Errorf("validate upgraded handover manifest v2: %w", err)
	}
	return m1, m2, nil
}

// NewPlugin validates the embedded manifest, initializes the store & engine,
// and wires ext/wire v2 Reverse WS handlers.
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
		cfg.Transport = string(extsdk.TransportReverseWS)
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	store, err := NewHandoverStore(cfg.StateFile)
	if err != nil {
		return nil, err
	}
	engine := NewHandoverEngine(store, EngineConfig{
		HighValueThresholdCents: cfg.HighValueThresholdCents,
		MaxAssetsPerPlan:        cfg.MaxAssetsPerPlan,
		MaxPlaybookTodos:        cfg.MaxPlaybookTodos,
		Now:                     cfg.Now,
	})

	mCopy := *m2
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	if cfg.Endpoint != "" {
		mCopy.Runtime.Endpoint = cfg.Endpoint
	}
	switch cfg.Transport {
	case string(extsdk.TransportUnixSocket):
		mCopy.Runtime.Transport = extsdk.TransportUnixSocket
	case string(extsdk.TransportStreamableHTTP):
		mCopy.Runtime.Transport = extsdk.TransportStreamableHTTP
	default:
		mCopy.Runtime.Transport = extsdk.TransportReverseWS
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
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		st := p.store.Stats()
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-atomic-handover ready (plans=%d, executed=%d, assets=%d)", st.TotalPlans, st.ExecutedPlans, st.TrackedAssets),
			CheckedAt: p.now().UTC(),
		}
	}).HandleTools(HandoverToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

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

// Close releases resources on shutdown.
func (p *Plugin) Close() {}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV1 returns the validated v1 manifest parsed from fdbase-extension.json.
func (p *Plugin) ManifestV1() *extsdk.Manifest { return p.manifestV1 }

// ManifestV2 returns the validated ManifestV2 used on ext/wire v2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifestV2 }

// Dispatch exposes direct wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func (p *Plugin) executeTool(_ context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolCreatePlan:
		var req CreatePlanRequest
		if err := json.Unmarshal(inv.Arguments, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
		}
		if req.CreatedBy == "" && inv.Principal.UserID != "" {
			req.CreatedBy = inv.Principal.UserID
		}
		plan, err := p.engine.CreatePlan(req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
		}
		raw, _ := json.Marshal(plan)
		summary := fmt.Sprintf("已生成交接预演计划 %s：共盘点 %d 项资产（阻断项 %d，提醒项 %d，可执行：%v）。",
			plan.PlanID, plan.Summary.TotalAssets, plan.Summary.BlockerCount, plan.Summary.WarningCount, plan.Summary.CanExecute)
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolExecute:
		var req ExecutePlanRequest
		if err := json.Unmarshal(inv.Arguments, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
		}
		if req.Executor == "" && inv.Principal.UserID != "" {
			req.Executor = inv.Principal.UserID
		}
		res, err := p.engine.ExecutePlan(req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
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
		var req RollbackPlanRequest
		if err := json.Unmarshal(inv.Arguments, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
		}
		if req.Operator == "" && inv.Principal.UserID != "" {
			req.Operator = inv.Principal.UserID
		}
		res, err := p.engine.RollbackPlan(req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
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
		var req PlaybookRequest
		if err := json.Unmarshal(inv.Arguments, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
		}
		res, err := p.engine.GeneratePlaybook(req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
		}
		raw, _ := json.Marshal(res)
		summary := fmt.Sprintf("已汇编《客户交接手册》%s：覆盖 %d 家客户、%d 条下周最紧迫待办，引用 %d 处原文来源。",
			res.PlaybookID, res.CustomerCount, len(res.TopNextWeekTodos), res.TotalSourcesCited)
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolGetAuditReport:
		var req AuditReportRequest
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &req); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
			}
		}
		res, err := p.engine.GetAuditReport(req)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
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

func (p *Plugin) handleWireHTTP(_ context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	cleanPath := "/" + strings.TrimLeft(strings.TrimSpace(req.Path), "/")
	cleanPath = strings.TrimRight(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))

	switch {
	case cleanPath == "/healthz" && method == http.MethodGet:
		st := p.store.Stats()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy": true,
			"plugin":  p.cfg.Slug,
			"version": p.cfg.Version,
			"stats":   st,
		}), nil

	case cleanPath == "/plans" && method == http.MethodGet:
		res, err := p.engine.GetAuditReport(AuditReportRequest{})
		if err != nil {
			return p.httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, res), nil

	case cleanPath == "/plans" && method == http.MethodPost:
		var in CreatePlanRequest
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid handover plan payload"}), nil
		}
		if in.CreatedBy == "" && req.Principal.UserID != "" {
			in.CreatedBy = req.Principal.UserID
		}
		plan, err := p.engine.CreatePlan(in)
		if err != nil {
			return p.httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusCreated, plan), nil

	case cleanPath == "/playbooks" && method == http.MethodPost:
		var in PlaybookRequest
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid playbook payload"}), nil
		}
		res, err := p.engine.GeneratePlaybook(in)
		if err != nil {
			return p.httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, res), nil

	case strings.HasPrefix(cleanPath, "/assets/") && method == http.MethodGet:
		assetID := strings.TrimPrefix(cleanPath, "/assets/")
		if assetID == "" || strings.Contains(assetID, "/") {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid asset_id"}), nil
		}
		asset, ok := p.store.GetAsset(assetID)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, asset), nil

	case strings.HasPrefix(cleanPath, "/plans/"):
		rest := strings.TrimPrefix(cleanPath, "/plans/")
		parts := strings.Split(rest, "/")
		planID := strings.TrimSpace(parts[0])
		if planID == "" {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "plan_id is required"}), nil
		}
		switch {
		case len(parts) == 1 && method == http.MethodGet:
			res, err := p.engine.GetAuditReport(AuditReportRequest{PlanID: planID})
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil

		case len(parts) == 2 && parts[1] == "execute" && method == http.MethodPost:
			var in ExecutePlanRequest
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid execute payload"}), nil
				}
			}
			in.PlanID = planID
			if in.Executor == "" && req.Principal.UserID != "" {
				in.Executor = req.Principal.UserID
			}
			res, err := p.engine.ExecutePlan(in)
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil

		case len(parts) == 2 && parts[1] == "rollback" && method == http.MethodPost:
			var in RollbackPlanRequest
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid rollback payload"}), nil
				}
			}
			in.PlanID = planID
			if in.Operator == "" && req.Principal.UserID != "" {
				in.Operator = req.Principal.UserID
			}
			res, err := p.engine.RollbackPlan(in)
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil
		}
	}

	return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
}

func (p *Plugin) httpErrorResponse(err error) wireclient.HTTPInvokeResult {
	status := http.StatusInternalServerError
	switch {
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
		"error": scrubSecrets(err.Error(), p.cfg.Token),
	})
}
