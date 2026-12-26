package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const internalTransparentHeader = "X-ExtCockpit-Wire-Body"

// wrapDialer installs transparentHTTPTransport so /apps/ext-ceo-cockpit/* static assets
// emit wire v2 body_text / body_base64 frames expected by FDBase host http_assets proxy.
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

// --- Ontology Wire Provider (`ontology.query`, `ontology.get`, `ontology.mutate`) ---

func resolveCockpitOntologyTenant(ctx context.Context, principal extsdk.Principal, spaceID, spaceSlug string) (context.Context, extsdk.Principal, appstorekit.TenantScope, error) {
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
	ctx, _, scope, err := resolveCockpitOntologyTenant(ctx, req.Principal, req.SpaceID, req.SpaceSlug)
	if err != nil {
		return nil, err
	}

	var records []extsdk.WireOntologyRecord
	switch req.ResourceType {
	case "brief_snapshot":
		briefs, err := p.store.ListBriefs(ctx, scope, 200)
		if err != nil {
			return nil, err
		}
		for _, b := range briefs {
			records = append(records, briefSummaryToWireRecord(scope, b))
		}

	case "analysis_run":
		runs, err := p.store.History(ctx, scope, 500)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			records = append(records, analysisRecordToWireRecord(scope, r))
		}

	case "settings":
		th, err := p.store.Thresholds(ctx, scope)
		if err != nil {
			return nil, err
		}
		records = append(records, settingsToWireRecord(scope, th, p.now().UTC()))

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType),
		}
	}

	filtered := filterCockpitWireRecords(records, req.Filters)
	sortCockpitWireRecords(filtered, req.Sort)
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
	ctx, _, scope, err := resolveCockpitOntologyTenant(ctx, req.Principal, req.SpaceID, req.SpaceSlug)
	if err != nil {
		return nil, err
	}

	switch req.ResourceType {
	case "brief_snapshot":
		briefs, err := p.store.ListBriefs(ctx, scope, 200)
		if err != nil {
			return nil, err
		}
		for _, b := range briefs {
			if b.ID == req.ObjectID {
				rec := briefSummaryToWireRecord(scope, b)
				return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
			}
		}
		return &extsdk.OntologyGetResponse{Found: false}, nil

	case "analysis_run":
		runs, err := p.store.History(ctx, scope, 500)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			if r.ID == req.ObjectID {
				rec := analysisRecordToWireRecord(scope, r)
				return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
			}
		}
		return &extsdk.OntologyGetResponse{Found: false}, nil

	case "settings":
		expectedID := tenantSettingsID(scope)
		if req.ObjectID != expectedID && req.ObjectID != "default" {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		th, err := p.store.Thresholds(ctx, scope)
		if err != nil {
			return nil, err
		}
		rec := settingsToWireRecord(scope, th, p.now().UTC())
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType),
		}
	}
}

func (p *Plugin) handleOntologyMutate(ctx context.Context, req extsdk.OntologyMutateRequest) (*extsdk.OntologyMutateResponse, error) {
	ctx, principal, scope, err := resolveCockpitOntologyTenant(ctx, req.Principal, req.SpaceID, req.SpaceSlug)
	if err != nil {
		return nil, err
	}
	if req.ResourceType == "settings" && req.Operation == extsdk.OntologyMutateUpdate {
		if err := appstorekit.RequireAdminAccess(principal); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(req.Patch)
		if err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
		}
		var patch ThresholdPatch
		if err := decodeStrictJSON(raw, &patch); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
		}
		updated, err := p.store.UpdateThresholds(ctx, scope, patch)
		if err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
		}
		rec := settingsToWireRecord(scope, updated, p.now().UTC())
		return &extsdk.OntologyMutateResponse{
			ObjectID: rec.ID,
			Record:   &rec,
		}, nil
	}
	return nil, &wireclient.RPCError{
		Code:    wireclient.CodeInvalidParams,
		Message: fmt.Sprintf("unsupported ontology.mutate %s on %s", req.Operation, req.ResourceType),
	}
}

func briefSummaryToWireRecord(scope appstorekit.TenantScope, b BriefSummary) extsdk.WireOntologyRecord {
	u := b.CreatedAt.UTC()
	return extsdk.WireOntologyRecord{
		ID:         b.ID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-ceo-cockpit/brief_snapshot/%s", scope.SpaceID, b.ID),
		Properties: map[string]any{
			"id":            b.ID,
			"as_of_date":    b.AsOfDate,
			"company_name":  b.CompanyName,
			"currency":      b.Currency,
			"health_signal": b.HealthSignal,
			"headline":      b.Headline,
			"created_at":    u.Format(time.RFC3339),
		},
		UpdatedAt: &u,
	}
}

func analysisRecordToWireRecord(scope appstorekit.TenantScope, r AnalysisRecord) extsdk.WireOntologyRecord {
	u := r.CreatedAt.UTC()
	return extsdk.WireOntologyRecord{
		ID:         r.ID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-ceo-cockpit/analysis_run/%s", scope.SpaceID, r.ID),
		Properties: map[string]any{
			"id":            r.ID,
			"tool_name":     r.ToolName,
			"as_of_date":    r.AsOfDate,
			"health_signal": r.HealthSignal,
			"summary":       r.Summary,
			"created_at":    u.Format(time.RFC3339),
		},
		UpdatedAt: &u,
	}
}

func settingsToWireRecord(scope appstorekit.TenantScope, th CockpitThresholds, now time.Time) extsdk.WireOntologyRecord {
	id := tenantSettingsID(scope)
	u := now.UTC()
	return extsdk.WireOntologyRecord{
		ID:         id,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-ceo-cockpit/settings/%s", scope.SpaceID, id),
		Properties: map[string]any{
			"id":                          id,
			"default_currency":            th.DefaultCurrency,
			"low_margin_threshold_bps":    th.LowMarginThresholdBps,
			"stagnant_days_threshold":     th.StagnantDaysThreshold,
			"high_risk_overdue_days":      th.HighRiskOverdueDays,
			"consecutive_loss_min_orders": th.ConsecutiveLossMinOrders,
			"max_history_records":         th.MaxHistoryRecords,
		},
		UpdatedAt: &u,
	}
}

func filterCockpitWireRecords(records []extsdk.WireOntologyRecord, filters []extsdk.WireOntologyFilter) []extsdk.WireOntologyRecord {
	if len(filters) == 0 {
		return records
	}
	out := make([]extsdk.WireOntologyRecord, 0, len(records))
	for _, rec := range records {
		matched := true
		for _, f := range filters {
			if !matchCockpitWireFilter(rec.Properties[f.Property], f.Op, f.Value) {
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

func matchCockpitWireFilter(actual any, op string, expected any) bool {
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

func sortCockpitWireRecords(records []extsdk.WireOntologyRecord, sorts []extsdk.WireOntologySort) {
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
