package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultLedgerSlug    = "ext-ai-ledger"
	defaultLedgerVersion = "1.0.0"

	ToolRecordUsage     = "ledger.record_usage"
	ToolSetBudget       = "ledger.set_budget"
	ToolSummary         = "ledger.summary"
	ToolBreakdown       = "ledger.breakdown"
	ToolCheckAlerts     = "ledger.check_alerts"
	ToolExportStatement = "ledger.export_statement"
)

// Config configures the ext-ai-ledger L2 App Plugin.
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
	Settings          LedgerSettings
	Store             LedgerStore
	Now               func() time.Time
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the 6 AI Workload & Cost Ledger tools, REST API, and embedded Tone UI SPA over FDBase ext/wire v2.
type Plugin struct {
	cfg      Config
	manifest *extsdk.ManifestV2
	client   *wireclient.Client
	store    LedgerStore
	now      func() time.Time
}

// NewPlugin validates the embedded ManifestV2 and builds the ext-ai-ledger L2 plugin.
// Production boot is fail-closed: Store or DatabaseURL is required unless DevEphemeral is true.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded ai-ledger manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-ai-ledger must declare empty egressDomains (offline plugin)")
	}

	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(m.Runtime.Transport)
		if cfg.Transport == "" {
			cfg.Transport = string(extsdk.TransportUnixSocket)
		}
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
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

	store := cfg.Store
	if store == nil {
		if dsn := strings.TrimSpace(cfg.DatabaseURL); dsn != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			pgStore, pgErr := NewPGStore(ctx, dsn, cfg.Settings, cfg.Now)
			cancel()
			if pgErr != nil {
				return nil, fmt.Errorf("init pg17 store: %s", scrubSecrets(pgErr.Error(), dsn, cfg.Token))
			}
			store = pgStore
		} else if cfg.DevEphemeral {
			store = NewMemStore(cfg.Settings, cfg.Now)
		} else {
			return nil, fmt.Errorf("ext-ai-ledger: %w", appstorekit.ErrDatabaseURLRequired)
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
			"cap.ai.ledger/v1",
			"http.assets",
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	p.client.HandleHealth(p.handleHealth).
		HandleTools(LedgerToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-ai-ledger workload & cost ledger ready",
		CheckedAt: p.now().UTC(),
		Details: map[string]string{
			"slug":         p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       AppLedgerSchemaName,
			"storage_mode": p.store.StorageMode(),
		},
	}
}

// LedgerToolSpecs returns the 6 standardized ToolSpecs registered by ext-ai-ledger.
func LedgerToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultLedgerSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolRecordUsage,
			Title:          "记录 AI 用量与花费",
			Description:    "记录一笔 AI 任务消耗与节省人工分钟数；省略显式花费时按内置/自定义模型费率表以纯整数微元自动计价，支持 idempotency_key 幂等防重。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"model"},
				"properties": map[string]any{
					"idempotency_key":  map[string]any{"type": "string", "description": "幂等防重键，重复提交返回已入账记录。"},
					"occurred_at":      map[string]any{"type": "string", "description": "发生时间（RFC3339 或 YYYY-MM-DD，留空默认当前时间）。"},
					"department":       map[string]any{"type": "string", "description": "归属部门。"},
					"employee":         map[string]any{"type": "string", "description": "使用员工姓名或工号。"},
					"project":          map[string]any{"type": "string", "description": "所属项目。"},
					"plugin_slug":      map[string]any{"type": "string", "description": "来源插件标识（如 ext-ceo-cockpit）。"},
					"model":            map[string]any{"type": "string", "description": "模型名称（如 deepseek-chat、gpt-4o、gemini-2.5-pro）。"},
					"task_type":        map[string]any{"type": "string", "description": "任务类型（如 quote_capture、code_review、document_summary）。"},
					"status":           map[string]any{"type": "string", "enum": []string{"completed", "failed"}, "default": "completed"},
					"input_tokens":     map[string]any{"type": "integer", "minimum": 0},
					"output_tokens":    map[string]any{"type": "integer", "minimum": 0},
					"cached_tokens":    map[string]any{"type": "integer", "minimum": 0},
					"cost_micro_units": map[string]any{"type": "integer", "minimum": 0, "description": "显式花费（微元，1,000,000 = 1.00 元）。"},
					"cost_cents":       map[string]any{"type": "integer", "minimum": 0, "description": "显式花费（整数分）。"},
					"cost":             map[string]any{"type": "string", "description": "显式花费十进制字符串（如 \"0.1250\"），内部无损转整数微元。"},
					"currency":         map[string]any{"type": "string"},
					"saved_minutes":    map[string]any{"type": "integer", "minimum": 0, "description": "估算节省人工分钟数。"},
					"note":             map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolSetBudget,
			Title:          "设置月度预算红线",
			Description:    "为全公司、部门、项目或员工设置月度（或每月长期）AI 预算硬上限与黄灯预警线。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"scope_type"},
				"properties": map[string]any{
					"scope_type":     map[string]any{"type": "string", "enum": []string{"global", "department", "project", "employee"}},
					"scope_value":    map[string]any{"type": "string", "description": "global 时自动为 *，其余为部门/项目/员工名称。"},
					"period_month":   map[string]any{"type": "string", "description": "YYYY-MM 或 *（每月长期生效）。"},
					"hard_cap_cents": map[string]any{"type": "integer", "minimum": 1, "description": "月度硬上限（整数分）。"},
					"hard_cap":       map[string]any{"type": "string", "description": "月度硬上限金额字符串（如 \"5000.00\"）。"},
					"warn_bps":       map[string]any{"type": "integer", "minimum": 1, "maximum": 10000, "default": 8000, "description": "软预警水位万分比（默认 8000 = 80%）。"},
					"currency":       map[string]any{"type": "string"},
					"enabled":        map[string]any{"type": "boolean", "default": true},
					"note":           map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolSummary,
			Title:          "查询 AI 花费与 ROI 总览",
			Description:    "按月份汇总 AI 总花费、完成/失败任务数、Token 消耗、折算节省人工价值、净节省、回本倍数与预算水位。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"period_month":      map[string]any{"type": "string", "description": "账期 YYYY-MM，默认当月。"},
					"department":        map[string]any{"type": "string"},
					"project":           map[string]any{"type": "string"},
					"employee":          map[string]any{"type": "string"},
					"hourly_rate_cents": map[string]any{"type": "integer", "minimum": 1},
				},
			},
		},
		{
			Name:           ToolBreakdown,
			Title:          "多维花费与工作量拆解",
			Description:    "按部门、员工、项目、模型、插件或任务类型输出月度 AI 成本分摊、占比、节省工时与回本倍数排行。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"period_month":      map[string]any{"type": "string"},
					"group_by":          map[string]any{"type": "string", "enum": []string{"department", "employee", "project", "model", "plugin", "task_type"}, "default": "department"},
					"department":        map[string]any{"type": "string"},
					"project":           map[string]any{"type": "string"},
					"employee":          map[string]any{"type": "string"},
					"limit":             map[string]any{"type": "integer", "minimum": 1},
					"hourly_rate_cents": map[string]any{"type": "integer", "minimum": 1},
				},
			},
		},
		{
			Name:           ToolCheckAlerts,
			Title:          "预算水位与异常突增巡检",
			Description:    "检查各维度月度预算预警/超限状态及单日花费异常突增，输出结构化告警与熔断限流建议（suggest_throttle）。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"period_month": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolExportStatement,
			Title:          "导出成本分摊对账单",
			Description:    "导出指定月份按部门/项目/员工/模型分摊的 Excel 友好 UTF-8 BOM CSV 对账表与大白话中文 Markdown 高管月报。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"period_month":      map[string]any{"type": "string"},
					"group_by":          map[string]any{"type": "string", "enum": []string{"department", "project", "employee", "model"}, "default": "department"},
					"format":            map[string]any{"type": "string", "enum": []string{"both", "csv", "markdown"}, "default": "both"},
					"hourly_rate_cents": map[string]any{"type": "integer", "minimum": 1},
				},
			},
		},
	}
}

// Run starts the ext/wire v2 sidecar session until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error {
	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close shuts down the wire client and backing storage cleanly.
func (p *Plugin) Close() error {
	var err error
	if p.client != nil {
		err = p.client.Close()
	}
	if p.store != nil {
		p.store.Close()
	}
	return err
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func ledgerAuthErrorResponse(err error) wireclient.HTTPInvokeResult {
	switch {
	case errors.Is(err, appstorekit.ErrUnauthenticated):
		return wireclient.JSONResponse(http.StatusUnauthorized, map[string]string{"error": err.Error()})
	case errors.Is(err, appstorekit.ErrMissingTenantScope):
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()})
	}
}

func ledgerToolAuthError(err error) (*extsdk.ToolResult, error) {
	return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolRecordUsage:
		if err := appstorekit.RequireWriteAccess(inv.Principal); err != nil {
			return ledgerToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return ledgerToolAuthError(err)
		}
		return p.handleRecordUsage(tenantCtx, inv.Arguments)
	case ToolSetBudget:
		if err := appstorekit.RequireAdminAccess(inv.Principal); err != nil {
			return ledgerToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return ledgerToolAuthError(err)
		}
		return p.handleSetBudget(tenantCtx, inv.Arguments)
	case ToolSummary:
		if err := appstorekit.RequireReadAccess(inv.Principal); err != nil {
			return ledgerToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return ledgerToolAuthError(err)
		}
		return p.handleSummary(tenantCtx, inv.Arguments)
	case ToolBreakdown:
		if err := appstorekit.RequireReadAccess(inv.Principal); err != nil {
			return ledgerToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return ledgerToolAuthError(err)
		}
		return p.handleBreakdown(tenantCtx, inv.Arguments)
	case ToolCheckAlerts:
		if err := appstorekit.RequireReadAccess(inv.Principal); err != nil {
			return ledgerToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return ledgerToolAuthError(err)
		}
		return p.handleCheckAlerts(tenantCtx, inv.Arguments)
	case ToolExportStatement:
		if err := appstorekit.RequireReadAccess(inv.Principal); err != nil {
			return ledgerToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return ledgerToolAuthError(err)
		}
		return p.handleExportStatement(tenantCtx, inv.Arguments)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown ai-ledger tool %q", inv.ToolName),
		}
	}
}

func decodeStrictJSON(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	return dec.Decode(dst)
}

func (p *Plugin) handleRecordUsage(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var req RecordUsageRequest
	if err := decodeStrictJSON(rawArgs, &req); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	settings := p.store.Settings(ctx)
	catalog := p.store.PricingCatalog(ctx)
	ev, err := PrepareUsageEvent(req, settings, catalog, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	stored, dedup, err := p.store.RecordUsage(ctx, ev)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}

	// Evaluate live alerts for the affected period to immediately signal throttle risk.
	periodEvents, _ := p.store.ListUsageByPeriod(ctx, stored.PeriodMonth)
	budgets, _ := p.store.ListBudgets(ctx)
	alerts := EvaluateAlerts(stored.PeriodMonth, periodEvents, budgets, settings)

	res := RecordUsageResult{
		Event:           stored,
		Deduplicated:    dedup,
		ActiveAlerts:    alerts.TotalAlerts,
		SuggestThrottle: alerts.SuggestThrottle,
	}
	data, _ := json.Marshal(res)
	msg := fmt.Sprintf("已入账 AI 用量（%s / %s / %s）：花费 %s，节省人工 %d 分钟。",
		stored.Department, stored.Employee, stored.Model, stored.CostDisplay, stored.SavedMinutes)
	if dedup {
		msg = fmt.Sprintf("检测到重复幂等键 %q，已返回原入账记录 %s（花费 %s）。",
			stored.IdempotencyKey, stored.ID, stored.CostDisplay)
	}
	return &extsdk.ToolResult{Content: msg, Data: data}, nil
}

func (p *Plugin) handleSetBudget(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var req SetBudgetRequest
	if err := decodeStrictJSON(rawArgs, &req); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	policy, err := PrepareBudgetPolicy(req, p.store.Settings(ctx), p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	saved, err := p.store.UpsertBudget(ctx, policy)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	data, _ := json.Marshal(saved)
	msg := fmt.Sprintf("已保存预算红线：%s 月度硬上限 %s（预警线 %s）。",
		scopeLabelZH(saved.ScopeType, saved.ScopeValue), saved.HardCapDisplay, saved.WarnPct)
	return &extsdk.ToolResult{Content: msg, Data: data}, nil
}

func (p *Plugin) handleSummary(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var req SummaryRequest
	if err := decodeStrictJSON(rawArgs, &req); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	period, err := ParsePeriodMonth(req.PeriodMonth, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	events, err := p.store.ListUsageByPeriod(ctx, period)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	events = filterEventsForScope(events, req.Department, req.Project, req.Employee)
	budgets, err := p.store.ListBudgets(ctx)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res := BuildSummary(period, events, budgets, p.store.Settings(ctx), req.HourlyRateCents)
	data, _ := json.Marshal(res)
	msg := fmt.Sprintf("%s AI 花费总览：总花费 %s，完成 %d/%d 笔任务，节省人工 %s 小时（折算 %s，回本倍数 %s）。",
		res.PeriodMonth, res.TotalCostDisplay, res.CompletedTasks, res.TotalTasks,
		res.ROI.SavedHoursDisplay, res.ROI.EstimatedLaborSavedDisplay, res.ROI.ROIMultipleDisplay)
	return &extsdk.ToolResult{Content: msg, Data: data}, nil
}

func (p *Plugin) handleBreakdown(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var req BreakdownRequest
	if err := decodeStrictJSON(rawArgs, &req); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	period, err := ParsePeriodMonth(req.PeriodMonth, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	groupBy, err := NormalizeGroupBy(req.GroupBy)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	events, err := p.store.ListUsageByPeriod(ctx, period)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	events = filterEventsForScope(events, req.Department, req.Project, req.Employee)
	budgets, err := p.store.ListBudgets(ctx)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res := BuildBreakdown(period, groupBy, events, budgets, p.store.Settings(ctx), req.HourlyRateCents, req.Limit)
	data, _ := json.Marshal(res)
	msg := fmt.Sprintf("%s 按%s拆解完成：共 %d 项，总花费 %s。", period, groupByLabelZH(groupBy), res.RowCount, res.TotalCostDisplay)
	return &extsdk.ToolResult{Content: msg, Data: data}, nil
}

func (p *Plugin) handleCheckAlerts(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var req CheckAlertsRequest
	if err := decodeStrictJSON(rawArgs, &req); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	period, err := ParsePeriodMonth(req.PeriodMonth, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	events, err := p.store.ListUsageByPeriod(ctx, period)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	budgets, err := p.store.ListBudgets(ctx)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res := EvaluateAlerts(period, events, budgets, p.store.Settings(ctx))
	data, _ := json.Marshal(res)
	msg := fmt.Sprintf("%s 预算与异常巡检：共 %d 条告警（超限 %d / 预警 %d / 突增 %d），限流建议=%v。",
		period, res.TotalAlerts, res.ExceededCount, res.WarningCount, res.SpikeCount, res.SuggestThrottle)
	return &extsdk.ToolResult{Content: msg, Data: data}, nil
}

func (p *Plugin) handleExportStatement(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var req ExportStatementRequest
	if err := decodeStrictJSON(rawArgs, &req); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	period, err := ParsePeriodMonth(req.PeriodMonth, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	events, err := p.store.ListUsageByPeriod(ctx, period)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	budgets, err := p.store.ListBudgets(ctx)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res, err := BuildExportStatement(period, req.GroupBy, req.Format, events, budgets, p.store.Settings(ctx), req.HourlyRateCents)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	data, _ := json.Marshal(res)
	content := res.MarkdownContent
	if content == "" {
		content = fmt.Sprintf("已生成 %s 按%s分摊 CSV 对账单（%s）。", res.PeriodMonth, groupByLabelZH(res.GroupBy), res.CSVFilename)
	}
	return &extsdk.ToolResult{Content: content, Data: data}, nil
}

func filterEventsForScope(events []UsageEvent, dept, proj, emp string) []UsageEvent {
	d := strings.TrimSpace(dept)
	pr := strings.TrimSpace(proj)
	em := strings.TrimSpace(emp)
	if d == "" && pr == "" && em == "" {
		return events
	}
	out := make([]UsageEvent, 0, len(events))
	for _, ev := range events {
		if d != "" && !strings.EqualFold(ev.Department, d) {
			continue
		}
		if pr != "" && !strings.EqualFold(ev.Project, pr) {
			continue
		}
		if em != "" && !strings.EqualFold(ev.Employee, em) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Static embedded Tone UI SPA served at /apps/ext-ai-ledger/*
	if rawPath == "/apps/ext-ai-ledger" || strings.HasPrefix(rawPath, "/apps/ext-ai-ledger/") {
		if method != http.MethodGet && method != http.MethodHead {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		data, ct, ok := ReadEmbeddedWebAsset(rawPath)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		cc := "public, max-age=300"
		if strings.HasPrefix(ct, "text/html") {
			cc = "no-cache"
		}
		if strings.HasPrefix(ct, "text/") || ct == "image/svg+xml" || ct == "application/json" {
			return transparentTextResponse(http.StatusOK, ct, string(data), map[string]string{"Cache-Control": cc}), nil
		}
		return transparentBytesResponse(http.StatusOK, ct, data, map[string]string{"Cache-Control": cc}), nil
	}

	// 2. Normalize REST API path (accept both stripped and full /api/v1/ext/routes/ext-ai-ledger/* paths).
	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-ai-ledger")
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	if cleanPath != "/" {
		cleanPath = strings.TrimSuffix(cleanPath, "/")
	}

	q, _ := url.ParseQuery(req.Query)

	if cleanPath == "/healthz" && method == http.MethodGet {
		evCount, bCount := p.store.Stats()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":      true,
			"state":        "ready",
			"plugin":       p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       AppLedgerSchemaName,
			"storage_mode": p.store.StorageMode(),
			"event_count":  evCount,
			"budget_count": bCount,
			"checked_at":   p.now().UTC(),
		}), nil
	}

	if cleanPath == "/mobile/summary" && method == http.MethodGet {
		return p.handleMobileSummary(ctx, req.Principal, req.Query), nil
	}

	requireReadCtx := func() (context.Context, *wireclient.HTTPInvokeResult) {
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			res := ledgerAuthErrorResponse(err)
			return nil, &res
		}
		tctx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			res := ledgerAuthErrorResponse(err)
			return nil, &res
		}
		return tctx, nil
	}
	requireWriteCtx := func() (context.Context, *wireclient.HTTPInvokeResult) {
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			res := ledgerAuthErrorResponse(err)
			return nil, &res
		}
		tctx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			res := ledgerAuthErrorResponse(err)
			return nil, &res
		}
		return tctx, nil
	}
	requireAdminCtx := func() (context.Context, *wireclient.HTTPInvokeResult) {
		if err := appstorekit.RequireAdminAccess(req.Principal); err != nil {
			res := ledgerAuthErrorResponse(err)
			return nil, &res
		}
		tctx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			res := ledgerAuthErrorResponse(err)
			return nil, &res
		}
		return tctx, nil
	}

	switch {
	case cleanPath == "/settings" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		return wireclient.JSONResponse(http.StatusOK, p.store.Settings(tctx)), nil

	case cleanPath == "/settings" && (method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch):
		tctx, errRes := requireAdminCtx()
		if errRes != nil {
			return *errRes, nil
		}
		var patch SettingsPatch
		if err := decodeStrictJSON(req.Body, &patch); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid settings payload"}), nil
		}
		updated, err := p.store.UpdateSettings(tctx, patch)
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, updated), nil

	case cleanPath == "/pricing" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		rules := SortedPricingRules(p.store.PricingCatalog(tctx))
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count": len(rules),
			"rules": rules,
		}), nil

	case cleanPath == "/pricing" && (method == http.MethodPost || method == http.MethodPut):
		tctx, errRes := requireAdminCtx()
		if errRes != nil {
			return *errRes, nil
		}
		var rule PricingRule
		if err := decodeStrictJSON(req.Body, &rule); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid pricing payload"}), nil
		}
		saved, err := p.store.UpsertPricingRule(tctx, rule)
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, saved), nil

	case cleanPath == "/usage" && method == http.MethodPost:
		tctx, errRes := requireWriteCtx()
		if errRes != nil {
			return *errRes, nil
		}
		return p.httpRunTool(tctx, p.handleRecordUsage, req.Body), nil

	case cleanPath == "/usage" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		limit := parsePositiveInt(q.Get("limit"), 100)
		events, err := p.store.ListUsage(tctx, UsageFilter{
			PeriodMonth: strings.TrimSpace(q.Get("period_month")),
			Department:  strings.TrimSpace(q.Get("department")),
			Employee:    strings.TrimSpace(q.Get("employee")),
			Project:     strings.TrimSpace(q.Get("project")),
			Model:       strings.TrimSpace(q.Get("model")),
			PluginSlug:  strings.TrimSpace(q.Get("plugin_slug")),
			Status:      strings.TrimSpace(q.Get("status")),
			Limit:       limit,
		})
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":  len(events),
			"events": events,
		}), nil

	case cleanPath == "/budgets" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		budgets, err := p.store.ListBudgets(tctx)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":   len(budgets),
			"budgets": budgets,
		}), nil

	case cleanPath == "/budgets" && (method == http.MethodPost || method == http.MethodPut):
		tctx, errRes := requireAdminCtx()
		if errRes != nil {
			return *errRes, nil
		}
		return p.httpRunTool(tctx, p.handleSetBudget, req.Body), nil

	case strings.HasPrefix(cleanPath, "/budgets/") && method == http.MethodDelete:
		tctx, errRes := requireAdminCtx()
		if errRes != nil {
			return *errRes, nil
		}
		rawID := strings.TrimPrefix(cleanPath, "/budgets/")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "budget not found"}), nil
		}
		deleted, err := p.store.DeleteBudget(tctx, id)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}), nil
		}
		if !deleted {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "budget not found"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"deleted": true, "id": id}), nil

	case cleanPath == "/summary" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		raw, _ := json.Marshal(SummaryRequest{
			PeriodMonth: strings.TrimSpace(q.Get("period_month")),
			Department:  strings.TrimSpace(q.Get("department")),
			Project:     strings.TrimSpace(q.Get("project")),
			Employee:    strings.TrimSpace(q.Get("employee")),
		})
		return p.httpRunTool(tctx, p.handleSummary, raw), nil

	case cleanPath == "/summary" && method == http.MethodPost:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		return p.httpRunTool(tctx, p.handleSummary, req.Body), nil

	case cleanPath == "/breakdown" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		raw, _ := json.Marshal(BreakdownRequest{
			PeriodMonth: strings.TrimSpace(q.Get("period_month")),
			GroupBy:     strings.TrimSpace(q.Get("group_by")),
			Department:  strings.TrimSpace(q.Get("department")),
			Project:     strings.TrimSpace(q.Get("project")),
			Employee:    strings.TrimSpace(q.Get("employee")),
			Limit:       parsePositiveInt(q.Get("limit"), 0),
		})
		return p.httpRunTool(tctx, p.handleBreakdown, raw), nil

	case cleanPath == "/breakdown" && method == http.MethodPost:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		return p.httpRunTool(tctx, p.handleBreakdown, req.Body), nil

	case cleanPath == "/alerts" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		raw, _ := json.Marshal(CheckAlertsRequest{
			PeriodMonth: strings.TrimSpace(q.Get("period_month")),
		})
		return p.httpRunTool(tctx, p.handleCheckAlerts, raw), nil

	case cleanPath == "/alerts" && method == http.MethodPost:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		return p.httpRunTool(tctx, p.handleCheckAlerts, req.Body), nil

	case cleanPath == "/export" && (method == http.MethodGet || method == http.MethodPost):
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		var expReq ExportStatementRequest
		if method == http.MethodPost && len(bytes.TrimSpace(req.Body)) > 0 {
			if err := decodeStrictJSON(req.Body, &expReq); err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid export payload"}), nil
			}
		} else {
			expReq = ExportStatementRequest{
				PeriodMonth: strings.TrimSpace(q.Get("period_month")),
				GroupBy:     strings.TrimSpace(q.Get("group_by")),
				Format:      strings.TrimSpace(q.Get("format")),
			}
		}
		if q.Get("download") == "1" {
			period, err := ParsePeriodMonth(expReq.PeriodMonth, p.now)
			if err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
			}
			events, _ := p.store.ListUsageByPeriod(tctx, period)
			budgets, _ := p.store.ListBudgets(tctx)
			expRes, err := BuildExportStatement(period, expReq.GroupBy, expReq.Format, events, budgets, p.store.Settings(tctx), expReq.HourlyRateCents)
			if err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
			}
			if strings.EqualFold(expRes.Format, "markdown") {
				return transparentTextResponse(http.StatusOK, "text/markdown; charset=utf-8", expRes.MarkdownContent, map[string]string{
					"Content-Disposition": fmt.Sprintf("attachment; filename=%q", expRes.MarkdownFilename),
				}), nil
			}
			return transparentTextResponse(http.StatusOK, "text/csv; charset=utf-8", expRes.CSVContent, map[string]string{
				"Content-Disposition": fmt.Sprintf("attachment; filename=%q", expRes.CSVFilename),
			}), nil
		}
		raw, _ := json.Marshal(expReq)
		return p.httpRunTool(tctx, p.handleExportStatement, raw), nil

	case cleanPath == "/demo-seed" && method == http.MethodPost:
		tctx, errRes := requireWriteCtx()
		if errRes != nil {
			return *errRes, nil
		}
		return p.handleDemoSeed(tctx, q.Get("period_month")), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

func (p *Plugin) handleDemoSeed(ctx context.Context, rawPeriod string) wireclient.HTTPInvokeResult {
	period, err := ParsePeriodMonth(rawPeriod, p.now)
	if err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	settings := p.store.Settings(ctx)
	catalog := p.store.PricingCatalog(ctx)

	samples := []RecordUsageRequest{
		{IdempotencyKey: "demo-" + period + "-01", OccurredAt: period + "-03T09:30:00Z", Department: "研发部", Employee: "陈志远", Project: "智能ERP重构", PluginSlug: "ext-pm", Model: "claude-sonnet-4", TaskType: "code_review", Status: "completed", InputTokens: 650000, OutputTokens: 180000, CachedTokens: 240000, SavedMinutes: 240, Note: "核心结算模块重构与代码审查"},
		{IdempotencyKey: "demo-" + period + "-02", OccurredAt: period + "-05T14:15:00Z", Department: "外贸销售部", Employee: "林伟", Project: "欧洲机电大客户", PluginSlug: "ext-ambient-capture", Model: "deepseek-chat", TaskType: "quote_capture", Status: "completed", InputTokens: 420000, OutputTokens: 150000, CachedTokens: 120000, SavedMinutes: 180, Note: "批量询盘邮件识别与中英文报价单生成"},
		{IdempotencyKey: "demo-" + period + "-03", OccurredAt: period + "-08T11:00:00Z", Department: "财务经营部", Employee: "周敏", Project: "月度毛利穿透", PluginSlug: "ext-ceo-cockpit", Model: "qwen-max", TaskType: "data_analysis", Status: "completed", InputTokens: 380000, OutputTokens: 110000, CachedTokens: 90000, SavedMinutes: 210, Note: "全月订单隐性成本穿透与逾期账龄核算"},
		{IdempotencyKey: "demo-" + period + "-04", OccurredAt: period + "-12T16:40:00Z", Department: "外贸销售部", Employee: "苏晴", Project: "北美新渠道拓展", PluginSlug: "ext-external-portal", Model: "gpt-4o", TaskType: "customer_reply", Status: "completed", InputTokens: 540000, OutputTokens: 210000, CachedTokens: 100000, SavedMinutes: 195, Note: "客户对账争议回复与多语种邮件润色"},
		{IdempotencyKey: "demo-" + period + "-05", OccurredAt: period + "-16T10:20:00Z", Department: "研发部", Employee: "王磊", Project: "智能ERP重构", PluginSlug: "direct-chat", Model: "gemini-2.5-pro", TaskType: "architecture", Status: "completed", InputTokens: 920000, OutputTokens: 260000, CachedTokens: 300000, SavedMinutes: 300, Note: "数据库隔离方案与压测脚本编写"},
		{IdempotencyKey: "demo-" + period + "-06", OccurredAt: period + "-19T18:05:00Z", Department: "运营市场部", Employee: "赵雪", Project: "秋季新品出海", PluginSlug: "direct-chat", Model: "gemini-2.5-flash", TaskType: "document_summary", Status: "completed", InputTokens: 800000, OutputTokens: 320000, CachedTokens: 150000, SavedMinutes: 150, Note: "社媒文案批量生成与竞品调研摘要"},
		{IdempotencyKey: "demo-" + period + "-07", OccurredAt: period + "-22T20:10:00Z", Department: "研发部", Employee: "王磊", Project: "自动化回归测试", PluginSlug: "direct-chat", Model: "claude-sonnet-4", TaskType: "batch_script", Status: "failed", InputTokens: 1850000, OutputTokens: 420000, CachedTokens: 0, SavedMinutes: 0, Note: "脚本循环重试导致单日异常突增"},
	}

	inserted := 0
	for _, s := range samples {
		ev, err := PrepareUsageEvent(s, settings, catalog, p.now)
		if err != nil {
			continue
		}
		_, dedup, err := p.store.RecordUsage(ctx, ev)
		if err == nil && !dedup {
			inserted++
		}
	}

	// Seed representative monthly guardrails (global warning + R&D exceeded).
	globalCap := int64(22000) // ¥220.00
	rdCap := int64(10000)     // ¥100.00
	salesCap := int64(8000)   // ¥80.00
	warn80 := int64(8000)
	for _, bReq := range []SetBudgetRequest{
		{ScopeType: "global", PeriodMonth: period, HardCapCents: &globalCap, WarnBps: &warn80, Note: "全公司月度 AI 总预算"},
		{ScopeType: "department", ScopeValue: "研发部", PeriodMonth: period, HardCapCents: &rdCap, WarnBps: &warn80, Note: "研发部模型调用硬红线"},
		{ScopeType: "department", ScopeValue: "外贸销售部", PeriodMonth: period, HardCapCents: &salesCap, WarnBps: &warn80, Note: "外贸销售部报价与客服额度"},
	} {
		if pol, err := PrepareBudgetPolicy(bReq, settings, p.now); err == nil {
			_, _ = p.store.UpsertBudget(ctx, pol)
		}
	}

	return wireclient.JSONResponse(http.StatusOK, map[string]any{
		"period_month": period,
		"inserted":     inserted,
		"total_sample": len(samples),
	})
}

func (p *Plugin) httpRunTool(ctx context.Context, fn func(context.Context, json.RawMessage) (*extsdk.ToolResult, error), body json.RawMessage) wireclient.HTTPInvokeResult {
	res, rpcErr := fn(ctx, body)
	if rpcErr != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": rpcErr.Error()})
	}
	if res.IsError {
		return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": res.Content})
	}
	return wireclient.HTTPInvokeResult{
		StatusCode: http.StatusOK,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       res.Data,
	}
}

func parsePositiveInt(raw string, fallback int) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return fallback
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
