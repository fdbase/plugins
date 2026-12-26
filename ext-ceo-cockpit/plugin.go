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
	defaultCockpitSlug = "ext-ceo-cockpit"

	ToolProfitBreakdown   = "cockpit.profit_breakdown"
	ToolReceivablesAging  = "cockpit.receivables_aging"
	ToolStagnantInventory = "cockpit.stagnant_inventory"
	ToolAnomalyAlerts     = "cockpit.anomaly_alerts"
	ToolMorningBrief      = "cockpit.morning_brief"
)

// Config configures the ext-ceo-cockpit L2 plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "unix_socket" | "reverse_ws" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	DatabaseURL       string
	HeartbeatInterval time.Duration
	Thresholds        CockpitThresholds
	Store             CockpitStorage
	Now               func() time.Time
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the 5 Executive Profit Cockpit tools, REST API, mobile Tone IR summary,
// ontology provider hooks, and embedded Tone UI SPA over FDBase ext/wire v2.
type Plugin struct {
	cfg      Config
	manifest *extsdk.ManifestV2
	client   *wireclient.Client
	store    CockpitStorage
	now      func() time.Time
}

// NewPlugin validates the embedded ManifestV2 and builds the ext-ceo-cockpit L2 plugin.
// When Store is nil and DatabaseURL is empty, it uses an in-memory store (startup fail-closed
// enforcement is handled in main.go via appstorekit.RegisterDBFlags).
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded ceo-cockpit manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-ceo-cockpit must declare empty egressDomains (offline plugin)")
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
		} else {
			store = NewCockpitStore(cfg.Thresholds, cfg.Now)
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
			"cap.ceo.cockpit/v1",
			"cap.wire.ontology_provider/v1",
			"http.assets",
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodOntologyQuery,
			wireclient.MethodOntologyGet,
			wireclient.MethodOntologyMutate,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	p.client.HandleHealth(p.handleHealth).
		HandleTools(CockpitToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP).
		HandleOntologyQuery(p.handleOntologyQuery).
		HandleOntologyGet(p.handleOntologyGet).
		HandleOntologyMutate(p.handleOntologyMutate)

	return p, nil
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-ceo-cockpit profit & risk radar ready",
		CheckedAt: p.now().UTC(),
		Details: map[string]string{
			"slug":         p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       AppCockpitSchemaName,
			"storage_mode": p.store.StorageMode(),
		},
	}
}

// CockpitToolSpecs returns the 5 standardized ToolSpecs registered by ext-ceo-cockpit.
func CockpitToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultCockpitSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolProfitBreakdown,
			Title:          "真实毛利穿透核算",
			Description:    "使用整数分精确核算每笔订单的净收入、全穿透成本（采购制造、海运物流、退货退款、客户返点、汇率损益、委外包材杂费）与真实净毛利，按客户、产品/SKU、业务员、订单四维汇总并标红亏损单。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"orders"},
				"properties": map[string]any{
					"currency":                 map[string]any{"type": "string", "description": "币种代码（默认 CNY）。"},
					"low_margin_threshold_bps": map[string]any{"type": "integer", "description": "低毛利警戒线万分比（如 1500 表示 15.00%）。"},
					"group_by":                 map[string]any{"type": "string", "enum": []string{"all", "customer", "product", "salesperson", "order"}, "default": "all"},
					"orders": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"order_id"},
							"properties": map[string]any{
								"order_id":               map[string]any{"type": "string"},
								"order_date":             map[string]any{"type": "string"},
								"customer_id":            map[string]any{"type": "string"},
								"customer_name":          map[string]any{"type": "string"},
								"sku":                    map[string]any{"type": "string"},
								"product_name":           map[string]any{"type": "string"},
								"salesperson_id":         map[string]any{"type": "string"},
								"salesperson_name":       map[string]any{"type": "string"},
								"gross_revenue_cents":    map[string]any{"type": "integer"},
								"procurement_cost_cents": map[string]any{"type": "integer"},
								"freight_cost_cents":     map[string]any{"type": "integer"},
								"return_refund_cents":    map[string]any{"type": "integer"},
								"customer_rebate_cents":  map[string]any{"type": "integer"},
								"fx_loss_cents":          map[string]any{"type": "integer"},
								"misc_cost_cents":        map[string]any{"type": "integer"},
							},
						},
					},
				},
			},
		},
		{
			Name:           ToolReceivablesAging,
			Title:          "逾期应收账龄分析",
			Description:    "按基准日划分未到期、1-30天、31-60天、61-90天、90天以上五档逾期账龄，自动汇总应收资金占用与高危逾期客户 Top 榜。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"invoices"},
				"properties": map[string]any{
					"as_of_date":             map[string]any{"type": "string", "description": "统计基准日（YYYY-MM-DD）。"},
					"currency":               map[string]any{"type": "string"},
					"high_risk_overdue_days": map[string]any{"type": "integer"},
					"top_n":                  map[string]any{"type": "integer"},
					"invoices": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"invoice_id", "due_date"},
							"properties": map[string]any{
								"invoice_id":         map[string]any{"type": "string"},
								"order_id":           map[string]any{"type": "string"},
								"customer_id":        map[string]any{"type": "string"},
								"customer_name":      map[string]any{"type": "string"},
								"due_date":           map[string]any{"type": "string"},
								"total_amount_cents": map[string]any{"type": "integer"},
								"paid_amount_cents":  map[string]any{"type": "integer"},
								"outstanding_cents":  map[string]any{"type": "integer"},
							},
						},
					},
				},
			},
		},
		{
			Name:           ToolStagnantInventory,
			Title:          "呆滞库存与延期交付扫描",
			Description:    "识别超过阈值天数未动销的呆滞料资金占用，并扫描已超约定交期或在途临期高风险订单清单。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"as_of_date":              map[string]any{"type": "string"},
					"currency":                map[string]any{"type": "string"},
					"stagnant_days_threshold": map[string]any{"type": "integer"},
					"at_risk_window_days":     map[string]any{"type": "integer"},
					"inventory":               map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"deliveries":              map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				},
			},
		},
		{
			Name:           ToolAnomalyAlerts,
			Title:          "低毛利与反常放行风控告警",
			Description:    "自动扫描亏损单、毛利率跌破警戒线单、连续亏损客户及超信用额度仍发货等异常单据，输出带订单号和证据线索的风险预警。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"orders"},
				"properties": map[string]any{
					"as_of_date":                  map[string]any{"type": "string"},
					"currency":                    map[string]any{"type": "string"},
					"low_margin_threshold_bps":    map[string]any{"type": "integer"},
					"consecutive_loss_min_orders": map[string]any{"type": "integer"},
					"orders":                      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"customer_credits":            map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				},
			},
		},
		{
			Name:           ToolMorningBrief,
			Title:          "老板 60 秒晨报与经营看板",
			Description:    "综合毛利、应收、呆滞库存、延期交付与风控告警，一键生成大白话 60 秒老板晨报 Markdown 摘要及可直接渲染的指标卡/图表/明细表看板 JSON。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"as_of_date":                  map[string]any{"type": "string"},
					"company_name":                map[string]any{"type": "string"},
					"period_label":                map[string]any{"type": "string"},
					"currency":                    map[string]any{"type": "string"},
					"low_margin_threshold_bps":    map[string]any{"type": "integer"},
					"stagnant_days_threshold":     map[string]any{"type": "integer"},
					"high_risk_overdue_days":      map[string]any{"type": "integer"},
					"consecutive_loss_min_orders": map[string]any{"type": "integer"},
					"orders":                      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"invoices":                    map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"inventory":                   map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"deliveries":                  map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"customer_credits":            map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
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

func resolveToolPrincipal(inv extsdk.ToolInvocation) extsdk.Principal {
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
	principal := resolveToolPrincipal(inv)
	switch inv.ToolName {
	case ToolProfitBreakdown, ToolReceivablesAging, ToolStagnantInventory, ToolAnomalyAlerts, ToolMorningBrief:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		// Only principals with write permission persist audit/brief records; viewers and
		// downgraded public #channel principals execute strictly read-only calculations.
		canPersist := appstorekit.RequireWriteAccess(principal) == nil
		switch inv.ToolName {
		case ToolProfitBreakdown:
			return p.handleProfitBreakdown(txCtx, scope, principal, canPersist, inv.Arguments)
		case ToolReceivablesAging:
			return p.handleReceivablesAging(txCtx, scope, principal, canPersist, inv.Arguments)
		case ToolStagnantInventory:
			return p.handleStagnantInventory(txCtx, scope, principal, canPersist, inv.Arguments)
		case ToolAnomalyAlerts:
			return p.handleAnomalyAlerts(txCtx, scope, principal, canPersist, inv.Arguments)
		case ToolMorningBrief:
			return p.handleMorningBrief(txCtx, scope, principal, canPersist, inv.Arguments)
		}
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown cockpit tool %q", inv.ToolName),
		}
	}
	return nil, &wireclient.RPCError{
		Code:    wireclient.CodeMethodNotFound,
		Message: fmt.Sprintf("unknown cockpit tool %q", inv.ToolName),
	}
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

func (p *Plugin) handleProfitBreakdown(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal, persist bool, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in ProfitBreakdownRequest
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		if err := decodeStrictJSON(rawArgs, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
	}
	if len(in.Orders) == 0 {
		if liveOrders, queried, err := p.fetchLiveOntologyOrders(ctx, scope, principal); err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		} else if queried && len(liveOrders) > 0 {
			in.Orders = liveOrders
		}
	}
	th, err := p.store.Thresholds(ctx, scope)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res, err := AnalyzeProfitBreakdown(in, th)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	summary := fmt.Sprintf("真实毛利核算完成：共 %d 单，净收入 %s，真实净毛利 %s（%s），亏损红灯 %d 单。",
		res.Summary.OrderCount, res.Summary.NetRevenueDisplay, res.Summary.TrueNetProfitDisplay, res.Summary.TrueMarginPct, res.Summary.LossOrderCount)
	sig := "green"
	if res.Summary.LossOrderCount > 0 || res.Summary.TrueNetProfitCents < 0 {
		sig = "red"
	} else if res.Summary.LowMarginOrderCount > 0 {
		sig = "yellow"
	}
	if persist {
		_, _ = p.store.RecordAnalysis(ctx, scope, ToolProfitBreakdown, "", sig, summary)
	}
	data, _ := json.Marshal(res)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleReceivablesAging(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal, persist bool, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in ReceivablesAgingRequest
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		if err := decodeStrictJSON(rawArgs, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
	}
	if len(in.Invoices) == 0 {
		if liveInvoices, queried, err := p.fetchLiveOntologyInvoices(ctx, scope, principal); err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		} else if queried && len(liveInvoices) > 0 {
			in.Invoices = liveInvoices
		}
	}
	th, err := p.store.Thresholds(ctx, scope)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res, err := AnalyzeReceivablesAging(in, th, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	summary := fmt.Sprintf("应收账龄分析完成（基准日 %s）：未收总额 %s，逾期 %s（%s），高危逾期 %s，涉及 %d 家逾期客户。",
		res.AsOfDate, res.TotalReceivablesDisplay, res.TotalOverdueDisplay, res.OverdueRatePct, res.HighRiskOverdueDisplay, len(res.TopRiskCustomers))
	sig := "green"
	if res.HighRiskOverdueCents > 0 {
		sig = "red"
	} else if res.TotalOverdueCents > 0 {
		sig = "yellow"
	}
	if persist {
		_, _ = p.store.RecordAnalysis(ctx, scope, ToolReceivablesAging, res.AsOfDate, sig, summary)
	}
	data, _ := json.Marshal(res)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleStagnantInventory(ctx context.Context, scope appstorekit.TenantScope, _ extsdk.Principal, persist bool, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in StagnantInventoryRequest
	if err := decodeStrictJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
	}
	th, err := p.store.Thresholds(ctx, scope)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res, err := AnalyzeStagnantInventory(in, th, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	summary := fmt.Sprintf("库存与交付扫描完成（基准日 %s）：呆滞 SKU %d 个占款 %s；已延期订单 %d 单，临期高风险 %d 单。",
		res.AsOfDate, res.InventorySummary.StagnantSKUCount, res.InventorySummary.StagnantValueDisplay, res.DeliverySummary.DelayedCount, res.DeliverySummary.AtRiskCount)
	sig := "green"
	if res.DeliverySummary.DelayedCount > 0 || res.InventorySummary.StagnantShareBps >= 2000 {
		sig = "red"
	} else if res.InventorySummary.StagnantSKUCount > 0 || res.DeliverySummary.AtRiskCount > 0 {
		sig = "yellow"
	}
	if persist {
		_, _ = p.store.RecordAnalysis(ctx, scope, ToolStagnantInventory, res.AsOfDate, sig, summary)
	}
	data, _ := json.Marshal(res)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleAnomalyAlerts(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal, persist bool, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in AnomalyAlertsRequest
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		if err := decodeStrictJSON(rawArgs, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
	}
	if len(in.Orders) == 0 {
		if liveOrders, queried, err := p.fetchLiveOntologyOrders(ctx, scope, principal); err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		} else if queried && len(liveOrders) > 0 {
			in.Orders = liveOrders
		}
	}
	th, err := p.store.Thresholds(ctx, scope)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res, err := AnalyzeAnomalyAlerts(in, th, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	summary := fmt.Sprintf("风控扫描完成：共发现 %d 条告警（红灯高危 %d 条，橙灯预警 %d 条，黄灯关注 %d 条），影响 %d 笔订单。",
		res.Summary.TotalAlerts, res.Summary.CriticalCount, res.Summary.HighCount, res.Summary.MediumCount, res.Summary.AffectedOrderCount)
	sig := "green"
	if res.Summary.CriticalCount > 0 {
		sig = "red"
	} else if res.Summary.HighCount > 0 || res.Summary.MediumCount > 0 {
		sig = "yellow"
	}
	if persist {
		_, _ = p.store.RecordAnalysis(ctx, scope, ToolAnomalyAlerts, res.AsOfDate, sig, summary)
	}
	data, _ := json.Marshal(res)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleMorningBrief(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal, persist bool, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in MorningBriefRequest
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		if err := decodeStrictJSON(rawArgs, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
	}
	if len(in.Orders) == 0 {
		if liveOrders, queried, err := p.fetchLiveOntologyOrders(ctx, scope, principal); err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		} else if queried && len(liveOrders) > 0 {
			in.Orders = liveOrders
		}
	}
	if len(in.Invoices) == 0 {
		if liveInvoices, queried, err := p.fetchLiveOntologyInvoices(ctx, scope, principal); err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		} else if queried && len(liveInvoices) > 0 {
			in.Invoices = liveInvoices
		}
	}
	th, err := p.store.Thresholds(ctx, scope)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	res, err := GenerateMorningBrief(in, th, p.now)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}
	if persist {
		_ = p.store.SaveLatestBrief(ctx, scope, res)
		_, _ = p.store.RecordAnalysis(ctx, scope, ToolMorningBrief, res.AsOfDate, res.HealthSignal, res.Headline)
	}
	data, _ := json.Marshal(res)
	return &extsdk.ToolResult{Content: res.MarkdownBrief, Data: data}, nil
}

func cockpitAuthErrorResponse(err error) wireclient.HTTPInvokeResult {
	status := http.StatusForbidden
	if errors.Is(err, appstorekit.ErrUnauthenticated) {
		status = http.StatusUnauthorized
	}
	return wireclient.JSONResponse(status, map[string]string{"error": err.Error()})
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Static embedded Tone UI SPA served at /apps/ext-ceo-cockpit/*
	if rawPath == "/apps/ext-ceo-cockpit" || strings.HasPrefix(rawPath, "/apps/ext-ceo-cockpit/") {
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

	// 2. Normalize REST API path (accept both host-stripped and full /api/v1/ext/routes/ext-ceo-cockpit/* paths).
	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-ceo-cockpit")
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	if cleanPath != "/" {
		cleanPath = strings.TrimSuffix(cleanPath, "/")
	}

	switch {
	case cleanPath == "/healthz" && method == http.MethodGet:
		histCount := 0
		hasBrief := false
		if scope, err := appstorekit.RequireTenant(req.Principal); err == nil {
			if err := appstorekit.RequireReadAccess(req.Principal); err == nil {
				histCount, hasBrief, _ = p.store.Stats(ctx, scope)
			}
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":          true,
			"state":            "ready",
			"plugin":           p.cfg.Slug,
			"version":          p.cfg.Version,
			"schema":           AppCockpitSchemaName,
			"storage_mode":     p.store.StorageMode(),
			"history_count":    histCount,
			"has_latest_brief": hasBrief,
			"checked_at":       p.now().UTC(),
		}), nil

	case cleanPath == "/mobile/summary" && method == http.MethodGet:
		return p.handleMobileSummary(ctx, req.Principal, req.Query), nil

	case cleanPath == "/config" && method == http.MethodGet:
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		th, err := p.store.Thresholds(txCtx, scope)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, th), nil

	case cleanPath == "/config" && (method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch):
		if err := appstorekit.RequireAdminAccess(req.Principal); err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		var patch ThresholdPatch
		if err := decodeStrictJSON(req.Body, &patch); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid config payload"}), nil
		}
		updated, err := p.store.UpdateThresholds(txCtx, scope, patch)
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, updated), nil

	case cleanPath == "/history" && method == http.MethodGet:
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		limit := parseLimitQuery(req.Query, 50)
		records, err := p.store.History(txCtx, scope, limit)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":   len(records),
			"records": records,
		}), nil

	case cleanPath == "/brief/latest" && method == http.MethodGet:
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		brief, ok, err := p.store.LatestBrief(txCtx, scope)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()}), nil
		}
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "no morning brief generated yet"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, brief), nil

	case cleanPath == "/briefs" && method == http.MethodGet:
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		limit := parseLimitQuery(req.Query, 20)
		briefs, err := p.store.ListBriefs(txCtx, scope, limit)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":  len(briefs),
			"briefs": briefs,
		}), nil

	case strings.HasPrefix(cleanPath, "/briefs/") && method == http.MethodGet:
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return cockpitAuthErrorResponse(err), nil
		}
		id := strings.TrimPrefix(cleanPath, "/briefs/")
		if strings.Contains(id, "/") || strings.TrimSpace(id) == "" {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "brief not found"}), nil
		}
		brief, ok, err := p.store.GetBrief(txCtx, scope, id)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()}), nil
		}
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "brief not found"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, brief), nil

	case cleanPath == "/profit-breakdown" && method == http.MethodPost:
		return p.httpRunWriteTool(ctx, req.Principal, p.handleProfitBreakdown, req.Body), nil

	case cleanPath == "/receivables-aging" && method == http.MethodPost:
		return p.httpRunWriteTool(ctx, req.Principal, p.handleReceivablesAging, req.Body), nil

	case cleanPath == "/stagnant-inventory" && method == http.MethodPost:
		return p.httpRunWriteTool(ctx, req.Principal, p.handleStagnantInventory, req.Body), nil

	case cleanPath == "/anomaly-alerts" && method == http.MethodPost:
		return p.httpRunWriteTool(ctx, req.Principal, p.handleAnomalyAlerts, req.Body), nil

	case cleanPath == "/morning-brief" && method == http.MethodPost:
		return p.httpRunWriteTool(ctx, req.Principal, p.handleMorningBrief, req.Body), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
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

func (p *Plugin) httpRunWriteTool(
	ctx context.Context,
	principal extsdk.Principal,
	fn func(context.Context, appstorekit.TenantScope, extsdk.Principal, bool, json.RawMessage) (*extsdk.ToolResult, error),
	body json.RawMessage,
) wireclient.HTTPInvokeResult {
	if err := appstorekit.RequireWriteAccess(principal); err != nil {
		return cockpitAuthErrorResponse(err)
	}
	txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return cockpitAuthErrorResponse(err)
	}
	res, rpcErr := fn(txCtx, scope, principal, true, body)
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
