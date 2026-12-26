package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type persistedSnapshot struct {
	Version int           `json:"version"`
	Seq     uint64        `json:"seq"`
	Drafts  []*OrderDraft `json:"drafts"`
}

// DraftStore manages order drafts with full concurrency safety, strict (org_id, space_id)
// tenant isolation, and optional atomic JSON persistence.
type DraftStore struct {
	mu      sync.RWMutex
	cfg     StoreConfig
	seq     uint64
	drafts  map[string]*OrderDraft
	order   []string          // insertion order of draft IDs
	idemIdx map[string]string // tenantIdemKey(scope, idempotency_key) -> draft_id
}

var _ DraftStorage = (*DraftStore)(nil)

func tenantIdemKey(scope appstorekit.TenantScope, idemKey string) string {
	norm := scope.Normalized()
	return norm.OrgID + "\x00" + norm.SpaceID + "\x00" + idemKey
}

func draftBelongsToTenant(d *OrderDraft, scope appstorekit.TenantScope) bool {
	if d == nil {
		return false
	}
	norm := scope.Normalized()
	return d.OrgID == norm.OrgID && d.SpaceID == norm.SpaceID
}

// validateStorePath rejects null/control bytes, parent-directory traversal segments, and bare root/current paths.
func validateStorePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, '\x00') || strings.ContainsAny(trimmed, "\r\n") {
		return "", errors.New("store_path contains forbidden control characters")
	}
	for _, seg := range strings.Split(filepath.ToSlash(trimmed), "/") {
		if seg == ".." {
			return "", errors.New("store_path path traversal segment \"..\" is forbidden")
		}
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == "/" {
		return "", fmt.Errorf("store_path cannot be %q", cleaned)
	}
	return cleaned, nil
}

// NewDraftStore constructs a DraftStore and loads existing JSON state if StorePath exists.
func NewDraftStore(cfg StoreConfig) (*DraftStore, error) {
	cleanPath, err := validateStorePath(cfg.StorePath)
	if err != nil {
		return nil, err
	}
	cfg.StorePath = cleanPath
	cfg = normalizeStoreConfig(cfg)

	s := &DraftStore{
		cfg:     cfg,
		drafts:  make(map[string]*OrderDraft),
		idemIdx: make(map[string]string),
	}
	if strings.TrimSpace(cfg.StorePath) != "" {
		if err := s.loadFromDisk(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *DraftStore) Mode() string { return StorageModeMemory }

func (s *DraftStore) Close() {}

func (s *DraftStore) loadFromDisk() error {
	raw, err := os.ReadFile(s.cfg.StorePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read store file %q: %w", s.cfg.StorePath, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var snap persistedSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("decode store file %q: %w", s.cfg.StorePath, err)
	}
	s.seq = snap.Seq
	for _, d := range snap.Drafts {
		if d == nil || strings.TrimSpace(d.ID) == "" {
			continue
		}
		cp := d.Clone()
		s.drafts[cp.ID] = cp
		s.order = append(s.order, cp.ID)
		if cp.IdempotencyKey != "" {
			key := tenantIdemKey(appstorekit.TenantScope{OrgID: cp.OrgID, SpaceID: cp.SpaceID}, cp.IdempotencyKey)
			s.idemIdx[key] = cp.ID
		}
	}
	return nil
}

// persistLocked atomically writes the store snapshot to disk. Caller MUST hold s.mu.Lock().
func (s *DraftStore) persistLocked() error {
	path := strings.TrimSpace(s.cfg.StorePath)
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create store directory: %w", err)
	}
	snap := persistedSnapshot{
		Version: 1,
		Seq:     s.seq,
		Drafts:  make([]*OrderDraft, 0, len(s.order)),
	}
	for _, id := range s.order {
		if d, ok := s.drafts[id]; ok {
			snap.Drafts = append(snap.Drafts, d)
		}
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal store snapshot: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".capture-store-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp store file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp store file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp store file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp store file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp store file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("atomic rename store file: %w", err)
	}
	cleanup = false
	return nil
}

// Ingest parses unstructured input, runs redline pre-checks, and stores a tenant-scoped pending draft.
func (s *DraftStore) Ingest(scope appstorekit.TenantScope, in IngestInput) (*IngestOutput, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	now := s.cfg.Now().UTC()
	defCurr := normalizeCurrency(in.DefaultCurr, s.cfg.DefaultCurrency)
	minMargin := s.cfg.MinMarginPct
	if in.MinMarginPct != nil {
		minMargin = *in.MinMarginPct
	}
	idemKey := strings.TrimSpace(in.IdempotencyKey)
	scopedIdemKey := ""
	if idemKey != "" {
		scopedIdemKey = tenantIdemKey(norm, idemKey)
	}

	// Fast idempotency check under read lock before parsing.
	if scopedIdemKey != "" {
		s.mu.RLock()
		if existingID, ok := s.idemIdx[scopedIdemKey]; ok {
			if existing, ok2 := s.drafts[existingID]; ok2 && draftBelongsToTenant(existing, norm) {
				out := &IngestOutput{Draft: existing.Clone(), Idempotent: true}
				s.mu.RUnlock()
				return out, nil
			}
		}
		s.mu.RUnlock()
	}

	parsed, err := ParseUnstructuredOrder(in.SourceType, in.RawText, defCurr, now)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Re-check idempotency under write lock to prevent concurrent duplicates.
	if scopedIdemKey != "" {
		if existingID, ok := s.idemIdx[scopedIdemKey]; ok {
			if existing, ok2 := s.drafts[existingID]; ok2 && draftBelongsToTenant(existing, norm) {
				return &IngestOutput{Draft: existing.Clone(), Idempotent: true}, nil
			}
		}
	}

	s.seq++
	id := fmt.Sprintf("drf_%06d", s.seq)
	quoteNo := fmt.Sprintf("QT-%s-%03d", now.Format("20060102"), s.seq)

	owner := strings.TrimSpace(in.Owner)
	if owner == "" {
		owner = "default"
	}

	draft := &OrderDraft{
		ID:                id,
		OrgID:             norm.OrgID,
		SpaceID:           norm.SpaceID,
		QuoteNo:           quoteNo,
		IdempotencyKey:    idemKey,
		Status:            DraftStatusPending,
		SourceType:        strings.ToLower(strings.TrimSpace(in.SourceType)),
		SourceRef:         strings.TrimSpace(in.SourceRef),
		Owner:             owner,
		RawText:           in.RawText,
		CustomerName:      parsed.CustomerName,
		ContactName:       parsed.ContactName,
		ContactPhone:      parsed.ContactPhone,
		ContactEmail:      parsed.ContactEmail,
		Currency:          parsed.Currency,
		DeliveryDate:      parsed.DeliveryDate,
		Items:             parsed.Items,
		StatedTotalCents:  parsed.StatedTotalCents,
		TotalCents:        parsed.TotalCents,
		Notes:             strings.TrimSpace(in.Notes),
		FieldEvidence:     parsed.FieldEvidence,
		OverallConfidence: parsed.OverallConfidence,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if draft.Items == nil {
		draft.Items = []LineItem{}
	}
	EvaluateRedlines(draft, minMargin, in.CostCatalog)

	s.drafts[id] = draft
	s.order = append(s.order, id)
	if scopedIdemKey != "" {
		s.idemIdx[scopedIdemKey] = id
	}
	if err := s.persistLocked(); err != nil {
		// Roll back in-memory state if persistence failed.
		delete(s.drafts, id)
		s.order = s.order[:len(s.order)-1]
		if scopedIdemKey != "" {
			delete(s.idemIdx, scopedIdemKey)
		}
		s.seq--
		return nil, err
	}
	return &IngestOutput{Draft: draft.Clone()}, nil
}

// Get returns a deep copy of a single tenant-owned draft by ID.
func (s *DraftStore) Get(scope appstorekit.TenantScope, id string) (*OrderDraft, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrDraftNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.drafts[id]
	if !ok || !draftBelongsToTenant(d, norm) {
		return nil, ErrDraftNotFound
	}
	return d.Clone(), nil
}

// Update edits a pending tenant-owned draft in place and re-runs redline pre-checks before confirmation.
func (s *DraftStore) Update(scope appstorekit.TenantScope, id string, patch *DraftPatch) (*OrderDraft, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrDraftNotFound
	}
	if patch == nil {
		return nil, errors.New("patch payload is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	orig, ok := s.drafts[id]
	if !ok || !draftBelongsToTenant(orig, norm) {
		return nil, ErrDraftNotFound
	}
	if orig.Status != DraftStatusPending {
		return nil, fmt.Errorf("%w: draft %q has status %q and cannot be edited", ErrInvalidTransition, id, orig.Status)
	}

	cand := orig.Clone()
	applyDraftPatch(cand, patch)
	EvaluateRedlines(cand, s.cfg.MinMarginPct, patch.CostCatalog)
	cand.UpdatedAt = s.cfg.Now().UTC()

	s.drafts[id] = cand
	if err := s.persistLocked(); err != nil {
		s.drafts[id] = orig
		return nil, err
	}
	return cand.Clone(), nil
}

// List filters and returns tenant-owned drafts in reverse chronological (newest first) order.
func (s *DraftStore) List(scope appstorekit.TenantScope, in ListDraftsInput) (*ListDraftsOutput, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	statusFilter := strings.ToLower(strings.TrimSpace(in.Status))
	if statusFilter == "" {
		statusFilter = "all"
	}
	ownerFilter := strings.TrimSpace(in.Owner)
	sourceFilter := strings.ToLower(strings.TrimSpace(in.SourceType))
	customerFilter := strings.ToLower(strings.TrimSpace(in.Customer))

	var pending, confirmed, rejected int
	matched := make([]*OrderDraft, 0, len(s.order))

	// Iterate newest first.
	for i := len(s.order) - 1; i >= 0; i-- {
		d := s.drafts[s.order[i]]
		if !draftBelongsToTenant(d, norm) {
			continue
		}
		switch d.Status {
		case DraftStatusPending:
			pending++
		case DraftStatusConfirmed:
			confirmed++
		case DraftStatusRejected:
			rejected++
		}
		if statusFilter != "all" && d.Status != statusFilter {
			continue
		}
		if ownerFilter != "" && !strings.EqualFold(d.Owner, ownerFilter) {
			continue
		}
		if sourceFilter != "" && d.SourceType != sourceFilter {
			continue
		}
		if customerFilter != "" && !strings.Contains(strings.ToLower(d.CustomerName), customerFilter) {
			continue
		}
		matched = append(matched, d.Clone())
	}

	totalMatched := len(matched)
	limit, offset := normalizeListPagination(in.Limit, in.Offset)
	if offset >= len(matched) {
		matched = []*OrderDraft{}
	} else {
		end := offset + limit
		if end > len(matched) {
			end = len(matched)
		}
		matched = matched[offset:end]
	}

	return &ListDraftsOutput{
		Total:     totalMatched,
		Pending:   pending,
		Confirmed: confirmed,
		Rejected:  rejected,
		Returned:  len(matched),
		Drafts:    matched,
	}, nil
}

// Confirm transitions a pending tenant-owned draft to confirmed (idempotently), applies optional patches,
// and immediately generates Quote MD/HTML, Reconciliation JSON, and Weekly Report.
func (s *DraftStore) Confirm(scope appstorekit.TenantScope, in ConfirmDraftInput) (*ConfirmDraftOutput, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.DraftID)
	if id == "" {
		return nil, errors.New("draft_id is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	orig, ok := s.drafts[id]
	if !ok || !draftBelongsToTenant(orig, norm) {
		return nil, ErrDraftNotFound
	}

	// Idempotent confirm: already confirmed -> return existing artifacts.
	if orig.Status == DraftStatusConfirmed {
		var art ConfirmedArtifacts
		if orig.Artifacts != nil {
			art = *orig.Artifacts
		}
		return &ConfirmDraftOutput{
			Draft:      orig.Clone(),
			Artifacts:  art,
			Idempotent: true,
		}, nil
	}
	if orig.Status == DraftStatusRejected {
		return nil, fmt.Errorf("%w: draft %q was already rejected (%s)", ErrInvalidTransition, id, orig.RejectReason)
	}

	// Work on a clone so failed validation/persistence leaves stored draft untouched.
	cand := orig.Clone()
	var costCatalog map[string]int64
	if in.Patch != nil {
		applyDraftPatch(cand, in.Patch)
		costCatalog = in.Patch.CostCatalog
	}
	EvaluateRedlines(cand, s.cfg.MinMarginPct, costCatalog)

	if err := validateConfirmInvariants(cand, in.Force); err != nil {
		return nil, err
	}

	now := s.cfg.Now().UTC()
	cand.Status = DraftStatusConfirmed
	cand.ConfirmedAt = &now
	cand.UpdatedAt = now
	if cb := strings.TrimSpace(in.ConfirmedBy); cb != "" {
		cand.ConfirmedBy = cb
	} else {
		cand.ConfirmedBy = cand.Owner
	}

	// Generate artifact 1: Bilingual/localized Quotation Markdown & HTML.
	compEN := fallbackStr(in.CompanyName, s.cfg.CompanyName)
	compZH := fallbackStr(in.CompanyNameZH, s.cfg.CompanyNameZH)
	quote := RenderQuotation(cand, compEN, compZH, in.Language, in.ValidDays, now)

	// Generate artifact 2: Structured Reconciliation JSON.
	rec := BuildReconciliationRecord(cand, now)

	// Generate artifact 3: Updated personal weekly report scoped strictly to this tenant.
	allDrafts := make([]*OrderDraft, 0, len(s.order))
	for _, did := range s.order {
		if did == id {
			allDrafts = append(allDrafts, cand)
		} else if d := s.drafts[did]; draftBelongsToTenant(d, norm) {
			allDrafts = append(allDrafts, d)
		}
	}
	weekly, err := BuildWeeklyReport(allDrafts, "", now.Format("2006-01-02"), cand.Owner, now)
	if err != nil {
		return nil, fmt.Errorf("build weekly report: %w", err)
	}

	artifacts := ConfirmedArtifacts{
		Quote:          quote,
		Reconciliation: rec,
		WeeklyReport:   weekly,
	}
	cand.Artifacts = &artifacts

	s.drafts[id] = cand
	if err := s.persistLocked(); err != nil {
		s.drafts[id] = orig
		return nil, err
	}

	outDraft := cand.Clone()
	return &ConfirmDraftOutput{
		Draft:     outDraft,
		Artifacts: *outDraft.Artifacts,
	}, nil
}

// Reject transitions a pending tenant-owned draft to rejected (idempotently) with a recorded reason.
func (s *DraftStore) Reject(scope appstorekit.TenantScope, in RejectDraftInput) (*RejectDraftOutput, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.DraftID)
	if id == "" {
		return nil, errors.New("draft_id is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	orig, ok := s.drafts[id]
	if !ok || !draftBelongsToTenant(orig, norm) {
		return nil, ErrDraftNotFound
	}
	if orig.Status == DraftStatusRejected {
		return &RejectDraftOutput{
			Draft:      orig.Clone(),
			Idempotent: true,
		}, nil
	}
	if orig.Status == DraftStatusConfirmed {
		return nil, fmt.Errorf("%w: draft %q is already confirmed and cannot be rejected", ErrInvalidTransition, id)
	}

	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return nil, errors.New("reason is required when rejecting a draft")
	}

	now := s.cfg.Now().UTC()
	cand := orig.Clone()
	cand.Status = DraftStatusRejected
	cand.RejectReason = reason
	cand.RejectedAt = &now
	cand.UpdatedAt = now
	if rb := strings.TrimSpace(in.RejectedBy); rb != "" {
		cand.RejectedBy = rb
	} else {
		cand.RejectedBy = cand.Owner
	}

	s.drafts[id] = cand
	if err := s.persistLocked(); err != nil {
		s.drafts[id] = orig
		return nil, err
	}
	return &RejectDraftOutput{Draft: cand.Clone()}, nil
}

// RenderQuote renders a quotation/confirmation sheet for any existing tenant-owned draft.
func (s *DraftStore) RenderQuote(scope appstorekit.TenantScope, in RenderQuoteInput) (*QuoteArtifacts, error) {
	d, err := s.Get(scope, in.DraftID)
	if err != nil {
		return nil, err
	}
	now := s.cfg.Now().UTC()
	compEN := fallbackStr(in.CompanyName, s.cfg.CompanyName)
	compZH := fallbackStr(in.CompanyNameZH, s.cfg.CompanyNameZH)
	q := RenderQuotation(d, compEN, compZH, in.Language, in.ValidDays, now)
	return &q, nil
}

// WeeklyReport aggregates tenant-owned orders for a target ISO week and optional owner.
func (s *DraftStore) WeeklyReport(scope appstorekit.TenantScope, in WeeklyReportInput) (*WeeklyReport, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	all := make([]*OrderDraft, 0, len(s.order))
	for _, id := range s.order {
		if d := s.drafts[id]; draftBelongsToTenant(d, norm) {
			all = append(all, d.Clone())
		}
	}
	s.mu.RUnlock()

	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.Before(all[j].CreatedAt) })
	rep, err := BuildWeeklyReport(all, in.Week, in.Date, in.Owner, s.cfg.Now().UTC())
	if err != nil {
		return nil, err
	}
	return &rep, nil
}

// Stats returns aggregate counts for operational health probes (memory store only).
func (s *DraftStore) Stats() (total, pending, confirmed, rejected int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, d := range s.drafts {
		total++
		switch d.Status {
		case DraftStatusPending:
			pending++
		case DraftStatusConfirmed:
			confirmed++
		case DraftStatusRejected:
			rejected++
		}
	}
	return
}
