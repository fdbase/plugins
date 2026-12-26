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
	defaultSandboxSlug    = "ext-scenario-sandbox"
	defaultSandboxVersion = "1.0.0"

	ToolCreateBaseline   = "sandbox.create_baseline"
	ToolSimulate         = "sandbox.simulate"
	ToolCompareScenarios = "sandbox.compare_scenarios"
	ToolCashflowStress   = "sandbox.cashflow_stress"
	ToolSensitivityGrid  = "sandbox.sensitivity_grid"
	ToolExportBrief      = "sandbox.export_brief"
)

// Config configures the ext-scenario-sandbox L2 App Plugin.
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
	Thresholds        SandboxThresholds
	Store             SandboxStorage
	Now               func() time.Time
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the 6 Business Scenario Sandbox tools, REST API, and embedded Tone UI SPA over FDBase ext/wire v2.
type Plugin struct {
	cfg      Config
	manifest *extsdk.ManifestV2
	client   *wireclient.Client
	store    SandboxStorage
	now      func() time.Time
}

// NewPlugin validates the embedded ManifestV2 and initializes the ext-scenario-sandbox L2 plugin.
// When Store is nil and DatabaseURL is empty, it falls back automatically to an in-memory store.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded scenario-sandbox manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-scenario-sandbox must declare empty egressDomains (offline plugin)")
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
			pgStore, pgErr := NewPGStore(ctx, dsn, cfg.Thresholds, cfg.Now)
			cancel()
			if pgErr != nil {
				return nil, fmt.Errorf("init pg17 store: %s", scrubSecrets(pgErr.Error(), dsn, cfg.Token))
			}
			store = pgStore
		} else if cfg.DevEphemeral {
			store = NewMemStore(cfg.Thresholds, cfg.Now)
		} else {
			return nil, appstorekit.ErrDatabaseURLRequired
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
			"cap.scenario.sandbox/v1",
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
		HandleTools(SandboxToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-scenario-sandbox what-if engine ready",
		CheckedAt: p.now().UTC(),
		Details: map[string]string{
			"slug":         p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       AppSandboxSchemaName,
			"storage_mode": p.store.StorageMode(),
		},
	}
}

// SandboxToolSpecs returns the 6 standardized ToolSpecs registered by ext-scenario-sandbox.
func SandboxToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultSandboxSlug
	}
	baselineProps := map[string]any{
		"id":                    map[string]any{"type": "string", "description": "基线编号（留空自动生成，传已有编号可更新）。"},
		"name":                  map[string]any{"type": "string", "description": "基线名称，如「2026Q2 主力产线月度基线」。"},
		"company_name":          map[string]any{"type": "string", "description": "公司或业务线名称。"},
		"currency":              map[string]any{"type": "string", "description": "币种代码（默认 CNY）。"},
		"period_type":           map[string]any{"type": "string", "enum": []string{"monthly", "quarterly"}, "default": "monthly"},
		"volume_units":          map[string]any{"type": "integer", "description": "周期基线销量件数。"},
		"revenue_cents":         map[string]any{"type": "integer", "description": "周期基线营收（整数分）。"},
		"revenue":               map[string]any{"type": "string", "description": "周期基线营收（元，如 800000.00）。"},
		"unit_cost_cents":       map[string]any{"type": "integer", "description": "周期采购与制造成本（整数分）。"},
		"unit_cost":             map[string]any{"type": "string", "description": "周期采购与制造成本（元）。"},
		"freight_cost_cents":    map[string]any{"type": "integer", "description": "海运物流费用（整数分）。"},
		"freight_cost":          map[string]any{"type": "string", "description": "海运物流费用（元）。"},
		"returns_rebates_cents": map[string]any{"type": "integer", "description": "退货与返点（整数分）。"},
		"returns_rebates":       map[string]any{"type": "string", "description": "退货与返点（元）。"},
		"fixed_overhead_cents":  map[string]any{"type": "integer", "description": "固定开销含房租工资（整数分）。"},
		"fixed_overhead":        map[string]any{"type": "string", "description": "固定开销含房租工资（元）。"},
		"fx_exposure_cents":     map[string]any{"type": "integer", "description": "外币结算净敞口（整数分）。"},
		"fx_exposure":           map[string]any{"type": "string", "description": "外币结算净敞口（元）。"},
		"ar_days":               map[string]any{"type": "integer", "description": "应收账期天数（0-365，默认 30）。"},
		"ap_days":               map[string]any{"type": "integer", "description": "应付账期天数（0-365，默认 30）。"},
		"starting_cash_cents":   map[string]any{"type": "integer", "description": "当前账面可用现金（整数分）。"},
		"starting_cash":         map[string]any{"type": "string", "description": "当前账面可用现金（元）。"},
		"credit_limit_cents":    map[string]any{"type": "integer", "description": "银行授信可用额度（整数分）。"},
		"credit_limit":          map[string]any{"type": "string", "description": "银行授信可用额度（元）。"},
		"notes":                 map[string]any{"type": "string"},
	}
	shockProps := map[string]any{
		"price_change_bps":         map[string]any{"type": "integer", "description": "调价幅度万分比（如 -500 表示降价 5%，+800 表示提价 8%）。"},
		"volume_change_bps":        map[string]any{"type": "integer", "description": "销量变化万分比（如 +1500 表示销量涨 15%）。"},
		"material_cost_shock_bps":  map[string]any{"type": "integer", "description": "原材料与采购成本涨跌万分比。"},
		"freight_surge_bps":        map[string]any{"type": "integer", "description": "海运物流涨跌万分比。"},
		"fx_swing_bps":             map[string]any{"type": "integer", "description": "汇率不利波动万分比（正数代表汇损，负数代表汇盈）。"},
		"fixed_cost_delta_cents":   map[string]any{"type": "integer", "description": "固定开销增减额（整数分，如扩招加薪）。"},
		"fixed_cost_delta":         map[string]any{"type": "string", "description": "固定开销增减额（元）。"},
		"payment_terms_shift_days": map[string]any{"type": "integer", "description": "客户回款账期变化天数（正数代表拉长）。"},
		"ap_terms_shift_days":      map[string]any{"type": "integer", "description": "供应商应付账期变化天数。"},
		"inventory_burst_cents":    map[string]any{"type": "integer", "description": "一次性备货支出（整数分）。"},
		"inventory_burst":          map[string]any{"type": "string", "description": "一次性备货支出（元）。"},
		"inventory_burst_week":     map[string]any{"type": "integer", "description": "备货支出发生周次（1-12，默认第 1 周）。"},
	}

	return []extsdk.ToolSpec{
		{
			Name:           ToolCreateBaseline,
			Title:          "创建或保存经营基线",
			Description:    "录入并保存月度或季度经营盘面（营收、单位成本、运费、退货返点、固定开销、外币敞口、应收应付账期、账面现金与授信），供后续多情景沙盘推演复用。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": baselineProps,
			},
		},
		{
			Name:           ToolSimulate,
			Title:          "经营方案沙盘推演",
			Description:    "在基线上叠加调价、销量、原材料、运费、汇率、人力固定开销、账期与备货冲击，按纯整数分精确输出预计净利、盈亏平衡线、12 周现金流、敏感因子与风险结论，可选保存不可变快照。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"baseline_id":   map[string]any{"type": "string", "description": "已保存基线 ID（与 inline baseline 二选一）。"},
					"baseline":      map[string]any{"type": "object", "properties": baselineProps},
					"scenario_name": map[string]any{"type": "string", "description": "方案名称，如「大促让利 8% 冲量」。"},
					"shock":         map[string]any{"type": "object", "properties": shockProps},
					"save_snapshot": map[string]any{"type": "boolean", "description": "是否将该方案保存为不可变命名快照。"},
				},
			},
		},
		{
			Name:           ToolCompareScenarios,
			Title:          "多方案横向对比与优选",
			Description:    "横向对比 2 至 5 个经营方案的净利差额、净利率、最低现金槽位与盈亏平衡线变化，自动按风险调整得分排序并给出推荐方案。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"scenarios"},
				"properties": map[string]any{
					"baseline_id":     map[string]any{"type": "string"},
					"baseline":        map[string]any{"type": "object", "properties": baselineProps},
					"title":           map[string]any{"type": "string"},
					"save_comparison": map[string]any{"type": "boolean"},
					"scenarios": map[string]any{
						"type":     "array",
						"minItems": 2,
						"maxItems": 5,
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name":  map[string]any{"type": "string"},
								"shock": map[string]any{"type": "object", "properties": shockProps},
							},
						},
					},
				},
			},
		},
		{
			Name:           ToolCashflowStress,
			Title:          "12 周现金流抗压测试",
			Description:    "针对指定方案输出未来 12 周逐周资金流入、流出、期末现金、最低现金槽位与断流预警周，并自动叠加账期拖延、销量骤降与集中备货三项抗压测试。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"baseline_id":   map[string]any{"type": "string"},
					"baseline":      map[string]any{"type": "object", "properties": baselineProps},
					"scenario_name": map[string]any{"type": "string"},
					"shock":         map[string]any{"type": "object", "properties": shockProps},
				},
			},
		},
		{
			Name:           ToolSensitivityGrid,
			Title:          "核心经营杠杆敏感度分析",
			Description:    "测算售价、销量、原材料、运费、汇率、固定费用与回款账期单因子对净利和现金的影响排序，并输出价量二维盈亏矩阵。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"baseline_id":      map[string]any{"type": "string"},
					"baseline":         map[string]any{"type": "object", "properties": baselineProps},
					"shock":            map[string]any{"type": "object", "properties": shockProps},
					"price_steps_bps":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
					"volume_steps_bps": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
				},
			},
		},
		{
			Name:           ToolExportBrief,
			Title:          "导出经营沙盘决策简报",
			Description:    "生成可直接发给老板、合伙人与财务团队的大白话 Markdown 决策简报与精确小数 CSV 表格。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"baseline_id":   map[string]any{"type": "string"},
					"baseline":      map[string]any{"type": "object", "properties": baselineProps},
					"comparison_id": map[string]any{"type": "string"},
					"snapshot_id":   map[string]any{"type": "string"},
					"title":         map[string]any{"type": "string"},
					"scenario_name": map[string]any{"type": "string"},
					"shock":         map[string]any{"type": "object", "properties": shockProps},
					"scenarios": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name":  map[string]any{"type": "string"},
								"shock": map[string]any{"type": "object", "properties": shockProps},
							},
						},
					},
					"format": map[string]any{"type": "string", "enum": []string{"markdown", "csv", "both"}, "default": "both"},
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

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	principal := inv.Principal
	if extsdk.IsPublicChannelVisibility(inv.ConversationVisibility) && !principal.IsPublicChannelPrincipal() {
		principal = extsdk.DerivePublicChannelPrincipal(principal, inv.SpaceSlug, nil)
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	switch inv.ToolName {
	case ToolCreateBaseline:
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		return p.handleCreateBaseline(tenantCtx, inv.Arguments)
	case ToolSimulate:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		return p.handleSimulate(tenantCtx, principal, inv.Arguments)
	case ToolCompareScenarios:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		return p.handleCompareScenarios(tenantCtx, principal, inv.Arguments)
	case ToolCashflowStress:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		return p.handleCashflowStress(tenantCtx, inv.Arguments)
	case ToolSensitivityGrid:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		return p.handleSensitivityGrid(tenantCtx, inv.Arguments)
	case ToolExportBrief:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		return p.handleExportBrief(tenantCtx, inv.Arguments)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown sandbox tool %q", inv.ToolName),
		}
	}
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

func (p *Plugin) resolveBaseline(ctx context.Context, baselineID string, inline *BaselineInput) (BaselineModel, error) {
	if id := strings.TrimSpace(baselineID); id != "" {
		b, ok := p.store.GetBaseline(ctx, id)
		if !ok {
			return BaselineModel{}, fmt.Errorf("未找到编号为 %q 的经营基线", id)
		}
		return b, nil
	}
	if inline != nil {
		return ParseBaseline(*inline, p.store.Thresholds(ctx).DefaultCurrency, p.now())
	}
	// If neither provided, fall back to the most recent saved baseline if one exists.
	existing := p.store.ListBaselines(ctx, 1)
	if len(existing) > 0 {
		return existing[0], nil
	}
	return BaselineModel{}, errors.New("请先提供 baseline_id 或传入 baseline 基线参数")
}

// SimulateRequest is the request envelope for tool.sandbox.simulate and POST /simulate.
type SimulateRequest struct {
	BaselineID   string           `json:"baseline_id,omitempty"`
	Baseline     *BaselineInput   `json:"baseline,omitempty"`
	ScenarioName string           `json:"scenario_name,omitempty"`
	Shock        ShockParamsInput `json:"shock"`
	SaveSnapshot bool             `json:"save_snapshot,omitempty"`
}

// SimulateResponse wraps SimulationResult and optional saved snapshot ID.
type SimulateResponse struct {
	SnapshotID string           `json:"snapshot_id,omitempty"`
	Result     SimulationResult `json:"result"`
}

// CompareRequest is the request envelope for tool.sandbox.compare_scenarios and POST /compare.
type CompareRequest struct {
	BaselineID     string              `json:"baseline_id,omitempty"`
	Baseline       *BaselineInput      `json:"baseline,omitempty"`
	Title          string              `json:"title,omitempty"`
	Scenarios      []ScenarioCandidate `json:"scenarios"`
	SaveComparison bool                `json:"save_comparison,omitempty"`
}

// CashflowStressRequest is the request envelope for tool.sandbox.cashflow_stress and POST /cashflow-stress.
type CashflowStressRequest struct {
	BaselineID   string           `json:"baseline_id,omitempty"`
	Baseline     *BaselineInput   `json:"baseline,omitempty"`
	ScenarioName string           `json:"scenario_name,omitempty"`
	Shock        ShockParamsInput `json:"shock"`
}

// ExportBriefRequest is the request envelope for tool.sandbox.export_brief and POST /export.
type ExportBriefRequest struct {
	BaselineID   string              `json:"baseline_id,omitempty"`
	Baseline     *BaselineInput      `json:"baseline,omitempty"`
	ComparisonID string              `json:"comparison_id,omitempty"`
	SnapshotID   string              `json:"snapshot_id,omitempty"`
	Title        string              `json:"title,omitempty"`
	ScenarioName string              `json:"scenario_name,omitempty"`
	Shock        *ShockParamsInput   `json:"shock,omitempty"`
	Scenarios    []ScenarioCandidate `json:"scenarios,omitempty"`
	Format       string              `json:"format,omitempty"`
}

func (p *Plugin) handleCreateBaseline(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in BaselineInput
	if err := decodeStrictJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	th := p.store.Thresholds(ctx)
	model, err := ParseBaseline(in, th.DefaultCurrency, p.now())
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	saved, err := p.store.SaveBaseline(ctx, model)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	baseSim := SimulateScenario(saved, "基线现状", ShockParams{}, th)
	payload := map[string]any{
		"baseline": saved,
		"preview":  baseSim,
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("经营基线「%s」已保存（编号 %s）：%s净营收 %s，基线净利 %s（%s），12 周最低现金 %s。",
		saved.Name, saved.ID, baseSim.PeriodLabel, baseSim.ProjectedRevenueDisplay,
		baseSim.ProjectedNetProfitDisplay, baseSim.ProjectedNetMarginPct, baseSim.Cashflow12W.MinCashDisplay)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleSimulate(ctx context.Context, principal extsdk.Principal, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in SimulateRequest
	if err := decodeStrictJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	if in.SaveSnapshot {
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return nil, err
		}
	}
	base, err := p.resolveBaseline(ctx, in.BaselineID, in.Baseline)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	shock, err := in.Shock.Normalize()
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	res := SimulateScenario(base, in.ScenarioName, shock, p.store.Thresholds(ctx))

	resp := SimulateResponse{Result: res}
	if in.SaveSnapshot {
		savedSnap, snapErr := p.store.SaveSnapshot(ctx, ScenarioSnapshot{
			BaselineID:            base.ID,
			ScenarioName:          res.ScenarioName,
			Currency:              res.Currency,
			ProjectedRevenueCents: res.ProjectedRevenueCents,
			ProjectedProfitCents:  res.ProjectedNetProfitCents,
			ProjectedMarginBps:    res.ProjectedNetMarginBps,
			BreakEvenRevenueCents: res.BreakEven.RevenueCents,
			MinCashCents:          res.Cashflow12W.MinCashCents,
			CashOutWeek:           res.Cashflow12W.CashOutWeek,
			VerdictColor:          res.Verdict.Color,
			VerdictLabel:          res.Verdict.Label,
			Shock:                 shock,
			Result:                res,
			CreatedAt:             p.now().UTC(),
		})
		if snapErr != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(snapErr.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		}
		resp.SnapshotID = savedSnap.ID
	}

	data, _ := json.Marshal(resp)
	summary := fmt.Sprintf("方案「%s」推演完成：%s净利 %s（净利率 %s，较基线 %s），盈亏平衡线 %s，12 周最低现金 %s，结论：%s。",
		res.ScenarioName, res.PeriodLabel, res.ProjectedNetProfitDisplay, res.ProjectedNetMarginPct,
		res.DeltaProfitDisplay, res.BreakEven.RevenueDisplay, res.Cashflow12W.MinCashDisplay, res.Verdict.Label)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleCompareScenarios(ctx context.Context, principal extsdk.Principal, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in CompareRequest
	if err := decodeStrictJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	if in.SaveComparison {
		if err := appstorekit.RequireWriteAccess(principal); err != nil {
			return nil, err
		}
	}
	base, err := p.resolveBaseline(ctx, in.BaselineID, in.Baseline)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	comp, err := CompareScenarios(base, in.Title, in.Scenarios, p.store.Thresholds(ctx), p.now())
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	if in.SaveComparison {
		if saved, saveErr := p.store.SaveComparison(ctx, comp); saveErr == nil {
			comp = saved
		}
	}
	data, _ := json.Marshal(comp)
	return &extsdk.ToolResult{Content: comp.RecommendationNote, Data: data}, nil
}

func (p *Plugin) handleCashflowStress(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in CashflowStressRequest
	if err := decodeStrictJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	base, err := p.resolveBaseline(ctx, in.BaselineID, in.Baseline)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	shock, err := in.Shock.Normalize()
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	res := AnalyzeCashflowStress(base, in.ScenarioName, shock, p.store.Thresholds(ctx))
	data, _ := json.Marshal(res)
	summary := fmt.Sprintf("12 周现金流压测完成：最低现金槽位 %s（第 %d 周），第 12 周期末现金 %s，结论：%s。",
		res.Cashflow12W.MinCashDisplay, res.Cashflow12W.MinCashWeek, res.Cashflow12W.EndingCashDisplay, res.Verdict.Label)
	if res.Cashflow12W.CashOutWeek > 0 {
		summary = fmt.Sprintf("现金断流预警：第 %d 周账面现金跌破零（最低 %s），结论：%s。",
			res.Cashflow12W.CashOutWeek, res.Cashflow12W.MinCashDisplay, res.Verdict.Label)
	}
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleSensitivityGrid(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in SensitivityGridRequest
	if err := decodeStrictJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	base, err := p.resolveBaseline(ctx, in.BaselineID, in.Baseline)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	shock, err := in.Shock.Normalize()
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	res := AnalyzeSensitivityGrid(base, shock, in.PriceStepsBps, in.VolumeStepsBps, p.store.Thresholds(ctx))
	data, _ := json.Marshal(res)
	summary := fmt.Sprintf("敏感度分析完成：最影响净利的核心杠杆是「%s」，已生成 %d×%d 价量二维盈亏矩阵。",
		res.MostSensitiveLabel, len(res.PriceStepsBps), len(res.VolumeStepsBps))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleExportBrief(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in ExportBriefRequest
	if err := decodeStrictJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}

	// Case 1: export an existing saved comparison by ID.
	if cid := strings.TrimSpace(in.ComparisonID); cid != "" {
		comp, ok := p.store.GetComparison(ctx, cid)
		if !ok {
			return &extsdk.ToolResult{Content: fmt.Sprintf("未找到编号为 %q 的方案对比记录", cid), IsError: true}, nil
		}
		base, ok := p.store.GetBaseline(ctx, comp.BaselineID)
		if !ok {
			base = BaselineModel{ID: comp.BaselineID, Name: comp.BaselineName, CompanyName: comp.CompanyName, Currency: comp.Currency}
		}
		brief := BuildExecutiveBrief(base, &comp, nil, in.Format)
		data, _ := json.Marshal(brief)
		content := brief.Markdown
		if content == "" {
			content = brief.CSV
		}
		return &extsdk.ToolResult{Content: content, Data: data}, nil
	}

	// Case 2: export an existing saved snapshot by ID.
	if sid := strings.TrimSpace(in.SnapshotID); sid != "" {
		sn, ok := p.store.GetSnapshot(ctx, sid)
		if !ok {
			return &extsdk.ToolResult{Content: fmt.Sprintf("未找到编号为 %q 的方案快照", sid), IsError: true}, nil
		}
		base, ok := p.store.GetBaseline(ctx, sn.BaselineID)
		if !ok {
			base = BaselineModel{ID: sn.BaselineID, Name: sn.Result.BaselineName, CompanyName: sn.Result.CompanyName, Currency: sn.Currency}
		}
		brief := BuildExecutiveBrief(base, nil, &sn.Result, in.Format)
		data, _ := json.Marshal(brief)
		content := brief.Markdown
		if content == "" {
			content = brief.CSV
		}
		return &extsdk.ToolResult{Content: content, Data: data}, nil
	}

	base, err := p.resolveBaseline(ctx, in.BaselineID, in.Baseline)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}

	// Case 3: multi-scenario comparison export.
	if len(in.Scenarios) >= 2 {
		comp, err := CompareScenarios(base, in.Title, in.Scenarios, p.store.Thresholds(ctx), p.now())
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		brief := BuildExecutiveBrief(base, &comp, nil, in.Format)
		data, _ := json.Marshal(brief)
		content := brief.Markdown
		if content == "" {
			content = brief.CSV
		}
		return &extsdk.ToolResult{Content: content, Data: data}, nil
	}

	// Case 4: single scenario export.
	var shock ShockParams
	if in.Shock != nil {
		shock, err = in.Shock.Normalize()
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
	}
	sim := SimulateScenario(base, in.ScenarioName, shock, p.store.Thresholds(ctx))
	brief := BuildExecutiveBrief(base, nil, &sim, in.Format)
	data, _ := json.Marshal(brief)
	content := brief.Markdown
	if content == "" {
		content = brief.CSV
	}
	return &extsdk.ToolResult{Content: content, Data: data}, nil
}

func (p *Plugin) seedDemoWorkspace(ctx context.Context) (map[string]any, error) {
	vol := int64(2400)
	ar := 45
	ap := 30
	rev := int64(120000000)   // ¥1,200,000.00 / 月
	uc := int64(72000000)     // ¥720,000.00
	fr := int64(7800000)      // ¥78,000.00
	ret := int64(3600000)     // ¥36,000.00
	fix := int64(18000000)    // ¥180,000.00
	fx := int64(48000000)     // ¥480,000.00 外币结算敞口
	cash := int64(35000000)   // ¥350,000.00 账面现金
	credit := int64(20000000) // ¥200,000.00 银行授信

	th := p.store.Thresholds(ctx)
	base, err := ParseBaseline(BaselineInput{
		Name:                "华东精工 · 2026Q2 主力产线月度基线",
		CompanyName:         "华东精工制造有限公司",
		Currency:            "CNY",
		PeriodType:          PeriodMonthly,
		VolumeUnits:         &vol,
		RevenueCents:        &rev,
		UnitCostCents:       &uc,
		FreightCostCents:    &fr,
		ReturnsRebatesCents: &ret,
		FixedOverheadCents:  &fix,
		FXExposureCents:     &fx,
		ARDays:              &ar,
		APDays:              &ap,
		StartingCashCents:   &cash,
		CreditLimitCents:    &credit,
		Notes:               "示例企业基线：外贸+内销混合制造型企业，用于体验调价、海运涨价、账期拉长与集中备货推演。",
	}, th.DefaultCurrency, p.now())
	if err != nil {
		return nil, err
	}
	savedBase, err := p.store.SaveBaseline(ctx, base)
	if err != nil {
		return nil, err
	}

	invBurst := int64(22000000)
	hireDelta := int64(4500000)
	candidates := []ScenarioCandidate{
		{
			Name: "稳健提价 4% + 提效降本",
			Shock: ShockParamsInput{
				PriceChangeBps:        400,
				VolumeChangeBps:       -300,
				MaterialCostShockBps:  -200,
				PaymentTermsShiftDays: -5,
			},
		},
		{
			Name: "大促降价 8% 冲量 + 扩招",
			Shock: ShockParamsInput{
				PriceChangeBps:        -800,
				VolumeChangeBps:       1800,
				FreightSurgeBps:       1500,
				FixedCostDeltaCents:   &hireDelta,
				PaymentTermsShiftDays: 10,
			},
		},
		{
			Name: "旺季垫资备货 + 账期拉长 30 天",
			Shock: ShockParamsInput{
				VolumeChangeBps:       2000,
				MaterialCostShockBps:  500,
				FreightSurgeBps:       2500,
				FXSwingBps:            300,
				PaymentTermsShiftDays: 30,
				InventoryBurstCents:   &invBurst,
				InventoryBurstWeek:    1,
			},
		},
	}

	comp, err := CompareScenarios(savedBase, "华东精工 Q2 经营策略沙盘对比", candidates, th, p.now())
	if err != nil {
		return nil, err
	}
	savedComp, err := p.store.SaveComparison(ctx, comp)
	if err != nil {
		return nil, err
	}

	// Save each candidate as an immutable snapshot too.
	for _, it := range savedComp.Items {
		_, _ = p.store.SaveSnapshot(ctx, ScenarioSnapshot{
			BaselineID:            savedBase.ID,
			ScenarioName:          it.ScenarioName,
			Currency:              savedBase.Currency,
			ProjectedRevenueCents: it.ProjectedRevenueCents,
			ProjectedProfitCents:  it.ProjectedProfitCents,
			ProjectedMarginBps:    it.ProjectedMarginBps,
			BreakEvenRevenueCents: it.BreakEvenRevenueCents,
			MinCashCents:          it.MinCashCents,
			CashOutWeek:           it.CashOutWeek,
			VerdictColor:          it.VerdictColor,
			VerdictLabel:          it.VerdictLabel,
			Shock:                 it.Detail.Shock,
			Result:                it.Detail,
			CreatedAt:             p.now().UTC(),
		})
	}

	return map[string]any{
		"baseline":   savedBase,
		"comparison": savedComp,
		"simulation": savedComp.Items[0].Detail,
	}, nil
}

func sandboxAuthErrorResponse(err error) wireclient.HTTPInvokeResult {
	switch {
	case errors.Is(err, appstorekit.ErrUnauthenticated):
		return wireclient.JSONResponse(http.StatusUnauthorized, map[string]string{"error": err.Error()})
	case errors.Is(err, appstorekit.ErrForbidden), errors.Is(err, appstorekit.ErrPublicChannelWriteDenied):
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()})
	case errors.Is(err, appstorekit.ErrMissingTenantScope):
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Static embedded Tone UI SPA served at /apps/ext-scenario-sandbox/*
	if rawPath == "/apps/ext-scenario-sandbox" || strings.HasPrefix(rawPath, "/apps/ext-scenario-sandbox/") {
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

	// 2. Normalize REST API path (accept both host-stripped and full /api/v1/ext/routes/ext-scenario-sandbox/* paths).
	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-scenario-sandbox")
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	if cleanPath != "/" {
		cleanPath = strings.TrimSuffix(cleanPath, "/")
	}

	if cleanPath == "/healthz" && method == http.MethodGet {
		stats := p.store.Stats()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":          true,
			"state":            "ready",
			"plugin":           p.cfg.Slug,
			"version":          p.cfg.Version,
			"schema":           AppSandboxSchemaName,
			"storage_mode":     p.store.StorageMode(),
			"baseline_count":   stats.BaselineCount,
			"snapshot_count":   stats.SnapshotCount,
			"comparison_count": stats.ComparisonCount,
			"checked_at":       p.now().UTC(),
		}), nil
	}

	if cleanPath == "/mobile/summary" {
		if method != http.MethodGet {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		return p.handleMobileSummary(ctx, req.Principal, req.Query), nil
	}

	// All business routes enforce RBAC and tenant scoping.
	if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
		return sandboxAuthErrorResponse(err), nil
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
	if err != nil {
		return sandboxAuthErrorResponse(err), nil
	}

	switch {
	case cleanPath == "/config" && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, p.store.Thresholds(tenantCtx)), nil

	case cleanPath == "/config" && (method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch):
		if err := appstorekit.RequireAdminAccess(req.Principal); err != nil {
			return sandboxAuthErrorResponse(err), nil
		}
		var patch ThresholdPatch
		if err := decodeStrictJSON(req.Body, &patch); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "配置参数格式有误"}), nil
		}
		updated, err := p.store.UpdateThresholds(tenantCtx, patch)
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, updated), nil

	case cleanPath == "/baselines" && method == http.MethodGet:
		limit := parseLimitQuery(req.Query, 50)
		items := p.store.ListBaselines(tenantCtx, limit)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":     len(items),
			"baselines": items,
		}), nil

	case cleanPath == "/baselines" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return sandboxAuthErrorResponse(err), nil
		}
		return p.httpRunTool(func(b json.RawMessage) (*extsdk.ToolResult, error) {
			return p.handleCreateBaseline(tenantCtx, b)
		}, req.Body), nil

	case strings.HasPrefix(cleanPath, "/baselines/") && method == http.MethodGet:
		id := strings.TrimPrefix(cleanPath, "/baselines/")
		if strings.Contains(id, "/") || strings.TrimSpace(id) == "" {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "未找到对应经营基线"}), nil
		}
		b, ok := p.store.GetBaseline(tenantCtx, id)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "未找到对应经营基线"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, b), nil

	case strings.HasPrefix(cleanPath, "/baselines/") && method == http.MethodDelete:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return sandboxAuthErrorResponse(err), nil
		}
		id := strings.TrimPrefix(cleanPath, "/baselines/")
		if strings.Contains(id, "/") || strings.TrimSpace(id) == "" || !p.store.DeleteBaseline(tenantCtx, id) {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "未找到对应经营基线"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"deleted": true, "id": id}), nil

	case cleanPath == "/snapshots" && method == http.MethodGet:
		limit := parseLimitQuery(req.Query, 50)
		baseID := parseQueryParam(req.Query, "baseline_id")
		items := p.store.ListSnapshots(tenantCtx, baseID, limit)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":     len(items),
			"snapshots": items,
		}), nil

	case strings.HasPrefix(cleanPath, "/snapshots/") && method == http.MethodGet:
		id := strings.TrimPrefix(cleanPath, "/snapshots/")
		if strings.Contains(id, "/") || strings.TrimSpace(id) == "" {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "未找到对应方案快照"}), nil
		}
		sn, ok := p.store.GetSnapshot(tenantCtx, id)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "未找到对应方案快照"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, sn), nil

	case cleanPath == "/comparisons" && method == http.MethodGet:
		limit := parseLimitQuery(req.Query, 20)
		items := p.store.ListComparisons(tenantCtx, limit)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":       len(items),
			"comparisons": items,
		}), nil

	case strings.HasPrefix(cleanPath, "/comparisons/") && method == http.MethodGet:
		id := strings.TrimPrefix(cleanPath, "/comparisons/")
		if strings.Contains(id, "/") || strings.TrimSpace(id) == "" {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "未找到对应方案对比记录"}), nil
		}
		comp, ok := p.store.GetComparison(tenantCtx, id)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "未找到对应方案对比记录"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, comp), nil

	case cleanPath == "/simulate" && method == http.MethodPost:
		return p.httpRunTool(func(b json.RawMessage) (*extsdk.ToolResult, error) {
			return p.handleSimulate(tenantCtx, req.Principal, b)
		}, req.Body), nil

	case cleanPath == "/compare" && method == http.MethodPost:
		return p.httpRunTool(func(b json.RawMessage) (*extsdk.ToolResult, error) {
			return p.handleCompareScenarios(tenantCtx, req.Principal, b)
		}, req.Body), nil

	case cleanPath == "/cashflow-stress" && method == http.MethodPost:
		return p.httpRunTool(func(b json.RawMessage) (*extsdk.ToolResult, error) {
			return p.handleCashflowStress(tenantCtx, b)
		}, req.Body), nil

	case cleanPath == "/sensitivity" && method == http.MethodPost:
		return p.httpRunTool(func(b json.RawMessage) (*extsdk.ToolResult, error) {
			return p.handleSensitivityGrid(tenantCtx, b)
		}, req.Body), nil

	case cleanPath == "/export" && method == http.MethodPost:
		return p.httpRunTool(func(b json.RawMessage) (*extsdk.ToolResult, error) {
			return p.handleExportBrief(tenantCtx, b)
		}, req.Body), nil

	case cleanPath == "/demo" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return sandboxAuthErrorResponse(err), nil
		}
		payload, err := p.seedDemoWorkspace(tenantCtx)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, payload), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

func (p *Plugin) httpRunTool(fn func(json.RawMessage) (*extsdk.ToolResult, error), body json.RawMessage) wireclient.HTTPInvokeResult {
	res, rpcErr := fn(body)
	if rpcErr != nil {
		if errors.Is(rpcErr, appstorekit.ErrForbidden) || errors.Is(rpcErr, appstorekit.ErrPublicChannelWriteDenied) || errors.Is(rpcErr, appstorekit.ErrUnauthenticated) {
			return sandboxAuthErrorResponse(rpcErr)
		}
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

func parseLimitQuery(rawQuery string, fallback int) int {
	limit := fallback
	if q, err := url.ParseQuery(rawQuery); err == nil {
		if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
			if parsed, err := strconv.Atoi(rawLim); err == nil && parsed > 0 {
				limit = parsed
			}
		}
	}
	return limit
}

func parseQueryParam(rawQuery, key string) string {
	if q, err := url.ParseQuery(rawQuery); err == nil {
		return strings.TrimSpace(q.Get(key))
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
