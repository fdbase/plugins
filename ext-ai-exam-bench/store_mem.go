package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// MemStore is a thread-safe in-memory ExamStorage with pre-seeded starter exam packs.
type MemStore struct {
	mu       sync.RWMutex
	cfg      StoreConfig
	suiteSeq int64
	runSeq   int64
	certSeq  int64
	suites   map[string]*ExamSuite // keyed by suite ID
	bySlug   map[string]string     // slug -> suite ID
	runs     map[string]*ExamRun   // keyed by run ID
	runOrder []string              // insertion order (newest appended)
	idemRuns map[string]string     // idempotency_key -> run ID
	certs    map[string][]*CertificationRecord
}

var _ ExamStorage = (*MemStore)(nil)

// NewMemStore initializes an in-memory store pre-populated with built-in starter exam packs.
func NewMemStore(cfg StoreConfig) *MemStore {
	norm := normalizeStoreConfig(cfg)
	ms := &MemStore{
		cfg:      norm,
		suites:   make(map[string]*ExamSuite),
		bySlug:   make(map[string]string),
		runs:     make(map[string]*ExamRun),
		runOrder: make([]string, 0),
		idemRuns: make(map[string]string),
		certs:    make(map[string][]*CertificationRecord),
	}
	for _, s := range BuiltinStarterSuites(norm.Now()) {
		cp := cloneSuite(s)
		ms.suites[cp.ID] = cp
		ms.bySlug[cp.Slug] = cp.ID
	}
	return ms
}

func (m *MemStore) Mode() string { return StorageModeMemory }

func (m *MemStore) Close() {}

func (m *MemStore) Stats() (suites, runs, passed, blocked, hold int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	suites = len(m.suites)
	runs = len(m.runs)
	for _, r := range m.runs {
		switch r.Verdict {
		case VerdictPassCertified:
			passed++
		case VerdictBlockedRedline:
			blocked++
		default:
			hold++
		}
	}
	return
}

func (m *MemStore) UpsertSuite(in UpsertSuiteInput) (*ExamSuite, error) {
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

	var existing *ExamSuite
	if candidate.ID != "" {
		existing = m.suites[candidate.ID]
	}
	if existing == nil {
		if existingID, ok := m.bySlug[candidate.Slug]; ok {
			existing = m.suites[existingID]
		}
	}
	if existing != nil {
		if existing.Slug != candidate.Slug {
			if conflictID, ok := m.bySlug[candidate.Slug]; ok && conflictID != existing.ID {
				return nil, fmt.Errorf("%w: suite slug %q already belongs to %q", ErrInvalidInput, candidate.Slug, conflictID)
			}
			delete(m.bySlug, existing.Slug)
		}
		candidate.ID = existing.ID
		candidate.IsBuiltin = existing.IsBuiltin
		candidate.CreatedAt = existing.CreatedAt
		candidate.CreatedBy = existing.CreatedBy
	} else {
		if candidate.ID == "" {
			m.suiteSeq++
			candidate.ID = fmt.Sprintf("suite_%06d", m.suiteSeq)
		}
	}

	stored := cloneSuite(candidate)
	m.suites[stored.ID] = stored
	m.bySlug[stored.Slug] = stored.ID
	return cloneSuite(stored), nil
}

func (m *MemStore) GetSuite(idOrSlug string) (*ExamSuite, error) {
	key := strings.TrimSpace(idOrSlug)
	if key == "" {
		return nil, ErrSuiteNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.suites[key]; ok {
		return cloneSuite(s), nil
	}
	if id, ok := m.bySlug[key]; ok {
		if s, ok2 := m.suites[id]; ok2 {
			return cloneSuite(s), nil
		}
	}
	return nil, ErrSuiteNotFound
}

func (m *MemStore) ListSuites() ([]*ExamSuite, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*ExamSuite, 0, len(m.suites))
	for _, s := range m.suites {
		out = append(out, cloneSuite(s))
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

func (m *MemStore) RunExam(in RunExamInput) (*RunExamOutput, error) {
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

	if in.IdempotencyKey != "" {
		if existingID, ok := m.idemRuns[in.IdempotencyKey]; ok {
			if existing, ok2 := m.runs[existingID]; ok2 {
				return &RunExamOutput{Run: cloneRun(existing), Idempotent: true}, nil
			}
		}
	}

	suite := m.suites[in.SuiteID]
	if suite == nil {
		if id, ok := m.bySlug[in.SuiteID]; ok {
			suite = m.suites[id]
		}
	}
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
	m.runs[stored.ID] = stored
	m.runOrder = append(m.runOrder, stored.ID)
	if stored.IdempotencyKey != "" {
		m.idemRuns[stored.IdempotencyKey] = stored.ID
	}
	return &RunExamOutput{Run: cloneRun(stored), Idempotent: false}, nil
}

func (m *MemStore) GetRun(runID string) (*ExamRun, error) {
	key := strings.TrimSpace(runID)
	if key == "" {
		return nil, ErrRunNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.runs[key]
	if !ok {
		return nil, ErrRunNotFound
	}
	return cloneRun(r), nil
}

func (m *MemStore) ListRuns(in ListRunsInput) (*ListRunsOutput, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	suiteFilter := strings.TrimSpace(in.SuiteID)
	if suiteFilter != "" {
		if id, ok := m.bySlug[suiteFilter]; ok {
			suiteFilter = id
		}
	}
	verdictFilter := strings.ToUpper(strings.TrimSpace(in.Verdict))
	if verdictFilter == "ALL" {
		verdictFilter = ""
	}
	candFilter := strings.ToLower(strings.TrimSpace(in.CandidateName))

	matched := make([]*ExamRun, 0, len(m.runOrder))
	out := &ListRunsOutput{Runs: []*ExamRun{}}

	for i := len(m.runOrder) - 1; i >= 0; i-- {
		r := m.runs[m.runOrder[i]]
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

func (m *MemStore) CompareRuns(in CompareRunsInput) (*RunComparison, error) {
	base, err := m.GetRun(in.BaselineRunID)
	if err != nil {
		return nil, fmt.Errorf("baseline %w", err)
	}
	cand, err := m.GetRun(in.CandidateRunID)
	if err != nil {
		return nil, fmt.Errorf("candidate %w", err)
	}
	return CompareExamRuns(base, cand)
}

func (m *MemStore) CertifyGate(in CertifyGateInput) (*CertificationRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	run := m.runs[strings.TrimSpace(in.RunID)]
	if run == nil {
		return nil, ErrRunNotFound
	}
	var baseline *ExamRun
	if strings.TrimSpace(in.BaselineRunID) != "" {
		baseline = m.runs[strings.TrimSpace(in.BaselineRunID)]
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
	m.certs[run.ID] = append([]*CertificationRecord{cloneCert(rec)}, m.certs[run.ID]...)
	return cloneCert(rec), nil
}

func (m *MemStore) ListCertifications(runID string) ([]*CertificationRecord, error) {
	key := strings.TrimSpace(runID)
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := m.certs[key]
	out := make([]*CertificationRecord, 0, len(list))
	for _, c := range list {
		out = append(out, cloneCert(c))
	}
	return out, nil
}
