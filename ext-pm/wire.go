package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/fdbase/plugins/internal/wireenv"
)

const internalTransparentHeader = "X-ExtPM-Wire-Body"

// PluginConfig configures the ext-pm sidecar wire plugin.
type PluginConfig struct {
	Slug              string
	Version           string
	Transport         string
	Endpoint          string
	SocketPath        string
	Token             string
	HeartbeatInterval time.Duration
	Store             Store
	Events            EventPublisher
	Approvals         ApprovalClient
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin wires ext-pm domain logic into the FDBase ext/wire v2 protocol.
type Plugin struct {
	cfg      PluginConfig
	manifest *extsdk.ManifestV2
	service  *Service
	client   *wireclient.Client
}

// NewPlugin initializes ext-pm with all Wire v2 handlers (HTTP, static assets, Ontology wire_provider,
// MCP Tools, Search, ResourceResolver, EventDeliver, ApprovalDecided, SpaceLifecycle).
func NewPlugin(cfg PluginConfig) (*Plugin, error) {
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = DefaultPluginSlug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = DefaultPluginVersion
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = wireenv.InferTransport(cfg.Endpoint, cfg.SocketPath, wireenv.TransportReverseWS)
	}
	manifest, err := extsdk.ParseManifestV2(embeddedManifestJSON)
	if err != nil {
		return nil, fmt.Errorf("parse embedded ext-pm manifest: %w", err)
	}
	store := cfg.Store
	if store == nil {
		store = NewMemStore()
	}

	p := &Plugin{
		cfg:      cfg,
		manifest: manifest,
	}

	clientCfg := wireclient.Config{
		Slug:              cfg.Slug,
		Version:           cfg.Version,
		Transport:         cfg.Transport,
		Endpoint:          cfg.Endpoint,
		SocketPath:        cfg.SocketPath,
		Token:             cfg.Token,
		Manifest:          manifest,
		SearchProvider:    cfg.Slug,
		ResourceProviders: []string{"ext:" + cfg.Slug, cfg.Slug},
		Metadata: map[string]string{
			"openapi_path": "/openapi.json",
		},
		Capabilities: []string{
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			wireclient.MethodHTTPInvoke,
			"http.assets",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodSearchQuery,
			wireclient.MethodResourceResolve,
			wireclient.MethodEventDeliver,
			wireclient.MethodOntologyQuery,
			wireclient.MethodOntologyGet,
			wireclient.MethodOntologyMutate,
			wireclient.MethodApprovalDecided,
			wireclient.MethodSpaceLifecycle,
		},
		HeartbeatInterval: cfg.HeartbeatInterval,
		Reconnect:         cfg.Dialer == nil,
		Dialer:            p.wrapDialer(cfg),
	}
	client := wireclient.New(clientCfg)
	p.client = client

	events := cfg.Events
	if events == nil {
		events = client
	}
	approvals := cfg.Approvals
	if approvals == nil {
		approvals = client
	}
	p.service = NewService(store, events, approvals)

	client.
		HandleHealth(p.handleHealth).
		HandleHTTP(p.handleWireHTTP).
		HandleTools(p.toolSpecs(), p.handleToolInvoke).
		HandleSearch(cfg.Slug, p.handleSearch).
		HandleResource([]string{"ext:" + cfg.Slug, cfg.Slug}, p.handleResolveResource).
		HandleEvent(p.service.HandleDomainEvent).
		HandleOntologyQuery(p.handleOntologyQuery).
		HandleOntologyGet(p.handleOntologyGet).
		HandleOntologyMutate(p.handleOntologyMutate).
		HandleApprovalDecided(p.service.HandleApprovalDecided).
		HandleSpaceLifecycle(p.service.HandleSpaceLifecycle)

	return p, nil
}

// Client returns the underlying wireclient.Client (useful for unit tests and Dispatch).
func (p *Plugin) Client() *wireclient.Client { return p.client }

// Service returns the underlying PM domain Service.
func (p *Plugin) Service() *Service { return p.service }

// Run connects to the FDBase host and serves until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error { return p.client.Run(ctx) }

// Close shuts down the wire client and backing store.
func (p *Plugin) Close() error {
	var err error
	if p.client != nil {
		err = p.client.Close()
	}
	if p.service != nil && p.service.store != nil {
		p.service.store.Close()
	}
	return err
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-pm ready",
		CheckedAt: time.Now().UTC(),
		Details: map[string]string{
			"slug":    p.cfg.Slug,
			"version": p.cfg.Version,
			"schema":  AppPMSchemaName,
		},
	}
}

// --- Transparent HTTP Transport Adapter (rewrites X-ExtPM-Wire-Body into body_text/body_base64 on wire) ---

func (p *Plugin) wrapDialer(cfg PluginConfig) func(ctx context.Context) (wireclient.Transport, error) {
	return func(ctx context.Context) (wireclient.Transport, error) {
		var (
			tr  wireclient.Transport
			err error
		)
		if cfg.Dialer != nil {
			tr, err = cfg.Dialer(ctx)
		} else {
			switch cfg.Transport {
			case string(extsdk.TransportUnixSocket):
				tr, err = wireclient.DialUDS(ctx, cfg.SocketPath, wireclient.DefaultMaxFrameBytes, wireclient.DefaultReadTimeout)
			case string(extsdk.TransportStreamableHTTP):
				tr, err = wireclient.DialHTTPStream(ctx, cfg.Endpoint, cfg.Token, wireclient.DefaultMaxFrameBytes)
			default:
				tr, err = wireclient.DialWS(ctx, cfg.Endpoint, cfg.Token, wireclient.DefaultMaxFrameBytes)
			}
		}
		if err != nil {
			return nil, err
		}
		return &transparentHTTPTransport{Transport: tr}, nil
	}
}

type transparentHTTPTransport struct {
	wireclient.Transport
}

func (t *transparentHTTPTransport) WriteFrame(ctx context.Context, payload []byte) error {
	rewritten := rewriteTransparentHTTPFrame(payload)
	return t.Transport.WriteFrame(ctx, rewritten)
}

func rewriteTransparentHTTPFrame(payload []byte) []byte {
	if !strings.Contains(string(payload), internalTransparentHeader) {
		return payload
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		return payload
	}
	resRaw, ok := frame["result"]
	if !ok || len(resRaw) == 0 {
		return payload
	}
	var res struct {
		StatusCode int               `json:"status_code"`
		Headers    map[string]string `json:"headers,omitempty"`
		Body       json.RawMessage   `json:"body,omitempty"`
	}
	if err := json.Unmarshal(resRaw, &res); err != nil {
		return payload
	}
	mode := res.Headers[internalTransparentHeader]
	if mode != "text" && mode != "base64" {
		return payload
	}
	var strVal string
	if err := json.Unmarshal(res.Body, &strVal); err != nil {
		return payload
	}
	hdrs := make(map[string]string, len(res.Headers))
	for k, v := range res.Headers {
		if k == internalTransparentHeader {
			continue
		}
		hdrs[k] = v
	}
	outRes := struct {
		StatusCode int               `json:"status_code"`
		Headers    map[string]string `json:"headers,omitempty"`
		BodyBase64 string            `json:"body_base64,omitempty"`
		BodyText   string            `json:"body_text,omitempty"`
	}{
		StatusCode: res.StatusCode,
		Headers:    hdrs,
	}
	if mode == "base64" {
		outRes.BodyBase64 = strVal
	} else {
		outRes.BodyText = strVal
	}
	newRes, err := json.Marshal(outRes)
	if err != nil {
		return payload
	}
	frame["result"] = newRes
	out, err := json.Marshal(frame)
	if err != nil {
		return payload
	}
	return out
}

func transparentTextResponse(status int, contentType, text string, extraHeaders map[string]string) wireclient.HTTPInvokeResult {
	hdrs := map[string]string{
		"Content-Type":            contentType,
		internalTransparentHeader: "text",
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	encoded, _ := json.Marshal(text)
	return wireclient.HTTPInvokeResult{
		StatusCode: status,
		Headers:    hdrs,
		Body:       encoded,
	}
}

func transparentBytesResponse(status int, contentType string, data []byte, extraHeaders map[string]string) wireclient.HTTPInvokeResult {
	hdrs := map[string]string{
		"Content-Type":            contentType,
		internalTransparentHeader: "base64",
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	encoded, _ := json.Marshal(base64.StdEncoding.EncodeToString(data))
	return wireclient.HTTPInvokeResult{
		StatusCode: status,
		Headers:    hdrs,
		Body:       encoded,
	}
}

func errorJSONResponse(err error) wireclient.HTTPInvokeResult {
	status, code, msg := httpStatusForError(err)
	return wireclient.JSONResponse(status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
}

// --- HTTP Invoke Router (`/api/v1/ext/routes/ext-pm/*` + `/apps/ext-pm/*`) ---

func withPMTenantContext(ctx context.Context, principal extsdk.Principal, overrideSpace string) context.Context {
	ctx = extsdk.WithPrincipal(ctx, principal)
	scope := appstorekit.ExtractTenant(principal)
	if scope.OrgID == "" {
		scope.OrgID = effectiveOrgID(principal)
	}
	if s := strings.TrimSpace(overrideSpace); s != "" {
		scope.SpaceID = s
	} else if scope.SpaceID == "" {
		scope.SpaceID = effectiveSpaceID(principal, "")
	}
	if !scope.IsEmpty() {
		ctx = appstorekit.WithTenant(ctx, scope)
	}
	return ctx
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	ctx = withPMTenantContext(ctx, req.Principal, "")
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Static read-only frontend assets served at /apps/ext-pm/*
	if rawPath == "/apps/ext-pm" || strings.HasPrefix(rawPath, "/apps/ext-pm/") {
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

	// Normalize API path (host strips /api/v1/ext/routes/ext-pm, but accept both).
	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-pm")
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	cleanPath = strings.TrimSuffix(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	q, _ := url.ParseQuery(req.Query)
	segs := splitPathSegments(cleanPath)

	// Public operational endpoints.
	if cleanPath == "/healthz" && method == http.MethodGet {
		return wireclient.JSONResponse(http.StatusOK, p.handleHealth(ctx)), nil
	}
	if cleanPath == "/openapi.json" && method == http.MethodGet {
		return wireclient.JSONResponse(http.StatusOK, buildPMOpenAPISpec()), nil
	}

	principal := req.Principal

	// Route dispatch.
	switch {
	// --- Mobile Native L1 Tone IR Endpoints ---
	case len(segs) == 2 && segs[0] == "mobile" && segs[1] == "summary":
		if method != http.MethodGet {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		return p.handleMobileSummary(ctx, principal, q), nil

	case len(segs) == 2 && segs[0] == "mobile" && segs[1] == "milestones":
		if method != http.MethodGet {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		return p.handleMobileMilestones(ctx, principal, q), nil

	// --- Boards ---
	case len(segs) == 1 && segs[0] == "boards":
		if method == http.MethodGet {
			boards, err := p.service.ListBoards(ctx, principal, q.Get("space_id"))
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"boards": boards}), nil
		}
		if method == http.MethodPost {
			var in CreateBoardInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			b, err := p.service.CreateBoard(ctx, principal, in)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusCreated, b), nil
		}

	case len(segs) == 2 && segs[0] == "boards":
		boardID := segs[1]
		switch method {
		case http.MethodGet:
			b, err := p.service.GetBoard(ctx, principal, boardID)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, b), nil
		case http.MethodPatch:
			var in UpdateBoardInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			b, err := p.service.UpdateBoard(ctx, principal, boardID, in)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, b), nil
		case http.MethodDelete:
			expVer, _ := strconv.Atoi(q.Get("expected_version"))
			if err := p.service.DeleteBoard(ctx, principal, boardID, expVer); err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]bool{"deleted": true}), nil
		}

	case len(segs) == 4 && segs[0] == "boards" && segs[2] == "members":
		boardID, userID := segs[1], segs[3]
		if method == http.MethodPut {
			var body struct {
				Role string `json:"role"`
			}
			_ = json.Unmarshal(req.Body, &body)
			if body.Role == "" {
				body.Role = "contributor"
			}
			b, err := p.service.SetBoardMember(ctx, principal, boardID, userID, body.Role)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, b), nil
		}
		if method == http.MethodDelete {
			b, err := p.service.SetBoardMember(ctx, principal, boardID, userID, "")
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, b), nil
		}

	// --- Board Sub-Resources: Cycles, Milestones, Timeline, ICS, Risk ---
	case len(segs) == 3 && segs[0] == "boards" && segs[2] == "cycles":
		boardID := segs[1]
		if method == http.MethodGet {
			list, err := p.service.ListCycles(ctx, principal, boardID)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"cycles": list}), nil
		}
		if method == http.MethodPost {
			var in CreateCycleInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			c, err := p.service.CreateCycle(ctx, principal, boardID, in)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusCreated, c), nil
		}

	case len(segs) == 3 && segs[0] == "cycles" && segs[2] == "start" && method == http.MethodPost:
		c, err := p.service.StartCycle(ctx, principal, segs[1])
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, c), nil

	case len(segs) == 3 && segs[0] == "cycles" && segs[2] == "complete" && method == http.MethodPost:
		var body struct {
			RolloverToCycleID string `json:"rollover_to_cycle_id"`
		}
		if len(req.Body) > 0 {
			_ = json.Unmarshal(req.Body, &body)
		}
		c, rolled, err := p.service.CompleteCycle(ctx, principal, segs[1], body.RolloverToCycleID)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"cycle": c, "rolled_over": rolled}), nil

	case len(segs) == 3 && segs[0] == "boards" && segs[2] == "milestones":
		boardID := segs[1]
		if method == http.MethodGet {
			list, err := p.service.ListMilestones(ctx, principal, boardID)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"milestones": list}), nil
		}
		if method == http.MethodPost {
			var in CreateMilestoneInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			m, err := p.service.CreateMilestone(ctx, principal, boardID, in)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusCreated, m), nil
		}

	case len(segs) == 2 && segs[0] == "milestones" && method == http.MethodPatch:
		var in UpdateMilestoneInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return errorJSONResponse(ErrInvalidInput), nil
		}
		m, err := p.service.UpdateMilestone(ctx, principal, segs[1], in)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, m), nil

	case len(segs) == 3 && segs[0] == "boards" && segs[2] == "timeline" && method == http.MethodGet:
		tl, err := p.service.GetBoardTimeline(ctx, principal, segs[1])
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, tl), nil

	case len(segs) == 3 && segs[0] == "boards" && segs[2] == "calendar.ics" && method == http.MethodGet:
		ics, err := p.service.ExportBoardICS(ctx, principal, segs[1])
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return transparentTextResponse(http.StatusOK, "text/calendar; charset=utf-8", ics, map[string]string{
			"Content-Disposition": fmt.Sprintf(`attachment; filename="board-%s.ics"`, segs[1]),
		}), nil

	case len(segs) == 3 && segs[0] == "boards" && segs[2] == "risk-scan" && method == http.MethodPost:
		days, _ := strconv.Atoi(q.Get("window_days"))
		snap, err := p.service.ScanBoardRisks(ctx, principal, segs[1], days)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, snap), nil

	case len(segs) == 3 && segs[0] == "boards" && segs[2] == "risk-snapshots" && method == http.MethodGet:
		if _, err := p.service.requireBoardRead(ctx, principal, segs[1]); err != nil {
			return errorJSONResponse(err), nil
		}
		snaps, err := p.service.store.ListRiskSnapshots(ctx, segs[1], 10)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"risk_snapshots": snaps}), nil

	case len(segs) == 4 && segs[0] == "boards" && segs[2] == "dependencies" && method == http.MethodDelete:
		if err := p.service.DeleteDependency(ctx, principal, segs[1], segs[3]); err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]bool{"deleted": true}), nil

	// --- Work Items ---
	case len(segs) == 1 && segs[0] == "items":
		if method == http.MethodGet {
			limit, _ := strconv.Atoi(q.Get("limit"))
			offset, _ := strconv.Atoi(q.Get("offset"))
			items, err := p.service.ListWorkItems(ctx, principal, WorkItemFilter{
				SpaceID:        q.Get("space_id"),
				BoardID:        q.Get("board_id"),
				CycleID:        q.Get("cycle_id"),
				MilestoneID:    q.Get("milestone_id"),
				ParentID:       q.Get("parent_id"),
				StatusCategory: q.Get("status"),
				Priority:       q.Get("priority"),
				Kind:           q.Get("kind"),
				AssigneeID:     q.Get("assignee_id"),
				Query:          q.Get("q"),
				Limit:          limit,
				Offset:         offset,
			})
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"items": items}), nil
		}
		if method == http.MethodPost {
			var in CreateWorkItemInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			if in.IdempotencyKey == "" {
				for k, v := range req.Headers {
					if strings.EqualFold(k, "Idempotency-Key") {
						in.IdempotencyKey = strings.TrimSpace(v)
						break
					}
				}
			}
			it, err := p.service.CreateWorkItem(ctx, principal, in)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusCreated, it), nil
		}

	case len(segs) == 2 && segs[0] == "items":
		itemID := segs[1]
		switch method {
		case http.MethodGet:
			it, err := p.service.GetWorkItem(ctx, principal, itemID)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, it), nil
		case http.MethodPatch:
			var in UpdateWorkItemInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			it, err := p.service.UpdateWorkItem(ctx, principal, itemID, in)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, it), nil
		case http.MethodDelete:
			expVer, _ := strconv.Atoi(q.Get("expected_version"))
			appr, err := p.service.DeleteWorkItem(ctx, principal, itemID, expVer)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			if appr != nil {
				return wireclient.JSONResponse(http.StatusAccepted, map[string]any{
					"pending_approval": true,
					"approval_id":      appr.ApprovalID,
					"proposal":         appr,
				}), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]bool{"deleted": true}), nil
		}

	case len(segs) == 3 && segs[0] == "items" && segs[2] == "transition" && method == http.MethodPost:
		var body struct {
			StatusCategory  string `json:"status_category"`
			ExpectedVersion int    `json:"expected_version"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return errorJSONResponse(ErrInvalidInput), nil
		}
		it, err := p.service.TransitionWorkItem(ctx, principal, segs[1], body.StatusCategory, body.ExpectedVersion)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, it), nil

	case len(segs) == 3 && segs[0] == "items" && segs[2] == "reorder" && method == http.MethodPost:
		var body struct {
			RankLex         string  `json:"rank_lex"`
			StatusCategory  *string `json:"status_category,omitempty"`
			ExpectedVersion int     `json:"expected_version"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return errorJSONResponse(ErrInvalidInput), nil
		}
		it, err := p.service.UpdateWorkItem(ctx, principal, segs[1], UpdateWorkItemInput{
			ExpectedVersion: body.ExpectedVersion,
			RankLex:         &body.RankLex,
			StatusCategory:  body.StatusCategory,
		})
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, it), nil

	case len(segs) == 3 && segs[0] == "items" && segs[2] == "dependencies":
		itemID := segs[1]
		if method == http.MethodGet {
			it, err := p.service.GetWorkItem(ctx, principal, itemID)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			deps, err := p.service.ListDependencies(ctx, principal, it.BoardID)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			rel := make([]Dependency, 0)
			for _, d := range deps {
				if d.FromItemID == itemID || d.ToItemID == itemID {
					rel = append(rel, d)
				}
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"dependencies": rel}), nil
		}
		if method == http.MethodPost {
			var in CreateDependencyInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			if in.FromItemID == "" {
				in.FromItemID = itemID
			}
			dep, err := p.service.CreateDependency(ctx, principal, in)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusCreated, dep), nil
		}

	case len(segs) == 3 && segs[0] == "items" && segs[2] == "comments":
		itemID := segs[1]
		if method == http.MethodGet {
			list, err := p.service.ListComments(ctx, principal, itemID)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"comments": list}), nil
		}
		if method == http.MethodPost {
			var body struct {
				BodyMD string `json:"body_md"`
			}
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			c, err := p.service.CreateComment(ctx, principal, itemID, body.BodyMD)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusCreated, c), nil
		}

	case len(segs) == 3 && segs[0] == "items" && segs[2] == "activities" && method == http.MethodGet:
		if _, err := p.service.GetWorkItem(ctx, principal, segs[1]); err != nil {
			return errorJSONResponse(err), nil
		}
		acts, err := p.service.store.ListActivities(ctx, "", segs[1], 50)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"activities": acts}), nil

	// --- Reschedule Proposals (HITL) ---
	case ((len(segs) == 2 && segs[0] == "reschedule" && segs[1] == "propose") ||
		(len(segs) == 3 && (segs[0] == "items" || segs[0] == "milestones") && segs[2] == "propose-reschedule")) && method == http.MethodPost:
		var in ProposeRescheduleInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return errorJSONResponse(ErrInvalidInput), nil
		}
		if len(segs) == 3 {
			in.TargetID = segs[1]
			if segs[0] == "milestones" {
				in.TargetType = "milestone"
			} else {
				in.TargetType = "work_item"
			}
		}
		rec, err := p.service.ProposeReschedule(ctx, principal, in)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusAccepted, rec), nil

	// --- Intake Triage Inbox ---
	case len(segs) == 1 && segs[0] == "intake":
		if method == http.MethodGet {
			list, err := p.service.ListIntakeItems(ctx, principal, q.Get("board_id"), q.Get("status"))
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"intake_items": list}), nil
		}
		if method == http.MethodPost {
			var in CreateIntakeInput
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return errorJSONResponse(ErrInvalidInput), nil
			}
			item, err := p.service.CreateIntakeItem(ctx, principal, in)
			if err != nil {
				return errorJSONResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusCreated, item), nil
		}

	case len(segs) == 3 && segs[0] == "intake" && segs[2] == "accept" && method == http.MethodPost:
		var overrides CreateWorkItemInput
		if len(req.Body) > 0 {
			_ = json.Unmarshal(req.Body, &overrides)
		}
		item, intake, err := p.service.AcceptIntakeItem(ctx, principal, segs[1], overrides)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"work_item": item, "intake_item": intake}), nil

	case len(segs) == 3 && segs[0] == "intake" && segs[2] == "merge" && method == http.MethodPost:
		var body struct {
			TargetItemID string `json:"target_item_id"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return errorJSONResponse(ErrInvalidInput), nil
		}
		item, intake, err := p.service.MergeIntakeItem(ctx, principal, segs[1], body.TargetItemID)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"work_item": item, "intake_item": intake}), nil

	case len(segs) == 3 && segs[0] == "intake" && segs[2] == "dismiss" && method == http.MethodPost:
		intake, err := p.service.DismissIntakeItem(ctx, principal, segs[1])
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, intake), nil

	// --- Personal & Portfolio Views ---
	case len(segs) == 1 && segs[0] == "my-work" && method == http.MethodGet:
		res, err := p.service.GetMyWork(ctx, principal)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, res), nil

	case len(segs) == 1 && segs[0] == "portfolio" && method == http.MethodGet:
		res, err := p.service.GetPortfolio(ctx, principal)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, res), nil

	// --- Mode 4 External Migration & Redirect Lookup ---
	case len(segs) == 2 && segs[0] == "migrate" && segs[1] == "dry-run" && method == http.MethodPost:
		var in ExternalMigrationRequest
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return errorJSONResponse(ErrInvalidInput), nil
		}
		res, err := p.service.DryRunExternalMigration(ctx, principal, in)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, res), nil

	case len(segs) == 2 && segs[0] == "migrate" && segs[1] == "commit" && method == http.MethodPost:
		var in ExternalMigrationRequest
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return errorJSONResponse(ErrInvalidInput), nil
		}
		res, err := p.service.CommitExternalMigration(ctx, principal, in)
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, res), nil

	case len(segs) == 2 && segs[0] == "external-links" && segs[1] == "resolve" && method == http.MethodGet:
		link, err := p.service.ResolveExternalLink(ctx, principal, q.Get("source_system"), q.Get("external_key"))
		if err != nil {
			return errorJSONResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, link), nil
	}

	return wireclient.JSONResponse(http.StatusNotFound, map[string]any{
		"error": map[string]string{
			"code":    "PM_ROUTE_NOT_FOUND",
			"message": "未找到对应的项目管理接口",
		},
	}), nil
}

// --- Ontology Wire Provider (`ontology.query`, `ontology.get`, `ontology.mutate`) ---

func (p *Plugin) handleOntologyQuery(ctx context.Context, req extsdk.OntologyQueryRequest) (*extsdk.OntologyQueryResponse, error) {
	spaceID := req.SpaceID
	if spaceID == "" {
		spaceID = req.SpaceSlug
	}
	ctx = withPMTenantContext(ctx, req.Principal, spaceID)
	var records []extsdk.WireOntologyRecord

	switch req.ResourceType {
	case "board":
		boards, err := p.service.ListBoards(ctx, req.Principal, spaceID)
		if err != nil {
			return nil, err
		}
		for _, b := range boards {
			records = append(records, boardToWireRecord(b))
		}
	case "cycle":
		boards, err := p.service.ListBoards(ctx, req.Principal, spaceID)
		if err != nil {
			return nil, err
		}
		for _, b := range boards {
			cycles, _ := p.service.ListCycles(ctx, req.Principal, b.ID)
			for _, c := range cycles {
				records = append(records, cycleToWireRecord(c))
			}
		}
	case "milestone":
		boards, err := p.service.ListBoards(ctx, req.Principal, spaceID)
		if err != nil {
			return nil, err
		}
		for _, b := range boards {
			msList, _ := p.service.ListMilestones(ctx, req.Principal, b.ID)
			for _, m := range msList {
				records = append(records, milestoneToWireRecord(m))
			}
		}
	case "work_item":
		items, err := p.service.ListWorkItems(ctx, req.Principal, WorkItemFilter{SpaceID: spaceID})
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			records = append(records, workItemToWireRecord(it))
		}
	case "comment":
		boards, err := p.service.ListBoards(ctx, req.Principal, spaceID)
		if err != nil {
			return nil, err
		}
		for _, b := range boards {
			cmts, _ := p.service.store.ListBoardComments(ctx, b.ID)
			for _, c := range cmts {
				records = append(records, commentToWireRecord(c))
			}
		}
	case "intake_item":
		list, err := p.service.ListIntakeItems(ctx, req.Principal, "", "")
		if err != nil {
			return nil, err
		}
		for _, in := range list {
			if spaceID != "" && in.SpaceID != spaceID {
				continue
			}
			records = append(records, intakeToWireRecord(in))
		}
	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType)}
	}

	filtered := filterWireRecords(records, req.Filters)
	sortWireRecords(filtered, req.Sort)
	total := len(filtered)
	offset := req.Offset
	if offset > len(filtered) {
		offset = len(filtered)
	}
	page := filtered[offset:]
	hasMore := false
	if req.Limit > 0 && len(page) > req.Limit {
		page = page[:req.Limit]
		hasMore = true
	}
	return &extsdk.OntologyQueryResponse{
		Records: page,
		Total:   total,
		HasMore: hasMore,
	}, nil
}

func (p *Plugin) handleOntologyGet(ctx context.Context, req extsdk.OntologyGetRequest) (*extsdk.OntologyGetResponse, error) {
	spaceID := req.SpaceID
	if spaceID == "" {
		spaceID = req.SpaceSlug
	}
	ctx = withPMTenantContext(ctx, req.Principal, spaceID)
	switch req.ResourceType {
	case "board":
		b, err := p.service.GetBoard(ctx, req.Principal, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := boardToWireRecord(*b)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "cycle":
		c, err := p.service.store.GetCycle(ctx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		if _, err := p.service.requireBoardRead(ctx, req.Principal, c.BoardID); err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := cycleToWireRecord(*c)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "milestone":
		m, err := p.service.store.GetMilestone(ctx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		if _, err := p.service.requireBoardRead(ctx, req.Principal, m.BoardID); err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := milestoneToWireRecord(*m)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "work_item":
		it, err := p.service.GetWorkItem(ctx, req.Principal, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := workItemToWireRecord(*it)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "comment":
		c, err := p.service.store.GetComment(ctx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		if _, err := p.service.requireBoardRead(ctx, req.Principal, c.BoardID); err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := commentToWireRecord(*c)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "intake_item":
		in, err := p.service.store.GetIntakeItem(ctx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		if _, err := p.service.requireBoardRead(ctx, req.Principal, in.BoardID); err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := intakeToWireRecord(*in)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType)}
	}
}

func (p *Plugin) handleOntologyMutate(ctx context.Context, req extsdk.OntologyMutateRequest) (*extsdk.OntologyMutateResponse, error) {
	spaceID := req.SpaceID
	if spaceID == "" {
		spaceID = req.SpaceSlug
	}
	ctx = withPMTenantContext(ctx, req.Principal, spaceID)
	switch req.ResourceType {
	case "work_item":
		switch req.Operation {
		case extsdk.OntologyMutateCreate:
			raw, _ := json.Marshal(req.Patch)
			var in CreateWorkItemInput
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
			in.IdempotencyKey = req.IdempotencyKey
			created, err := p.service.CreateWorkItem(ctx, req.Principal, in)
			if err != nil {
				return nil, err
			}
			rec := workItemToWireRecord(*created)
			return &extsdk.OntologyMutateResponse{Record: &rec, ObjectID: created.ID}, nil

		case extsdk.OntologyMutateUpdate:
			raw, _ := json.Marshal(req.Patch)
			var in UpdateWorkItemInput
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
			updated, err := p.service.UpdateWorkItem(ctx, req.Principal, req.ObjectID, in)
			if err != nil {
				return nil, err
			}
			rec := workItemToWireRecord(*updated)
			return &extsdk.OntologyMutateResponse{Record: &rec, ObjectID: updated.ID}, nil

		case extsdk.OntologyMutateDelete:
			appr, err := p.service.DeleteWorkItem(ctx, req.Principal, req.ObjectID, 0)
			if err != nil {
				return nil, err
			}
			if appr != nil {
				return &extsdk.OntologyMutateResponse{
					ObjectID: req.ObjectID,
					Deleted:  false,
					Output: map[string]any{
						"pending_approval": true,
						"approval_id":      appr.ApprovalID,
						"status":           appr.Status,
					},
				}, nil
			}
			return &extsdk.OntologyMutateResponse{ObjectID: req.ObjectID, Deleted: true}, nil
		}

	case "milestone":
		switch req.Operation {
		case extsdk.OntologyMutateUpdate:
			raw, _ := json.Marshal(req.Patch)
			var in UpdateMilestoneInput
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
			updated, err := p.service.UpdateMilestone(ctx, req.Principal, req.ObjectID, in)
			if err != nil {
				return nil, err
			}
			rec := milestoneToWireRecord(*updated)
			return &extsdk.OntologyMutateResponse{Record: &rec, ObjectID: updated.ID}, nil
		}

	case "board":
		if req.Operation == extsdk.OntologyMutateCreate {
			raw, _ := json.Marshal(req.Patch)
			var in CreateBoardInput
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
			created, err := p.service.CreateBoard(ctx, req.Principal, in)
			if err != nil {
				return nil, err
			}
			rec := boardToWireRecord(*created)
			return &extsdk.OntologyMutateResponse{Record: &rec, ObjectID: created.ID}, nil
		}
	}
	return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unsupported ontology.mutate %s on %s", req.Operation, req.ResourceType)}
}

// --- AI MCP Tools (`tool.list` / `tool.invoke`) ---

func (p *Plugin) toolSpecs() []extsdk.ToolSpec {
	return []extsdk.ToolSpec{
		{
			Name: "pm_list_boards", Title: "List PM Boards",
			Description: "List accessible project boards in the current space or organization.",
			PluginSlug:  p.cfg.Slug, RiskLevel: extsdk.RiskL0, ReadOnly: true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"space_id": map[string]any{"type": "string"},
			}},
		},
		{
			Name: "pm_list_work_items", Title: "Query PM Work Items",
			Description: "Query work items filtered by board, status, priority, assignee, or keyword.",
			PluginSlug:  p.cfg.Slug, RiskLevel: extsdk.RiskL0, ReadOnly: true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"board_id":    map[string]any{"type": "string"},
				"status":      map[string]any{"type": "string"},
				"priority":    map[string]any{"type": "string"},
				"assignee_id": map[string]any{"type": "string"},
				"query":       map[string]any{"type": "string"},
			}},
		},
		{
			Name: "pm_create_work_item", Title: "Create PM Work Item",
			Description: "Create a new work item on a project board.",
			PluginSlug:  p.cfg.Slug, RiskLevel: extsdk.RiskL1,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{"type": "object", "required": []string{"board_id", "title"}, "properties": map[string]any{
				"board_id":    map[string]any{"type": "string"},
				"title":       map[string]any{"type": "string"},
				"assignee_id": map[string]any{"type": "string"},
				"due_date":    map[string]any{"type": "string"},
				"priority":    map[string]any{"type": "string"},
			}},
		},
		{
			Name: "pm_create_intake", Title: "Add Draft to PM Triage Inbox",
			Description: "Add an AI-extracted or quick-captured action item into the human-reviewed PM inbox.",
			PluginSlug:  p.cfg.Slug, RiskLevel: extsdk.RiskL1,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{"type": "object", "required": []string{"board_id", "proposed_title"}, "properties": map[string]any{
				"board_id":       map[string]any{"type": "string"},
				"proposed_title": map[string]any{"type": "string"},
				"source_type":    map[string]any{"type": "string"},
				"source_uri":     map[string]any{"type": "string"},
			}},
		},
		{
			Name: "pm_scan_risks", Title: "Scan Project Schedule & DAG Risks",
			Description: "Scan a board's dependency DAG, critical path, blocked tasks, and at-risk milestones.",
			PluginSlug:  p.cfg.Slug, RiskLevel: extsdk.RiskL0, ReadOnly: true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{"type": "object", "required": []string{"board_id"}, "properties": map[string]any{
				"board_id": map[string]any{"type": "string"},
			}},
		},
		{
			Name: "pm_propose_reschedule", Title: "Propose Governed Reschedule (HITL)",
			Description: "Submit a work item or milestone reschedule proposal through FDBase L1 HITL Approvals.",
			PluginSlug:  p.cfg.Slug, RiskLevel: extsdk.RiskL2,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{"type": "object", "required": []string{"target_type", "target_id", "new_due_date", "reason"}, "properties": map[string]any{
				"target_type":  map[string]any{"type": "string"},
				"target_id":    map[string]any{"type": "string"},
				"new_due_date": map[string]any{"type": "string"},
				"reason":       map[string]any{"type": "string"},
			}},
		},
	}
}

func (p *Plugin) handleToolInvoke(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	// Enforce public #channel downgrade if signaled by host invocation metadata.
	principal := inv.Principal
	if extsdk.IsPublicChannelVisibility(inv.ConversationVisibility) && !principal.IsPublicChannelPrincipal() {
		principal = extsdk.DerivePublicChannelPrincipal(principal, inv.SpaceSlug, nil)
	}
	ctx = withPMTenantContext(ctx, principal, inv.SpaceSlug)
	marshalToolOK := func(summary string, data any) (*extsdk.ToolResult, error) {
		b, _ := json.Marshal(data)
		return &extsdk.ToolResult{Content: summary, Data: b}, nil
	}
	switch inv.ToolName {
	case "pm_list_boards":
		var args struct {
			SpaceID string `json:"space_id"`
		}
		_ = json.Unmarshal(inv.Arguments, &args)
		boards, err := p.service.ListBoards(ctx, principal, args.SpaceID)
		if err != nil {
			return &extsdk.ToolResult{IsError: true, Content: err.Error()}, nil
		}
		return marshalToolOK(fmt.Sprintf("找到 %d 个可访问的项目板", len(boards)), map[string]any{"boards": boards})

	case "pm_list_work_items":
		var args struct {
			BoardID    string `json:"board_id"`
			Status     string `json:"status"`
			Priority   string `json:"priority"`
			AssigneeID string `json:"assignee_id"`
			Query      string `json:"query"`
		}
		_ = json.Unmarshal(inv.Arguments, &args)
		items, err := p.service.ListWorkItems(ctx, principal, WorkItemFilter{
			BoardID: args.BoardID, StatusCategory: args.Status, Priority: args.Priority, AssigneeID: args.AssigneeID, Query: args.Query,
		})
		if err != nil {
			return &extsdk.ToolResult{IsError: true, Content: err.Error()}, nil
		}
		return marshalToolOK(fmt.Sprintf("找到 %d 条工作项", len(items)), map[string]any{"items": items})

	case "pm_create_work_item":
		var in CreateWorkItemInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return &extsdk.ToolResult{IsError: true, Content: "参数解析失败"}, nil
		}
		it, err := p.service.CreateWorkItem(ctx, principal, in)
		if err != nil {
			return &extsdk.ToolResult{IsError: true, Content: err.Error()}, nil
		}
		return marshalToolOK(fmt.Sprintf("已创建工作项 %s：%s", it.ItemKey, it.Title), it)

	case "pm_create_intake":
		var in CreateIntakeInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return &extsdk.ToolResult{IsError: true, Content: "参数解析失败"}, nil
		}
		if in.SourceType == "" {
			in.SourceType = "agent"
		}
		item, err := p.service.CreateIntakeItem(ctx, principal, in)
		if err != nil {
			return &extsdk.ToolResult{IsError: true, Content: err.Error()}, nil
		}
		return marshalToolOK(fmt.Sprintf("已写入待审草稿箱：%s", item.ProposedTitle), item)

	case "pm_scan_risks":
		var args struct {
			BoardID string `json:"board_id"`
		}
		_ = json.Unmarshal(inv.Arguments, &args)
		snap, err := p.service.ScanBoardRisks(ctx, principal, args.BoardID, 3)
		if err != nil {
			return &extsdk.ToolResult{IsError: true, Content: err.Error()}, nil
		}
		return marshalToolOK(snap.Summary, snap)

	case "pm_propose_reschedule":
		var in ProposeRescheduleInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return &extsdk.ToolResult{IsError: true, Content: "参数解析失败"}, nil
		}
		rec, err := p.service.ProposeReschedule(ctx, principal, in)
		if err != nil {
			return &extsdk.ToolResult{IsError: true, Content: err.Error()}, nil
		}
		b, _ := json.Marshal(rec)
		return &extsdk.ToolResult{
			Content:    fmt.Sprintf("已提交调期审批（%s）：%s", rec.ApprovalID, rec.Summary),
			Data:       b,
			NeedsHITL:  true,
			ApprovalID: rec.ApprovalID,
		}, nil
	}
	return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
}

// --- Federated Search & Resource Resolution ---

func (p *Plugin) handleSearch(ctx context.Context, principal extsdk.Principal, q extsdk.SearchQuery) (*extsdk.SearchResponse, error) {
	ctx = withPMTenantContext(ctx, principal, "")
	items, err := p.service.ListWorkItems(ctx, principal, WorkItemFilter{Query: q.Query, Limit: q.Limit})
	if err != nil {
		return nil, err
	}
	hits := make([]extsdk.SearchHit, 0, len(items))
	for _, it := range items {
		hits = append(hits, extsdk.SearchHit{
			URI:       fmt.Sprintf("fdb://%s/ext:ext-pm/item/%s", it.SpaceID, it.ID),
			Title:     fmt.Sprintf("%s %s", it.ItemKey, it.Title),
			Snippet:   it.DescriptionMD,
			Kind:      "item",
			Provider:  "ext:" + p.cfg.Slug,
			SpaceSlug: it.SpaceID,
			Score:     1.0,
			UpdatedAt: it.UpdatedAt,
		})
	}
	return &extsdk.SearchResponse{Hits: hits, TotalHint: len(hits)}, nil
}

func (p *Plugin) handleResolveResource(ctx context.Context, principal extsdk.Principal, rawURI string) (*extsdk.ResolvedResource, error) {
	u, err := extsdk.ParseURI(rawURI)
	if err != nil {
		return nil, err
	}
	ctx = withPMTenantContext(ctx, principal, u.Space)
	switch u.Kind {
	case "board":
		b, err := p.service.GetBoard(ctx, principal, u.ResourceID)
		if err != nil {
			return nil, err
		}
		return &extsdk.ResolvedResource{
			URI: rawURI, Title: b.Name, Kind: "board", Provider: u.Provider, SpaceSlug: b.SpaceID,
			Summary: b.Description, UpdatedAt: b.UpdatedAt,
		}, nil
	case "item":
		it, err := p.service.GetWorkItem(ctx, principal, u.ResourceID)
		if err != nil {
			return nil, err
		}
		return &extsdk.ResolvedResource{
			URI: rawURI, Title: fmt.Sprintf("%s %s", it.ItemKey, it.Title), Kind: "item", Provider: u.Provider, SpaceSlug: it.SpaceID,
			Summary: fmt.Sprintf("[%s / %s] %s", it.StatusCategory, it.Priority, it.Title), UpdatedAt: it.UpdatedAt,
		}, nil
	case "milestone":
		m, err := p.service.store.GetMilestone(ctx, u.ResourceID)
		if err != nil {
			return nil, err
		}
		if _, err := p.service.requireBoardRead(ctx, principal, m.BoardID); err != nil {
			return nil, err
		}
		return &extsdk.ResolvedResource{
			URI: rawURI, Title: m.Title, Kind: "milestone", Provider: u.Provider, SpaceSlug: m.SpaceID,
			Summary: fmt.Sprintf("目标日期 %s · 状态 %s", m.TargetDate, m.Status), UpdatedAt: m.UpdatedAt,
		}, nil
	case "intake":
		in, err := p.service.store.GetIntakeItem(ctx, u.ResourceID)
		if err != nil {
			return nil, err
		}
		if _, err := p.service.requireBoardRead(ctx, principal, in.BoardID); err != nil {
			return nil, err
		}
		return &extsdk.ResolvedResource{
			URI: rawURI, Title: in.ProposedTitle, Kind: "intake", Provider: u.Provider, SpaceSlug: in.SpaceID,
			Summary: fmt.Sprintf("来源 %s · 状态 %s", in.SourceType, in.Status), UpdatedAt: in.UpdatedAt,
		}, nil
	default:
		return nil, ErrNotFound
	}
}

// --- Ontology Record Converters & Filter/Sort Engine ---

func boardToWireRecord(b Board) extsdk.WireOntologyRecord {
	u := b.UpdatedAt
	props := map[string]any{
		"id":                  b.ID,
		"key_prefix":          b.KeyPrefix,
		"name":                b.Name,
		"status":              b.Status,
		"owner_id":            b.OwnerID,
		"department":          b.Department,
		"start_date":          b.StartDate,
		"target_date":         b.TargetDate,
		"progress_pct":        b.ProgressPct,
		"visibility":          b.Visibility,
		"context_project_uri": b.ContextProjectURI,
		"budget_cents":        nil,
		"actual_cost_cents":   nil,
	}
	if b.BudgetCents != nil {
		props["budget_cents"] = *b.BudgetCents
	}
	if b.ActualCostCents != nil {
		props["actual_cost_cents"] = *b.ActualCostCents
	}
	return extsdk.WireOntologyRecord{
		ID:         b.ID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-pm/board/%s", b.SpaceID, b.ID),
		Properties: props,
		UpdatedAt:  &u,
	}
}

func cycleToWireRecord(c Cycle) extsdk.WireOntologyRecord {
	u := c.UpdatedAt
	return extsdk.WireOntologyRecord{
		ID:         c.ID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-pm/cycle/%s", c.SpaceID, c.ID),
		Properties: map[string]any{
			"id": c.ID, "board_id": c.BoardID, "name": c.Name, "status": c.Status,
			"owner_id": c.OwnerID, "start_date": c.StartDate, "end_date": c.EndDate, "progress_pct": c.ProgressPct,
		},
		UpdatedAt: &u,
	}
}

func milestoneToWireRecord(m Milestone) extsdk.WireOntologyRecord {
	u := m.UpdatedAt
	return extsdk.WireOntologyRecord{
		ID:         m.ID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-pm/milestone/%s", m.SpaceID, m.ID),
		Properties: map[string]any{
			"id": m.ID, "board_id": m.BoardID, "title": m.Title, "status": m.Status,
			"target_date": m.TargetDate, "owner_id": m.OwnerID, "progress_pct": m.ProgressPct,
		},
		UpdatedAt: &u,
	}
}

func workItemToWireRecord(it WorkItem) extsdk.WireOntologyRecord {
	u := it.UpdatedAt
	props := map[string]any{
		"id":                  it.ID,
		"item_key":            it.ItemKey,
		"board_id":            it.BoardID,
		"cycle_id":            it.CycleID,
		"milestone_id":        it.MilestoneID,
		"parent_id":           it.ParentID,
		"kind":                it.Kind,
		"title":               it.Title,
		"status_category":     it.StatusCategory,
		"status_raw":          it.StatusRaw,
		"priority":            it.Priority,
		"assignee_id":         it.AssigneeID,
		"due_date":            it.DueDate,
		"hourly_cost_cents":   nil,
		"cost_cents":          nil,
		"internal_risk_note":  it.InternalRiskNote,
		"source_system":       it.SourceSystem,
		"source_pk":           it.SourcePK,
		"source_etag":         it.SourceETag,
		"context_project_uri": it.ContextProjectURI,
	}
	if it.HourlyCostCents != nil {
		props["hourly_cost_cents"] = *it.HourlyCostCents
	}
	if it.CostCents != nil {
		props["cost_cents"] = *it.CostCents
	}
	return extsdk.WireOntologyRecord{
		ID:         it.ID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-pm/item/%s", it.SpaceID, it.ID),
		Properties: props,
		UpdatedAt:  &u,
	}
}

func commentToWireRecord(c Comment) extsdk.WireOntologyRecord {
	u := c.UpdatedAt
	return extsdk.WireOntologyRecord{
		ID:         c.ID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-pm/comment/%s", c.SpaceID, c.ID),
		Properties: map[string]any{
			"id": c.ID, "board_id": c.BoardID, "item_id": c.ItemID, "author_id": c.AuthorID,
			"body_md": c.BodyMD, "source_comment_id": c.SourceCommentID,
		},
		UpdatedAt: &u,
	}
}

func intakeToWireRecord(in IntakeItem) extsdk.WireOntologyRecord {
	u := in.UpdatedAt
	return extsdk.WireOntologyRecord{
		ID:         in.ID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-pm/intake/%s", in.SpaceID, in.ID),
		Properties: map[string]any{
			"id": in.ID, "board_id": in.BoardID, "source_type": in.SourceType,
			"source_uri": in.SourceURI, "proposed_title": in.ProposedTitle,
			"status": in.Status, "confidence": in.Confidence, "target_item_id": in.TargetItemID,
		},
		UpdatedAt: &u,
	}
}

func filterWireRecords(records []extsdk.WireOntologyRecord, filters []extsdk.WireOntologyFilter) []extsdk.WireOntologyRecord {
	if len(filters) == 0 {
		return records
	}
	out := make([]extsdk.WireOntologyRecord, 0, len(records))
	for _, rec := range records {
		matched := true
		for _, f := range filters {
			if !matchWireFilter(rec.Properties[f.Property], f.Op, f.Value) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, rec)
		}
	}
	return out
}

func matchWireFilter(actual any, op string, expected any) bool {
	as := fmt.Sprint(actual)
	es := fmt.Sprint(expected)
	switch strings.ToLower(strings.TrimSpace(op)) {
	case "", "eq", "=":
		return as == es
	case "neq", "!=":
		return as != es
	case "gt", ">":
		return as > es
	case "gte", ">=":
		return as >= es
	case "lt", "<":
		return as < es
	case "lte", "<=":
		return as <= es
	case "contains":
		return strings.Contains(strings.ToLower(as), strings.ToLower(es))
	case "in":
		switch list := expected.(type) {
		case []any:
			for _, v := range list {
				if as == fmt.Sprint(v) {
					return true
				}
			}
		case []string:
			for _, v := range list {
				if as == v {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}

func sortWireRecords(records []extsdk.WireOntologyRecord, sorts []extsdk.WireOntologySort) {
	if len(sorts) == 0 || len(records) < 2 {
		return
	}
	sort.SliceStable(records, func(i, j int) bool {
		for _, sp := range sorts {
			a := fmt.Sprint(records[i].Properties[sp.Property])
			b := fmt.Sprint(records[j].Properties[sp.Property])
			if a == b {
				continue
			}
			if sp.Desc {
				return a > b
			}
			return a < b
		}
		return false
	})
}

func splitPathSegments(cleanPath string) []string {
	trimmed := strings.Trim(cleanPath, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func buildPMOpenAPISpec() map[string]any {
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":   "FDBase Official Project Management Plugin API (ext-pm)",
			"version": DefaultPluginVersion,
		},
		"paths": map[string]any{
			"/api/v1/ext/routes/ext-pm/boards":                   map[string]any{"get": map[string]any{"summary": "List boards"}, "post": map[string]any{"summary": "Create board"}},
			"/api/v1/ext/routes/ext-pm/mobile/summary":           map[string]any{"get": map[string]any{"summary": "Mobile L1 Tone IR project & work item summary"}},
			"/api/v1/ext/routes/ext-pm/mobile/milestones":        map[string]any{"get": map[string]any{"summary": "Mobile L1 Tone IR milestones timeline"}},
			"/api/v1/ext/routes/ext-pm/items":                    map[string]any{"get": map[string]any{"summary": "List work items"}, "post": map[string]any{"summary": "Create work item"}},
			"/api/v1/ext/routes/ext-pm/my-work":                  map[string]any{"get": map[string]any{"summary": "My Work focus, intake, and approvals"}},
			"/api/v1/ext/routes/ext-pm/portfolio":                map[string]any{"get": map[string]any{"summary": "Organization portfolio health"}},
			"/api/v1/ext/routes/ext-pm/intake":                   map[string]any{"get": map[string]any{"summary": "List triage inbox"}, "post": map[string]any{"summary": "Create intake draft"}},
			"/api/v1/ext/routes/ext-pm/boards/{id}/timeline":     map[string]any{"get": map[string]any{"summary": "Board Gantt timeline & critical path"}},
			"/api/v1/ext/routes/ext-pm/boards/{id}/calendar.ics": map[string]any{"get": map[string]any{"summary": "RFC 5545 calendar export"}},
			"/api/v1/ext/routes/ext-pm/migrate/dry-run":          map[string]any{"post": map[string]any{"summary": "Mode 4 migration dry-run"}},
			"/api/v1/ext/routes/ext-pm/migrate/commit":           map[string]any{"post": map[string]any{"summary": "Mode 4 migration commit"}},
		},
	}
}
