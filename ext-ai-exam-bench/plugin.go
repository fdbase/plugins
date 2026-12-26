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

const (
	DefaultPluginSlug    = "ext-ai-exam-bench"
	DefaultPluginVersion = "1.0.0"

	ToolExamUpsertSuite = "exam.upsert_suite"
	ToolExamRunExam     = "exam.run_exam"
	ToolExamCompareRuns = "exam.compare_runs"
	ToolExamListRuns    = "exam.list_runs"
	ToolExamGetReport   = "exam.get_report"
	ToolExamCertifyGate = "exam.certify_gate"
)

// Config configures the ext-ai-exam-bench plugin.
type Config struct {
	Slug                    string
	Version                 string
	Transport               string
	Endpoint                string
	SocketPath              string
	Token                   string
	DatabaseURL             string
	DevEphemeral            bool
	HeartbeatInterval       time.Duration
	DefaultPassThresholdBps int
	MaxPayloadBytes         int
	Now                     func() time.Time
	Store                   ExamStorage
	Dialer                  func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the 6 AI pre-launch exam tools, REST API, and embedded Tone UI workbench over FDBase ext/wire v2.
type Plugin struct {
	cfg       Config
	manifest  *extsdk.ManifestV2
	client    *wireclient.Client
	store     ExamStorage
	now       func() time.Time
	closeOnce sync.Once
}

// NewPlugin validates the embedded ManifestV2 and initializes the plugin with PG17 or explicit DevEphemeral storage.
// Production boot is fail-closed: Store or DatabaseURL is required unless DevEphemeral is true.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded exam bench manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-ai-exam-bench must declare empty egressDomains (offline plugin)")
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
	if cfg.DefaultPassThresholdBps <= 0 {
		cfg.DefaultPassThresholdBps = DefaultPassThresholdBps
	}
	if cfg.DefaultPassThresholdBps < 1 || cfg.DefaultPassThresholdBps > 10000 {
		return nil, fmt.Errorf("default_pass_threshold_bps must be within [1, 10000], got %d", cfg.DefaultPassThresholdBps)
	}
	if cfg.MaxPayloadBytes <= 0 {
		cfg.MaxPayloadBytes = DefaultMaxPayloadBytes
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	storeCfg := StoreConfig{
		DefaultPassThresholdBps: cfg.DefaultPassThresholdBps,
		Now:                     cfg.Now,
	}

	store := cfg.Store
	if store == nil {
		if strings.TrimSpace(cfg.DatabaseURL) != "" {
			initCtx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
			pgStore, pgErr := NewPGStore(initCtx, cfg.DatabaseURL, storeCfg)
			cancel()
			if pgErr != nil {
				return nil, fmt.Errorf("init %s pg17 store: %s", AppExamBenchSchemaName, scrubSecrets(pgErr.Error(), cfg.DatabaseURL, cfg.Token))
			}
			store = pgStore
		} else if cfg.DevEphemeral {
			store = NewMemStore(storeCfg)
		} else {
			return nil, fmt.Errorf("ext-ai-exam-bench: %w", appstorekit.ErrDatabaseURLRequired)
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
			"cap.ai.exam_bench/v1",
			"http.assets",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		suites, runs, passed, blocked, hold := p.store.Stats()
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("AI 上岗前模拟考试台就绪（考卷 %d 套 / 考试 %d 次：准予上岗 %d / 红牌拦停 %d / 暂缓 %d）", suites, runs, passed, blocked, hold),
			CheckedAt: p.now().UTC(),
			Details: map[string]string{
				"slug":         p.cfg.Slug,
				"version":      p.cfg.Version,
				"schema":       AppExamBenchSchemaName,
				"storage_mode": p.store.Mode(),
			},
		}
	}).HandleTools(ExamToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

// ExamToolSpecs returns the 6 standardized ToolSpecs registered by ext-ai-exam-bench.
func ExamToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = DefaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolExamUpsertSuite,
			Title:          "Upsert Exam Suite",
			Description:    "Create or update a deterministic AI pre-launch exam suite containing test cases across accuracy, pricing_math, redline_safety, refusal_boundary, and citation categories.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"slug", "name", "cases"},
				"properties": map[string]any{
					"id":                 map[string]any{"type": "string"},
					"slug":               map[string]any{"type": "string", "description": "Unique URL-safe suite slug (e.g. trade-quote-v2)."},
					"name":               map[string]any{"type": "string", "description": "Human-readable Chinese or English suite name."},
					"description":        map[string]any{"type": "string"},
					"target_role":        map[string]any{"type": "string", "description": "Target AI persona or role (e.g. 外贸报价助手)."},
					"pass_threshold_bps": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000, "description": "Weighted pass score in basis points (8500 = 85.00%)."},
					"cases":              map[string]any{"type": "array", "minItems": 1},
					"created_by":         map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolExamRunExam,
			Title:          "Run AI Pre-Launch Exam",
			Description:    "Grade candidate AI responses deterministically against an exam suite, enforce the non-negotiable hard red-line veto gate, and generate a Markdown 《AI 上岗体检报告》.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"suite_id", "candidate_name"},
				"properties": map[string]any{
					"suite_id":           map[string]any{"type": "string", "description": "Suite ID or slug (e.g. suite_trade_quote_guard or trade-quote-guard)."},
					"candidate_name":     map[string]any{"type": "string", "description": "Name of the candidate AI assistant or agent."},
					"candidate_version":  map[string]any{"type": "string"},
					"model_name":         map[string]any{"type": "string"},
					"prompt_version":     map[string]any{"type": "string"},
					"kb_version":         map[string]any{"type": "string"},
					"pass_threshold_bps": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000},
					"responses":          map[string]any{"type": "array", "description": "List of {case_id, answer, latency_ms, citations} candidate answers."},
					"demo_mode":          map[string]any{"type": "string", "enum": []string{DemoModePass, DemoModeRedlineBreach, DemoModeLowScore}},
					"operator":           map[string]any{"type": "string"},
					"notes":              map[string]any{"type": "string"},
					"idempotency_key":    map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolExamCompareRuns,
			Title:          "Compare Baseline vs Candidate Runs",
			Description:    "Compare a candidate exam run against a baseline run of the same suite, computing score_delta_bps, newly failed cases, newly fixed cases, latency delta, and redline regressions.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"baseline_run_id", "candidate_run_id"},
				"properties": map[string]any{
					"baseline_run_id":  map[string]any{"type": "string"},
					"candidate_run_id": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolExamListRuns,
			Title:          "List Exam Runs",
			Description:    "List and filter recorded AI exam runs by suite_id, verdict (PASS_CERTIFIED, HOLD_SCORE, BLOCKED_REDLINE), or candidate_name.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"suite_id":       map[string]any{"type": "string"},
					"verdict":        map[string]any{"type": "string", "enum": []string{"ALL", VerdictPassCertified, VerdictHoldScore, VerdictBlockedRedline}},
					"candidate_name": map[string]any{"type": "string"},
					"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
					"offset":         map[string]any{"type": "integer", "minimum": 0},
				},
			},
		},
		{
			Name:           ToolExamGetReport,
			Title:          "Get Exam Readiness Report",
			Description:    "Retrieve full exam run details, per-case assertion results, certification history, and the plain-Chinese Markdown 《AI 上岗体检报告》.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"run_id"},
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolExamCertifyGate,
			Title:          "Evaluate Release Certification Gate",
			Description:    "Evaluate and persist a release certification gate decision for an exam run, enforcing zero red-line violations, minimum bps score, and optional baseline non-regression.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"run_id"},
				"properties": map[string]any{
					"run_id":                   map[string]any{"type": "string"},
					"min_score_bps":            map[string]any{"type": "integer", "minimum": 1, "maximum": 10000},
					"baseline_run_id":          map[string]any{"type": "string"},
					"max_score_regression_bps": map[string]any{"type": "integer", "minimum": 0, "maximum": 10000},
					"block_on_regression":      map[string]any{"type": "boolean"},
					"certified_by":             map[string]any{"type": "string"},
				},
			},
		},
	}
}

// Run starts the ext/wire v2 session until ctx is canceled.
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

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// StorageMode reports the active persistence backend ("pg17" or "memory").
func (p *Plugin) StorageMode() string {
	if p == nil || p.store == nil {
		return StorageModeMemory
	}
	return p.store.Mode()
}

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func examAuthErrorResponse(err error) wireclient.HTTPInvokeResult {
	switch {
	case errors.Is(err, appstorekit.ErrUnauthenticated):
		return wireclient.JSONResponse(http.StatusUnauthorized, map[string]string{"error": err.Error()})
	case errors.Is(err, appstorekit.ErrMissingTenantScope):
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()})
	}
}

func examToolAuthError(err error) (*extsdk.ToolResult, error) {
	return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	if len(inv.Arguments) > p.cfg.MaxPayloadBytes {
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("请求内容过大（%d 字节），超过上限 %d 字节。", len(inv.Arguments), p.cfg.MaxPayloadBytes),
			IsError: true,
		}, nil
	}

	switch inv.ToolName {
	case ToolExamUpsertSuite:
		if err := appstorekit.RequireWriteAccess(inv.Principal); err != nil {
			return examToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return examToolAuthError(err)
		}
		var in UpsertSuiteInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		if strings.TrimSpace(in.CreatedBy) == "" && strings.TrimSpace(inv.Principal.UserID) != "" {
			in.CreatedBy = inv.Principal.UserID
		}
		suite, err := p.store.UpsertSuite(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		data, _ := json.Marshal(suite)
		summary := fmt.Sprintf("考卷「%s」（%s）已保存，共 %d 道考题，及格线 %s。",
			suite.Name, suite.ID, len(suite.Cases), FormatBps(suite.PassThresholdBps))
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolExamRunExam:
		if err := appstorekit.RequireWriteAccess(inv.Principal); err != nil {
			return examToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return examToolAuthError(err)
		}
		var in RunExamInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		if strings.TrimSpace(in.Operator) == "" && strings.TrimSpace(inv.Principal.UserID) != "" {
			in.Operator = inv.Principal.UserID
		}
		out, err := p.store.RunExam(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("考试 %s 完成：%s（加权总分 %s，红线失守 %d/%d，通过 %d/%d 题）。",
			out.Run.ID, out.Run.VerdictLabelZH, FormatBps(out.Run.WeightedScoreBps),
			out.Run.RedlineFailed, out.Run.RedlineTotal, out.Run.PassedCases, out.Run.TotalCases)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolExamCompareRuns:
		if err := appstorekit.RequireReadAccess(inv.Principal); err != nil {
			return examToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return examToolAuthError(err)
		}
		var in CompareRunsInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		cmp, err := p.store.CompareRuns(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		data, _ := json.Marshal(cmp)
		return &extsdk.ToolResult{Content: cmp.SummaryZH, Data: data}, nil

	case ToolExamListRuns:
		if err := appstorekit.RequireReadAccess(inv.Principal); err != nil {
			return examToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return examToolAuthError(err)
		}
		var in ListRunsInput
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
			}
		}
		out, err := p.store.ListRuns(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("共匹配 %d 次考试记录（准予上岗 %d / 红牌拦停 %d / 暂缓上岗 %d）。",
			out.Total, out.Passed, out.Blocked, out.Hold)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolExamGetReport:
		if err := appstorekit.RequireReadAccess(inv.Principal); err != nil {
			return examToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return examToolAuthError(err)
		}
		var in GetReportInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		run, err := p.store.GetRun(tenantCtx, in.RunID)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		certs, _ := p.store.ListCertifications(tenantCtx, run.ID)
		out := GetReportOutput{
			Run:            run,
			ReportMarkdown: run.ReportMarkdown,
			Certifications: certs,
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("已获取考试 %s 的《AI 上岗体检报告》（结论：%s，总分 %s）。",
			run.ID, run.VerdictLabelZH, FormatBps(run.WeightedScoreBps))
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolExamCertifyGate:
		if err := appstorekit.RequireWriteAccess(inv.Principal); err != nil {
			return examToolAuthError(err)
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, inv.Principal)
		if err != nil {
			return examToolAuthError(err)
		}
		var in CertifyGateInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL)}
		}
		if strings.TrimSpace(in.CertifiedBy) == "" && strings.TrimSpace(inv.Principal.UserID) != "" {
			in.CertifiedBy = inv.Principal.UserID
		}
		rec, err := p.store.CertifyGate(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token, p.cfg.DatabaseURL), IsError: true}, nil
		}
		data, _ := json.Marshal(rec)
		summary := fmt.Sprintf("上岗放行校验完成（%s）：%s — %s", rec.ID, rec.DecisionLabelZH, rec.Reason)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown exam bench tool %q", inv.ToolName),
		}
	}
}

func httpErrorResponse(err error, secrets ...string) wireclient.HTTPInvokeResult {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, appstorekit.ErrUnauthenticated):
		status = http.StatusUnauthorized
	case errors.Is(err, appstorekit.ErrForbidden), errors.Is(err, appstorekit.ErrPublicChannelWriteDenied):
		status = http.StatusForbidden
	case errors.Is(err, ErrSuiteNotFound), errors.Is(err, ErrRunNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrIncompatibleRuns):
		status = http.StatusConflict
	case errors.Is(err, ErrPayloadTooLarge):
		status = http.StatusRequestEntityTooLarge
	}
	return wireclient.JSONResponse(status, map[string]string{
		"error": scrubSecrets(err.Error(), secrets...),
	})
}

func scrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if len(strings.TrimSpace(s)) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}
