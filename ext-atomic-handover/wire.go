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

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const (
	internalTransparentHeader = "X-ExtHandover-Wire-Body"
	staticAppPrefix           = "/apps/ext-atomic-handover"
	routeAPIPrefix            = "/api/v1/ext/routes/ext-atomic-handover"
)

// --- Transparent HTTP Transport Adapter (rewrites X-ExtHandover-Wire-Body into body_text/body_base64 on wire) ---

func (p *Plugin) wrapDialer(cfg Config) func(ctx context.Context) (wireclient.Transport, error) {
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

// --- HTTP Invoke Router (`/apps/ext-atomic-handover/*` + `/api/v1/ext/routes/ext-atomic-handover/*`) ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Static read-only embedded Tone UI assets served at /apps/ext-atomic-handover/*
	if rawPath == staticAppPrefix || strings.HasPrefix(rawPath, staticAppPrefix+"/") {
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

	// 2. Normalize API path (host may strip /api/v1/ext/routes/ext-atomic-handover; accept both).
	cleanPath := strings.TrimPrefix(rawPath, routeAPIPrefix)
	cleanPath = "/" + strings.TrimLeft(cleanPath, "/")
	cleanPath = strings.TrimRight(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	q, _ := url.ParseQuery(req.Query)

	switch {
	case cleanPath == "/healthz" && method == http.MethodGet:
		var st StoreStats
		if scope, err := appstorekit.RequireTenant(req.Principal); err == nil {
			if err := appstorekit.RequireReadAccess(req.Principal); err == nil {
				st = p.store.Stats(ctx, scope)
			}
		}
		cfg := p.engine.snapshotConfig()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":                    true,
			"state":                      "ready",
			"plugin":                     p.cfg.Slug,
			"version":                    p.cfg.Version,
			"schema":                     AppHandoverSchemaName,
			"storage_mode":               p.store.Mode(),
			"stats":                      st,
			"high_value_threshold_cents": cfg.HighValueThresholdCents,
			"max_assets_per_plan":        cfg.MaxAssetsPerPlan,
			"max_playbook_todos":         cfg.MaxPlaybookTodos,
		}), nil

	case cleanPath == "/mobile/summary" && method == http.MethodGet:
		return p.handleMobileSummary(ctx, req.Principal, req.Query), nil

	case cleanPath == "/config" && method == http.MethodGet:
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		if _, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal); err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		cfg := p.engine.snapshotConfig()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"high_value_threshold_cents": cfg.HighValueThresholdCents,
			"max_assets_per_plan":        cfg.MaxAssetsPerPlan,
			"max_playbook_todos":         cfg.MaxPlaybookTodos,
		}), nil

	case cleanPath == "/config" && (method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch):
		if err := appstorekit.RequireAdminAccess(req.Principal); err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		if _, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal); err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		var patch HandoverConfigPatch
		if err := json.Unmarshal(req.Body, &patch); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid config payload"}), nil
		}
		updated, err := p.engine.UpdateConfig(patch)
		if err != nil {
			return p.httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"high_value_threshold_cents": updated.HighValueThresholdCents,
			"max_assets_per_plan":        updated.MaxAssetsPerPlan,
			"max_playbook_todos":         updated.MaxPlaybookTodos,
		}), nil

	case cleanPath == "/plans" && method == http.MethodGet:
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		res, err := p.engine.GetAuditReport(txCtx, AuditReportRequest{})
		if err != nil {
			return p.httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, res), nil

	case cleanPath == "/plans" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		txCtx = withHandoverPrincipal(txCtx, req.Principal)
		var in CreatePlanRequest
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid handover plan payload"}), nil
		}
		if in.CreatedBy == "" && req.Principal.UserID != "" {
			in.CreatedBy = req.Principal.UserID
		}
		plan, err := p.engine.CreatePlan(txCtx, in)
		if err != nil {
			return p.httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusCreated, plan), nil

	case cleanPath == "/playbooks" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		var in PlaybookRequest
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid playbook payload"}), nil
		}
		res, err := p.engine.GeneratePlaybook(txCtx, in)
		if err != nil {
			return p.httpErrorResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, res), nil

	case strings.HasPrefix(cleanPath, "/assets/") && method == http.MethodGet:
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return handoverAuthErrorResponse(err), nil
		}
		assetID := strings.TrimPrefix(cleanPath, "/assets/")
		if assetID == "" || strings.Contains(assetID, "/") || strings.Contains(assetID, "..") {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid asset_id"}), nil
		}
		asset, ok := p.store.GetAsset(txCtx, scope, assetID)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, asset), nil

	case strings.HasPrefix(cleanPath, "/plans/"):
		rest := strings.TrimPrefix(cleanPath, "/plans/")
		parts := strings.Split(rest, "/")
		planID := strings.TrimSpace(parts[0])
		if planID == "" || strings.Contains(planID, "..") {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid plan_id"}), nil
		}
		switch {
		// GET /plans/{id}
		case len(parts) == 1 && method == http.MethodGet:
			if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			res, err := p.engine.GetAuditReport(txCtx, AuditReportRequest{PlanID: planID})
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil

		// POST /plans/{id}/execute
		case len(parts) == 2 && parts[1] == "execute" && method == http.MethodPost:
			if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			txCtx = withHandoverPrincipal(txCtx, req.Principal)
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
			res, err := p.engine.ExecutePlan(txCtx, in)
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil

		// POST /plans/{id}/rollback
		case len(parts) == 2 && parts[1] == "rollback" && method == http.MethodPost:
			if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			txCtx = withHandoverPrincipal(txCtx, req.Principal)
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
			res, err := p.engine.RollbackPlan(txCtx, in)
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil

		// GET /plans/{id}/playbook (returns cached playbook or compiles on demand; ?refresh=1 forces recompile)
		case len(parts) == 2 && parts[1] == "playbook" && method == http.MethodGet:
			if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			plan, ok := p.store.GetPlan(txCtx, scope, planID)
			if !ok {
				return p.httpErrorResponse(ErrPlanNotFound), nil
			}
			refresh := strings.EqualFold(q.Get("refresh"), "1") || strings.EqualFold(q.Get("refresh"), "true")
			if refresh {
				if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
					return handoverAuthErrorResponse(err), nil
				}
			}
			if plan.Playbook != nil && !refresh {
				return wireclient.JSONResponse(http.StatusOK, plan.Playbook), nil
			}
			topLimit, _ := strconv.Atoi(q.Get("top_todo_limit"))
			pb, err := p.engine.GeneratePlaybook(txCtx, PlaybookRequest{
				PlanID:        planID,
				ReferenceDate: q.Get("reference_date"),
				TopTodoLimit:  topLimit,
			})
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, pb), nil

		// POST /plans/{id}/playbook (compile/enrich playbook bound to plan_id)
		case len(parts) == 2 && parts[1] == "playbook" && method == http.MethodPost:
			if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			var in PlaybookRequest
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid playbook payload"}), nil
				}
			}
			in.PlanID = planID
			pb, err := p.engine.GeneratePlaybook(txCtx, in)
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, pb), nil

		// GET /plans/{id}/audit
		case len(parts) == 2 && parts[1] == "audit" && method == http.MethodGet:
			if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			txCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return handoverAuthErrorResponse(err), nil
			}
			verify := true
			if rawVerify := strings.TrimSpace(q.Get("verify_chain")); rawVerify != "" {
				if b, err := strconv.ParseBool(rawVerify); err == nil {
					verify = b
				}
			}
			res, err := p.engine.GetAuditReport(txCtx, AuditReportRequest{
				PlanID:      planID,
				VerifyChain: &verify,
			})
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil
		}
	}

	return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
}

// --- Ontology Wire Provider (`ontology.query`, `ontology.get`, `ontology.mutate`) ---

func resolveHandoverOntologyTenant(ctx context.Context, principal extsdk.Principal, spaceID, spaceSlug string) (context.Context, extsdk.Principal, appstorekit.TenantScope, error) {
	p := principal
	sp := strings.TrimSpace(spaceID)
	if sp == "" {
		sp = strings.TrimSpace(spaceSlug)
	}
	if p.SpaceSlug == "" && sp != "" {
		p.SpaceSlug = sp
	}
	if err := appstorekit.RequireReadAccess(p); err != nil {
		return ctx, p, appstorekit.TenantScope{}, err
	}
	txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, p)
	if err != nil {
		return ctx, p, appstorekit.TenantScope{}, err
	}
	return txCtx, p, scope, nil
}

func (p *Plugin) handleOntologyQuery(ctx context.Context, req extsdk.OntologyQueryRequest) (*extsdk.OntologyQueryResponse, error) {
	txCtx, _, scope, err := resolveHandoverOntologyTenant(ctx, req.Principal, req.SpaceID, req.SpaceSlug)
	if err != nil {
		return nil, err
	}

	var records []extsdk.WireOntologyRecord
	switch req.ResourceType {
	case "plan":
		for _, item := range p.store.ListPlans(txCtx, scope) {
			if full, ok := p.store.GetPlan(txCtx, scope, item.PlanID); ok {
				records = append(records, planToWireRecord(scope, full))
			}
		}

	case "live_asset":
		for _, a := range p.store.ListAssets(txCtx, scope) {
			records = append(records, liveAssetToWireRecord(scope, a))
		}

	case "playbook":
		for _, item := range p.store.ListPlans(txCtx, scope) {
			if full, ok := p.store.GetPlan(txCtx, scope, item.PlanID); ok && full.Playbook != nil {
				records = append(records, playbookToWireRecord(scope, full.Playbook))
			}
		}

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType),
		}
	}

	filtered := filterHandoverWireRecords(records, req.Filters)
	sortHandoverWireRecords(filtered, req.Sort)
	total := len(filtered)
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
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
	txCtx, _, scope, err := resolveHandoverOntologyTenant(ctx, req.Principal, req.SpaceID, req.SpaceSlug)
	if err != nil {
		return nil, err
	}

	switch req.ResourceType {
	case "plan":
		full, ok := p.store.GetPlan(txCtx, scope, req.ObjectID)
		if !ok {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := planToWireRecord(scope, full)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil

	case "live_asset":
		a, ok := p.store.GetAsset(txCtx, scope, req.ObjectID)
		if !ok {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := liveAssetToWireRecord(scope, *a)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil

	case "playbook":
		for _, item := range p.store.ListPlans(txCtx, scope) {
			if full, ok := p.store.GetPlan(txCtx, scope, item.PlanID); ok && full.Playbook != nil {
				if full.Playbook.PlaybookID == req.ObjectID || full.PlanID == req.ObjectID {
					rec := playbookToWireRecord(scope, full.Playbook)
					return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
				}
			}
		}
		return &extsdk.OntologyGetResponse{Found: false}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType),
		}
	}
}

func (p *Plugin) handleOntologyMutate(ctx context.Context, req extsdk.OntologyMutateRequest) (*extsdk.OntologyMutateResponse, error) {
	txCtx, principal, scope, err := resolveHandoverOntologyTenant(ctx, req.Principal, req.SpaceID, req.SpaceSlug)
	if err != nil {
		return nil, err
	}
	if err := appstorekit.RequireWriteAccess(principal); err != nil {
		return nil, err
	}

	if req.ResourceType == "plan" {
		switch req.Operation {
		case extsdk.OntologyMutateCreate:
			raw, err := json.Marshal(req.Patch)
			if err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
			var in CreatePlanRequest
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
			if in.CreatedBy == "" {
				in.CreatedBy = principal.UserID
			}
			plan, err := p.engine.CreatePlan(txCtx, in)
			if err != nil {
				return nil, err
			}
			rec := planToWireRecord(scope, plan)
			return &extsdk.OntologyMutateResponse{ObjectID: plan.PlanID, Record: &rec}, nil

		case extsdk.OntologyMutateUpdate:
			targetStatus, _ := req.Patch["status"].(string)
			switch PlanStatus(strings.TrimSpace(targetStatus)) {
			case PlanStatusExecuted:
				note, _ := req.Patch["note"].(string)
				_, err := p.engine.ExecutePlan(txCtx, ExecutePlanRequest{
					PlanID:         req.ObjectID,
					Executor:       principal.UserID,
					IdempotencyKey: req.IdempotencyKey,
					Note:           note,
				})
				if err != nil {
					return nil, err
				}
				full, _ := p.store.GetPlan(txCtx, scope, req.ObjectID)
				rec := planToWireRecord(scope, full)
				return &extsdk.OntologyMutateResponse{ObjectID: req.ObjectID, Record: &rec}, nil

			case PlanStatusRolledBack:
				reason, _ := req.Patch["reason"].(string)
				_, err := p.engine.RollbackPlan(txCtx, RollbackPlanRequest{
					PlanID:         req.ObjectID,
					Operator:       principal.UserID,
					Reason:         reason,
					IdempotencyKey: req.IdempotencyKey,
				})
				if err != nil {
					return nil, err
				}
				full, _ := p.store.GetPlan(txCtx, scope, req.ObjectID)
				rec := planToWireRecord(scope, full)
				return &extsdk.OntologyMutateResponse{ObjectID: req.ObjectID, Record: &rec}, nil
			}
		}
	}

	return nil, &wireclient.RPCError{
		Code:    wireclient.CodeInvalidParams,
		Message: fmt.Sprintf("unsupported ontology.mutate %s on %s", req.Operation, req.ResourceType),
	}
}

func planToWireRecord(scope appstorekit.TenantScope, plan *HandoverPlan) extsdk.WireOntologyRecord {
	u := plan.UpdatedAt.UTC()
	return extsdk.WireOntologyRecord{
		ID:         plan.PlanID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-atomic-handover/plan/%s", scope.SpaceID, plan.PlanID),
		Properties: map[string]any{
			"plan_id":            plan.PlanID,
			"handover_type":      string(plan.HandoverType),
			"status":             string(plan.Status),
			"from_employee_id":   plan.FromEmployee.ID,
			"from_employee_name": plan.FromEmployee.Name,
			"to_employee_id":     plan.ToEmployee.ID,
			"to_employee_name":   plan.ToEmployee.Name,
			"created_by":         plan.CreatedBy,
			"reason":             plan.Reason,
			"effective_date":     plan.EffectiveDate,
			"total_assets":       plan.Summary.TotalAssets,
			"blocker_count":      plan.Summary.BlockerCount,
			"warning_count":      plan.Summary.WarningCount,
			"plan_hash":          plan.PlanHash,
		},
		UpdatedAt: &u,
	}
}

func liveAssetToWireRecord(scope appstorekit.TenantScope, a LiveAssetState) extsdk.WireOntologyRecord {
	u := a.UpdatedAt.UTC()
	return extsdk.WireOntologyRecord{
		ID:         a.AssetID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-atomic-handover/live_asset/%s", scope.SpaceID, a.AssetID),
		Properties: map[string]any{
			"asset_id":         a.AssetID,
			"asset_type":       string(a.AssetType),
			"title":            a.Title,
			"current_owner_id": a.CurrentOwnerID,
			"status":           a.Status,
			"customer_id":      a.CustomerID,
			"customer_name":    a.CustomerName,
			"amount_cents":     a.AmountCents,
			"currency":         a.Currency,
			"last_plan_id":     a.LastPlanID,
		},
		UpdatedAt: &u,
	}
}

func playbookToWireRecord(scope appstorekit.TenantScope, pb *PlaybookResult) extsdk.WireOntologyRecord {
	u := pb.GeneratedAt.UTC()
	return extsdk.WireOntologyRecord{
		ID:         pb.PlaybookID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-atomic-handover/playbook/%s", scope.SpaceID, pb.PlaybookID),
		Properties: map[string]any{
			"playbook_id":         pb.PlaybookID,
			"plan_id":             pb.PlanID,
			"reference_date":      pb.ReferenceDate,
			"customer_count":      pb.CustomerCount,
			"total_sources_cited": pb.TotalSourcesCited,
			"content_sha256":      pb.ContentSHA256,
		},
		UpdatedAt: &u,
	}
}

func filterHandoverWireRecords(records []extsdk.WireOntologyRecord, filters []extsdk.WireOntologyFilter) []extsdk.WireOntologyRecord {
	if len(filters) == 0 {
		return records
	}
	out := make([]extsdk.WireOntologyRecord, 0, len(records))
	for _, rec := range records {
		matched := true
		for _, f := range filters {
			if !matchHandoverWireFilter(rec.Properties[f.Property], f.Op, f.Value) {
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

func matchHandoverWireFilter(actual any, op string, expected any) bool {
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

func sortHandoverWireRecords(records []extsdk.WireOntologyRecord, sorts []extsdk.WireOntologySort) {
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
