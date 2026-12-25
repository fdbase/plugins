package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemStore is a concurrency-safe full in-memory Store implementation covering all 10 app_pm tables.
type MemStore struct {
	mu           sync.RWMutex
	boards       map[string]*Board
	cycles       map[string]*Cycle
	milestones   map[string]*Milestone
	items        map[string]*WorkItem
	dependencies map[string]*Dependency
	comments     map[string]*Comment
	intakes      map[string]*IntakeItem
	extLinks     map[string]*ExternalLink
	risks        map[string]*RiskSnapshot
	activities   []ActivityLog
	nextActID    int64
}

// NewMemStore creates an empty initialized MemStore.
func NewMemStore() *MemStore {
	return &MemStore{
		boards:       make(map[string]*Board),
		cycles:       make(map[string]*Cycle),
		milestones:   make(map[string]*Milestone),
		items:        make(map[string]*WorkItem),
		dependencies: make(map[string]*Dependency),
		comments:     make(map[string]*Comment),
		intakes:      make(map[string]*IntakeItem),
		extLinks:     make(map[string]*ExternalLink),
		risks:        make(map[string]*RiskSnapshot),
		nextActID:    1,
	}
}

func (s *MemStore) Close() {}

func cloneBoard(b *Board) *Board {
	if b == nil {
		return nil
	}
	cp := *b
	if b.BudgetCents != nil {
		v := *b.BudgetCents
		cp.BudgetCents = &v
	}
	if b.ActualCostCents != nil {
		v := *b.ActualCostCents
		cp.ActualCostCents = &v
	}
	if b.DeletedAt != nil {
		t := *b.DeletedAt
		cp.DeletedAt = &t
	}
	cp.WorkflowStates = append([]string(nil), b.WorkflowStates...)
	if b.DefaultApprovalPolicy != nil {
		cp.DefaultApprovalPolicy = cloneAnyMap(b.DefaultApprovalPolicy)
	}
	if b.MemberRoles != nil {
		cp.MemberRoles = make(map[string]string, len(b.MemberRoles))
		for k, v := range b.MemberRoles {
			cp.MemberRoles[k] = v
		}
	}
	return &cp
}

func cloneCycle(c *Cycle) *Cycle {
	if c == nil {
		return nil
	}
	cp := *c
	if c.DeletedAt != nil {
		t := *c.DeletedAt
		cp.DeletedAt = &t
	}
	if c.MetricsSnapshot != nil {
		cp.MetricsSnapshot = cloneAnyMap(c.MetricsSnapshot)
	}
	return &cp
}

func cloneMilestone(m *Milestone) *Milestone {
	if m == nil {
		return nil
	}
	cp := *m
	if m.CompletedAt != nil {
		t := *m.CompletedAt
		cp.CompletedAt = &t
	}
	if m.DeletedAt != nil {
		t := *m.DeletedAt
		cp.DeletedAt = &t
	}
	cp.LinkedURIs = append([]string(nil), m.LinkedURIs...)
	return &cp
}

func cloneWorkItem(it *WorkItem) *WorkItem {
	if it == nil {
		return nil
	}
	cp := *it
	if it.HourlyCostCents != nil {
		v := *it.HourlyCostCents
		cp.HourlyCostCents = &v
	}
	if it.CostCents != nil {
		v := *it.CostCents
		cp.CostCents = &v
	}
	if it.CompletedAt != nil {
		t := *it.CompletedAt
		cp.CompletedAt = &t
	}
	if it.SyncedAt != nil {
		t := *it.SyncedAt
		cp.SyncedAt = &t
	}
	if it.DeletedAt != nil {
		t := *it.DeletedAt
		cp.DeletedAt = &t
	}
	cp.Labels = append([]string(nil), it.Labels...)
	cp.LinkedURIs = append([]string(nil), it.LinkedURIs...)
	if it.CustomFields != nil {
		cp.CustomFields = cloneAnyMap(it.CustomFields)
	}
	return &cp
}

func cloneComment(c *Comment) *Comment {
	if c == nil {
		return nil
	}
	cp := *c
	if c.DeletedAt != nil {
		t := *c.DeletedAt
		cp.DeletedAt = &t
	}
	return &cp
}

func cloneIntake(in *IntakeItem) *IntakeItem {
	if in == nil {
		return nil
	}
	cp := *in
	if in.ReviewedAt != nil {
		t := *in.ReviewedAt
		cp.ReviewedAt = &t
	}
	if in.ProposedPayload != nil {
		cp.ProposedPayload = cloneAnyMap(in.ProposedPayload)
	}
	cp.DuplicateCandidates = append([]DuplicateCandidate(nil), in.DuplicateCandidates...)
	return &cp
}

func cloneExtLink(l *ExternalLink) *ExternalLink {
	if l == nil {
		return nil
	}
	cp := *l
	if l.Metadata != nil {
		cp.Metadata = cloneAnyMap(l.Metadata)
	}
	return &cp
}

func cloneRiskSnapshot(r *RiskSnapshot) *RiskSnapshot {
	if r == nil {
		return nil
	}
	cp := *r
	cp.AtRiskMilestones = append([]RiskMilestoneAlert(nil), r.AtRiskMilestones...)
	cp.BlockedItems = append([]RiskItemAlert(nil), r.BlockedItems...)
	cp.OverdueItems = append([]RiskItemAlert(nil), r.OverdueItems...)
	cp.CriticalPathIDs = append([]string(nil), r.CriticalPathIDs...)
	cp.ProposedReschedules = append([]RescheduleProposal(nil), r.ProposedReschedules...)
	return &cp
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch tv := v.(type) {
		case map[string]any:
			out[k] = cloneAnyMap(tv)
		case []string:
			out[k] = append([]string(nil), tv...)
		case []any:
			cp := make([]any, len(tv))
			copy(cp, tv)
			out[k] = cp
		default:
			out[k] = v
		}
	}
	return out
}

// --- Boards ---

func (s *MemStore) CreateBoard(_ context.Context, b *Board) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.boards {
		if existing.DeletedAt == nil && existing.OrgID == b.OrgID && existing.SpaceID == b.SpaceID && strings.EqualFold(existing.KeyPrefix, b.KeyPrefix) {
			return ErrDuplicateKey
		}
	}
	s.boards[b.ID] = cloneBoard(b)
	return nil
}

func (s *MemStore) GetBoard(_ context.Context, id string) (*Board, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.boards[id]
	if !ok || b.DeletedAt != nil {
		return nil, ErrNotFound
	}
	return cloneBoard(b), nil
}

func (s *MemStore) ListBoards(_ context.Context, orgID, spaceID string) ([]Board, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Board, 0, len(s.boards))
	for _, b := range s.boards {
		if b.DeletedAt != nil {
			continue
		}
		if orgID != "" && b.OrgID != orgID {
			continue
		}
		if spaceID != "" && b.SpaceID != spaceID {
			continue
		}
		out = append(out, *cloneBoard(b))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (s *MemStore) UpdateBoard(_ context.Context, b *Board, expectedVersion int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.boards[b.ID]
	if !ok || cur.DeletedAt != nil {
		return ErrNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return ErrConflictVersion
	}
	b.Version = cur.Version + 1
	b.LastItemNumber = cur.LastItemNumber
	s.boards[b.ID] = cloneBoard(b)
	return nil
}

func (s *MemStore) SoftDeleteBoard(_ context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.boards[id]
	if !ok || cur.DeletedAt != nil {
		return ErrNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return ErrConflictVersion
	}
	t := deletedAt
	cur.DeletedAt = &t
	cur.Version++
	cur.UpdatedAt = deletedAt
	return nil
}

func (s *MemStore) NextItemNumber(_ context.Context, boardID string) (int64, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.boards[boardID]
	if !ok || cur.DeletedAt != nil {
		return 0, "", ErrNotFound
	}
	cur.LastItemNumber++
	return cur.LastItemNumber, fmt.Sprintf("%s-%d", cur.KeyPrefix, cur.LastItemNumber), nil
}

// --- Cycles ---

func (s *MemStore) CreateCycle(_ context.Context, c *Cycle) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cycles[c.ID] = cloneCycle(c)
	return nil
}

func (s *MemStore) GetCycle(_ context.Context, id string) (*Cycle, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.cycles[id]
	if !ok || c.DeletedAt != nil {
		return nil, ErrNotFound
	}
	return cloneCycle(c), nil
}

func (s *MemStore) ListCycles(_ context.Context, boardID string) ([]Cycle, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Cycle, 0)
	for _, c := range s.cycles {
		if c.DeletedAt != nil {
			continue
		}
		if boardID != "" && c.BoardID != boardID {
			continue
		}
		out = append(out, *cloneCycle(c))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartDate == out[j].StartDate {
			return out[i].ID < out[j].ID
		}
		return out[i].StartDate < out[j].StartDate
	})
	return out, nil
}

func (s *MemStore) UpdateCycle(_ context.Context, c *Cycle, expectedVersion int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.cycles[c.ID]
	if !ok || cur.DeletedAt != nil {
		return ErrNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return ErrConflictVersion
	}
	c.Version = cur.Version + 1
	s.cycles[c.ID] = cloneCycle(c)
	return nil
}

// --- Milestones ---

func (s *MemStore) CreateMilestone(_ context.Context, m *Milestone) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.milestones[m.ID] = cloneMilestone(m)
	return nil
}

func (s *MemStore) GetMilestone(_ context.Context, id string) (*Milestone, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.milestones[id]
	if !ok || m.DeletedAt != nil {
		return nil, ErrNotFound
	}
	return cloneMilestone(m), nil
}

func (s *MemStore) ListMilestones(_ context.Context, boardID string) ([]Milestone, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Milestone, 0)
	for _, m := range s.milestones {
		if m.DeletedAt != nil {
			continue
		}
		if boardID != "" && m.BoardID != boardID {
			continue
		}
		out = append(out, *cloneMilestone(m))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TargetDate == out[j].TargetDate {
			return out[i].ID < out[j].ID
		}
		return out[i].TargetDate < out[j].TargetDate
	})
	return out, nil
}

func (s *MemStore) UpdateMilestone(_ context.Context, m *Milestone, expectedVersion int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.milestones[m.ID]
	if !ok || cur.DeletedAt != nil {
		return ErrNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return ErrConflictVersion
	}
	m.Version = cur.Version + 1
	s.milestones[m.ID] = cloneMilestone(m)
	return nil
}

// --- Work Items ---

func (s *MemStore) CreateWorkItem(_ context.Context, it *WorkItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if it.IdempotencyKey != "" {
		for _, ex := range s.items {
			if ex.DeletedAt == nil && ex.OrgID == it.OrgID && ex.SpaceID == it.SpaceID && ex.IdempotencyKey == it.IdempotencyKey {
				*it = *cloneWorkItem(ex)
				return nil
			}
		}
	}
	s.items[it.ID] = cloneWorkItem(it)
	return nil
}

func (s *MemStore) GetWorkItem(_ context.Context, id string) (*WorkItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	it, ok := s.items[id]
	if !ok || it.DeletedAt != nil {
		return nil, ErrNotFound
	}
	return cloneWorkItem(it), nil
}

func (s *MemStore) GetWorkItemByIdempotencyKey(_ context.Context, orgID, spaceID, key string) (*WorkItem, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, it := range s.items {
		if it.DeletedAt == nil && it.OrgID == orgID && it.SpaceID == spaceID && it.IdempotencyKey == key {
			return cloneWorkItem(it), nil
		}
	}
	return nil, ErrNotFound
}

func (s *MemStore) ListWorkItems(_ context.Context, flt WorkItemFilter) ([]WorkItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	qLower := strings.ToLower(strings.TrimSpace(flt.Query))
	out := make([]WorkItem, 0)
	for _, it := range s.items {
		if !flt.IncludeDeleted && it.DeletedAt != nil {
			continue
		}
		if flt.OrgID != "" && it.OrgID != flt.OrgID {
			continue
		}
		if flt.SpaceID != "" && it.SpaceID != flt.SpaceID {
			continue
		}
		if flt.BoardID != "" && it.BoardID != flt.BoardID {
			continue
		}
		if flt.CycleID != "" && it.CycleID != flt.CycleID {
			continue
		}
		if flt.MilestoneID != "" && it.MilestoneID != flt.MilestoneID {
			continue
		}
		if flt.ParentID != "" && it.ParentID != flt.ParentID {
			continue
		}
		if flt.StatusCategory != "" && it.StatusCategory != flt.StatusCategory {
			continue
		}
		if flt.Priority != "" && it.Priority != flt.Priority {
			continue
		}
		if flt.Kind != "" && it.Kind != flt.Kind {
			continue
		}
		if flt.AssigneeID != "" && it.AssigneeID != flt.AssigneeID {
			continue
		}
		if flt.SourceSystem != "" && it.SourceSystem != flt.SourceSystem {
			continue
		}
		if flt.SourcePK != "" && it.SourcePK != flt.SourcePK {
			continue
		}
		if qLower != "" {
			if !strings.Contains(strings.ToLower(it.Title), qLower) &&
				!strings.Contains(strings.ToLower(it.ItemKey), qLower) &&
				!strings.Contains(strings.ToLower(it.DescriptionMD), qLower) {
				continue
			}
		}
		out = append(out, *cloneWorkItem(it))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RankLex != out[j].RankLex {
			return out[i].RankLex < out[j].RankLex
		}
		if out[i].ItemNumber != out[j].ItemNumber {
			return out[i].ItemNumber < out[j].ItemNumber
		}
		return out[i].ID < out[j].ID
	})
	if flt.Offset > 0 {
		if flt.Offset >= len(out) {
			return []WorkItem{}, nil
		}
		out = out[flt.Offset:]
	}
	if flt.Limit > 0 && len(out) > flt.Limit {
		out = out[:flt.Limit]
	}
	return out, nil
}

func (s *MemStore) UpdateWorkItem(_ context.Context, it *WorkItem, expectedVersion int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.items[it.ID]
	if !ok || cur.DeletedAt != nil {
		return ErrNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return ErrConflictVersion
	}
	it.Version = cur.Version + 1
	s.items[it.ID] = cloneWorkItem(it)
	return nil
}

func (s *MemStore) SoftDeleteWorkItem(_ context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.items[id]
	if !ok || cur.DeletedAt != nil {
		return ErrNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return ErrConflictVersion
	}
	t := deletedAt
	cur.DeletedAt = &t
	cur.Version++
	cur.UpdatedAt = deletedAt
	return nil
}

// --- Dependencies ---

func (s *MemStore) CreateDependency(_ context.Context, dep *Dependency) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ex := range s.dependencies {
		if ex.FromItemID == dep.FromItemID && ex.ToItemID == dep.ToItemID && ex.Relation == dep.Relation {
			*dep = *ex
			return nil
		}
	}
	cp := *dep
	s.dependencies[dep.ID] = &cp
	return nil
}

func (s *MemStore) DeleteDependency(_ context.Context, boardID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dep, ok := s.dependencies[id]
	if !ok || dep.BoardID != boardID {
		return ErrNotFound
	}
	delete(s.dependencies, id)
	return nil
}

func (s *MemStore) ListDependencies(_ context.Context, boardID string) ([]Dependency, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Dependency, 0)
	for _, d := range s.dependencies {
		if boardID != "" && d.BoardID != boardID {
			continue
		}
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// --- Comments ---

func (s *MemStore) CreateComment(_ context.Context, c *Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comments[c.ID] = cloneComment(c)
	return nil
}

func (s *MemStore) GetComment(_ context.Context, id string) (*Comment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.comments[id]
	if !ok || c.DeletedAt != nil {
		return nil, ErrNotFound
	}
	return cloneComment(c), nil
}

func (s *MemStore) ListComments(_ context.Context, itemID string) ([]Comment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Comment, 0)
	for _, c := range s.comments {
		if c.DeletedAt != nil {
			continue
		}
		if itemID != "" && c.ItemID != itemID {
			continue
		}
		out = append(out, *cloneComment(c))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *MemStore) ListBoardComments(_ context.Context, boardID string) ([]Comment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Comment, 0)
	for _, c := range s.comments {
		if c.DeletedAt != nil {
			continue
		}
		if boardID != "" && c.BoardID != boardID {
			continue
		}
		out = append(out, *cloneComment(c))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *MemStore) UpdateComment(_ context.Context, c *Comment, expectedVersion int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.comments[c.ID]
	if !ok || cur.DeletedAt != nil {
		return ErrNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return ErrConflictVersion
	}
	c.Version = cur.Version + 1
	s.comments[c.ID] = cloneComment(c)
	return nil
}

func (s *MemStore) SoftDeleteComment(_ context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.comments[id]
	if !ok || cur.DeletedAt != nil {
		return ErrNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return ErrConflictVersion
	}
	t := deletedAt
	cur.DeletedAt = &t
	cur.Version++
	cur.UpdatedAt = deletedAt
	return nil
}

// --- Intake Items ---

func (s *MemStore) CreateIntakeItem(_ context.Context, in *IntakeItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.intakes[in.ID] = cloneIntake(in)
	return nil
}

func (s *MemStore) GetIntakeItem(_ context.Context, id string) (*IntakeItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	in, ok := s.intakes[id]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneIntake(in), nil
}

func (s *MemStore) GetIntakeByDedupeHash(_ context.Context, orgID, spaceID, boardID, hash string) (*IntakeItem, error) {
	if hash == "" {
		return nil, ErrNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, in := range s.intakes {
		if in.OrgID == orgID && in.SpaceID == spaceID && in.BoardID == boardID && in.DedupeHash == hash {
			return cloneIntake(in), nil
		}
	}
	return nil, ErrNotFound
}

func (s *MemStore) ListIntakeItems(_ context.Context, orgID, spaceID, boardID, status string) ([]IntakeItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]IntakeItem, 0)
	for _, in := range s.intakes {
		if orgID != "" && in.OrgID != orgID {
			continue
		}
		if spaceID != "" && in.SpaceID != spaceID {
			continue
		}
		if boardID != "" && in.BoardID != boardID {
			continue
		}
		if status != "" && in.Status != status {
			continue
		}
		out = append(out, *cloneIntake(in))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *MemStore) UpdateIntakeItem(_ context.Context, in *IntakeItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.intakes[in.ID]; !ok {
		return ErrNotFound
	}
	s.intakes[in.ID] = cloneIntake(in)
	return nil
}

// --- External Links ---

func (s *MemStore) UpsertExternalLink(_ context.Context, link *ExternalLink) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, ex := range s.extLinks {
		if ex.OrgID == link.OrgID && ex.SpaceID == link.SpaceID && ex.SourceSystem == link.SourceSystem && ex.ExternalKey == link.ExternalKey {
			link.ID = id
			link.CreatedAt = ex.CreatedAt
			s.extLinks[id] = cloneExtLink(link)
			return nil
		}
	}
	s.extLinks[link.ID] = cloneExtLink(link)
	return nil
}

func (s *MemStore) ResolveExternalLink(_ context.Context, orgID, spaceID, sourceSystem, externalKey string) (*ExternalLink, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ex := range s.extLinks {
		if (orgID == "" || ex.OrgID == orgID) &&
			(spaceID == "" || ex.SpaceID == spaceID) &&
			strings.EqualFold(ex.SourceSystem, sourceSystem) &&
			strings.EqualFold(ex.ExternalKey, externalKey) {
			return cloneExtLink(ex), nil
		}
	}
	return nil, ErrNotFound
}

func (s *MemStore) ListExternalLinks(_ context.Context, boardID string) ([]ExternalLink, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ExternalLink, 0)
	for _, ex := range s.extLinks {
		if boardID != "" && ex.BoardID != boardID {
			continue
		}
		out = append(out, *cloneExtLink(ex))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// --- Risk Snapshots ---

func (s *MemStore) CreateRiskSnapshot(_ context.Context, snap *RiskSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.risks[snap.ID] = cloneRiskSnapshot(snap)
	return nil
}

func (s *MemStore) ListRiskSnapshots(_ context.Context, boardID string, limit int) ([]RiskSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]RiskSnapshot, 0)
	for _, r := range s.risks {
		if boardID != "" && r.BoardID != boardID {
			continue
		}
		out = append(out, *cloneRiskSnapshot(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// --- Activity Logs ---

func (s *MemStore) AppendActivity(_ context.Context, log *ActivityLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	log.ID = s.nextActID
	s.nextActID++
	cp := *log
	cp.BeforeDiff = cloneAnyMap(log.BeforeDiff)
	cp.AfterDiff = cloneAnyMap(log.AfterDiff)
	s.activities = append(s.activities, cp)
	return nil
}

func (s *MemStore) ListActivities(_ context.Context, boardID, itemID string, limit int) ([]ActivityLog, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ActivityLog, 0)
	for i := len(s.activities) - 1; i >= 0; i-- {
		a := s.activities[i]
		if boardID != "" && a.BoardID != boardID {
			continue
		}
		if itemID != "" && a.ItemID != itemID {
			continue
		}
		cp := a
		cp.BeforeDiff = cloneAnyMap(a.BeforeDiff)
		cp.AfterDiff = cloneAnyMap(a.AfterDiff)
		out = append(out, cp)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *MemStore) ListActivitiesByApprovalID(_ context.Context, approvalID string) ([]ActivityLog, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ActivityLog, 0)
	for _, a := range s.activities {
		if a.ApprovalID == approvalID && approvalID != "" {
			cp := a
			cp.BeforeDiff = cloneAnyMap(a.BeforeDiff)
			cp.AfterDiff = cloneAnyMap(a.AfterDiff)
			out = append(out, cp)
		}
	}
	return out, nil
}

func (s *MemStore) ListPendingApprovalActivities(_ context.Context, orgID, spaceID string) ([]ActivityLog, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	decided := make(map[string]bool)
	for _, a := range s.activities {
		if a.ApprovalID != "" && (a.Action == "approval.applied" || a.Action == "approval.rejected") {
			decided[a.ApprovalID] = true
		}
	}
	out := make([]ActivityLog, 0)
	for i := len(s.activities) - 1; i >= 0; i-- {
		a := s.activities[i]
		if a.Action != "approval.proposed" || a.ApprovalID == "" || decided[a.ApprovalID] {
			continue
		}
		if orgID != "" && a.OrgID != orgID {
			continue
		}
		if spaceID != "" && a.SpaceID != spaceID {
			continue
		}
		cp := a
		cp.BeforeDiff = cloneAnyMap(a.BeforeDiff)
		cp.AfterDiff = cloneAnyMap(a.AfterDiff)
		out = append(out, cp)
	}
	return out, nil
}

// --- Space Lifecycle Cleanup ---

func (s *MemStore) CleanupSpace(_ context.Context, orgID, spaceID string, hardDelete bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	affected := 0
	for id, b := range s.boards {
		if b.SpaceID != spaceID || (orgID != "" && b.OrgID != orgID) {
			continue
		}
		if hardDelete {
			delete(s.boards, id)
		} else if b.DeletedAt == nil {
			t := now
			b.DeletedAt = &t
			b.Status = "cancelled"
			b.UpdatedAt = now
		}
		affected++
	}
	for id, c := range s.cycles {
		if c.SpaceID != spaceID || (orgID != "" && c.OrgID != orgID) {
			continue
		}
		if hardDelete {
			delete(s.cycles, id)
		} else if c.DeletedAt == nil {
			t := now
			c.DeletedAt = &t
		}
		affected++
	}
	for id, m := range s.milestones {
		if m.SpaceID != spaceID || (orgID != "" && m.OrgID != orgID) {
			continue
		}
		if hardDelete {
			delete(s.milestones, id)
		} else if m.DeletedAt == nil {
			t := now
			m.DeletedAt = &t
		}
		affected++
	}
	for id, it := range s.items {
		if it.SpaceID != spaceID || (orgID != "" && it.OrgID != orgID) {
			continue
		}
		if hardDelete {
			delete(s.items, id)
		} else if it.DeletedAt == nil {
			t := now
			it.DeletedAt = &t
		}
		affected++
	}
	if hardDelete {
		for id, d := range s.dependencies {
			if d.SpaceID == spaceID && (orgID == "" || d.OrgID == orgID) {
				delete(s.dependencies, id)
				affected++
			}
		}
		for id, c := range s.comments {
			if c.SpaceID == spaceID && (orgID == "" || c.OrgID == orgID) {
				delete(s.comments, id)
				affected++
			}
		}
		for id, in := range s.intakes {
			if in.SpaceID == spaceID && (orgID == "" || in.OrgID == orgID) {
				delete(s.intakes, id)
				affected++
			}
		}
		for id, l := range s.extLinks {
			if l.SpaceID == spaceID && (orgID == "" || l.OrgID == orgID) {
				delete(s.extLinks, id)
				affected++
			}
		}
		for id, r := range s.risks {
			if r.SpaceID == spaceID && (orgID == "" || r.OrgID == orgID) {
				delete(s.risks, id)
				affected++
			}
		}
	}
	return affected, nil
}
