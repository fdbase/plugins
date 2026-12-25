package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemStore is a thread-safe in-memory ApprovalStorage used when FDBASE_PLUGIN_DATABASE_URL is empty.
type MemStore struct {
	mu              sync.RWMutex
	now             func() time.Time
	defaultCurrency string
	reqSeq          int64
	auditSeq        int64
	templates       map[string]Template        // keyed by template_id
	templateByCode  map[string]string          // code -> template_id
	requests        map[string]ApprovalRequest // keyed by request_id
	idempotencyIdx  map[string]string          // idempotency_key -> request_id
	auditLedger     []AuditEntry
}

// NewMemStore initializes an in-memory approval store preloaded with built-in templates.
func NewMemStore(cfg StoreConfig) *MemStore {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	curr := strings.ToUpper(strings.TrimSpace(cfg.DefaultCurrency))
	if curr == "" {
		curr = DefaultCurrency
	}
	s := &MemStore{
		now:             nowFn,
		defaultCurrency: curr,
		templates:       make(map[string]Template),
		templateByCode:  make(map[string]string),
		requests:        make(map[string]ApprovalRequest),
		idempotencyIdx:  make(map[string]string),
		auditLedger:     make([]AuditEntry, 0, 64),
	}
	for _, tpl := range BuiltinTemplates(nowFn().UTC()) {
		s.templates[tpl.TemplateID] = cloneTemplate(tpl)
		s.templateByCode[strings.ToLower(tpl.Code)] = tpl.TemplateID
	}
	return s
}

func (s *MemStore) StorageMode() string { return "memory" }
func (s *MemStore) Close()              {}

func (s *MemStore) ListTemplates(activeOnly bool) ([]Template, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Template, 0, len(s.templates))
	for _, tpl := range s.templates {
		if activeOnly && !tpl.Active {
			continue
		}
		out = append(out, cloneTemplate(tpl))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsBuiltin != out[j].IsBuiltin {
			return out[i].IsBuiltin
		}
		return out[i].Code < out[j].Code
	})
	return out, nil
}

func (s *MemStore) GetTemplate(idOrCode string) (*Template, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tpl, ok := s.findTemplateLocked(idOrCode)
	if !ok {
		return nil, ErrTemplateNotFound
	}
	cp := cloneTemplate(tpl)
	return &cp, nil
}

func (s *MemStore) findTemplateLocked(idOrCode string) (Template, bool) {
	key := strings.TrimSpace(idOrCode)
	if key == "" {
		return Template{}, false
	}
	if tpl, ok := s.templates[key]; ok {
		return tpl, true
	}
	if id, ok := s.templateByCode[strings.ToLower(key)]; ok {
		if tpl, ok2 := s.templates[id]; ok2 {
			return tpl, true
		}
	}
	return Template{}, false
}

func (s *MemStore) UpsertTemplate(in UpsertTemplateInput, actor string) (*Template, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var existing *Template
	if id := strings.TrimSpace(in.TemplateID); id != "" {
		if t, ok := s.templates[id]; ok {
			cp := cloneTemplate(t)
			existing = &cp
		}
	}
	if existing == nil && strings.TrimSpace(in.Code) != "" {
		if id, ok := s.templateByCode[strings.ToLower(strings.TrimSpace(in.Code))]; ok {
			if t, ok2 := s.templates[id]; ok2 {
				cp := cloneTemplate(t)
				existing = &cp
			}
		}
	}

	tpl, err := ValidateAndNormalizeTemplate(in, actor, s.now().UTC(), existing)
	if err != nil {
		return nil, err
	}
	// Ensure code uniqueness if updating template_id with a different code.
	if otherID, exists := s.templateByCode[strings.ToLower(tpl.Code)]; exists && otherID != tpl.TemplateID {
		return nil, fmt.Errorf("%w: template code %q is already used by %s", ErrInvalidInput, tpl.Code, otherID)
	}
	if existing != nil && !strings.EqualFold(existing.Code, tpl.Code) {
		delete(s.templateByCode, strings.ToLower(existing.Code))
	}
	s.templates[tpl.TemplateID] = cloneTemplate(*tpl)
	s.templateByCode[strings.ToLower(tpl.Code)] = tpl.TemplateID
	cp := cloneTemplate(*tpl)
	return &cp, nil
}

func (s *MemStore) Submit(in SubmitApprovalInput, actor string) (*ApprovalRequest, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC()
	idemKey := strings.TrimSpace(in.IdempotencyKey)
	if idemKey != "" {
		if existingID, ok := s.idempotencyIdx[idemKey]; ok {
			if req, ok2 := s.requests[existingID]; ok2 {
				cp := cloneRequest(req)
				EnrichRequestComputedFields(&cp, now)
				return &cp, true, nil
			}
		}
	}

	tplKey := strings.TrimSpace(in.TemplateID)
	if tplKey == "" {
		tplKey = strings.TrimSpace(in.TemplateCode)
	}
	tpl, ok := s.findTemplateLocked(tplKey)
	if !ok {
		return nil, false, ErrTemplateNotFound
	}
	if !tpl.Active {
		return nil, false, fmt.Errorf("%w: template %s is inactive", ErrInvalidInput, tpl.Code)
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, false, fmt.Errorf("%w: title is required", ErrInvalidInput)
	}
	if in.AmountCents < 0 {
		return nil, false, fmt.Errorf("%w: amount_cents cannot be negative", ErrInvalidInput)
	}
	applicant := strings.TrimSpace(in.Applicant)
	if applicant == "" {
		applicant = strings.TrimSpace(actor)
	}
	if applicant == "" {
		return nil, false, fmt.Errorf("%w: applicant is required", ErrInvalidInput)
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = tpl.DefaultCurrency
	}
	if currency == "" {
		currency = s.defaultCurrency
	}
	urgency := normalizeUrgency(in.Urgency)

	var marginPtr *int64
	if in.MarginBps != nil {
		v := *in.MarginBps
		marginPtr = &v
	}

	stages, ccUsers, err := BuildStageInstances(tpl, EvalContext{
		AmountCents: in.AmountCents,
		MarginBps:   marginPtr,
		Category:    tpl.Category,
		Department:  strings.TrimSpace(in.Department),
		Urgency:     urgency,
	}, now)
	if err != nil {
		return nil, false, err
	}

	s.reqSeq++
	reqID := formatRequestID(s.reqSeq)
	reqNo := formatRequestNo(now, s.reqSeq)

	req := ApprovalRequest{
		RequestID:         reqID,
		RequestNo:         reqNo,
		TemplateID:        tpl.TemplateID,
		TemplateCode:      tpl.Code,
		TemplateName:      tpl.Name,
		Category:          tpl.Category,
		Title:             title,
		Applicant:         applicant,
		Department:        strings.TrimSpace(in.Department),
		Currency:          currency,
		AmountCents:       in.AmountCents,
		MarginBps:         marginPtr,
		Urgency:           urgency,
		Summary:           strings.TrimSpace(in.Summary),
		FormData:          cloneMap(in.FormData),
		Attachments:       dedupNonEmpty(in.Attachments),
		AllowSelfApprove:  tpl.AllowSelfApprove,
		IdempotencyKey:    idemKey,
		Status:            StatusPending,
		CurrentStageIndex: 0,
		Stages:            stages,
		CCUsers:           ccUsers,
		Revision:          1,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	EnrichRequestComputedFields(&req, now)

	s.requests[req.RequestID] = cloneRequest(req)
	if idemKey != "" {
		s.idempotencyIdx[idemKey] = req.RequestID
	}

	details := map[string]any{
		"template_id":  tpl.TemplateID,
		"amount_cents": req.AmountCents,
		"stage_count":  len(req.Stages),
	}
	if req.MarginBps != nil {
		details["margin_bps"] = *req.MarginBps
	}
	s.appendAuditLocked(req.RequestID, req.RequestNo, applicant, ActionSubmit, 0, "", StatusPending, "", req.Summary, details, now)

	cp := cloneRequest(req)
	return &cp, false, nil
}

func (s *MemStore) Decide(in DecideApprovalInput, actor string) (*ApprovalRequest, *AuditEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	reqID := strings.TrimSpace(in.RequestID)
	req, ok := s.requests[reqID]
	if !ok {
		return nil, nil, ErrRequestNotFound
	}
	work := cloneRequest(req)

	var tplPtr *Template
	if t, ok := s.templates[work.TemplateID]; ok {
		cp := cloneTemplate(t)
		tplPtr = &cp
	}

	actUser := strings.TrimSpace(in.Actor)
	if actUser == "" {
		actUser = strings.TrimSpace(actor)
	}
	now := s.now().UTC()
	fromStatus, stageIdx, targetUser, details, err := ApplyDecision(&work, tplPtr, in, actUser, now)
	if err != nil {
		return nil, nil, err
	}
	s.requests[work.RequestID] = cloneRequest(work)

	entry := s.appendAuditLocked(
		work.RequestID,
		work.RequestNo,
		actUser,
		strings.ToLower(strings.TrimSpace(in.Action)),
		stageIdx,
		fromStatus,
		work.Status,
		targetUser,
		strings.TrimSpace(in.Comment),
		details,
		now,
	)

	cpReq := cloneRequest(work)
	cpEntry := cloneAuditEntry(entry)
	return &cpReq, &cpEntry, nil
}

func (s *MemStore) GetDetail(requestID string) (*ApprovalDetail, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	req, ok := s.requests[strings.TrimSpace(requestID)]
	if !ok {
		return nil, ErrRequestNotFound
	}
	now := s.now().UTC()
	cp := cloneRequest(req)
	EnrichRequestComputedFields(&cp, now)

	trail := make([]AuditEntry, 0, 8)
	for _, e := range s.auditLedger {
		if e.RequestID == cp.RequestID {
			trail = append(trail, cloneAuditEntry(e))
		}
	}
	ver := VerifyAuditChain(s.auditLedger)
	return &ApprovalDetail{
		Request:           cp,
		AuditTrail:        trail,
		AuditVerification: ver,
	}, nil
}

func (s *MemStore) ListInbox(filter ListInboxFilter) (*InboxResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now().UTC()
	all := make([]ApprovalRequest, 0, len(s.requests))
	for _, r := range s.requests {
		cp := cloneRequest(r)
		EnrichRequestComputedFields(&cp, now)
		all = append(all, cp)
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].UpdatedAt.Equal(all[j].UpdatedAt) {
			return all[i].UpdatedAt.After(all[j].UpdatedAt)
		}
		return all[i].RequestID > all[j].RequestID
	})

	ver := VerifyAuditChain(s.auditLedger)
	summary := computeInboxSummary(all, strings.TrimSpace(filter.Actor), ver.Verified)

	filtered := make([]ApprovalRequest, 0, len(all))
	for _, r := range all {
		if matchesRequestFilter(r, filter) {
			filtered = append(filtered, r)
		}
	}
	return &InboxResult{
		Requests: filtered,
		Summary:  summary,
		Actor:    strings.TrimSpace(filter.Actor),
	}, nil
}

func (s *MemStore) CheckSLAAndAudit(in CheckSLAAndAuditInput) (*SLAAndAuditReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC()
	reqFilter := strings.TrimSpace(in.RequestID)
	actor := strings.TrimSpace(in.Actor)
	if actor == "" {
		actor = "sla_monitor"
	}

	overdue := make([]SLAOverdueItem, 0)
	reminded := 0

	// Sort request IDs deterministically before optional auto-remind appends to audit chain.
	ids := make([]string, 0, len(s.requests))
	for id := range s.requests {
		if reqFilter != "" && id != reqFilter {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		r := cloneRequest(s.requests[id])
		EnrichRequestComputedFields(&r, now)
		if r.Status != StatusPending || !r.SLAOverdue || r.CurrentDueAt == nil {
			continue
		}
		st := &r.Stages[r.CurrentStageIndex]
		if in.AutoRemind {
			remAt := now
			st.ReminderCount++
			st.LastRemindedAt = &remAt
			r.UpdatedAt = now
			s.requests[id] = cloneRequest(r)
			s.appendAuditLocked(
				r.RequestID,
				r.RequestNo,
				actor,
				ActionRemind,
				r.CurrentStageIndex,
				StatusPending,
				StatusPending,
				strings.Join(r.PendingApprovers, ","),
				"系统自动超时催办",
				map[string]any{
					"stage_id":       st.StageID,
					"reminder_count": st.ReminderCount,
					"auto_remind":    true,
				},
				now,
			)
			reminded++
		}
		overdueMins := int64(now.Sub(*r.CurrentDueAt).Minutes())
		if overdueMins < 1 {
			overdueMins = 1
		}
		overdue = append(overdue, SLAOverdueItem{
			RequestID:        r.RequestID,
			RequestNo:        r.RequestNo,
			Title:            r.Title,
			Applicant:        r.Applicant,
			Category:         r.Category,
			CurrentStageName: st.Name,
			PendingApprovers: append([]string(nil), r.PendingApprovers...),
			DueAt:            *r.CurrentDueAt,
			OverdueMinutes:   overdueMins,
			ReminderCount:    st.ReminderCount,
		})
	}

	ver := VerifyAuditChain(s.auditLedger)
	return &SLAAndAuditReport{
		CheckedAt:         now,
		OverdueCount:      len(overdue),
		RemindedCount:     reminded,
		OverdueItems:      overdue,
		AuditVerification: ver,
	}, nil
}

func (s *MemStore) VerifyAuditChain() (*AuditVerification, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ver := VerifyAuditChain(s.auditLedger)
	return &ver, nil
}

func (s *MemStore) PendingCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, r := range s.requests {
		if r.Status == StatusPending {
			n++
		}
	}
	return n
}

func (s *MemStore) appendAuditLocked(requestID, requestNo, actor, action string, stageIdx int, fromStatus, toStatus, targetUser, comment string, details map[string]any, ts time.Time) AuditEntry {
	prevHash := AuditGenesisPrevHash
	if len(s.auditLedger) > 0 {
		prevHash = s.auditLedger[len(s.auditLedger)-1].EntryHash
	}
	s.auditSeq++
	entry := AuditEntry{
		Seq:        s.auditSeq,
		EntryID:    formatAuditEntryID(s.auditSeq),
		RequestID:  requestID,
		RequestNo:  requestNo,
		Actor:      actor,
		Action:     action,
		StageIndex: stageIdx,
		FromStatus: fromStatus,
		ToStatus:   toStatus,
		TargetUser: targetUser,
		Comment:    comment,
		Details:    canonicalizeJSONMap(details),
		CreatedAt:  ts.UTC().Truncate(time.Microsecond),
		PrevHash:   prevHash,
	}
	entry.EntryHash = ComputeAuditEntryHash(entry)
	s.auditLedger = append(s.auditLedger, entry)
	return entry
}
