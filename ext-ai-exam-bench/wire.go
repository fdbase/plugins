package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const (
	internalTransparentHeader = "X-ExtExamBench-Wire-Body"
	staticAppPrefix           = "/apps/ext-ai-exam-bench"
	routeAPIPrefix            = "/api/v1/ext/routes/ext-ai-exam-bench"
)

// --- Transparent HTTP Transport Adapter (rewrites internal header into body_text/body_base64 on wire) ---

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

// --- HTTP Invoke Router (`/apps/ext-ai-exam-bench/*` + `/api/v1/ext/routes/ext-ai-exam-bench/*`) ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Embedded read-only Tone UI assets served at /apps/ext-ai-exam-bench/*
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

	// 2. Payload size guard on write endpoints
	if len(req.Body) > p.cfg.MaxPayloadBytes {
		return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{
			"error": fmt.Sprintf("request body exceeds max_payload_bytes (%d)", p.cfg.MaxPayloadBytes),
		}), nil
	}

	// 3. Normalize API route path (accept with or without /api/v1/ext/routes/ext-ai-exam-bench prefix)
	cleanPath := strings.TrimPrefix(rawPath, routeAPIPrefix)
	cleanPath = "/" + strings.TrimLeft(cleanPath, "/")
	cleanPath = strings.TrimRight(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	q, _ := url.ParseQuery(req.Query)

	if cleanPath == "/healthz" && method == http.MethodGet {
		suites, runs, passed, blocked, hold := p.store.Stats()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":      true,
			"state":        "ready",
			"plugin":       p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       AppExamBenchSchemaName,
			"storage_mode": p.store.Mode(),
			"suites":       suites,
			"runs":         runs,
			"passed":       passed,
			"blocked":      blocked,
			"hold":         hold,
		}), nil
	}

	if cleanPath == "/mobile/summary" && method == http.MethodGet {
		return p.handleMobileSummary(ctx, req.Principal, req.Query), nil
	}

	requireReadCtx := func() (context.Context, *wireclient.HTTPInvokeResult) {
		if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
			res := examAuthErrorResponse(err)
			return nil, &res
		}
		tctx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			res := examAuthErrorResponse(err)
			return nil, &res
		}
		return tctx, nil
	}
	requireWriteCtx := func() (context.Context, *wireclient.HTTPInvokeResult) {
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			res := examAuthErrorResponse(err)
			return nil, &res
		}
		tctx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			res := examAuthErrorResponse(err)
			return nil, &res
		}
		return tctx, nil
	}

	switch {
	case cleanPath == "/suites" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		suites, err := p.store.ListSuites(tctx)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"suites": suites,
			"total":  len(suites),
		}), nil

	case cleanPath == "/suites" && method == http.MethodPost:
		tctx, errRes := requireWriteCtx()
		if errRes != nil {
			return *errRes, nil
		}
		var in UpsertSuiteInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid suite payload"}), nil
		}
		if strings.TrimSpace(in.CreatedBy) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
			in.CreatedBy = req.Principal.UserID
		}
		suite, err := p.store.UpsertSuite(tctx, in)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusCreated, suite), nil

	case strings.HasPrefix(cleanPath, "/suites/") && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		suiteID := strings.TrimSpace(strings.TrimPrefix(cleanPath, "/suites/"))
		if suiteID == "" || strings.Contains(suiteID, "/") || strings.Contains(suiteID, "..") {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid suite_id"}), nil
		}
		suite, err := p.store.GetSuite(tctx, suiteID)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusOK, suite), nil

	case cleanPath == "/runs" && method == http.MethodGet:
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		out, err := p.store.ListRuns(tctx, ListRunsInput{
			SuiteID:       q.Get("suite_id"),
			Verdict:       q.Get("verdict"),
			CandidateName: q.Get("candidate_name"),
			Limit:         limit,
			Offset:        offset,
		})
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusOK, out), nil

	case cleanPath == "/runs" && method == http.MethodPost:
		tctx, errRes := requireWriteCtx()
		if errRes != nil {
			return *errRes, nil
		}
		var in RunExamInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid run_exam payload"}), nil
		}
		if strings.TrimSpace(in.Operator) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
			in.Operator = req.Principal.UserID
		}
		out, err := p.store.RunExam(tctx, in)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		status := http.StatusCreated
		if out.Idempotent {
			status = http.StatusOK
		}
		return wireclient.JSONResponse(status, out), nil

	case cleanPath == "/compare" && (method == http.MethodGet || method == http.MethodPost):
		tctx, errRes := requireReadCtx()
		if errRes != nil {
			return *errRes, nil
		}
		var in CompareRunsInput
		if method == http.MethodPost && len(req.Body) > 0 {
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid compare payload"}), nil
			}
		}
		if in.BaselineRunID == "" {
			in.BaselineRunID = q.Get("baseline_run_id")
		}
		if in.CandidateRunID == "" {
			in.CandidateRunID = q.Get("candidate_run_id")
		}
		cmp, err := p.store.CompareRuns(tctx, in)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusOK, cmp), nil

	case strings.HasPrefix(cleanPath, "/runs/"):
		rest := strings.TrimPrefix(cleanPath, "/runs/")
		parts := strings.Split(rest, "/")
		runID := strings.TrimSpace(parts[0])
		if runID == "" || strings.Contains(runID, "..") {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid run_id"}), nil
		}

		if len(parts) == 1 && method == http.MethodGet {
			tctx, errRes := requireReadCtx()
			if errRes != nil {
				return *errRes, nil
			}
			run, err := p.store.GetRun(tctx, runID)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			return wireclient.JSONResponse(http.StatusOK, run), nil
		}

		if len(parts) == 2 && parts[1] == "report" && method == http.MethodGet {
			tctx, errRes := requireReadCtx()
			if errRes != nil {
				return *errRes, nil
			}
			run, err := p.store.GetRun(tctx, runID)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			certs, _ := p.store.ListCertifications(tctx, run.ID)
			return wireclient.JSONResponse(http.StatusOK, GetReportOutput{
				Run:            run,
				ReportMarkdown: run.ReportMarkdown,
				Certifications: certs,
			}), nil
		}

		if len(parts) == 2 && parts[1] == "certify" && method == http.MethodPost {
			tctx, errRes := requireWriteCtx()
			if errRes != nil {
				return *errRes, nil
			}
			var in CertifyGateInput
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid certify payload"}), nil
				}
			}
			in.RunID = runID
			if strings.TrimSpace(in.CertifiedBy) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
				in.CertifiedBy = req.Principal.UserID
			}
			rec, err := p.store.CertifyGate(tctx, in)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			return wireclient.JSONResponse(http.StatusOK, rec), nil
		}
	}

	return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
}
