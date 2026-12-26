package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type examTenantBucket struct {
	suites   map[string]*ExamSuite // tenant-owned suites keyed by suite ID
	bySlug   map[string]string     // slug -> suite ID
	runs     map[string]*ExamRun   // keyed by run ID
	runOrder []string              // insertion order (newest appended)
	idemRuns map[string]string     // idempotency_key -> run ID
	certs    map[string][]*CertificationRecord
}

// MemStore is a thread-safe, strictly tenant-partitioned in-memory ExamStorage
// with shared read-only built-in starter exam packs.
type MemStore struct {
	mu            sync.RWMutex
	cfg           StoreConfig
	suiteSeq      int64
	runSeq        int64
	certSeq       int64
	builtinSuites map[string]*ExamSuite
	builtinBySlug map[string]string
	tenants       map[string]*examTenantBucket
}

var _ ExamStorage = (*MemStore)(nil)

// NewMemStore initializes a tenant-partitioned in-memory store with shared read-only starter packs.
func NewMemStore(cfg StoreConfig) *MemStore {
	norm := normalizeStoreConfig(cfg)
	ms := &MemStore{
		cfg:           norm,
		builtinSuites: make(map[string]*ExamSuite),
		builtinBySlug: make(map[string]string),
		tenants:       make(map[string]*examTenantBucket),
	}
	for _, s := range BuiltinStarterSuites(norm.Now()) {
		cp := cloneSuite(s)
		ms.builtinSuites[cp.ID] = cp
		ms.builtinBySlug[cp.Slug] = cp.ID
	}
	return ms
}

func (m *MemStore) Mode() string { return StorageModeMemory }

func (m *MemStore) Close() {}

func (m *MemStore) tenantKey(ctx context.Context) (string, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return "", err
	}
	return scope.OrgID + "\x00" + scope.SpaceID, nil
}

func (m *MemStore) bucketLocked(key string) *examTenantBucket {
	b, ok := m.tenants[key]
	if !ok {
		b = &examTenantBucket{
			suites:   make(map[string]*ExamSuite),
			bySlug:   make(map[string]string),
			runs:     make(map[string]*ExamRun),
			runOrder: make([]string, 0),
			idemRuns: make(map[string]string),
			certs:    make(map[string][]*CertificationRecord),
		}
		m.tenants[key] = b
	}
	return b
}

func (m *MemStore) lookupSuiteLocked(b *examTenantBucket, idOrSlug string) *ExamSuite {
	key := strings.TrimSpace(idOrSlug)
	if key == "" {
		return nil
	}
	if b != nil {
		if s, ok := b.suites[key]; ok {
			return s
		}
		if id, ok := b.bySlug[key]; ok {
			if s, ok2 := b.suites[id]; ok2 {
				return s
			}
		}
	}
	if s, ok := m.builtinSuites[key]; ok {
		return s
	}
	if id, ok := m.builtinBySlug[key]; ok {
		if s, ok2 := m.builtinSuites[id]; ok2 {
			return s
		}
	}
	return nil
}

func (m *MemStore) Stats() (suites, runs, passed, blocked, hold int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	suites = len(m.builtinSuites)
	for _, b := range m.tenants {
		suites += len(b.suites)
		runs += len(b.runs)
		for _, r := range b.runs {
			switch r.Verdict {
			case VerdictPassCertified:
				passed++
			case VerdictBlockedRedline:
				blocked++
			default:
				hold++
			}
		}
	}
	return
}

func (m *MemStore) UpsertSuite(ctx context.Context, in UpsertSuiteInput) (*ExamSuite, error) {
	tkey, err := m.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	now := m.cfg.Now().UTC()
	threshold := in.PassThresholdBps
	if threshold <= 0 {
		threshold = m.cfg.DefaultPassThresholdBps
	}
	candidate := &ExamSuite{
		ID:               strings.TrimSpace(in.ID),
		Slug:             strings.TrimSpace(in.Slug),
		Name:             strings.TrimSpace(in.Name),
		Description:      strings.TrimSpace(in.Description),
		TargetRole:       strings.TrimSpace(in.TargetRole),
		PassThresholdBps: threshold,
		Cases:            in.Cases,
		CreatedBy:        fallbackStr(in.CreatedBy, "default"),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := ValidateSuite(candidate); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.bucketLocked(tkey)

	var existing *ExamSuite
	if candidate.ID != "" {
		existing = b.suites[candidate.ID]
	}
	if existing == nil {
		if existingID, ok := b.bySlug[candidate.Slug]; ok {
			existing = b.suites[existingID]
		}
	}
	if existing != nil {
		if existing.Slug != candidate.Slug {
			if conflictID, ok := b.bySlug[candidate.Slug]; ok && conflictID != existing.ID {
				return nil, fmt.Errorf("%w: suite slug %q already belongs to %q", ErrInvalidInput, candidate.Slug, conflictID)
			}
			delete(b.bySlug, existing.Slug)
		}
		candidate.ID = existing.ID
		candidate.IsBuiltin = false
		candidate.CreatedAt = existing.CreatedAt
		candidate.CreatedBy = existing.CreatedBy
	} else {
		if candidate.ID == "" {
			m.suiteSeq++
			candidate.ID = fmt.Sprintf("suite_%06d", m.suiteSeq)
		}
		candidate.IsBuiltin = false
	}

	stored := cloneSuite(candidate)
	b.suites[stored.ID] = stored
	b.bySlug[stored.Slug] = stored.ID
	return cloneSuite(stored), nil
}

func (m *MemStore) GetSuite(ctx context.Context, idOrSlug string) (*ExamSuite, error) {
	tkey, err := m.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s := m.lookupSuiteLocked(m.tenants[tkey], idOrSlug)
	if s == nil {
		return nil, ErrSuiteNotFound
	}
	return cloneSuite(s), nil
}

func (m *MemStore) ListSuites(ctx context.Context) ([]*ExamSuite, error) {
	tkey, err := m.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	merged := make(map[string]*ExamSuite, len(m.builtinSuites))
	for _, s := range m.builtinSuites {
		merged[s.Slug] = cloneSuite(s)
	}
	if b, ok := m.tenants[tkey]; ok {
		for _, s := range b.suites {
			merged[s.Slug] = cloneSuite(s)
		}
	}

	out := make([]*ExamSuite, 0, len(merged))
	for _, s := range merged {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsBuiltin != out[j].IsBuiltin {
			return out[i].IsBuiltin
		}
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemStore) RunExam(ctx context.Context, in RunExamInput) (*RunExamOutput, error) {
	tkey, err := m.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	in.SuiteID = strings.TrimSpace(in.SuiteID)
	in.CandidateName = strings.TrimSpace(in.CandidateName)
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	if in.SuiteID == "" {
		return nil, fmt.Errorf("%w: suite_id is required", ErrInvalidInput)
	}
	if in.CandidateName == "" {
		return nil, fmt.Errorf("%w: candidate_name is required", ErrInvalidInput)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.bucketLocked(tkey)

	if in.IdempotencyKey != "" {
		if existingID, ok := b.idemRuns[in.IdempotencyKey]; ok {
			if existing, ok2 := b.runs[existingID]; ok2 {
				return &RunExamOutput{Run: cloneRun(existing), Idempotent: true}, nil
			}
		}
	}

	suite := m.lookupSuiteLocked(b, in.SuiteID)
	if suite == nil {
		return nil, ErrSuiteNotFound
	}

	if len(in.Responses) == 0 && strings.TrimSpace(in.DemoMode) != "" {
		in.Responses = BuildDemoResponses(suite, in.DemoMode)
	}
	if len(in.Responses) == 0 {
		return nil, fmt.Errorf("%w: responses or demo_mode is required", ErrInvalidInput)
	}

	m.runSeq++
	runID := fmt.Sprintf("run_%06d", m.runSeq)
	run, err := GradeExam(suite, in, runID, m.cfg.Now())
	if err != nil {
		m.runSeq--
		return nil, err
	}

	stored := cloneRun(run)
	b.runs[stored.ID] = stored
	b.runOrder = append(b.runOrder, stored.ID)
	if stored.IdempotencyKey != "" {
		b.idemRuns[stored.IdempotencyKey] = stored.ID
	}
	return &RunExamOutput{Run: cloneRun(stored), Idempotent: false}, nil
}

func (m *MemStore) GetRun(ctx context.Context, runID string) (*ExamRun, error) {
	tkey, err := m.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(runID)
	if key == "" {
		return nil, ErrRunNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.tenants[tkey]
	if !ok {
		return nil, ErrRunNotFound
	}
	r, ok := b.runs[key]
	if !ok {
		return nil, ErrRunNotFound
	}
	return cloneRun(r), nil
}

func (m *MemStore) ListRuns(ctx context.Context, in ListRunsInput) (*ListRunsOutput, error) {
	tkey, err := m.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := &ListRunsOutput{Runs: []*ExamRun{}}
	b, ok := m.tenants[tkey]
	if !ok {
		return out, nil
	}

	suiteFilter := strings.TrimSpace(in.SuiteID)
	if suiteFilter != "" {
		if s := m.lookupSuiteLocked(b, suiteFilter); s != nil {
			suiteFilter = s.ID
		}
	}
	verdictFilter := strings.ToUpper(strings.TrimSpace(in.Verdict))
	if verdictFilter == "ALL" {
		verdictFilter = ""
	}
	candFilter := strings.ToLower(strings.TrimSpace(in.CandidateName))

	matched := make([]*ExamRun, 0, len(b.runOrder))
	for i := len(b.runOrder) - 1; i >= 0; i-- {
		r := b.runs[b.runOrder[i]]
		if r == nil {
			continue
		}
		if suiteFilter != "" && r.SuiteID != suiteFilter {
			continue
		}
		if verdictFilter != "" && r.Verdict != verdictFilter {
			continue
		}
		if candFilter != "" && !strings.Contains(strings.ToLower(r.CandidateName), candFilter) {
			continue
		}
		matched = append(matched, r)
		out.Total++
		switch r.Verdict {
		case VerdictPassCertified:
			out.Passed++
		case VerdictBlockedRedline:
			out.Blocked++
		default:
			out.Hold++
		}
	}

	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := in.Offset
	if offset < 0 {
		offset = 0
	}
	if offset < len(matched) {
		end := offset + limit
		if end > len(matched) {
			end = len(matched)
		}
		for _, r := range matched[offset:end] {
			out.Runs = append(out.Runs, cloneRun(r))
		}
	}
	return out, nil
}

func (m *MemStore) CompareRuns(ctx context.Context, in CompareRunsInput) (*RunComparison, error) {
	base, err := m.GetRun(ctx, in.BaselineRunID)
	if err != nil {
		return nil, fmt.Errorf("baseline %w", err)
	}
	cand, err := m.GetRun(ctx, in.CandidateRunID)
	if err != nil {
		return nil, fmt.Errorf("candidate %w", err)
	}
	return CompareExamRuns(base, cand)
}

func (m *MemStore) CertifyGate(ctx context.Context, in CertifyGateInput) (*CertificationRecord, error) {
	tkey, err := m.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.tenants[tkey]
	if !ok {
		return nil, ErrRunNotFound
	}

	run := b.runs[strings.TrimSpace(in.RunID)]
	if run == nil {
		return nil, ErrRunNotFound
	}
	var baseline *ExamRun
	if strings.TrimSpace(in.BaselineRunID) != "" {
		baseline = b.runs[strings.TrimSpace(in.BaselineRunID)]
		if baseline == nil {
			return nil, fmt.Errorf("baseline %w", ErrRunNotFound)
		}
	}

	m.certSeq++
	certID := fmt.Sprintf("cert_%06d", m.certSeq)
	rec, err := evaluateCertificationDecision(run, baseline, in, certID, m.cfg.Now())
	if err != nil {
		m.certSeq--
		return nil, err
	}
	b.certs[run.ID] = append([]*CertificationRecord{cloneCert(rec)}, b.certs[run.ID]...)
	return cloneCert(rec), nil
}

func (m *MemStore) ListCertifications(ctx context.Context, runID string) ([]*CertificationRecord, error) {
	tkey, err := m.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(runID)
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.tenants[tkey]
	if !ok {
		return []*CertificationRecord{}, nil
	}
	list := b.certs[key]
	out := make([]*CertificationRecord, 0, len(list))
	for _, c := range list {
		out = append(out, cloneCert(c))
	}
	return out, nil
}
