package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type memTenantPartition struct {
	templates      map[string]Template        // keyed by template_id
	templateByCode map[string]string          // lower(code) -> template_id
	requests       map[string]ApprovalRequest // keyed by request_id
	idempotencyIdx map[string]string          // idempotency_key -> request_id
	l1ApprovalIdx  map[string]string          // l1_approval_id -> request_id
	auditLedger    []AuditEntry
}

func newMemTenantPartition() *memTenantPartition {
	return &memTenantPartition{
		templates:      make(map[string]Template),
		templateByCode: make(map[string]string),
		requests:       make(map[string]ApprovalRequest),
		idempotencyIdx: make(map[string]string),
		l1ApprovalIdx:  make(map[string]string),
		auditLedger:    make([]AuditEntry, 0, 32),
	}
}

// MemStore is a thread-safe, tenant-partitioned in-memory ApprovalStorage used when --dev-ephemeral is set.
type MemStore struct {
	mu               sync.RWMutex
	now              func() time.Time
	defaultCurrency  string
	reqSeq           int64
	auditSeq         int64
	builtinTemplates map[string]Template
	builtinByCode    map[string]string
	tenants          map[string]*memTenantPartition
}

// NewMemStore initializes an in-memory approval store preloaded with shared read-only built-in templates.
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
		now:              nowFn,
		defaultCurrency:  curr,
		builtinTemplates: make(map[string]Template),
		builtinByCode:    make(map[string]string),
		tenants:          make(map[string]*memTenantPartition),
	}
	for _, tpl := range BuiltinTemplates(nowFn().UTC()) {
		s.builtinTemplates[tpl.TemplateID] = cloneTemplate(tpl)
		s.builtinByCode[strings.ToLower(tpl.Code)] = tpl.TemplateID
	}
	return s
}

func (s *MemStore) StorageMode() string { return appstorekit.StorageModeMemory }
func (s *MemStore) Close()              {}

func tenantPartitionKey(scope appstorekit.TenantScope) string {
	norm := scope.Normalized()
	return norm.OrgID + "\x00" + norm.SpaceID
}

func (s *MemStore) partitionLocked(scope appstorekit.TenantScope) *memTenantPartition {
	k := tenantPartitionKey(scope)
	p, ok := s.tenants[k]
	if !ok {
		p = newMemTenantPartition()
		s.tenants[k] = p
	}
	return p
}

func (s *MemStore) partitionReadLocked(scope appstorekit.TenantScope) *memTenantPartition {
	return s.tenants[tenantPartitionKey(scope)]
}

func (s *MemStore) ListTemplates(ctx context.Context, activeOnly bool) ([]Template, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[string]bool)
	out := make([]Template, 0, len(s.builtinTemplates)+8)
	if part := s.partitionReadLocked(scope); part != nil {
		for _, tpl := range part.templates {
			if activeOnly && !tpl.Active {
				continue
			}
			seen[tpl.TemplateID] = true
			out = append(out, cloneTemplate(tpl))
		}
	}
	for _, tpl := range s.builtinTemplates {
		if seen[tpl.TemplateID] {
			continue
		}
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

func (s *MemStore) GetTemplate(ctx context.Context, idOrCode string) (*Template, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	tpl, ok := s.findTemplateLocked(s.partitionReadLocked(scope), idOrCode)
	if !ok {
		return nil, ErrTemplateNotFound
	}
	cp := cloneTemplate(tpl)
	return &cp, nil
}

func (s *MemStore) findTemplateLocked(part *memTenantPartition, idOrCode string) (Template, bool) {
	key := strings.TrimSpace(idOrCode)
	if key == "" {
		return Template{}, false
	}
	if part != nil {
		if tpl, ok := part.templates[key]; ok {
			return tpl, true
		}
		if id, ok := part.templateByCode[strings.ToLower(key)]; ok {
			if tpl, ok2 := part.templates[id]; ok2 {
				return tpl, true
			}
		}
	}
	if tpl, ok := s.builtinTemplates[key]; ok {
		return tpl, true
	}
	if id, ok := s.builtinByCode[strings.ToLower(key)]; ok {
		if tpl, ok2 := s.builtinTemplates[id]; ok2 {
			return tpl, true
		}
	}
	return Template{}, false
}

func (s *MemStore) UpsertTemplate(ctx context.Context, in UpsertTemplateInput, actor string) (*Template, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionLocked(scope)
	var existing *Template
	if id := strings.TrimSpace(in.TemplateID); id != "" {
		if _, isBuiltin := s.builtinTemplates[id]; isBuiltin {
			return nil, fmt.Errorf("%w: built-in template %s is read-only", ErrForbidden, id)
		}
		if t, ok := part.templates[id]; ok {
			cp := cloneTemplate(t)
			existing = &cp
		}
	}
	if existing == nil && strings.TrimSpace(in.Code) != "" {
		if id, ok := part.templateByCode[strings.ToLower(strings.TrimSpace(in.Code))]; ok {
			if t, ok2 := part.templates[id]; ok2 {
				cp := cloneTemplate(t)
				existing = &cp
			}
		}
	}

	tpl, err := ValidateAndNormalizeTemplate(in, actor, s.now().UTC(), existing)
	if err != nil {
		return nil, err
	}
	if otherID, exists := part.templateByCode[strings.ToLower(tpl.Code)]; exists && otherID != tpl.TemplateID {
		return nil, fmt.Errorf("%w: template code %q is already used by %s", ErrInvalidInput, tpl.Code, otherID)
	}
	if existing != nil && !strings.EqualFold(existing.Code, tpl.Code) {
		delete(part.templateByCode, strings.ToLower(existing.Code))
	}
	part.templates[tpl.TemplateID] = cloneTemplate(*tpl)
	part.templateByCode[strings.ToLower(tpl.Code)] = tpl.TemplateID
	cp := cloneTemplate(*tpl)
	return &cp, nil
}

func (s *MemStore) Submit(ctx context.Context, in SubmitApprovalInput, actor string) (*ApprovalRequest, bool, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionLocked(scope)
	now := s.now().UTC()
	idemKey := strings.TrimSpace(in.IdempotencyKey)
	if idemKey != "" {
		if existingID, ok := part.idempotencyIdx[idemKey]; ok {
			if req, ok2 := part.requests[existingID]; ok2 {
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
	tpl, ok := s.findTemplateLocked(part, tplKey)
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

	part.requests[req.RequestID] = cloneRequest(req)
	if idemKey != "" {
		part.idempotencyIdx[idemKey] = req.RequestID
	}

	details := map[string]any{
		"template_id":  tpl.TemplateID,
		"amount_cents": req.AmountCents,
		"stage_count":  len(req.Stages),
	}
	if req.MarginBps != nil {
		details["margin_bps"] = *req.MarginBps
	}
	s.appendAuditLocked(part, req.RequestID, req.RequestNo, applicant, ActionSubmit, 0, "", StatusPending, "", req.Summary, details, now)

	cp := cloneRequest(req)
	return &cp, false, nil
}

func (s *MemStore) Decide(ctx context.Context, in DecideApprovalInput, actor string) (*ApprovalRequest, *AuditEntry, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, nil, ErrRequestNotFound
	}
	reqID := strings.TrimSpace(in.RequestID)
	req, ok := part.requests[reqID]
	if !ok {
		return nil, nil, ErrRequestNotFound
	}
	work := cloneRequest(req)

	var tplPtr *Template
	if t, ok := s.findTemplateLocked(part, work.TemplateID); ok {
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
	part.requests[work.RequestID] = cloneRequest(work)

	entry := s.appendAuditLocked(
		part,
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

func (s *MemStore) SetL1ApprovalID(ctx context.Context, requestID, l1ApprovalID string) error {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return ErrRequestNotFound
	}
	req, ok := part.requests[strings.TrimSpace(requestID)]
	if !ok {
		return ErrRequestNotFound
	}
	if prev := strings.TrimSpace(req.L1ApprovalID); prev != "" {
		delete(part.l1ApprovalIdx, prev)
	}
	cleanID := strings.TrimSpace(l1ApprovalID)
	req.L1ApprovalID = cleanID
	part.requests[req.RequestID] = req
	if cleanID != "" {
		part.l1ApprovalIdx[cleanID] = req.RequestID
	}
	return nil
}

func (s *MemStore) GetRequestByL1ApprovalID(ctx context.Context, l1ApprovalID string) (*ApprovalRequest, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, ErrRequestNotFound
	}
	reqID, ok := part.l1ApprovalIdx[strings.TrimSpace(l1ApprovalID)]
	if !ok {
		return nil, ErrRequestNotFound
	}
	req, ok := part.requests[reqID]
	if !ok {
		return nil, ErrRequestNotFound
	}
	cp := cloneRequest(req)
	EnrichRequestComputedFields(&cp, s.now().UTC())
	return &cp, nil
}

func (s *MemStore) GetDetail(ctx context.Context, requestID string) (*ApprovalDetail, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, ErrRequestNotFound
	}
	req, ok := part.requests[strings.TrimSpace(requestID)]
	if !ok {
		return nil, ErrRequestNotFound
	}
	now := s.now().UTC()
	cp := cloneRequest(req)
	EnrichRequestComputedFields(&cp, now)

	trail := make([]AuditEntry, 0, 8)
	for _, e := range part.auditLedger {
		if e.RequestID == cp.RequestID {
			trail = append(trail, cloneAuditEntry(e))
		}
	}
	ver := verifyRequestTrailAndHead(trail, part.auditLedger)
	return &ApprovalDetail{
		Request:           cp,
		AuditTrail:        trail,
		AuditVerification: ver,
	}, nil
}

func (s *MemStore) ListAuditEntries(ctx context.Context, requestID string) ([]AuditEntry, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return []AuditEntry{}, nil
	}
	reqFilter := strings.TrimSpace(requestID)
	out := make([]AuditEntry, 0, len(part.auditLedger))
	for _, e := range part.auditLedger {
		if reqFilter != "" && e.RequestID != reqFilter {
			continue
		}
		out = append(out, cloneAuditEntry(e))
	}
	return out, nil
}

func (s *MemStore) ListInbox(ctx context.Context, filter ListInboxFilter) (*InboxResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return &InboxResult{
			Requests: []ApprovalRequest{},
			Summary:  InboxSummary{AuditVerified: true},
			Actor:    strings.TrimSpace(filter.Actor),
		}, nil
	}

	now := s.now().UTC()
	all := make([]ApprovalRequest, 0, len(part.requests))
	for _, r := range part.requests {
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

	headVer := verifyHeadEntry(part.auditLedger)
	summary := computeInboxSummary(all, strings.TrimSpace(filter.Actor), headVer.Verified)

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

func (s *MemStore) CheckSLAAndAudit(ctx context.Context, in CheckSLAAndAuditInput) (*SLAAndAuditReport, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionLocked(scope)
	now := s.now().UTC()
	reqFilter := strings.TrimSpace(in.RequestID)
	actor := strings.TrimSpace(in.Actor)
	if actor == "" {
		actor = "sla_monitor"
	}

	overdue := make([]SLAOverdueItem, 0)
	reminded := 0

	ids := make([]string, 0, len(part.requests))
	for id := range part.requests {
		if reqFilter != "" && id != reqFilter {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		r := cloneRequest(part.requests[id])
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
			part.requests[id] = cloneRequest(r)
			s.appendAuditLocked(
				part,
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

	ver := VerifyAuditChain(part.auditLedger)
	return &SLAAndAuditReport{
		CheckedAt:         now,
		OverdueCount:      len(overdue),
		RemindedCount:     reminded,
		OverdueItems:      overdue,
		AuditVerification: ver,
	}, nil
}

func (s *MemStore) VerifyAuditChain(ctx context.Context) (*AuditVerification, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	part := s.partitionReadLocked(scope)
	if part == nil {
		ver := VerifyAuditChain(nil)
		return &ver, nil
	}
	ver := VerifyAuditChain(part.auditLedger)
	return &ver, nil
}

func (s *MemStore) PendingCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, part := range s.tenants {
		for _, r := range part.requests {
			if r.Status == StatusPending {
				n++
			}
		}
	}
	return n
}

func (s *MemStore) appendAuditLocked(part *memTenantPartition, requestID, requestNo, actor, action string, stageIdx int, fromStatus, toStatus, targetUser, comment string, details map[string]any, ts time.Time) AuditEntry {
	prevHash := AuditGenesisPrevHash
	if len(part.auditLedger) > 0 {
		prevHash = part.auditLedger[len(part.auditLedger)-1].EntryHash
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
	part.auditLedger = append(part.auditLedger, entry)
	return entry
}

// verifyHeadEntry performs O(1) verification on the latest head entry of a tenant's audit ledger.
func verifyHeadEntry(ledger []AuditEntry) AuditVerification {
	if len(ledger) == 0 {
		return AuditVerification{
			Verified:       true,
			TotalEntries:   0,
			CheckedEntries: 0,
			HeadHash:       AuditGenesisPrevHash,
			Message:        "审计链为空，状态正常",
		}
	}
	head := ledger[len(ledger)-1]
	recomputed := ComputeAuditEntryHash(head)
	if recomputed != head.EntryHash {
		return AuditVerification{
			Verified:       false,
			TotalEntries:   len(ledger),
			CheckedEntries: 1,
			BrokenAtSeq:    head.Seq,
			ExpectedHash:   recomputed,
			ActualHash:     head.EntryHash,
			HeadHash:       head.EntryHash,
			Message:        fmt.Sprintf("审计链头节点 #%d 检测到内容篡改", head.Seq),
		}
	}
	return AuditVerification{
		Verified:       true,
		TotalEntries:   len(ledger),
		CheckedEntries: 1,
		HeadHash:       head.EntryHash,
		Message:        fmt.Sprintf("O(1) 审计链头校验通过（共 %d 条记录）", len(ledger)),
	}
}

// verifyRequestTrailAndHead verifies every audit entry belonging to a single request plus O(1) head checkpoint.
func verifyRequestTrailAndHead(trail []AuditEntry, ledger []AuditEntry) AuditVerification {
	headVer := verifyHeadEntry(ledger)
	if !headVer.Verified {
		return headVer
	}
	for i, e := range trail {
		recomputed := ComputeAuditEntryHash(e)
		if recomputed != e.EntryHash {
			return AuditVerification{
				Verified:       false,
				TotalEntries:   len(ledger),
				CheckedEntries: i,
				BrokenAtSeq:    e.Seq,
				ExpectedHash:   recomputed,
				ActualHash:     e.EntryHash,
				HeadHash:       headVer.HeadHash,
				Message:        fmt.Sprintf("审批单审计记录 #%d 检测到内容篡改", e.Seq),
			}
		}
	}
	headVer.CheckedEntries = len(trail)
	headVer.Message = fmt.Sprintf("审批单 %d 条审计记录及链头哈希校验通过", len(trail))
	return headVer
}
