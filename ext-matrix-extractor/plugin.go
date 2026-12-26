package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

var (
	reAuthSecret  = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reQuerySecret = regexp.MustCompile(`(?i)([?&](?:token|access_token|secret|key|sig|signature|ticket|password)=)[^&\s"'<>]+`)
	reDSNSecret   = regexp.MustCompile(`(?i)(postgres(?:ql)?://[^:@/\s]+:)([^@/\s]+)(@)`)
)

// Config configures the ext-matrix-extractor L2 app plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "unix_socket" | "reverse_ws" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	DatabaseURL       string
	HeartbeatInterval time.Duration
	MaxWorkers        int
	MaxDocuments      int
	MaxTasks          int
	OutlierZThreshold float64
	Store             MatrixStorage
	Now               func() time.Time
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the batch document matrix extractor tools, REST API, and embedded Tone UI SPA over FDBase ext/wire v2.
type Plugin struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	engine     *ExtractionEngine
	store      MatrixStorage
	now        func() time.Time
	settingsMu sync.RWMutex
}

// NewPlugin validates the embedded manifest and creates a configured matrix extractor plugin.
// When Store is nil and DatabaseURL is empty, it falls back automatically to an in-memory store.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded matrix-extractor manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-matrix-extractor must declare empty egressDomains (offline plugin)")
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
	if cfg.MaxWorkers <= 0 {
		cfg.MaxWorkers = defaultMaxWorkers
	}
	if cfg.MaxDocuments <= 0 {
		cfg.MaxDocuments = defaultMaxDocuments
	}
	if cfg.MaxTasks <= 0 {
		cfg.MaxTasks = defaultMaxTasks
	}
	if cfg.OutlierZThreshold <= 0 {
		cfg.OutlierZThreshold = defaultOutlierZThreshold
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
			pgStore, pgErr := NewPGStore(ctx, dsn, cfg.Now)
			cancel()
			if pgErr != nil {
				return nil, fmt.Errorf("init pg17 store: %s", scrubSecrets(pgErr.Error(), dsn, cfg.Token))
			}
			store = pgStore
		} else {
			store = NewMatrixStore(cfg.MaxTasks, cfg.Now)
		}
	}

	p := &Plugin{
		cfg:      cfg,
		manifest: &mCopy,
		engine:   NewExtractionEngine(cfg.MaxWorkers, cfg.MaxDocuments, cfg.Now),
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
			"cap.document.matrix/v1",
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

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-matrix-extractor ready (%s, %d matrix task(s) stored)", p.store.StorageMode(), p.store.Count()),
			CheckedAt: p.now().UTC(),
		}
	}).HandleTools(MatrixToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

// MatrixToolSpecs returns the 5 standardized ToolSpecs exposed by ext-matrix-extractor.
func MatrixToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultMatrixSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolMatrixCreateAndExtract,
			Title:          "Create Batch Document Matrix",
			Description:    "Concurrently extract structured columns (amounts, currencies, tax rates, dates, payment terms, penalty clauses, party A/B, regex, keywords) from multiple paginated documents with exact page numbers, character ranges, and verbatim snippets.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"columns", "documents"},
				"properties": map[string]any{
					"matrix_id":   map[string]any{"type": "string", "description": "Optional caller-chosen matrix ID; auto-generated if omitted."},
					"name":        map[string]any{"type": "string", "description": "Human-readable name for the comparison matrix."},
					"description": map[string]any{"type": "string", "description": "Optional description of the batch review task."},
					"workers":     map[string]any{"type": "integer", "minimum": 1, "maximum": 32, "description": "Optional worker pool concurrency override."},
					"auto_audit":  map[string]any{"type": "boolean", "description": "If true, immediately run cross-document comparison and red-line scanning after extraction."},
					"columns": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"key"},
							"properties": map[string]any{
								"key":               map[string]any{"type": "string"},
								"title":             map[string]any{"type": "string"},
								"type":              map[string]any{"type": "string", "enum": []string{"amount", "money", "tax_rate", "percent", "date", "payment_term", "days", "penalty", "clause", "boolean", "party_a", "buyer", "party_b", "seller", "regex", "keyword", "text"}},
								"keywords":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"negative_keywords": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"pattern":           map[string]any{"type": "string"},
								"capture_group":     map[string]any{"type": "integer"},
								"unit":              map[string]any{"type": "string"},
								"required":          map[string]any{"type": "boolean"},
							},
						},
					},
					"documents": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"doc_id":   map[string]any{"type": "string"},
								"filename": map[string]any{"type": "string"},
								"title":    map[string]any{"type": "string"},
								"content":  map[string]any{"type": "string"},
								"pages": map[string]any{
									"type": "array",
									"items": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"page_number": map[string]any{"type": "integer"},
											"text":        map[string]any{"type": "string"},
											"paragraphs":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
										},
									},
								},
								"metadata": map[string]any{"type": "object"},
							},
						},
					},
					"rules": map[string]any{"type": "array", "description": "Optional red-line rules applied when auto_audit is true."},
				},
			},
		},
		{
			Name:           ToolMatrixGet,
			Title:          "Get Document Matrix",
			Description:    "Retrieve a stored document comparison matrix, including all rows, extracted cells with page/snippet provenance, stats, and latest audit report.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"matrix_id"},
				"properties": map[string]any{
					"matrix_id": map[string]any{"type": "string", "description": "ID of the matrix to retrieve."},
				},
			},
		},
		{
			Name:           ToolMatrixCompareAndAudit,
			Title:          "Compare Documents & Scan Red Lines",
			Description:    "Run cross-document comparison (min/max values, mean, statistical outliers, term inconsistencies) and scan custom or built-in red-line risk rules.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"matrix_id"},
				"properties": map[string]any{
					"matrix_id":             map[string]any{"type": "string"},
					"include_default_rules": map[string]any{"type": "boolean", "description": "Include built-in red-line checks (payment cycle > 60 days, missing penalty cap, required fields)."},
					"outlier_z_threshold":   map[string]any{"type": "number", "description": "Optional outlier sensitivity override."},
					"rules": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"column_key", "operator"},
							"properties": map[string]any{
								"rule_id":      map[string]any{"type": "string"},
								"name":         map[string]any{"type": "string"},
								"column_key":   map[string]any{"type": "string"},
								"operator":     map[string]any{"type": "string", "enum": []string{"gt", "gte", "lt", "lte", "eq", "neq", "contains", "not_contains", "missing", "clause_absent", "clause_present", "exceeds_baseline_pct"}},
								"threshold":    map[string]any{"type": "number"},
								"baseline":     map[string]any{"type": "number"},
								"target_value": map[string]any{"type": "string"},
								"severity":     map[string]any{"type": "string", "enum": []string{"high", "medium", "low"}},
								"message":      map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		},
		{
			Name:           ToolMatrixUpdateCell,
			Title:          "Update Matrix Cell",
			Description:    "Manually correct or annotate an extracted matrix cell while preserving provenance metadata and recording audit attribution.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"matrix_id", "doc_id", "column_key", "value"},
				"properties": map[string]any{
					"matrix_id":         map[string]any{"type": "string"},
					"doc_id":            map[string]any{"type": "string"},
					"column_key":        map[string]any{"type": "string"},
					"value":             map[string]any{"type": "string"},
					"normalized_number": map[string]any{"type": "number"},
					"currency":          map[string]any{"type": "string"},
					"clause_present":    map[string]any{"type": "boolean"},
					"confidence":        map[string]any{"type": "number"},
					"page_number":       map[string]any{"type": "integer"},
					"char_start":        map[string]any{"type": "integer"},
					"char_end":          map[string]any{"type": "integer"},
					"source_snippet":    map[string]any{"type": "string"},
					"edit_note":         map[string]any{"type": "string"},
					"edited_by":         map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolMatrixExport,
			Title:          "Export Document Matrix",
			Description:    "Export a document matrix to RFC 4180 CSV (with UTF-8 BOM for Excel), structured JSON, or a Markdown review table with verbatim source excerpts.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"matrix_id", "format"},
				"properties": map[string]any{
					"matrix_id":          map[string]any{"type": "string"},
					"format":             map[string]any{"type": "string", "enum": []string{"csv", "json", "markdown", "md"}},
					"filename":           map[string]any{"type": "string"},
					"include_provenance": map[string]any{"type": "boolean", "default": true},
					"include_audit":      map[string]any{"type": "boolean", "default": true},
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

// Close releases storage and connection resources held by the plugin.
func (p *Plugin) Close() {
	if p != nil && p.store != nil {
		p.store.Close()
	}
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func resolveMatrixToolPrincipal(ctx context.Context, inv extsdk.ToolInvocation) extsdk.Principal {
	principal := inv.Principal
	if strings.TrimSpace(principal.UserID) == "" && !principal.IsPublicChannelPrincipal() {
		if ctxP, ok := extsdk.PrincipalFromContext(ctx); ok {
			principal = ctxP
		}
	}
	if strings.TrimSpace(principal.SpaceSlug) == "" && strings.TrimSpace(inv.SpaceSlug) != "" {
		principal.SpaceSlug = strings.TrimSpace(inv.SpaceSlug)
	}
	if strings.EqualFold(strings.TrimSpace(inv.ConversationVisibility), "public") && !principal.IsPublicChannelPrincipal() {
		principal = extsdk.DerivePublicChannelPrincipal(principal, principal.SpaceSlug, nil)
	}
	return principal
}

func (p *Plugin) currentOutlierZThreshold() float64 {
	p.settingsMu.RLock()
	defer p.settingsMu.RUnlock()
	return p.cfg.OutlierZThreshold
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	principal := resolveMatrixToolPrincipal(ctx, inv)

	switch inv.ToolName {
	case ToolMatrixCreateAndExtract, ToolMatrixUpdateCell:
		if err := appstorekit.RequireWriteAccess(principal, "space:write"); err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		}
	case ToolMatrixGet, ToolMatrixCompareAndAudit, ToolMatrixExport:
		if err := appstorekit.RequireReadAccess(principal); err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		}
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown matrix tool %q", inv.ToolName),
		}
	}

	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
	}

	switch inv.ToolName {
	case ToolMatrixCreateAndExtract:
		var in CreateAndExtractInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
		task, err := p.CreateAndExtract(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		}
		raw, _ := json.Marshal(task)
		summary := fmt.Sprintf("Extracted matrix %s: %d document(s), %d column(s), %d/%d cells matched.",
			task.MatrixID, task.Stats.DocumentCount, task.Stats.ColumnCount, task.Stats.ExtractedCells, task.Stats.TotalCells)
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolMatrixGet:
		var in struct {
			MatrixID string `json:"matrix_id"`
		}
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
		task, err := p.GetMatrix(tenantCtx, in.MatrixID)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		}
		raw, _ := json.Marshal(task)
		summary := fmt.Sprintf("Matrix %s (%s): %d document(s), %d column(s).",
			task.MatrixID, task.Name, len(task.Rows), len(task.Columns))
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolMatrixCompareAndAudit:
		var in CompareAndAuditInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
		persist := appstorekit.RequireWriteAccess(principal, "space:write") == nil
		report, err := p.compareAndAuditMatrix(tenantCtx, in, persist)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		}
		raw, _ := json.Marshal(report)
		summary := fmt.Sprintf("Audited matrix %s: %d finding(s) (%d high, %d medium, %d low), %d outlier(s), %d inconsistent column(s).",
			report.MatrixID, report.Summary.TotalFindings, report.Summary.HighRiskCount, report.Summary.MediumRiskCount,
			report.Summary.LowRiskCount, report.Summary.OutlierCount, report.Summary.InconsistentColumns)
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolMatrixUpdateCell:
		var in UpdateCellInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
		if strings.TrimSpace(in.EditedBy) == "" {
			in.EditedBy = principal.UserID
		}
		cell, err := p.UpdateMatrixCell(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		}
		raw, _ := json.Marshal(cell)
		summary := fmt.Sprintf("Updated cell (%s, %s) in matrix %s to %q.", in.DocID, in.ColumnKey, in.MatrixID, cell.Value)
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	case ToolMatrixExport:
		var in ExportInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)}
		}
		res, err := p.ExportMatrixTask(tenantCtx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token), IsError: true}, nil
		}
		raw, _ := json.Marshal(res)
		summary := fmt.Sprintf("Exported matrix %s as %s (%s, %d bytes).", res.MatrixID, res.Format, res.Filename, res.SizeBytes)
		return &extsdk.ToolResult{Content: summary, Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown matrix tool %q", inv.ToolName),
		}
	}
}

// CreateAndExtract runs batch extraction and persists the resulting matrix task strictly inside ctx's tenant scope.
func (p *Plugin) CreateAndExtract(ctx context.Context, in CreateAndExtractInput) (*MatrixTask, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	matrixID := strings.TrimSpace(in.MatrixID)
	if matrixID == "" {
		matrixID = generateMatrixID()
	} else if err := validateMatrixID(matrixID); err != nil {
		return nil, err
	}

	task, err := p.engine.ExtractBatch(ctx, in, matrixID)
	if err != nil {
		return nil, err
	}
	task.OrgID = scope.OrgID
	task.SpaceID = scope.SpaceID

	if in.AutoAudit || len(in.Rules) > 0 {
		report := CompareAndAudit(task, CompareAndAuditInput{
			MatrixID: matrixID,
			Rules:    in.Rules,
		}, p.currentOutlierZThreshold(), p.now())
		task.LastAudit = report
		for _, r := range task.Rows {
			if lvl, ok := report.RowRiskSummary[r.DocID]; ok {
				r.RiskLevel = lvl
			}
		}
	}

	if err := p.store.Put(ctx, scope, task); err != nil {
		return nil, fmt.Errorf("persist matrix task: %w", err)
	}
	return task.Clone(), nil
}

// GetMatrix fetches a cloned snapshot of a stored matrix task strictly inside ctx's tenant scope.
func (p *Plugin) GetMatrix(ctx context.Context, matrixID string) (*MatrixTask, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateMatrixID(matrixID); err != nil {
		return nil, err
	}
	task, ok := p.store.Get(ctx, scope, matrixID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrMatrixNotFound, matrixID)
	}
	return task, nil
}

// CompareAndAuditMatrix executes cross-document comparison and red-line checks and saves the audit.
func (p *Plugin) CompareAndAuditMatrix(ctx context.Context, in CompareAndAuditInput) (*AuditReport, error) {
	return p.compareAndAuditMatrix(ctx, in, true)
}

func (p *Plugin) compareAndAuditMatrix(ctx context.Context, in CompareAndAuditInput, persist bool) (*AuditReport, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateMatrixID(in.MatrixID); err != nil {
		return nil, err
	}
	task, ok := p.store.Get(ctx, scope, in.MatrixID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrMatrixNotFound, in.MatrixID)
	}
	report := CompareAndAudit(task, in, p.currentOutlierZThreshold(), p.now())
	if persist {
		if err := p.store.SaveAudit(ctx, scope, in.MatrixID, report); err != nil {
			return nil, err
		}
	}
	return report.Clone(), nil
}

// UpdateMatrixCell updates a single extracted cell and persists the change strictly inside ctx's tenant scope.
func (p *Plugin) UpdateMatrixCell(ctx context.Context, in UpdateCellInput) (*CellValue, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateMatrixID(in.MatrixID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.DocID) == "" {
		return nil, errors.New("doc_id is required")
	}
	if strings.TrimSpace(in.ColumnKey) == "" {
		return nil, errors.New("column_key is required")
	}
	return p.store.UpdateCell(ctx, scope, in)
}

// ExportMatrixTask exports a stored matrix to CSV (UTF-8 BOM), JSON, or Markdown strictly inside ctx's tenant scope.
func (p *Plugin) ExportMatrixTask(ctx context.Context, in ExportInput) (*ExportResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateMatrixID(in.MatrixID); err != nil {
		return nil, err
	}
	task, ok := p.store.Get(ctx, scope, in.MatrixID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrMatrixNotFound, in.MatrixID)
	}
	return ExportMatrix(task, in)
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}
	if idx := strings.IndexByte(rawPath, '?'); idx >= 0 {
		rawPath = rawPath[:idx]
	}

	// 1. Static embedded Tone UI SPA served at /apps/ext-matrix-extractor/*
	if rawPath == "/apps/ext-matrix-extractor" || strings.HasPrefix(rawPath, "/apps/ext-matrix-extractor/") {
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

	// 2. Strip host route prefix `/api/v1/ext/routes/ext-matrix-extractor` before dispatching API routes.
	stripped := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-matrix-extractor")
	cleanPath := "/" + strings.Trim(strings.TrimSpace(stripped), "/")
	if cleanPath == "/" {
		cleanPath = "/healthz"
	}

	if cleanPath == "/healthz" && method == http.MethodGet {
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":      true,
			"state":        "ready",
			"slug":         p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       AppMatrixSchemaName,
			"storage_mode": p.store.StorageMode(),
			"task_count":   p.store.Count(),
		}), nil
	}

	if cleanPath == "/mobile/summary" {
		if method != http.MethodGet {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		q, _ := url.ParseQuery(req.Query)
		return p.handleMobileSummary(ctx, req.Principal, q), nil
	}

	if cleanPath == "/settings" {
		if method == http.MethodGet {
			if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
				return httpErrorResponse(err), nil
			}
			if _, err := appstorekit.RequireTenant(req.Principal); err != nil {
				return httpErrorResponse(err), nil
			}
			p.settingsMu.RLock()
			resp := map[string]any{
				"max_workers":         p.cfg.MaxWorkers,
				"max_documents":       p.cfg.MaxDocuments,
				"max_tasks":           p.cfg.MaxTasks,
				"outlier_z_threshold": p.cfg.OutlierZThreshold,
			}
			p.settingsMu.RUnlock()
			return wireclient.JSONResponse(http.StatusOK, resp), nil
		}
		if method == http.MethodPut || method == http.MethodPatch {
			if err := appstorekit.RequireAdminAccess(req.Principal, "space:admin"); err != nil {
				return httpErrorResponse(err), nil
			}
			if _, err := appstorekit.RequireTenant(req.Principal); err != nil {
				return httpErrorResponse(err), nil
			}
			var in struct {
				MaxWorkers        *int     `json:"max_workers,omitempty"`
				MaxDocuments      *int     `json:"max_documents,omitempty"`
				OutlierZThreshold *float64 `json:"outlier_z_threshold,omitempty"`
			}
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid settings request body"}), nil
			}
			p.settingsMu.Lock()
			if in.MaxWorkers != nil {
				if *in.MaxWorkers < 1 || *in.MaxWorkers > 32 {
					p.settingsMu.Unlock()
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "max_workers must be between 1 and 32"}), nil
				}
				p.cfg.MaxWorkers = *in.MaxWorkers
			}
			if in.MaxDocuments != nil {
				if *in.MaxDocuments < 1 || *in.MaxDocuments > 2000 {
					p.settingsMu.Unlock()
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "max_documents must be between 1 and 2000"}), nil
				}
				p.cfg.MaxDocuments = *in.MaxDocuments
			}
			if in.OutlierZThreshold != nil {
				if *in.OutlierZThreshold < 0.5 || *in.OutlierZThreshold > 5.0 {
					p.settingsMu.Unlock()
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "outlier_z_threshold must be between 0.5 and 5.0"}), nil
				}
				p.cfg.OutlierZThreshold = *in.OutlierZThreshold
			}
			resp := map[string]any{
				"max_workers":         p.cfg.MaxWorkers,
				"max_documents":       p.cfg.MaxDocuments,
				"max_tasks":           p.cfg.MaxTasks,
				"outlier_z_threshold": p.cfg.OutlierZThreshold,
			}
			p.settingsMu.Unlock()
			return wireclient.JSONResponse(http.StatusOK, resp), nil
		}
		return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
	}

	if cleanPath == "/matrices" && method == http.MethodGet {
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return httpErrorResponse(err), nil
		}
		tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"matrices": p.store.List(tenantCtx, scope),
		}), nil
	}

	if cleanPath == "/matrices" && method == http.MethodPost {
		if err := appstorekit.RequireWriteAccess(req.Principal, "space:write"); err != nil {
			return httpErrorResponse(err), nil
		}
		tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return httpErrorResponse(err), nil
		}
		var in CreateAndExtractInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid matrix extraction request body"}), nil
		}
		task, err := p.CreateAndExtract(tenantCtx, in)
		if err != nil {
			return httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusCreated, task), nil
	}

	if strings.HasPrefix(cleanPath, "/matrices/") {
		rest := strings.TrimPrefix(cleanPath, "/matrices/")
		parts := strings.Split(rest, "/")
		matrixID := parts[0]
		if err := validateMatrixID(matrixID); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
		}

		// GET /matrices/{id}
		if len(parts) == 1 && method == http.MethodGet {
			if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
				return httpErrorResponse(err), nil
			}
			tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return httpErrorResponse(err), nil
			}
			task, err := p.GetMatrix(tenantCtx, matrixID)
			if err != nil {
				return httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, task), nil
		}

		// PATCH /matrices/{id}/cells
		if len(parts) == 2 && parts[1] == "cells" && method == http.MethodPatch {
			if err := appstorekit.RequireWriteAccess(req.Principal, "space:write"); err != nil {
				return httpErrorResponse(err), nil
			}
			tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return httpErrorResponse(err), nil
			}
			var in UpdateCellInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid cell update request body"}), nil
			}
			in.MatrixID = matrixID
			if strings.TrimSpace(in.EditedBy) == "" {
				in.EditedBy = req.Principal.UserID
			}
			cell, err := p.UpdateMatrixCell(tenantCtx, in)
			if err != nil {
				return httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, cell), nil
		}

		// GET/POST /matrices/{id}/audit
		if len(parts) == 2 && parts[1] == "audit" {
			if method == http.MethodGet {
				if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
					return httpErrorResponse(err), nil
				}
				tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
				if err != nil {
					return httpErrorResponse(err), nil
				}
				task, err := p.GetMatrix(tenantCtx, matrixID)
				if err != nil {
					return httpErrorResponse(err), nil
				}
				if task.LastAudit != nil {
					return wireclient.JSONResponse(http.StatusOK, task.LastAudit), nil
				}
				persist := appstorekit.RequireWriteAccess(req.Principal, "space:write") == nil
				report, err := p.compareAndAuditMatrix(tenantCtx, CompareAndAuditInput{MatrixID: matrixID}, persist)
				if err != nil {
					return httpErrorResponse(err), nil
				}
				return wireclient.JSONResponse(http.StatusOK, report), nil
			}
			if method == http.MethodPost {
				if err := appstorekit.RequireWriteAccess(req.Principal, "space:write"); err != nil {
					return httpErrorResponse(err), nil
				}
				tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
				if err != nil {
					return httpErrorResponse(err), nil
				}
				var in CompareAndAuditInput
				if len(req.Body) > 0 {
					if err := json.Unmarshal(req.Body, &in); err != nil {
						return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid audit request body"}), nil
					}
				}
				in.MatrixID = matrixID
				report, err := p.CompareAndAuditMatrix(tenantCtx, in)
				if err != nil {
					return httpErrorResponse(err), nil
				}
				return wireclient.JSONResponse(http.StatusOK, report), nil
			}
		}

		// GET /matrices/{id}/export?format=csv|json|markdown&include_provenance=true|false&include_audit=true|false
		if len(parts) == 2 && parts[1] == "export" && method == http.MethodGet {
			if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
				return httpErrorResponse(err), nil
			}
			tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return httpErrorResponse(err), nil
			}
			vals, _ := url.ParseQuery(req.Query)
			in := ExportInput{
				MatrixID: matrixID,
				Format:   vals.Get("format"),
				Filename: vals.Get("filename"),
			}
			if rawProv := strings.TrimSpace(vals.Get("include_provenance")); rawProv != "" {
				b := strings.EqualFold(rawProv, "true") || rawProv == "1"
				in.IncludeProvenance = &b
			}
			if rawAudit := strings.TrimSpace(vals.Get("include_audit")); rawAudit != "" {
				b := strings.EqualFold(rawAudit, "true") || rawAudit == "1"
				in.IncludeAudit = &b
			}
			res, err := p.ExportMatrixTask(tenantCtx, in)
			if err != nil {
				return httpErrorResponse(err), nil
			}
			out := wireclient.JSONResponse(http.StatusOK, res)
			out.Headers["X-Export-Filename"] = res.Filename
			out.Headers["X-Export-Mime-Type"] = res.MimeType
			return out, nil
		}
	}

	return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
}

func httpErrorResponse(err error) wireclient.HTTPInvokeResult {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, appstorekit.ErrUnauthenticated):
		status = http.StatusUnauthorized
	case errors.Is(err, appstorekit.ErrForbidden),
		errors.Is(err, appstorekit.ErrPublicChannelWriteDenied),
		errors.Is(err, appstorekit.ErrMissingTenantScope):
		status = http.StatusForbidden
	case errors.Is(err, ErrMatrixNotFound), errors.Is(err, ErrRowNotFound), errors.Is(err, ErrColumnNotFound):
		status = http.StatusNotFound
	}
	return wireclient.JSONResponse(status, map[string]string{"error": err.Error()})
}

func generateMatrixID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("mtx_%d", time.Now().UnixNano())
	}
	return "mtx_" + hex.EncodeToString(b[:])
}

func scrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	out = reDSNSecret.ReplaceAllString(out, "${1}[REDACTED]${3}")
	out = reAuthSecret.ReplaceAllString(out, "${1}${2} [REDACTED]")
	out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	return out
}
