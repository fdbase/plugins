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
	"time"
)

var (
	ErrDraftNotFound     = errors.New("draft not found")
	ErrInvalidTransition = errors.New("invalid draft status transition")
	ErrBlockingRedlines  = errors.New("draft has blocking pre-check errors")
)

// StoreConfig controls persistence and business defaults for DraftStore.
type StoreConfig struct {
	StorePath       string
	CompanyName     string
	CompanyNameZH   string
	DefaultCurrency string
	MinMarginPct    float64
	Now             func() time.Time
}

type persistedSnapshot struct {
	Version int           `json:"version"`
	Seq     uint64        `json:"seq"`
	Drafts  []*OrderDraft `json:"drafts"`
}

// DraftStore manages order drafts with full concurrency safety and optional atomic JSON persistence.
type DraftStore struct {
	mu      sync.RWMutex
	cfg     StoreConfig
	seq     uint64
	drafts  map[string]*OrderDraft
	order   []string          // insertion order of draft IDs
	idemIdx map[string]string // idempotency_key -> draft_id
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
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if strings.TrimSpace(cfg.CompanyName) == "" {
		cfg.CompanyName = "FDBase Trading Co., Ltd."
	}
	if strings.TrimSpace(cfg.CompanyNameZH) == "" {
		cfg.CompanyNameZH = "星核商贸有限公司"
	}
	cfg.DefaultCurrency = normalizeCurrency(cfg.DefaultCurrency, "CNY")
	if cfg.MinMarginPct < 0 {
		cfg.MinMarginPct = 15
	}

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
			s.idemIdx[cp.IdempotencyKey] = cp.ID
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

// Ingest parses unstructured input, runs redline pre-checks, and stores a pending draft.
func (s *DraftStore) Ingest(in IngestInput) (*IngestOutput, error) {
	now := s.cfg.Now().UTC()
	defCurr := normalizeCurrency(in.DefaultCurr, s.cfg.DefaultCurrency)
	minMargin := s.cfg.MinMarginPct
	if in.MinMarginPct != nil {
		minMargin = *in.MinMarginPct
	}
	idemKey := strings.TrimSpace(in.IdempotencyKey)

	// Fast idempotency check under read lock before parsing.
	if idemKey != "" {
		s.mu.RLock()
		if existingID, ok := s.idemIdx[idemKey]; ok {
			if existing, ok2 := s.drafts[existingID]; ok2 {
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
	if idemKey != "" {
		if existingID, ok := s.idemIdx[idemKey]; ok {
			if existing, ok2 := s.drafts[existingID]; ok2 {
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
	if idemKey != "" {
		s.idemIdx[idemKey] = id
	}
	if err := s.persistLocked(); err != nil {
		// Roll back in-memory state if persistence failed.
		delete(s.drafts, id)
		s.order = s.order[:len(s.order)-1]
		if idemKey != "" {
			delete(s.idemIdx, idemKey)
		}
		s.seq--
		return nil, err
	}
	return &IngestOutput{Draft: draft.Clone()}, nil
}

// Get returns a deep copy of a single draft by ID.
func (s *DraftStore) Get(id string) (*OrderDraft, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrDraftNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.drafts[id]
	if !ok {
		return nil, ErrDraftNotFound
	}
	return d.Clone(), nil
}

// List filters and returns drafts in reverse chronological (newest first) order.
func (s *DraftStore) List(in ListDraftsInput) *ListDraftsOutput {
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
		if d == nil {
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
	offset := in.Offset
	if offset < 0 {
		offset = 0
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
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
	}
}

// Confirm transitions a pending draft to confirmed (idempotently), applies optional patches,
// and immediately generates Quote MD/HTML, Reconciliation JSON, and Weekly Report.
func (s *DraftStore) Confirm(in ConfirmDraftInput) (*ConfirmDraftOutput, error) {
	id := strings.TrimSpace(in.DraftID)
	if id == "" {
		return nil, errors.New("draft_id is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	orig, ok := s.drafts[id]
	if !ok {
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

	// Hard invariants: customer name and at least one valid line item must be present even if Force=true.
	if strings.TrimSpace(cand.CustomerName) == "" {
		return nil, fmt.Errorf("%w: 缺少客户名称，请通过 patch.customer_name 补充后再确认", ErrBlockingRedlines)
	}
	if len(cand.Items) == 0 {
		return nil, fmt.Errorf("%w: 缺少商品明细，请通过 patch.items 补充后再确认", ErrBlockingRedlines)
	}
	for i, it := range cand.Items {
		if strings.TrimSpace(it.Name) == "" || it.Quantity <= 0 || it.UnitPriceCents <= 0 {
			return nil, fmt.Errorf("%w: 第 %d 行商品缺少有效品名、数量或单价", ErrBlockingRedlines, i+1)
		}
	}

	if cand.BlockingAlerts > 0 && !in.Force {
		var msgs []string
		for _, a := range cand.Alerts {
			if a.Severity == SeverityError {
				msgs = append(msgs, a.MessageZH)
			}
		}
		return nil, fmt.Errorf("%w: %s（若已人工核实无误，可传入 force=true 强制确认）", ErrBlockingRedlines, strings.Join(msgs, "；"))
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

	// Generate artifact 3: Updated personal weekly report including this newly confirmed order.
	allDrafts := make([]*OrderDraft, 0, len(s.order))
	for _, did := range s.order {
		if did == id {
			allDrafts = append(allDrafts, cand)
		} else if d := s.drafts[did]; d != nil {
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

// Reject transitions a pending draft to rejected (idempotently) with a recorded reason.
func (s *DraftStore) Reject(in RejectDraftInput) (*RejectDraftOutput, error) {
	id := strings.TrimSpace(in.DraftID)
	if id == "" {
		return nil, errors.New("draft_id is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	orig, ok := s.drafts[id]
	if !ok {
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

// RenderQuote renders a quotation/confirmation sheet for any existing draft.
func (s *DraftStore) RenderQuote(in RenderQuoteInput) (*QuoteArtifacts, error) {
	d, err := s.Get(in.DraftID)
	if err != nil {
		return nil, err
	}
	now := s.cfg.Now().UTC()
	compEN := fallbackStr(in.CompanyName, s.cfg.CompanyName)
	compZH := fallbackStr(in.CompanyNameZH, s.cfg.CompanyNameZH)
	q := RenderQuotation(d, compEN, compZH, in.Language, in.ValidDays, now)
	return &q, nil
}

// WeeklyReport aggregates orders for a target ISO week and optional owner.
func (s *DraftStore) WeeklyReport(in WeeklyReportInput) (*WeeklyReport, error) {
	s.mu.RLock()
	all := make([]*OrderDraft, 0, len(s.order))
	for _, id := range s.order {
		if d := s.drafts[id]; d != nil {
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

// Stats returns live counts of drafts by status for health checks.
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

func applyDraftPatch(d *OrderDraft, p *DraftPatch) {
	if p == nil || d == nil {
		return
	}
	if p.CustomerName != nil {
		d.CustomerName = strings.TrimSpace(*p.CustomerName)
	}
	if p.ContactName != nil {
		d.ContactName = strings.TrimSpace(*p.ContactName)
	}
	if p.ContactPhone != nil {
		d.ContactPhone = strings.TrimSpace(*p.ContactPhone)
	}
	if p.ContactEmail != nil {
		d.ContactEmail = strings.TrimSpace(*p.ContactEmail)
	}
	if p.Currency != nil && strings.TrimSpace(*p.Currency) != "" {
		d.Currency = normalizeCurrency(*p.Currency, d.Currency)
	}
	if p.DeliveryDate != nil {
		d.DeliveryDate = strings.TrimSpace(*p.DeliveryDate)
	}
	if p.Owner != nil && strings.TrimSpace(*p.Owner) != "" {
		d.Owner = strings.TrimSpace(*p.Owner)
	}
	if p.Notes != nil {
		d.Notes = strings.TrimSpace(*p.Notes)
	}
	if len(p.Items) > 0 {
		items := make([]LineItem, len(p.Items))
		copy(items, p.Items)
		d.Items = items
		// If caller patched line items without setting a new stated_total_cents, clear old stated total mismatch.
		if p.StatedTotalCents == nil {
			d.StatedTotalCents = 0
		}
	}
	if p.StatedTotalCents != nil {
		d.StatedTotalCents = *p.StatedTotalCents
	}
}
