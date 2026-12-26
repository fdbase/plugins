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
)

const (
	internalTransparentHeader = "X-ExtCapture-Wire-Body"
	staticAppPrefix           = "/apps/ext-ambient-capture"
	routeAPIPrefix            = "/api/v1/ext/routes/ext-ambient-capture"
)

// --- Transparent HTTP Transport Adapter (rewrites X-ExtCapture-Wire-Body into body_text/body_base64 on wire) ---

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

// --- HTTP Invoke Router (`/apps/ext-ambient-capture/*` + `/api/v1/ext/routes/ext-ambient-capture/*`) ---

func (p *Plugin) handleWireHTTP(_ context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Static read-only embedded Tone UI assets served at /apps/ext-ambient-capture/*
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

	// 2. Normalize API path (host strips /api/v1/ext/routes/ext-ambient-capture, accept both).
	cleanPath := strings.TrimPrefix(rawPath, routeAPIPrefix)
	cleanPath = "/" + strings.TrimLeft(cleanPath, "/")
	cleanPath = strings.TrimRight(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	q, _ := url.ParseQuery(req.Query)

	switch {
	case cleanPath == "/healthz" && method == http.MethodGet:
		total, pending, confirmed, rejected := p.store.Stats()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":      true,
			"state":        "ready",
			"plugin":       p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       AppCaptureSchemaName,
			"storage_mode": p.store.Mode(),
			"total":        total,
			"pending":      pending,
			"confirmed":    confirmed,
			"rejected":     rejected,
		}), nil

	case cleanPath == "/mobile/summary":
		if method != http.MethodGet {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		return p.handleMobileSummary(req.Principal, req.Query), nil

	case cleanPath == "/ingest" && method == http.MethodPost:
		scope, err := authorizeCaptureWrite(req.Principal)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		var in IngestInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid ingest payload"}), nil
		}
		if len(in.RawText) > p.cfg.MaxInputBytes {
			return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{
				"error": fmt.Sprintf("raw_text exceeds max_input_bytes (%d)", p.cfg.MaxInputBytes),
			}), nil
		}
		if strings.TrimSpace(in.Owner) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
			in.Owner = req.Principal.UserID
		}
		out, err := p.store.Ingest(scope, in)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		status := http.StatusCreated
		if out.Idempotent {
			status = http.StatusOK
		}
		return wireclient.JSONResponse(status, out), nil

	case cleanPath == "/drafts" && method == http.MethodGet:
		scope, err := authorizeCaptureRead(req.Principal)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		out, err := p.store.List(scope, ListDraftsInput{
			Status:     q.Get("status"),
			Owner:      q.Get("owner"),
			SourceType: q.Get("source_type"),
			Customer:   q.Get("customer"),
			Limit:      limit,
			Offset:     offset,
		})
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusOK, out), nil

	case cleanPath == "/reports/weekly" && (method == http.MethodGet || method == http.MethodPost):
		scope, err := authorizeCaptureRead(req.Principal)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		var in WeeklyReportInput
		if method == http.MethodPost && len(req.Body) > 0 {
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid weekly report payload"}), nil
			}
		}
		if in.Week == "" {
			in.Week = q.Get("week")
		}
		if in.Date == "" {
			in.Date = q.Get("date")
		}
		if in.Owner == "" {
			in.Owner = q.Get("owner")
		}
		rep, err := p.store.WeeklyReport(scope, in)
		if err != nil {
			return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusOK, rep), nil

	case strings.HasPrefix(cleanPath, "/drafts/"):
		rest := strings.TrimPrefix(cleanPath, "/drafts/")
		parts := strings.Split(rest, "/")
		draftID := strings.TrimSpace(parts[0])
		if draftID == "" || strings.Contains(draftID, "..") {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid draft_id"}), nil
		}

		// GET /drafts/{id}
		if len(parts) == 1 && method == http.MethodGet {
			scope, err := authorizeCaptureRead(req.Principal)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			d, err := p.store.Get(scope, draftID)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			return wireclient.JSONResponse(http.StatusOK, d), nil
		}

		// PATCH /drafts/{id} — edit pending draft before confirmation & re-run redlines
		if len(parts) == 1 && method == http.MethodPatch {
			scope, err := authorizeCaptureWrite(req.Principal)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			var patch DraftPatch
			if err := json.Unmarshal(req.Body, &patch); err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid patch payload"}), nil
			}
			updated, err := p.store.Update(scope, draftID, &patch)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			return wireclient.JSONResponse(http.StatusOK, updated), nil
		}

		// POST /drafts/{id}/confirm
		if len(parts) == 2 && parts[1] == "confirm" && method == http.MethodPost {
			scope, err := authorizeCaptureWrite(req.Principal)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			var in ConfirmDraftInput
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid confirm payload"}), nil
				}
			}
			in.DraftID = draftID
			if strings.TrimSpace(in.ConfirmedBy) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
				in.ConfirmedBy = req.Principal.UserID
			}
			out, err := p.store.Confirm(scope, in)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			return wireclient.JSONResponse(http.StatusOK, out), nil
		}

		// POST /drafts/{id}/reject
		if len(parts) == 2 && parts[1] == "reject" && method == http.MethodPost {
			scope, err := authorizeCaptureWrite(req.Principal)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			var in RejectDraftInput
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid reject payload"}), nil
				}
			}
			in.DraftID = draftID
			if strings.TrimSpace(in.RejectedBy) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
				in.RejectedBy = req.Principal.UserID
			}
			out, err := p.store.Reject(scope, in)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			return wireclient.JSONResponse(http.StatusOK, out), nil
		}

		// GET or POST /drafts/{id}/quote
		if len(parts) == 2 && parts[1] == "quote" && (method == http.MethodGet || method == http.MethodPost) {
			scope, err := authorizeCaptureRead(req.Principal)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			var in RenderQuoteInput
			if method == http.MethodPost && len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid quote payload"}), nil
				}
			}
			in.DraftID = draftID
			if in.Language == "" {
				in.Language = q.Get("lang")
			}
			if in.CompanyName == "" {
				in.CompanyName = q.Get("company_name")
			}
			if in.CompanyNameZH == "" {
				in.CompanyNameZH = q.Get("company_name_zh")
			}
			if in.ValidDays == 0 {
				if vd, err := strconv.Atoi(q.Get("valid_days")); err == nil && vd > 0 {
					in.ValidDays = vd
				}
			}
			out, err := p.store.RenderQuote(scope, in)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL), nil
			}
			return wireclient.JSONResponse(http.StatusOK, out), nil
		}
	}

	return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
}
