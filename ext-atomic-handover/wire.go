package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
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

func (p *Plugin) handleWireHTTP(_ context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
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
		st := p.store.Stats()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":                    true,
			"state":                      "ready",
			"plugin":                     p.cfg.Slug,
			"version":                    p.cfg.Version,
			"schema":                     AppHandoverSchemaName,
			"storage_mode":               p.store.Mode(),
			"stats":                      st,
			"high_value_threshold_cents": p.cfg.HighValueThresholdCents,
			"max_assets_per_plan":        p.cfg.MaxAssetsPerPlan,
			"max_playbook_todos":         p.cfg.MaxPlaybookTodos,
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
		if assetID == "" || strings.Contains(assetID, "/") || strings.Contains(assetID, "..") {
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
		if planID == "" || strings.Contains(planID, "..") {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid plan_id"}), nil
		}
		switch {
		// GET /plans/{id}
		case len(parts) == 1 && method == http.MethodGet:
			res, err := p.engine.GetAuditReport(AuditReportRequest{PlanID: planID})
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, res), nil

		// POST /plans/{id}/execute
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

		// POST /plans/{id}/rollback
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

		// GET /plans/{id}/playbook (returns cached playbook or compiles on demand; ?refresh=1 forces recompile)
		case len(parts) == 2 && parts[1] == "playbook" && method == http.MethodGet:
			plan, ok := p.store.GetPlan(planID)
			if !ok {
				return p.httpErrorResponse(ErrPlanNotFound), nil
			}
			refresh := strings.EqualFold(q.Get("refresh"), "1") || strings.EqualFold(q.Get("refresh"), "true")
			if plan.Playbook != nil && !refresh {
				return wireclient.JSONResponse(http.StatusOK, plan.Playbook), nil
			}
			topLimit, _ := strconv.Atoi(q.Get("top_todo_limit"))
			pb, err := p.engine.GeneratePlaybook(PlaybookRequest{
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
			var in PlaybookRequest
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid playbook payload"}), nil
				}
			}
			in.PlanID = planID
			pb, err := p.engine.GeneratePlaybook(in)
			if err != nil {
				return p.httpErrorResponse(err), nil
			}
			return wireclient.JSONResponse(http.StatusOK, pb), nil

		// GET /plans/{id}/audit
		case len(parts) == 2 && parts[1] == "audit" && method == http.MethodGet:
			verify := true
			if rawVerify := strings.TrimSpace(q.Get("verify_chain")); rawVerify != "" {
				if b, err := strconv.ParseBool(rawVerify); err == nil {
					verify = b
				}
			}
			res, err := p.engine.GetAuditReport(AuditReportRequest{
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
