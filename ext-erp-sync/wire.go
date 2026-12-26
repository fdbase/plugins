package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const internalTransparentHeader = "X-ExtERPSync-Wire-Body"

// wrapDialer wraps the underlying wire transport with transparentHTTPTransport so
// `/apps/ext-erp-sync/*` static assets emit `result.body_text` / `result.body_base64`
// frames expected by the FDBase host static asset proxy.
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

func splitPathSegments(cleanPath string) []string {
	trimmed := strings.Trim(cleanPath, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// --- Ontology Wire Provider (`ontology.query`, `ontology.get`, `ontology.mutate`) ---

func (p *Plugin) handleOntologyQuery(ctx context.Context, req extsdk.OntologyQueryRequest) (*extsdk.OntologyQueryResponse, error) {
	if err := checkAuth(req.Principal, false); err != nil {
		return nil, err
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
	if err != nil {
		return nil, err
	}

	var records []extsdk.WireOntologyRecord
	switch req.ResourceType {
	case "connection":
		conns, err := p.store.ListConnections(tenantCtx)
		if err != nil {
			return nil, err
		}
		for _, c := range conns {
			records = append(records, connectionToWireRecord(scope.SpaceID, c))
		}
	case "sync_run":
		runs, err := p.store.ListSyncRuns(tenantCtx, "", 200)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			records = append(records, syncRunToWireRecord(scope.SpaceID, r))
		}
	case "record":
		recs, err := p.store.ListRecords(tenantCtx, ListRecordsFilter{Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			records = append(records, erpRecordToWireRecord(scope.SpaceID, r))
		}
	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType)}
	}

	filtered := filterERPWireRecords(records, req.Filters)
	sortERPWireRecords(filtered, req.Sort)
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
	if err := checkAuth(req.Principal, false); err != nil {
		return nil, err
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
	if err != nil {
		return nil, err
	}

	switch req.ResourceType {
	case "connection":
		c, _, err := p.store.GetConnection(tenantCtx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := connectionToWireRecord(scope.SpaceID, *c)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "sync_run":
		r, err := p.store.GetSyncRun(tenantCtx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := syncRunToWireRecord(scope.SpaceID, *r)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "record":
		r, err := p.store.GetRecordByID(tenantCtx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := erpRecordToWireRecord(scope.SpaceID, *r)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType)}
	}
}

func (p *Plugin) handleOntologyMutate(ctx context.Context, req extsdk.OntologyMutateRequest) (*extsdk.OntologyMutateResponse, error) {
	if err := checkAuth(req.Principal, true); err != nil {
		return nil, err
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
	if err != nil {
		return nil, err
	}

	switch req.ResourceType {
	case "record":
		if req.Operation == extsdk.OntologyMutateUpdate {
			resolution, _ := req.Patch["resolution"].(string)
			note, _ := req.Patch["note"].(string)
			updated, err := p.engine.ResolveConflict(tenantCtx, ResolveConflictInput{
				RecordID:   req.ObjectID,
				Resolution: resolution,
				Note:       note,
				ResolvedBy: req.Principal.UserID,
			})
			if err != nil {
				return nil, err
			}
			rec := erpRecordToWireRecord(scope.SpaceID, *updated)
			return &extsdk.OntologyMutateResponse{Record: &rec, ObjectID: updated.RecordID}, nil
		}
	}
	return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unsupported ontology.mutate %s on %s", req.Operation, req.ResourceType)}
}

func connectionToWireRecord(spaceID string, c ERPConnection) extsdk.WireOntologyRecord {
	u := c.UpdatedAt
	return extsdk.WireOntologyRecord{
		ID:         c.ConnectionID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-erp-sync/connection/%s", spaceID, c.ConnectionID),
		Properties: map[string]any{
			"connection_id":    c.ConnectionID,
			"name":             c.Name,
			"adapter_kind":     c.AdapterKind,
			"default_entity":   c.DefaultEntity,
			"enabled":          c.Enabled,
			"has_secret":       c.HasSecret,
			"last_test_status": c.LastTestStatus,
			"database_label":   c.DatabaseLabel,
		},
		UpdatedAt: &u,
	}
}

func syncRunToWireRecord(spaceID string, r SyncRunReport) extsdk.WireOntologyRecord {
	u := r.FinishedAt
	return extsdk.WireOntologyRecord{
		ID:         r.RunID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-erp-sync/sync_run/%s", spaceID, r.RunID),
		Properties: map[string]any{
			"run_id":         r.RunID,
			"connection_id":  r.ConnectionID,
			"adapter_kind":   r.AdapterKind,
			"entity_type":    r.EntityType,
			"dry_run":        r.DryRun,
			"status":         r.Status,
			"created_count":  r.CreatedCount,
			"updated_count":  r.UpdatedCount,
			"conflict_count": r.ConflictCount,
			"error_count":    r.ErrorCount,
		},
		UpdatedAt: &u,
	}
}

func erpRecordToWireRecord(spaceID string, r SyncedRecord) extsdk.WireOntologyRecord {
	u := r.UpdatedAt
	return extsdk.WireOntologyRecord{
		ID:         r.RecordID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-erp-sync/record/%s", spaceID, r.RecordID),
		Properties: map[string]any{
			"record_id":      r.RecordID,
			"connection_id":  r.ConnectionID,
			"entity_type":    r.EntityType,
			"external_id":    r.ExternalID,
			"code":           r.Code,
			"name":           r.Name,
			"status":         r.Status,
			"currency":       r.Currency,
			"amount_cents":   r.AmountCents,
			"quantity":       r.Quantity,
			"conflict_state": r.ConflictState,
			"resolution":     r.Resolution,
		},
		UpdatedAt: &u,
	}
}

func filterERPWireRecords(records []extsdk.WireOntologyRecord, filters []extsdk.WireOntologyFilter) []extsdk.WireOntologyRecord {
	if len(filters) == 0 {
		return records
	}
	out := make([]extsdk.WireOntologyRecord, 0, len(records))
	for _, rec := range records {
		matched := true
		for _, f := range filters {
			if !matchERPWireFilter(rec.Properties[f.Property], f.Op, f.Value) {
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

func matchERPWireFilter(actual any, op string, expected any) bool {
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

func sortERPWireRecords(records []extsdk.WireOntologyRecord, sorts []extsdk.WireOntologySort) {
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
