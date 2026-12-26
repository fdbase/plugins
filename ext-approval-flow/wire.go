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

const internalTransparentHeader = "X-ExtApproval-Wire-Body"

// ApprovalClient abstracts host L1 HITL `approval.create` RPCs (implemented by *wireclient.Client).
type ApprovalClient interface {
	CreateApproval(ctx context.Context, req extsdk.ApprovalCreateRequest) (*extsdk.ApprovalCreateResponse, error)
}

// wrapDialer wraps the underlying wire transport with transparentHTTPTransport so
// `/apps/ext-approval-flow/*` static assets emit `result.body_text` / `result.body_base64`
// frames expected by the FDBase host asset proxy.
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

// --- L1 HITL Bridge (`approval.create` & `approval.decided`) ---

func (p *Plugin) syncStageToL1Approval(ctx context.Context, principal extsdk.Principal, req *ApprovalRequest) {
	if p == nil || p.approvals == nil || req == nil || req.Status != StatusPending {
		return
	}
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return
	}
	stageName := ""
	stageID := ""
	if req.CurrentStageIndex >= 0 && req.CurrentStageIndex < len(req.Stages) {
		stageName = req.Stages[req.CurrentStageIndex].Name
		stageID = req.Stages[req.CurrentStageIndex].StageID
	}
	risk := extsdk.RiskL1
	if req.Urgency == UrgencyUrgent || req.AmountCents >= 10000000 {
		risk = extsdk.RiskL2
	}
	summaryBytes, _ := json.Marshal(map[string]any{
		"request_id":        req.RequestID,
		"request_no":        req.RequestNo,
		"title":             req.Title,
		"stage_index":       req.CurrentStageIndex,
		"stage_id":          stageID,
		"stage_name":        stageName,
		"pending_approvers": req.PendingApprovers,
		"amount_cents":      req.AmountCents,
		"currency":          req.Currency,
	})
	payloadBytes, _ := json.Marshal(map[string]any{
		"request_id":  req.RequestID,
		"stage_index": req.CurrentStageIndex,
		"stage_id":    stageID,
		"org_id":      scope.OrgID,
		"space_id":    scope.SpaceID,
	})
	resp, err := p.approvals.CreateApproval(ctx, extsdk.ApprovalCreateRequest{
		OrgID:          scope.OrgID,
		SpaceID:        scope.SpaceID,
		SpaceSlug:      principal.SpaceSlug,
		Kind:           "ext.approval_flow.stage",
		RiskLevel:      risk,
		Principal:      principal,
		SubjectURI:     fmt.Sprintf("fdb://%s/ext:%s/request/%s", scope.SpaceID, p.cfg.Slug, req.RequestID),
		ContextSummary: summaryBytes,
		Payload:        payloadBytes,
	})
	if err != nil || resp == nil || strings.TrimSpace(resp.ApprovalID) == "" {
		return
	}
	req.L1ApprovalID = strings.TrimSpace(resp.ApprovalID)
	_ = p.store.SetL1ApprovalID(ctx, req.RequestID, req.L1ApprovalID)
}

// HandleApprovalDecided processes targeted host->plugin `approval.decided` callbacks so external
// L1 HITL decisions advance or reject the multi-stage approval workflow with hash-chain audit integrity.
func (p *Plugin) HandleApprovalDecided(ctx context.Context, note extsdk.ApprovalDecidedNotification) error {
	approvalID := strings.TrimSpace(note.ApprovalID)
	if approvalID == "" {
		return fmt.Errorf("%w: approval_id is required", ErrInvalidInput)
	}
	scope := appstorekit.TenantScope{
		OrgID:   strings.TrimSpace(note.OrgID),
		SpaceID: strings.TrimSpace(note.SpaceID),
	}
	if scope.SpaceID == "" && strings.TrimSpace(note.SubjectURI) != "" {
		if u, err := extsdk.ParseURI(note.SubjectURI); err == nil && strings.TrimSpace(u.Space) != "" {
			scope.SpaceID = strings.TrimSpace(u.Space)
		}
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	tenantCtx := appstorekit.WithTenant(ctx, scope)

	req, err := p.store.GetRequestByL1ApprovalID(tenantCtx, approvalID)
	if err != nil {
		// Fallback to SubjectURI `fdb://<space>/ext:ext-approval-flow/request/<request_id>` if present.
		if strings.TrimSpace(note.SubjectURI) != "" {
			if u, parseErr := extsdk.ParseURI(note.SubjectURI); parseErr == nil && u.Kind == "request" && strings.TrimSpace(u.ResourceID) != "" {
				det, detErr := p.store.GetDetail(tenantCtx, u.ResourceID)
				if detErr == nil && det != nil {
					cp := det.Request
					req = &cp
					err = nil
				}
			}
		}
	}
	if err != nil {
		return err
	}
	// Single-use replay protection: ignore already terminal requests or stale stage approval IDs.
	if req.Status != StatusPending {
		return nil
	}
	if req.L1ApprovalID != "" && req.L1ApprovalID != approvalID {
		return nil
	}

	decidedBy := strings.TrimSpace(note.DecidedBy)
	if decidedBy == "" {
		return fmt.Errorf("%w: decided_by is required on approval.decided", ErrInvalidInput)
	}

	var action, comment string
	switch strings.ToLower(strings.TrimSpace(note.Status)) {
	case "approved":
		action = ActionApprove
		comment = fmt.Sprintf("L1 HITL approval %s approved by %s", approvalID, decidedBy)
	case "rejected":
		action = ActionReject
		comment = fmt.Sprintf("L1 HITL approval %s rejected by %s", approvalID, decidedBy)
	case "expired":
		action = ActionReject
		comment = fmt.Sprintf("L1 HITL approval %s expired", approvalID)
	default:
		return nil
	}

	prevStage := req.CurrentStageIndex
	updated, _, err := p.store.Decide(tenantCtx, DecideApprovalInput{
		RequestID: req.RequestID,
		Action:    action,
		Actor:     decidedBy,
		Comment:   comment,
	}, decidedBy)
	if err != nil {
		return err
	}

	// If stage advanced to a subsequent pending stage, bridge the new stage to L1 HITL.
	if updated.Status == StatusPending && updated.CurrentStageIndex != prevStage {
		p.syncStageToL1Approval(tenantCtx, extsdk.Principal{
			UserID:    decidedBy,
			OrgID:     scope.OrgID,
			SpaceSlug: scope.SpaceID,
			Role:      extsdk.RoleMember,
		}, updated)
	}
	return nil
}

// --- Ontology Wire Provider (`ontology.query`, `ontology.get`, `ontology.mutate`) ---

func (p *Plugin) handleOntologyQuery(ctx context.Context, req extsdk.OntologyQueryRequest) (*extsdk.OntologyQueryResponse, error) {
	if err := requireInternalPrincipal(req.Principal, false); err != nil {
		return nil, err
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
	if err != nil {
		return nil, err
	}

	var records []extsdk.WireOntologyRecord
	switch req.ResourceType {
	case "template":
		tpls, err := p.store.ListTemplates(tenantCtx, false)
		if err != nil {
			return nil, err
		}
		for _, t := range tpls {
			records = append(records, templateToWireRecord(scope.SpaceID, t))
		}
	case "request":
		res, err := p.store.ListInbox(tenantCtx, ListInboxFilter{Actor: req.Principal.UserID, Scope: "all"})
		if err != nil {
			return nil, err
		}
		for _, r := range res.Requests {
			records = append(records, requestToWireRecord(scope.SpaceID, r))
		}
	case "audit_entry":
		entries, err := p.store.ListAuditEntries(tenantCtx, "")
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			records = append(records, auditToWireRecord(scope.SpaceID, e))
		}
	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType)}
	}

	filtered := filterApprovalWireRecords(records, req.Filters)
	sortApprovalWireRecords(filtered, req.Sort)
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
	if err := requireInternalPrincipal(req.Principal, false); err != nil {
		return nil, err
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
	if err != nil {
		return nil, err
	}

	switch req.ResourceType {
	case "template":
		t, err := p.store.GetTemplate(tenantCtx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := templateToWireRecord(scope.SpaceID, *t)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "request":
		det, err := p.store.GetDetail(tenantCtx, req.ObjectID)
		if err != nil {
			return &extsdk.OntologyGetResponse{Found: false}, nil
		}
		rec := requestToWireRecord(scope.SpaceID, det.Request)
		return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
	case "audit_entry":
		entries, err := p.store.ListAuditEntries(tenantCtx, "")
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.EntryID == req.ObjectID {
				rec := auditToWireRecord(scope.SpaceID, e)
				return &extsdk.OntologyGetResponse{Found: true, Record: &rec}, nil
			}
		}
		return &extsdk.OntologyGetResponse{Found: false}, nil
	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unknown resource_type %q", req.ResourceType)}
	}
}

func (p *Plugin) handleOntologyMutate(ctx context.Context, req extsdk.OntologyMutateRequest) (*extsdk.OntologyMutateResponse, error) {
	if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
		return nil, err
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
	if err != nil {
		return nil, err
	}

	switch req.ResourceType {
	case "request":
		switch req.Operation {
		case extsdk.OntologyMutateCreate:
			raw, _ := json.Marshal(req.Patch)
			var in SubmitApprovalInput
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
			in.Applicant = req.Principal.UserID
			if in.IdempotencyKey == "" {
				in.IdempotencyKey = req.IdempotencyKey
			}
			created, dedup, err := p.store.Submit(tenantCtx, in, req.Principal.UserID)
			if err != nil {
				return nil, err
			}
			if !dedup {
				p.syncStageToL1Approval(tenantCtx, req.Principal, created)
			}
			rec := requestToWireRecord(scope.SpaceID, *created)
			return &extsdk.OntologyMutateResponse{Record: &rec, ObjectID: created.RequestID}, nil

		case extsdk.OntologyMutateUpdate:
			raw, _ := json.Marshal(req.Patch)
			var in DecideApprovalInput
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
			if strings.TrimSpace(in.Action) == "" {
				if st, ok := req.Patch["status"].(string); ok {
					switch strings.ToLower(strings.TrimSpace(st)) {
					case StatusApproved:
						in.Action = ActionApprove
					case StatusRejected:
						in.Action = ActionReject
					case StatusReturned:
						in.Action = ActionReturn
					case StatusCancelled:
						in.Action = ActionCancel
					}
				}
			}
			in.RequestID = req.ObjectID
			// Unconditionally bind actor to authenticated principal (prevents approver impersonation).
			in.Actor = req.Principal.UserID
			updated, _, err := p.store.Decide(tenantCtx, in, req.Principal.UserID)
			if err != nil {
				return nil, err
			}
			rec := requestToWireRecord(scope.SpaceID, *updated)
			return &extsdk.OntologyMutateResponse{Record: &rec, ObjectID: updated.RequestID}, nil
		}
	}
	return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unsupported ontology.mutate %s on %s", req.Operation, req.ResourceType)}
}

func templateToWireRecord(spaceID string, t Template) extsdk.WireOntologyRecord {
	u := t.UpdatedAt
	return extsdk.WireOntologyRecord{
		ID:         t.TemplateID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-approval-flow/template/%s", spaceID, t.TemplateID),
		Properties: map[string]any{
			"template_id":        t.TemplateID,
			"code":               t.Code,
			"name":               t.Name,
			"category":           t.Category,
			"allow_self_approve": t.AllowSelfApprove,
			"default_currency":   t.DefaultCurrency,
			"is_builtin":         t.IsBuiltin,
			"active":             t.Active,
			"version":            t.Version,
		},
		UpdatedAt: &u,
	}
}

func requestToWireRecord(spaceID string, r ApprovalRequest) extsdk.WireOntologyRecord {
	u := r.UpdatedAt
	props := map[string]any{
		"request_id":          r.RequestID,
		"request_no":          r.RequestNo,
		"template_id":         r.TemplateID,
		"template_code":       r.TemplateCode,
		"category":            r.Category,
		"title":               r.Title,
		"applicant":           r.Applicant,
		"department":          r.Department,
		"currency":            r.Currency,
		"amount_cents":        r.AmountCents,
		"margin_bps":          nil,
		"urgency":             r.Urgency,
		"status":              r.Status,
		"current_stage_index": r.CurrentStageIndex,
		"sla_overdue":         r.SLAOverdue,
		"l1_approval_id":      r.L1ApprovalID,
	}
	if r.MarginBps != nil {
		props["margin_bps"] = *r.MarginBps
	}
	return extsdk.WireOntologyRecord{
		ID:         r.RequestID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-approval-flow/request/%s", spaceID, r.RequestID),
		Properties: props,
		UpdatedAt:  &u,
	}
}

func auditToWireRecord(spaceID string, e AuditEntry) extsdk.WireOntologyRecord {
	u := e.CreatedAt
	return extsdk.WireOntologyRecord{
		ID:         e.EntryID,
		BackingURI: fmt.Sprintf("fdb://%s/ext:ext-approval-flow/audit/%s", spaceID, e.EntryID),
		Properties: map[string]any{
			"entry_id":    e.EntryID,
			"seq":         e.Seq,
			"request_id":  e.RequestID,
			"request_no":  e.RequestNo,
			"actor":       e.Actor,
			"action":      e.Action,
			"from_status": e.FromStatus,
			"to_status":   e.ToStatus,
			"prev_hash":   e.PrevHash,
			"entry_hash":  e.EntryHash,
		},
		UpdatedAt: &u,
	}
}

func filterApprovalWireRecords(records []extsdk.WireOntologyRecord, filters []extsdk.WireOntologyFilter) []extsdk.WireOntologyRecord {
	if len(filters) == 0 {
		return records
	}
	out := make([]extsdk.WireOntologyRecord, 0, len(records))
	for _, rec := range records {
		matched := true
		for _, f := range filters {
			if !matchApprovalWireFilter(rec.Properties[f.Property], f.Op, f.Value) {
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

func matchApprovalWireFilter(actual any, op string, expected any) bool {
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

func sortApprovalWireRecords(records []extsdk.WireOntologyRecord, sorts []extsdk.WireOntologySort) {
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
