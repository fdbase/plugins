package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// EventPublisher dispatches domain events upstream to the host EventBus via `event.publish`.
type EventPublisher interface {
	PublishEvent(ctx context.Context, req extsdk.EventPublishRequest) (*extsdk.EventPublishResponse, error)
}

// ApprovalClient submits L1 HITL approval requests upstream to `core/approvals` via `approval.create`.
type ApprovalClient interface {
	CreateApproval(ctx context.Context, req extsdk.ApprovalCreateRequest) (*extsdk.ApprovalCreateResponse, error)
}

// Service implements all PM business rules, authorization, DAG guards, intake triage, and HITL approvals.
type Service struct {
	store     Store
	events    EventPublisher
	approvals ApprovalClient
	nowFn     func() time.Time
}

// NewService constructs a Service backed by store and optional host wire callbacks.
func NewService(store Store, events EventPublisher, approvals ApprovalClient) *Service {
	if store == nil {
		store = NewMemStore()
	}
	return &Service{
		store:     store,
		events:    events,
		approvals: approvals,
		nowFn:     func() time.Time { return time.Now().UTC() },
	}
}

func (s *Service) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) emitEvent(ctx context.Context, eventType, orgID, spaceID, subjectURI string, data map[string]any) {
	if s.events == nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	if len(raw) > extsdk.MaxWireEventPayloadBytes {
		// Trim payload to stay safely under PG17 NOTIFY envelope.
		raw, _ = json.Marshal(map[string]any{"truncated": true, "type": eventType})
	}
	_, _ = s.events.PublishEvent(ctx, extsdk.EventPublishRequest{
		ID:         newID("evt"),
		Type:       eventType,
		OrgID:      orgID,
		SpaceID:    spaceID,
		SubjectURI: subjectURI,
		Data:       raw,
	})
}

func (s *Service) requireBoardRead(ctx context.Context, p extsdk.Principal, boardID string) (*Board, error) {
	b, err := s.store.GetBoard(ctx, boardID)
	if err != nil {
		return nil, err
	}
	if !canReadBoard(p, b) {
		return nil, ErrForbidden
	}
	return b, nil
}

func (s *Service) requireBoardWrite(ctx context.Context, p extsdk.Principal, boardID string) (*Board, error) {
	b, err := s.store.GetBoard(ctx, boardID)
	if err != nil {
		return nil, err
	}
	if !canWriteBoard(p, b) {
		return nil, ErrForbidden
	}
	return b, nil
}

// --- Boards ---

type CreateBoardInput struct {
	SpaceID           string            `json:"space_id,omitempty"`
	Slug              string            `json:"slug,omitempty"`
	KeyPrefix         string            `json:"key_prefix"`
	Name              string            `json:"name"`
	Description       string            `json:"description,omitempty"`
	Visibility        string            `json:"visibility,omitempty"`
	Department        string            `json:"department,omitempty"`
	StartDate         string            `json:"start_date,omitempty"`
	TargetDate        string            `json:"target_date,omitempty"`
	ContextProjectURI string            `json:"context_project_uri,omitempty"`
	BudgetCents       *int64            `json:"budget_cents,omitempty"`
	ActualCostCents   *int64            `json:"actual_cost_cents,omitempty"`
	MemberRoles       map[string]string `json:"member_roles,omitempty"`
}

func (s *Service) CreateBoard(ctx context.Context, p extsdk.Principal, in CreateBoardInput) (*Board, error) {
	spaceID := effectiveSpaceID(p, in.SpaceID)
	if !canWriteSpace(p, spaceID) {
		return nil, ErrForbidden
	}
	name := strings.TrimSpace(in.Name)
	prefix := strings.ToUpper(strings.TrimSpace(in.KeyPrefix))
	if name == "" || prefix == "" || len(prefix) > 12 {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "项目板名称和代号（1–12位）均为必填项")
	}
	vis := strings.ToLower(strings.TrimSpace(in.Visibility))
	if vis == "" {
		vis = "space"
	}
	if vis != "space" && vis != "private" {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "可见性仅支持 space 或 private")
	}
	if in.ContextProjectURI != "" {
		if err := validateFDBURIs([]string{in.ContextProjectURI}); err != nil {
			return nil, err
		}
	}
	slug := strings.ToLower(strings.TrimSpace(in.Slug))
	if slug == "" {
		slug = strings.ToLower(prefix)
	}
	members := make(map[string]string)
	for k, v := range in.MemberRoles {
		members[k] = v
	}
	if p.UserID != "" {
		members[p.UserID] = "owner"
	}
	now := s.now()
	b := &Board{
		ID:                newID("brd"),
		OrgID:             effectiveOrgID(p),
		SpaceID:           spaceID,
		Slug:              slug,
		KeyPrefix:         prefix,
		Name:              name,
		Description:       strings.TrimSpace(in.Description),
		Status:            "active",
		Visibility:        vis,
		OwnerID:           p.UserID,
		Department:        strings.TrimSpace(in.Department),
		StartDate:         strings.TrimSpace(in.StartDate),
		TargetDate:        strings.TrimSpace(in.TargetDate),
		ContextProjectURI: strings.TrimSpace(in.ContextProjectURI),
		WorkflowStates:    []string{StatusBacklog, StatusTodo, StatusInProgress, StatusInReview, StatusBlocked, StatusDone},
		MemberRoles:       members,
		BudgetCents:       in.BudgetCents,
		ActualCostCents:   in.ActualCostCents,
		Version:           1,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := s.store.CreateBoard(ctx, b); err != nil {
		return nil, err
	}
	_ = s.store.AppendActivity(ctx, &ActivityLog{
		OrgID:     b.OrgID,
		SpaceID:   b.SpaceID,
		BoardID:   b.ID,
		Action:    "board.created",
		ActorType: "user",
		ActorID:   p.UserID,
		AfterDiff: map[string]any{"name": b.Name, "key_prefix": b.KeyPrefix, "visibility": b.Visibility},
		CreatedAt: now,
	})
	s.emitEvent(ctx, "ext.pm.board.created", b.OrgID, b.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/board/%s", b.SpaceID, b.ID), map[string]any{
		"board_id":   b.ID,
		"key_prefix": b.KeyPrefix,
		"name":       b.Name,
	})
	masked := maskBoardForPrincipal(p, *b)
	return &masked, nil
}

func (s *Service) ListBoards(ctx context.Context, p extsdk.Principal, spaceID string) ([]Board, error) {
	orgID := ""
	if p.OrgID != "" {
		orgID = p.OrgID
	}
	all, err := s.store.ListBoards(ctx, orgID, spaceID)
	if err != nil {
		return nil, err
	}
	out := make([]Board, 0, len(all))
	for i := range all {
		if !canReadBoard(p, &all[i]) {
			continue
		}
		out = append(out, maskBoardForPrincipal(p, all[i]))
	}
	return out, nil
}

func (s *Service) GetBoard(ctx context.Context, p extsdk.Principal, boardID string) (*Board, error) {
	b, err := s.requireBoardRead(ctx, p, boardID)
	if err != nil {
		return nil, err
	}
	masked := maskBoardForPrincipal(p, *b)
	return &masked, nil
}

type UpdateBoardInput struct {
	ExpectedVersion   int     `json:"expected_version"`
	Name              *string `json:"name,omitempty"`
	Description       *string `json:"description,omitempty"`
	Status            *string `json:"status,omitempty"`
	Visibility        *string `json:"visibility,omitempty"`
	Department        *string `json:"department,omitempty"`
	StartDate         *string `json:"start_date,omitempty"`
	TargetDate        *string `json:"target_date,omitempty"`
	ContextProjectURI *string `json:"context_project_uri,omitempty"`
	BudgetCents       *int64  `json:"budget_cents,omitempty"`
	ActualCostCents   *int64  `json:"actual_cost_cents,omitempty"`
}

func (s *Service) UpdateBoard(ctx context.Context, p extsdk.Principal, boardID string, in UpdateBoardInput) (*Board, error) {
	b, err := s.requireBoardWrite(ctx, p, boardID)
	if err != nil {
		return nil, err
	}
	before := map[string]any{"name": b.Name, "status": b.Status, "visibility": b.Visibility}
	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "项目板名称不能为空")
		}
		b.Name = strings.TrimSpace(*in.Name)
	}
	if in.Description != nil {
		b.Description = strings.TrimSpace(*in.Description)
	}
	if in.Status != nil {
		if !IsValidBoardStatus(*in.Status) {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的项目板状态")
		}
		b.Status = *in.Status
	}
	if in.Visibility != nil {
		if *in.Visibility != "space" && *in.Visibility != "private" {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的可见性设置")
		}
		b.Visibility = *in.Visibility
	}
	if in.Department != nil {
		b.Department = strings.TrimSpace(*in.Department)
	}
	if in.StartDate != nil {
		b.StartDate = strings.TrimSpace(*in.StartDate)
	}
	if in.TargetDate != nil {
		b.TargetDate = strings.TrimSpace(*in.TargetDate)
	}
	if in.ContextProjectURI != nil {
		if *in.ContextProjectURI != "" {
			if err := validateFDBURIs([]string{*in.ContextProjectURI}); err != nil {
				return nil, err
			}
		}
		b.ContextProjectURI = strings.TrimSpace(*in.ContextProjectURI)
	}
	if in.BudgetCents != nil {
		b.BudgetCents = in.BudgetCents
	}
	if in.ActualCostCents != nil {
		b.ActualCostCents = in.ActualCostCents
	}
	b.UpdatedAt = s.now()
	if err := s.store.UpdateBoard(ctx, b, in.ExpectedVersion); err != nil {
		return nil, err
	}
	_ = s.store.AppendActivity(ctx, &ActivityLog{
		OrgID:      b.OrgID,
		SpaceID:    b.SpaceID,
		BoardID:    b.ID,
		Action:     "board.updated",
		ActorType:  "user",
		ActorID:    p.UserID,
		BeforeDiff: before,
		AfterDiff:  map[string]any{"name": b.Name, "status": b.Status, "visibility": b.Visibility},
		CreatedAt:  b.UpdatedAt,
	})
	masked := maskBoardForPrincipal(p, *b)
	return &masked, nil
}

func (s *Service) SetBoardMember(ctx context.Context, p extsdk.Principal, boardID, userID, role string) (*Board, error) {
	b, err := s.requireBoardWrite(ctx, p, boardID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(userID) == "" {
		return nil, ErrInvalidInput
	}
	if b.MemberRoles == nil {
		b.MemberRoles = make(map[string]string)
	}
	if strings.TrimSpace(role) == "" {
		delete(b.MemberRoles, userID)
	} else {
		b.MemberRoles[userID] = strings.ToLower(strings.TrimSpace(role))
	}
	b.UpdatedAt = s.now()
	if err := s.store.UpdateBoard(ctx, b, b.Version); err != nil {
		return nil, err
	}
	masked := maskBoardForPrincipal(p, *b)
	return &masked, nil
}

func (s *Service) DeleteBoard(ctx context.Context, p extsdk.Principal, boardID string, expectedVersion int) error {
	b, err := s.requireBoardWrite(ctx, p, boardID)
	if err != nil {
		return err
	}
	now := s.now()
	if err := s.store.SoftDeleteBoard(ctx, b.ID, expectedVersion, now); err != nil {
		return err
	}
	s.emitEvent(ctx, "ext.pm.board.archived", b.OrgID, b.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/board/%s", b.SpaceID, b.ID), map[string]any{
		"board_id": b.ID,
	})
	return nil
}

// --- Cycles ---

type CreateCycleInput struct {
	Name           string  `json:"name"`
	Goal           string  `json:"goal,omitempty"`
	OwnerID        string  `json:"owner_id,omitempty"`
	StartDate      string  `json:"start_date"`
	EndDate        string  `json:"end_date"`
	CapacityPoints float64 `json:"capacity_points,omitempty"`
}

func (s *Service) CreateCycle(ctx context.Context, p extsdk.Principal, boardID string, in CreateCycleInput) (*Cycle, error) {
	b, err := s.requireBoardWrite(ctx, p, boardID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.StartDate) == "" || strings.TrimSpace(in.EndDate) == "" || in.EndDate < in.StartDate {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "迭代名称、开始日期与结束日期必填，且结束日期不可早于开始日期")
	}
	now := s.now()
	c := &Cycle{
		ID:             newID("cyc"),
		OrgID:          b.OrgID,
		SpaceID:        b.SpaceID,
		BoardID:        b.ID,
		Name:           strings.TrimSpace(in.Name),
		Goal:           strings.TrimSpace(in.Goal),
		Status:         "planned",
		OwnerID:        strings.TrimSpace(in.OwnerID),
		StartDate:      strings.TrimSpace(in.StartDate),
		EndDate:        strings.TrimSpace(in.EndDate),
		CapacityPoints: in.CapacityPoints,
		Version:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if c.OwnerID == "" {
		c.OwnerID = p.UserID
	}
	if err := s.store.CreateCycle(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *Service) ListCycles(ctx context.Context, p extsdk.Principal, boardID string) ([]Cycle, error) {
	if _, err := s.requireBoardRead(ctx, p, boardID); err != nil {
		return nil, err
	}
	cycles, err := s.store.ListCycles(ctx, boardID)
	if err != nil {
		return nil, err
	}
	items, _ := s.store.ListWorkItems(ctx, WorkItemFilter{BoardID: boardID})
	for i := range cycles {
		cycles[i].ProgressPct = computeGroupProgress(items, func(it WorkItem) bool { return it.CycleID == cycles[i].ID })
	}
	return cycles, nil
}

func (s *Service) StartCycle(ctx context.Context, p extsdk.Principal, cycleID string) (*Cycle, error) {
	c, err := s.store.GetCycle(ctx, cycleID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardWrite(ctx, p, c.BoardID); err != nil {
		return nil, err
	}
	c.Status = "active"
	c.UpdatedAt = s.now()
	if err := s.store.UpdateCycle(ctx, c, c.Version); err != nil {
		return nil, err
	}
	s.emitEvent(ctx, "ext.pm.cycle.started", c.OrgID, c.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/cycle/%s", c.SpaceID, c.ID), map[string]any{
		"cycle_id": c.ID, "board_id": c.BoardID, "name": c.Name,
	})
	return c, nil
}

func (s *Service) CompleteCycle(ctx context.Context, p extsdk.Principal, cycleID, rolloverToCycleID string) (*Cycle, int, error) {
	c, err := s.store.GetCycle(ctx, cycleID)
	if err != nil {
		return nil, 0, err
	}
	if _, err := s.requireBoardWrite(ctx, p, c.BoardID); err != nil {
		return nil, 0, err
	}
	items, err := s.store.ListWorkItems(ctx, WorkItemFilter{BoardID: c.BoardID, CycleID: c.ID})
	if err != nil {
		return nil, 0, err
	}
	now := s.now()
	doneCount := 0
	rolledCount := 0
	for i := range items {
		it := items[i]
		if it.StatusCategory == StatusDone {
			doneCount++
			continue
		}
		if it.StatusCategory == StatusCancelled {
			continue
		}
		// Roll over incomplete items to next cycle or backlog (empty CycleID).
		it.CycleID = strings.TrimSpace(rolloverToCycleID)
		it.UpdatedAt = now
		it.UpdatedBy = p.UserID
		if err := s.store.UpdateWorkItem(ctx, &it, it.Version); err == nil {
			rolledCount++
		}
	}
	total := len(items)
	pct := 0.0
	if total > 0 {
		pct = math.Round(float64(doneCount)/float64(total)*10000) / 100
	}
	c.Status = "completed"
	c.ProgressPct = pct
	c.MetricsSnapshot = map[string]any{
		"total_items":  total,
		"done_items":   doneCount,
		"rolled_over":  rolledCount,
		"rollover_to":  rolloverToCycleID,
		"completed_at": now.Format(time.RFC3339),
	}
	c.UpdatedAt = now
	if err := s.store.UpdateCycle(ctx, c, c.Version); err != nil {
		return nil, 0, err
	}
	s.emitEvent(ctx, "ext.pm.cycle.completed", c.OrgID, c.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/cycle/%s", c.SpaceID, c.ID), map[string]any{
		"cycle_id": c.ID, "done_items": doneCount, "rolled_over": rolledCount,
	})
	return c, rolledCount, nil
}

// --- Milestones ---

type CreateMilestoneInput struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	TargetDate  string   `json:"target_date"`
	OwnerID     string   `json:"owner_id,omitempty"`
	Status      string   `json:"status,omitempty"`
	LinkedURIs  []string `json:"linked_uris,omitempty"`
}

func (s *Service) CreateMilestone(ctx context.Context, p extsdk.Principal, boardID string, in CreateMilestoneInput) (*Milestone, error) {
	b, err := s.requireBoardWrite(ctx, p, boardID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.TargetDate) == "" {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "里程碑名称与目标日期均为必填项")
	}
	if err := validateFDBURIs(in.LinkedURIs); err != nil {
		return nil, err
	}
	st := strings.TrimSpace(in.Status)
	if st == "" {
		st = "planned"
	}
	if !IsValidMilestoneStatus(st) {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的里程碑状态")
	}
	now := s.now()
	m := &Milestone{
		ID:          newID("ms"),
		OrgID:       b.OrgID,
		SpaceID:     b.SpaceID,
		BoardID:     b.ID,
		Title:       strings.TrimSpace(in.Title),
		Description: strings.TrimSpace(in.Description),
		Status:      st,
		TargetDate:  strings.TrimSpace(in.TargetDate),
		OwnerID:     strings.TrimSpace(in.OwnerID),
		LinkedURIs:  append([]string(nil), in.LinkedURIs...),
		Version:     1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if m.OwnerID == "" {
		m.OwnerID = p.UserID
	}
	if err := s.store.CreateMilestone(ctx, m); err != nil {
		return nil, err
	}
	return m, nil
}

func (s *Service) ListMilestones(ctx context.Context, p extsdk.Principal, boardID string) ([]Milestone, error) {
	if _, err := s.requireBoardRead(ctx, p, boardID); err != nil {
		return nil, err
	}
	msList, err := s.store.ListMilestones(ctx, boardID)
	if err != nil {
		return nil, err
	}
	items, _ := s.store.ListWorkItems(ctx, WorkItemFilter{BoardID: boardID})
	for i := range msList {
		msList[i].ProgressPct = computeGroupProgress(items, func(it WorkItem) bool { return it.MilestoneID == msList[i].ID })
	}
	return msList, nil
}

type UpdateMilestoneInput struct {
	ExpectedVersion int      `json:"expected_version"`
	Title           *string  `json:"title,omitempty"`
	Description     *string  `json:"description,omitempty"`
	Status          *string  `json:"status,omitempty"`
	TargetDate      *string  `json:"target_date,omitempty"`
	OwnerID         *string  `json:"owner_id,omitempty"`
	LinkedURIs      []string `json:"linked_uris,omitempty"`
}

func (s *Service) UpdateMilestone(ctx context.Context, p extsdk.Principal, milestoneID string, in UpdateMilestoneInput) (*Milestone, error) {
	m, err := s.store.GetMilestone(ctx, milestoneID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardWrite(ctx, p, m.BoardID); err != nil {
		return nil, err
	}
	if in.Title != nil {
		m.Title = strings.TrimSpace(*in.Title)
	}
	if in.Description != nil {
		m.Description = strings.TrimSpace(*in.Description)
	}
	if in.Status != nil {
		if !IsValidMilestoneStatus(*in.Status) {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的里程碑状态")
		}
		m.Status = *in.Status
		if m.Status == "achieved" && m.CompletedAt == nil {
			t := s.now()
			m.CompletedAt = &t
		}
	}
	if in.TargetDate != nil {
		m.TargetDate = strings.TrimSpace(*in.TargetDate)
	}
	if in.OwnerID != nil {
		m.OwnerID = strings.TrimSpace(*in.OwnerID)
	}
	if in.LinkedURIs != nil {
		if err := validateFDBURIs(in.LinkedURIs); err != nil {
			return nil, err
		}
		m.LinkedURIs = append([]string(nil), in.LinkedURIs...)
	}
	m.UpdatedAt = s.now()
	if err := s.store.UpdateMilestone(ctx, m, in.ExpectedVersion); err != nil {
		return nil, err
	}
	if m.Status == "achieved" {
		s.emitEvent(ctx, "ext.pm.milestone.completed", m.OrgID, m.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/milestone/%s", m.SpaceID, m.ID), map[string]any{
			"milestone_id": m.ID, "board_id": m.BoardID, "title": m.Title,
		})
	} else if m.Status == "at_risk" || m.Status == "delayed" {
		s.emitEvent(ctx, "ext.pm.milestone.at_risk", m.OrgID, m.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/milestone/%s", m.SpaceID, m.ID), map[string]any{
			"milestone_id": m.ID, "board_id": m.BoardID, "title": m.Title, "target_date": m.TargetDate,
		})
	}
	return m, nil
}

// --- Work Items ---

type CreateWorkItemInput struct {
	BoardID          string         `json:"board_id"`
	ParentID         string         `json:"parent_id,omitempty"`
	CycleID          string         `json:"cycle_id,omitempty"`
	MilestoneID      string         `json:"milestone_id,omitempty"`
	Kind             string         `json:"kind,omitempty"`
	Title            string         `json:"title"`
	DescriptionMD    string         `json:"description_md,omitempty"`
	StatusCategory   string         `json:"status_category,omitempty"`
	StatusRaw        string         `json:"status_raw,omitempty"`
	Priority         string         `json:"priority,omitempty"`
	AssigneeID       string         `json:"assignee_id,omitempty"`
	StoryPoints      float64        `json:"story_points,omitempty"`
	HourlyCostCents  *int64         `json:"hourly_cost_cents,omitempty"`
	CostCents        *int64         `json:"cost_cents,omitempty"`
	InternalRiskNote string         `json:"internal_risk_note,omitempty"`
	StartDate        string         `json:"start_date,omitempty"`
	DueDate          string         `json:"due_date,omitempty"`
	RankLex          string         `json:"rank_lex,omitempty"`
	Labels           []string       `json:"labels,omitempty"`
	LinkedURIs       []string       `json:"linked_uris,omitempty"`
	CustomFields     map[string]any `json:"custom_fields,omitempty"`
	IdempotencyKey   string         `json:"idempotency_key,omitempty"`
}

func (s *Service) CreateWorkItem(ctx context.Context, p extsdk.Principal, in CreateWorkItemInput) (*WorkItem, error) {
	b, err := s.requireBoardWrite(ctx, p, in.BoardID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Title) == "" {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "工作项标题不能为空")
	}
	if err := validateFDBURIs(in.LinkedURIs); err != nil {
		return nil, err
	}
	if in.IdempotencyKey != "" {
		if existing, gErr := s.store.GetWorkItemByIdempotencyKey(ctx, b.OrgID, b.SpaceID, in.IdempotencyKey); gErr == nil {
			masked := maskWorkItemForPrincipal(p, *existing)
			return &masked, nil
		}
	}

	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		if in.ParentID != "" {
			kind = KindSubtask
		} else {
			kind = KindTask
		}
	}
	if !IsValidKind(kind) {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的工作项类型")
	}
	status := strings.TrimSpace(in.StatusCategory)
	if status == "" {
		status = StatusTodo
	}
	if !IsValidStatusCategory(status) {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的工作项状态")
	}
	statusRaw := strings.TrimSpace(in.StatusRaw)
	if statusRaw == "" {
		statusRaw = status
	}
	prio := strings.ToUpper(strings.TrimSpace(in.Priority))
	if prio == "" {
		prio = PriorityP2
	}
	if !IsValidPriority(prio) {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "优先级仅支持 P0/P1/P2/P3")
	}
	if in.ParentID != "" {
		par, pErr := s.store.GetWorkItem(ctx, in.ParentID)
		if pErr != nil || par.BoardID != b.ID {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "父工作项不存在或不属于同一项目板")
		}
	}

	num, itemKey, err := s.store.NextItemNumber(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	rank := strings.TrimSpace(in.RankLex)
	if rank == "" {
		rank = fmt.Sprintf("m%06d", num)
	}
	now := s.now()
	it := &WorkItem{
		ID:                newID("itm"),
		OrgID:             b.OrgID,
		SpaceID:           b.SpaceID,
		BoardID:           b.ID,
		ItemNumber:        num,
		ItemKey:           itemKey,
		ParentID:          strings.TrimSpace(in.ParentID),
		CycleID:           strings.TrimSpace(in.CycleID),
		MilestoneID:       strings.TrimSpace(in.MilestoneID),
		Kind:              kind,
		Title:             strings.TrimSpace(in.Title),
		DescriptionMD:     in.DescriptionMD,
		StatusRaw:         statusRaw,
		StatusCategory:    status,
		Priority:          prio,
		AssigneeID:        strings.TrimSpace(in.AssigneeID),
		ReporterID:        p.UserID,
		StoryPoints:       in.StoryPoints,
		HourlyCostCents:   in.HourlyCostCents,
		CostCents:         in.CostCents,
		InternalRiskNote:  in.InternalRiskNote,
		StartDate:         strings.TrimSpace(in.StartDate),
		DueDate:           strings.TrimSpace(in.DueDate),
		RankLex:           rank,
		Labels:            append([]string(nil), in.Labels...),
		LinkedURIs:        append([]string(nil), in.LinkedURIs...),
		CustomFields:      cloneAnyMap(in.CustomFields),
		Visibility:        "internal",
		SourceSystem:      "fdbase_pm",
		SyncMode:          "native",
		ContextProjectURI: b.ContextProjectURI,
		Version:           1,
		IdempotencyKey:    strings.TrimSpace(in.IdempotencyKey),
		CreatedBy:         p.UserID,
		UpdatedBy:         p.UserID,
		UpdatedByType:     "user",
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if status == StatusDone {
		t := now
		it.CompletedAt = &t
	}
	if err := s.store.CreateWorkItem(ctx, it); err != nil {
		return nil, err
	}
	_ = s.store.AppendActivity(ctx, &ActivityLog{
		OrgID:       it.OrgID,
		SpaceID:     it.SpaceID,
		BoardID:     it.BoardID,
		ItemID:      it.ID,
		ItemVersion: it.Version,
		Action:      "work_item.created",
		ActorType:   "user",
		ActorID:     p.UserID,
		AfterDiff:   map[string]any{"item_key": it.ItemKey, "title": it.Title, "status": it.StatusCategory, "priority": it.Priority},
		CreatedAt:   now,
	})
	_ = s.recomputeBoardProgress(ctx, b.ID)
	uri := fmt.Sprintf("fdb://%s/ext:ext-pm/item/%s", it.SpaceID, it.ID)
	s.emitEvent(ctx, "ext.pm.work_item.created", it.OrgID, it.SpaceID, uri, map[string]any{
		"item_id": it.ID, "item_key": it.ItemKey, "board_id": it.BoardID, "title": it.Title, "priority": it.Priority,
	})
	s.emitEvent(ctx, "resource.upserted", it.OrgID, it.SpaceID, uri, map[string]any{
		"uri": uri, "title": it.ItemKey + " " + it.Title, "kind": "item",
	})
	masked := maskWorkItemForPrincipal(p, *it)
	return &masked, nil
}

func (s *Service) GetWorkItem(ctx context.Context, p extsdk.Principal, itemID string) (*WorkItem, error) {
	it, err := s.store.GetWorkItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardRead(ctx, p, it.BoardID); err != nil {
		return nil, err
	}
	// Populate WBS subtask rollup.
	children, _ := s.store.ListWorkItems(ctx, WorkItemFilter{BoardID: it.BoardID, ParentID: it.ID})
	applySingleItemRollup(it, children)
	masked := maskWorkItemForPrincipal(p, *it)
	return &masked, nil
}

func (s *Service) ListWorkItems(ctx context.Context, p extsdk.Principal, flt WorkItemFilter) ([]WorkItem, error) {
	if p.OrgID != "" && flt.OrgID == "" {
		flt.OrgID = p.OrgID
	}
	// Preload accessible boards map so private boards are never leaked.
	boards, err := s.store.ListBoards(ctx, flt.OrgID, flt.SpaceID)
	if err != nil {
		return nil, err
	}
	allowedBoards := make(map[string]bool, len(boards))
	for i := range boards {
		if canReadBoard(p, &boards[i]) {
			allowedBoards[boards[i].ID] = true
		}
	}
	if flt.BoardID != "" && !allowedBoards[flt.BoardID] {
		return nil, ErrForbidden
	}

	raw, err := s.store.ListWorkItems(ctx, flt)
	if err != nil {
		return nil, err
	}
	// Compute WBS rollup counts across board items.
	allByParent := make(map[string][]WorkItem)
	filtered := make([]WorkItem, 0, len(raw))
	for _, it := range raw {
		if !allowedBoards[it.BoardID] {
			continue
		}
		if it.ParentID != "" {
			allByParent[it.ParentID] = append(allByParent[it.ParentID], it)
		}
		filtered = append(filtered, it)
	}
	for i := range filtered {
		applySingleItemRollup(&filtered[i], allByParent[filtered[i].ID])
		filtered[i] = maskWorkItemForPrincipal(p, filtered[i])
	}
	return filtered, nil
}

func applySingleItemRollup(it *WorkItem, children []WorkItem) {
	total := 0
	done := 0
	for _, ch := range children {
		if ch.DeletedAt != nil || ch.StatusCategory == StatusCancelled {
			continue
		}
		total++
		if ch.StatusCategory == StatusDone {
			done++
		}
	}
	it.SubtaskTotal = total
	it.SubtaskDone = done
	if total > 0 {
		it.ProgressPct = math.Round(float64(done)/float64(total)*10000) / 100
	} else if it.StatusCategory == StatusDone {
		it.ProgressPct = 100
	} else if it.StatusCategory == StatusInReview {
		it.ProgressPct = 80
	} else if it.StatusCategory == StatusInProgress {
		it.ProgressPct = 40
	}
}

type UpdateWorkItemInput struct {
	ExpectedVersion  int            `json:"expected_version"`
	Title            *string        `json:"title,omitempty"`
	DescriptionMD    *string        `json:"description_md,omitempty"`
	Kind             *string        `json:"kind,omitempty"`
	Priority         *string        `json:"priority,omitempty"`
	AssigneeID       *string        `json:"assignee_id,omitempty"`
	ParentID         *string        `json:"parent_id,omitempty"`
	CycleID          *string        `json:"cycle_id,omitempty"`
	MilestoneID      *string        `json:"milestone_id,omitempty"`
	StartDate        *string        `json:"start_date,omitempty"`
	DueDate          *string        `json:"due_date,omitempty"`
	StoryPoints      *float64       `json:"story_points,omitempty"`
	LoggedHours      *float64       `json:"logged_hours,omitempty"`
	HourlyCostCents  *int64         `json:"hourly_cost_cents,omitempty"`
	CostCents        *int64         `json:"cost_cents,omitempty"`
	InternalRiskNote *string        `json:"internal_risk_note,omitempty"`
	RankLex          *string        `json:"rank_lex,omitempty"`
	Labels           []string       `json:"labels,omitempty"`
	LinkedURIs       []string       `json:"linked_uris,omitempty"`
	CustomFields     map[string]any `json:"custom_fields,omitempty"`
	StatusCategory   *string        `json:"status_category,omitempty"`
	StatusRaw        *string        `json:"status_raw,omitempty"`
}

func (s *Service) UpdateWorkItem(ctx context.Context, p extsdk.Principal, itemID string, in UpdateWorkItemInput) (*WorkItem, error) {
	it, err := s.store.GetWorkItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardWrite(ctx, p, it.BoardID); err != nil {
		return nil, err
	}
	before := map[string]any{
		"title": it.Title, "status": it.StatusCategory, "priority": it.Priority,
		"assignee_id": it.AssigneeID, "due_date": it.DueDate, "cycle_id": it.CycleID,
	}
	oldStatus := it.StatusCategory

	if in.Title != nil {
		if strings.TrimSpace(*in.Title) == "" {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "工作项标题不能为空")
		}
		it.Title = strings.TrimSpace(*in.Title)
	}
	if in.DescriptionMD != nil {
		it.DescriptionMD = *in.DescriptionMD
	}
	if in.Kind != nil {
		if !IsValidKind(*in.Kind) {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的工作项类型")
		}
		it.Kind = *in.Kind
	}
	if in.Priority != nil {
		pr := strings.ToUpper(strings.TrimSpace(*in.Priority))
		if !IsValidPriority(pr) {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "优先级仅支持 P0/P1/P2/P3")
		}
		it.Priority = pr
	}
	if in.StatusCategory != nil {
		nextSt := strings.TrimSpace(*in.StatusCategory)
		if !CanTransitionStatus(it.StatusCategory, nextSt) {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_TRANSITION", fmt.Sprintf("不允许从 %s 直接流转到 %s", it.StatusCategory, nextSt))
		}
		it.StatusCategory = nextSt
		if in.StatusRaw == nil {
			it.StatusRaw = nextSt
		}
		if nextSt == StatusDone {
			t := s.now()
			it.CompletedAt = &t
		} else {
			it.CompletedAt = nil
		}
	}
	if in.StatusRaw != nil {
		it.StatusRaw = strings.TrimSpace(*in.StatusRaw)
	}
	if in.AssigneeID != nil {
		it.AssigneeID = strings.TrimSpace(*in.AssigneeID)
	}
	if in.ParentID != nil {
		if *in.ParentID == it.ID {
			return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "工作项不能以自身为父任务")
		}
		it.ParentID = strings.TrimSpace(*in.ParentID)
	}
	if in.CycleID != nil {
		it.CycleID = strings.TrimSpace(*in.CycleID)
	}
	if in.MilestoneID != nil {
		it.MilestoneID = strings.TrimSpace(*in.MilestoneID)
	}
	if in.StartDate != nil {
		it.StartDate = strings.TrimSpace(*in.StartDate)
	}
	if in.DueDate != nil {
		it.DueDate = strings.TrimSpace(*in.DueDate)
	}
	if in.StoryPoints != nil {
		it.StoryPoints = *in.StoryPoints
	}
	if in.LoggedHours != nil {
		it.LoggedHours = *in.LoggedHours
	}
	if in.HourlyCostCents != nil {
		it.HourlyCostCents = in.HourlyCostCents
	}
	if in.CostCents != nil {
		it.CostCents = in.CostCents
	}
	if in.InternalRiskNote != nil {
		it.InternalRiskNote = *in.InternalRiskNote
	}
	if in.RankLex != nil {
		it.RankLex = strings.TrimSpace(*in.RankLex)
	}
	if in.Labels != nil {
		it.Labels = append([]string(nil), in.Labels...)
	}
	if in.LinkedURIs != nil {
		if err := validateFDBURIs(in.LinkedURIs); err != nil {
			return nil, err
		}
		it.LinkedURIs = append([]string(nil), in.LinkedURIs...)
	}
	if in.CustomFields != nil {
		it.CustomFields = cloneAnyMap(in.CustomFields)
	}

	now := s.now()
	it.UpdatedBy = p.UserID
	it.UpdatedByType = "user"
	it.UpdatedAt = now
	if err := s.store.UpdateWorkItem(ctx, it, in.ExpectedVersion); err != nil {
		return nil, err
	}
	after := map[string]any{
		"title": it.Title, "status": it.StatusCategory, "priority": it.Priority,
		"assignee_id": it.AssigneeID, "due_date": it.DueDate, "cycle_id": it.CycleID,
	}
	_ = s.store.AppendActivity(ctx, &ActivityLog{
		OrgID:       it.OrgID,
		SpaceID:     it.SpaceID,
		BoardID:     it.BoardID,
		ItemID:      it.ID,
		ItemVersion: it.Version,
		Action:      "work_item.updated",
		ActorType:   "user",
		ActorID:     p.UserID,
		BeforeDiff:  before,
		AfterDiff:   after,
		CreatedAt:   now,
	})
	_ = s.recomputeBoardProgress(ctx, it.BoardID)
	uri := fmt.Sprintf("fdb://%s/ext:ext-pm/item/%s", it.SpaceID, it.ID)
	s.emitEvent(ctx, "ext.pm.work_item.updated", it.OrgID, it.SpaceID, uri, map[string]any{
		"item_id": it.ID, "item_key": it.ItemKey, "version": it.Version,
	})
	if oldStatus != it.StatusCategory {
		s.emitEvent(ctx, "ext.pm.work_item.status_changed", it.OrgID, it.SpaceID, uri, map[string]any{
			"item_id": it.ID, "item_key": it.ItemKey, "from": oldStatus, "to": it.StatusCategory,
		})
		if it.StatusCategory == StatusBlocked {
			s.emitEvent(ctx, "ext.pm.work_item.blocked", it.OrgID, it.SpaceID, uri, map[string]any{
				"item_id": it.ID, "item_key": it.ItemKey, "title": it.Title,
			})
		}
	}
	masked := maskWorkItemForPrincipal(p, *it)
	return &masked, nil
}

// TransitionWorkItem enforces state machine transition + optimistic lock.
func (s *Service) TransitionWorkItem(ctx context.Context, p extsdk.Principal, itemID, toStatus string, expectedVersion int) (*WorkItem, error) {
	return s.UpdateWorkItem(ctx, p, itemID, UpdateWorkItemInput{
		ExpectedVersion: expectedVersion,
		StatusCategory:  &toStatus,
	})
}

// DeleteWorkItem soft-deletes normal items directly, or submits an L1 HITL approval for P0 / Epic items.
func (s *Service) DeleteWorkItem(ctx context.Context, p extsdk.Principal, itemID string, expectedVersion int) (*PendingApprovalRecord, error) {
	it, err := s.store.GetWorkItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardWrite(ctx, p, it.BoardID); err != nil {
		return nil, err
	}
	if expectedVersion > 0 && it.Version != expectedVersion {
		return nil, ErrConflictVersion
	}
	// High-risk delete (P0 or Epic) routes through L1 HITL approval when approval client is wired.
	if (it.Priority == PriorityP0 || it.Kind == KindEpic) && s.approvals != nil {
		rec, err := s.createApprovalProposal(ctx, p, ApprovalKindItemDelete, extsdk.RiskL2, it.OrgID, it.SpaceID, it.BoardID, "work_item", it.ID, it.Version,
			map[string]any{"operation": "delete"},
			fmt.Sprintf("删除高优/史诗工作项 %s (%s)", it.ItemKey, it.Title),
		)
		return rec, err
	}
	now := s.now()
	if err := s.store.SoftDeleteWorkItem(ctx, it.ID, expectedVersion, now); err != nil {
		return nil, err
	}
	_ = s.store.AppendActivity(ctx, &ActivityLog{
		OrgID:       it.OrgID,
		SpaceID:     it.SpaceID,
		BoardID:     it.BoardID,
		ItemID:      it.ID,
		ItemVersion: it.Version + 1,
		Action:      "work_item.deleted",
		ActorType:   "user",
		ActorID:     p.UserID,
		CreatedAt:   now,
	})
	_ = s.recomputeBoardProgress(ctx, it.BoardID)
	uri := fmt.Sprintf("fdb://%s/ext:ext-pm/item/%s", it.SpaceID, it.ID)
	s.emitEvent(ctx, "ext.pm.work_item.deleted", it.OrgID, it.SpaceID, uri, map[string]any{"item_id": it.ID, "item_key": it.ItemKey})
	s.emitEvent(ctx, "resource.deleted", it.OrgID, it.SpaceID, uri, map[string]any{"uri": uri})
	return nil, nil
}

// --- Dependencies ---

type CreateDependencyInput struct {
	FromItemID string `json:"from_item_id"`
	ToItemID   string `json:"to_item_id"`
	Relation   string `json:"relation,omitempty"`
	LagDays    int    `json:"lag_days,omitempty"`
}

func (s *Service) CreateDependency(ctx context.Context, p extsdk.Principal, in CreateDependencyInput) (*Dependency, error) {
	rel := strings.TrimSpace(in.Relation)
	if rel == "" {
		rel = RelationBlocks
	}
	if !IsValidRelation(rel) {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的依赖关系类型")
	}
	if strings.TrimSpace(in.FromItemID) == "" || strings.TrimSpace(in.ToItemID) == "" {
		return nil, ErrInvalidInput
	}
	if in.FromItemID == in.ToItemID {
		return nil, ErrDependencyCycle
	}
	fromItem, err := s.store.GetWorkItem(ctx, in.FromItemID)
	if err != nil {
		return nil, err
	}
	toItem, err := s.store.GetWorkItem(ctx, in.ToItemID)
	if err != nil {
		return nil, err
	}
	if fromItem.BoardID != toItem.BoardID {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "依赖关系两端必须属于同一项目板")
	}
	if _, err := s.requireBoardWrite(ctx, p, fromItem.BoardID); err != nil {
		return nil, err
	}
	if rel == RelationBlocks {
		existing, err := s.store.ListDependencies(ctx, fromItem.BoardID)
		if err != nil {
			return nil, err
		}
		if WouldCreateDependencyCycle(existing, fromItem.ID, toItem.ID) {
			return nil, ErrDependencyCycle
		}
	}
	dep := &Dependency{
		ID:         newID("dep"),
		OrgID:      fromItem.OrgID,
		SpaceID:    fromItem.SpaceID,
		BoardID:    fromItem.BoardID,
		FromItemID: fromItem.ID,
		ToItemID:   toItem.ID,
		Relation:   rel,
		LagDays:    in.LagDays,
		CreatedBy:  p.UserID,
		CreatedAt:  s.now(),
	}
	if err := s.store.CreateDependency(ctx, dep); err != nil {
		return nil, err
	}
	return dep, nil
}

func (s *Service) DeleteDependency(ctx context.Context, p extsdk.Principal, boardID, depID string) error {
	if _, err := s.requireBoardWrite(ctx, p, boardID); err != nil {
		return err
	}
	return s.store.DeleteDependency(ctx, boardID, depID)
}

func (s *Service) ListDependencies(ctx context.Context, p extsdk.Principal, boardID string) ([]Dependency, error) {
	if _, err := s.requireBoardRead(ctx, p, boardID); err != nil {
		return nil, err
	}
	return s.store.ListDependencies(ctx, boardID)
}

// --- Comments ---

func (s *Service) CreateComment(ctx context.Context, p extsdk.Principal, itemID, bodyMD string) (*Comment, error) {
	it, err := s.store.GetWorkItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardWrite(ctx, p, it.BoardID); err != nil {
		return nil, err
	}
	body := strings.TrimSpace(bodyMD)
	if body == "" {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "评论内容不能为空")
	}
	now := s.now()
	c := &Comment{
		ID:           newID("cmt"),
		OrgID:        it.OrgID,
		SpaceID:      it.SpaceID,
		BoardID:      it.BoardID,
		ItemID:       it.ID,
		AuthorID:     p.UserID,
		BodyMD:       body,
		SourceSystem: "fdbase_pm",
		Version:      1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.store.CreateComment(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *Service) ListComments(ctx context.Context, p extsdk.Principal, itemID string) ([]Comment, error) {
	it, err := s.store.GetWorkItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardRead(ctx, p, it.BoardID); err != nil {
		return nil, err
	}
	return s.store.ListComments(ctx, itemID)
}

// --- AI Triage Inbox (pm_intake_items) ---

type CreateIntakeInput struct {
	BoardID         string         `json:"board_id"`
	SourceType      string         `json:"source_type"` // meeting | conversation | workflow | quick_capture | agent
	SourceURI       string         `json:"source_uri,omitempty"`
	ProposedTitle   string         `json:"proposed_title"`
	ProposedPayload map[string]any `json:"proposed_payload,omitempty"`
	Confidence      float64        `json:"confidence,omitempty"`
}

func (s *Service) CreateIntakeItem(ctx context.Context, p extsdk.Principal, in CreateIntakeInput) (*IntakeItem, error) {
	b, err := s.requireBoardWrite(ctx, p, in.BoardID)
	if err != nil {
		return nil, err
	}
	return s.createIntakeInternal(ctx, b, in)
}

func (s *Service) createIntakeInternal(ctx context.Context, b *Board, in CreateIntakeInput) (*IntakeItem, error) {
	title := strings.TrimSpace(in.ProposedTitle)
	if title == "" {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "草稿标题不能为空")
	}
	srcType := strings.TrimSpace(in.SourceType)
	if srcType == "" {
		srcType = "quick_capture"
	}
	switch srcType {
	case "meeting", "conversation", "workflow", "quick_capture", "agent":
	default:
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "无效的草稿来源类型")
	}
	if in.SourceURI != "" {
		if err := validateFDBURIs([]string{in.SourceURI}); err != nil {
			return nil, err
		}
	}
	conf := in.Confidence
	if conf <= 0 {
		conf = 0.85
	}
	dedupeHash := computeIntakeDedupeHash(b.ID, srcType, in.SourceURI, title)
	if existing, gErr := s.store.GetIntakeByDedupeHash(ctx, b.OrgID, b.SpaceID, b.ID, dedupeHash); gErr == nil {
		existing.DuplicateCandidates = s.findSimilarWorkItems(ctx, b.ID, existing.ProposedTitle)
		return existing, nil
	}
	now := s.now()
	item := &IntakeItem{
		ID:              newID("intk"),
		OrgID:           b.OrgID,
		SpaceID:         b.SpaceID,
		BoardID:         b.ID,
		SourceType:      srcType,
		SourceURI:       strings.TrimSpace(in.SourceURI),
		ProposedTitle:   title,
		ProposedPayload: cloneAnyMap(in.ProposedPayload),
		Confidence:      conf,
		DedupeHash:      dedupeHash,
		Status:          "pending",
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.store.CreateIntakeItem(ctx, item); err != nil {
		return nil, err
	}
	item.DuplicateCandidates = s.findSimilarWorkItems(ctx, b.ID, item.ProposedTitle)
	s.emitEvent(ctx, "ext.pm.intake.created", b.OrgID, b.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/intake/%s", b.SpaceID, item.ID), map[string]any{
		"intake_id": item.ID, "board_id": b.ID, "source_type": srcType, "title": title,
	})
	return item, nil
}

func (s *Service) ListIntakeItems(ctx context.Context, p extsdk.Principal, boardID, status string) ([]IntakeItem, error) {
	if boardID != "" {
		if _, err := s.requireBoardRead(ctx, p, boardID); err != nil {
			return nil, err
		}
	}
	boards, err := s.store.ListBoards(ctx, p.OrgID, "")
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(boards))
	for i := range boards {
		if canReadBoard(p, &boards[i]) {
			allowed[boards[i].ID] = true
		}
	}
	list, err := s.store.ListIntakeItems(ctx, p.OrgID, "", boardID, status)
	if err != nil {
		return nil, err
	}
	out := make([]IntakeItem, 0, len(list))
	for _, in := range list {
		if !allowed[in.BoardID] {
			continue
		}
		if in.Status == "pending" {
			in.DuplicateCandidates = s.findSimilarWorkItems(ctx, in.BoardID, in.ProposedTitle)
		}
		out = append(out, in)
	}
	return out, nil
}

// AcceptIntakeItem promotes a pending intake draft into a formal WorkItem with source evidence attached.
func (s *Service) AcceptIntakeItem(ctx context.Context, p extsdk.Principal, intakeID string, overrides CreateWorkItemInput) (*WorkItem, *IntakeItem, error) {
	in, err := s.store.GetIntakeItem(ctx, intakeID)
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.requireBoardWrite(ctx, p, in.BoardID); err != nil {
		return nil, nil, err
	}
	if in.Status != "pending" {
		return nil, nil, newAPIError(http.StatusConflict, "PM_INTAKE_ALREADY_REVIEWED", "该草稿已被处理")
	}
	createIn := overrides
	createIn.BoardID = in.BoardID
	if strings.TrimSpace(createIn.Title) == "" {
		createIn.Title = in.ProposedTitle
	}
	if createIn.DescriptionMD == "" {
		if d, ok := in.ProposedPayload["description_md"].(string); ok {
			createIn.DescriptionMD = d
		}
	}
	if createIn.Priority == "" {
		if pr, ok := in.ProposedPayload["priority"].(string); ok {
			createIn.Priority = pr
		}
	}
	if createIn.AssigneeID == "" {
		if as, ok := in.ProposedPayload["assignee_id"].(string); ok {
			createIn.AssigneeID = as
		}
	}
	if createIn.DueDate == "" {
		if dd, ok := in.ProposedPayload["due_date"].(string); ok {
			createIn.DueDate = dd
		}
	}
	if in.SourceURI != "" {
		createIn.LinkedURIs = appendUniqueString(createIn.LinkedURIs, in.SourceURI)
	}
	created, err := s.CreateWorkItem(ctx, p, createIn)
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	in.Status = "accepted"
	in.TargetItemID = created.ID
	in.ReviewedBy = p.UserID
	in.ReviewedAt = &now
	in.UpdatedAt = now
	if err := s.store.UpdateIntakeItem(ctx, in); err != nil {
		return nil, nil, err
	}
	s.emitEvent(ctx, "ext.pm.intake.accepted", in.OrgID, in.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/intake/%s", in.SpaceID, in.ID), map[string]any{
		"intake_id": in.ID, "work_item_id": created.ID, "item_key": created.ItemKey,
	})
	return created, in, nil
}

// MergeIntakeItem merges a pending draft's evidence and summary into an existing WorkItem.
func (s *Service) MergeIntakeItem(ctx context.Context, p extsdk.Principal, intakeID, targetItemID string) (*WorkItem, *IntakeItem, error) {
	in, err := s.store.GetIntakeItem(ctx, intakeID)
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.requireBoardWrite(ctx, p, in.BoardID); err != nil {
		return nil, nil, err
	}
	if in.Status != "pending" {
		return nil, nil, newAPIError(http.StatusConflict, "PM_INTAKE_ALREADY_REVIEWED", "该草稿已被处理")
	}
	target, err := s.store.GetWorkItem(ctx, targetItemID)
	if err != nil {
		return nil, nil, err
	}
	if target.BoardID != in.BoardID {
		return nil, nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "合并目标任务必须位于同一项目板")
	}
	uris := append([]string(nil), target.LinkedURIs...)
	if in.SourceURI != "" {
		uris = appendUniqueString(uris, in.SourceURI)
	}
	desc := target.DescriptionMD
	if desc != "" {
		desc += "\n\n"
	}
	desc += fmt.Sprintf("- 合并自待审草稿（%s）：%s", in.SourceType, in.ProposedTitle)
	updated, err := s.UpdateWorkItem(ctx, p, target.ID, UpdateWorkItemInput{
		ExpectedVersion: target.Version,
		DescriptionMD:   &desc,
		LinkedURIs:      uris,
	})
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	in.Status = "merged"
	in.TargetItemID = target.ID
	in.ReviewedBy = p.UserID
	in.ReviewedAt = &now
	in.UpdatedAt = now
	if err := s.store.UpdateIntakeItem(ctx, in); err != nil {
		return nil, nil, err
	}
	return updated, in, nil
}

func (s *Service) DismissIntakeItem(ctx context.Context, p extsdk.Principal, intakeID string) (*IntakeItem, error) {
	in, err := s.store.GetIntakeItem(ctx, intakeID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardWrite(ctx, p, in.BoardID); err != nil {
		return nil, err
	}
	now := s.now()
	in.Status = "dismissed"
	in.ReviewedBy = p.UserID
	in.ReviewedAt = &now
	in.UpdatedAt = now
	if err := s.store.UpdateIntakeItem(ctx, in); err != nil {
		return nil, err
	}
	return in, nil
}

func computeIntakeDedupeHash(boardID, sourceType, sourceURI, title string) string {
	norm := strings.ToLower(strings.TrimSpace(title))
	h := sha256.Sum256([]byte(boardID + "|" + sourceType + "|" + strings.TrimSpace(sourceURI) + "|" + norm))
	return hex.EncodeToString(h[:16])
}

func (s *Service) findSimilarWorkItems(ctx context.Context, boardID, title string) []DuplicateCandidate {
	items, err := s.store.ListWorkItems(ctx, WorkItemFilter{BoardID: boardID})
	if err != nil || len(items) == 0 {
		return nil
	}
	cands := make([]DuplicateCandidate, 0)
	for _, it := range items {
		if it.StatusCategory == StatusCancelled {
			continue
		}
		sim := titleSimilarity(title, it.Title)
		if sim >= 0.45 {
			cands = append(cands, DuplicateCandidate{
				ItemID:     it.ID,
				ItemKey:    it.ItemKey,
				Title:      it.Title,
				Similarity: math.Round(sim*100) / 100,
			})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].Similarity > cands[j].Similarity })
	if len(cands) > 3 {
		cands = cands[:3]
	}
	return cands
}

// titleSimilarity computes bigram Dice similarity supporting both CJK and Latin titles.
func titleSimilarity(a, b string) float64 {
	na := normalizeSimilarityRunes(a)
	nb := normalizeSimilarityRunes(b)
	if len(na) == 0 || len(nb) == 0 {
		return 0
	}
	if string(na) == string(nb) {
		return 1.0
	}
	if len(na) == 1 || len(nb) == 1 {
		if strings.Contains(string(na), string(nb)) || strings.Contains(string(nb), string(na)) {
			return 0.6
		}
		return 0
	}
	biA := make(map[string]int, len(na))
	for i := 0; i < len(na)-1; i++ {
		biA[string(na[i:i+2])]++
	}
	matches := 0
	for i := 0; i < len(nb)-1; i++ {
		bg := string(nb[i : i+2])
		if biA[bg] > 0 {
			matches++
			biA[bg]--
		}
	}
	return float64(2*matches) / float64((len(na)-1)+(len(nb)-1))
}

func normalizeSimilarityRunes(s string) []rune {
	out := make([]rune, 0, len(s))
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			out = append(out, r)
		}
	}
	return out
}

// --- Risk Scan & HITL Approvals (approval.create / approval.decided) ---

func (s *Service) ScanBoardRisks(ctx context.Context, p extsdk.Principal, boardID string, riskWindowDays int) (*RiskSnapshot, error) {
	b, err := s.requireBoardRead(ctx, p, boardID)
	if err != nil {
		return nil, err
	}
	items, err := s.store.ListWorkItems(ctx, WorkItemFilter{BoardID: b.ID})
	if err != nil {
		return nil, err
	}
	milestones, err := s.store.ListMilestones(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	deps, err := s.store.ListDependencies(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	snap := BuildBoardRiskSnapshot(b, items, milestones, deps, s.now(), riskWindowDays)
	if err := s.store.CreateRiskSnapshot(ctx, &snap); err != nil {
		return nil, err
	}
	for _, ms := range snap.AtRiskMilestones {
		s.emitEvent(ctx, "ext.pm.milestone.at_risk", b.OrgID, b.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/milestone/%s", b.SpaceID, ms.MilestoneID), map[string]any{
			"milestone_id": ms.MilestoneID, "board_id": b.ID, "title": ms.Title, "reason": ms.Reason,
		})
	}
	return &snap, nil
}

type ProposeRescheduleInput struct {
	TargetType      string `json:"target_type"` // "work_item" | "milestone"
	TargetID        string `json:"target_id"`
	NewDueDate      string `json:"new_due_date"`
	TargetCycleID   string `json:"target_cycle_id,omitempty"`
	Reason          string `json:"reason"`
	ExpectedVersion int    `json:"expected_version,omitempty"`
}

// ProposeReschedule submits a schedule adjustment through L1 `approval.create` HITL governance.
func (s *Service) ProposeReschedule(ctx context.Context, p extsdk.Principal, in ProposeRescheduleInput) (*PendingApprovalRecord, error) {
	if strings.TrimSpace(in.NewDueDate) == "" || strings.TrimSpace(in.Reason) == "" {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "调期提案必须提供新截止日期和原因")
	}
	targetType := strings.TrimSpace(in.TargetType)
	if targetType == "" {
		targetType = "work_item"
	}
	switch targetType {
	case "work_item":
		it, err := s.store.GetWorkItem(ctx, in.TargetID)
		if err != nil {
			return nil, err
		}
		if _, err := s.requireBoardWrite(ctx, p, it.BoardID); err != nil {
			return nil, err
		}
		expVer := in.ExpectedVersion
		if expVer == 0 {
			expVer = it.Version
		}
		patch := map[string]any{
			"due_date": strings.TrimSpace(in.NewDueDate),
			"reason":   strings.TrimSpace(in.Reason),
		}
		if strings.TrimSpace(in.TargetCycleID) != "" {
			patch["cycle_id"] = strings.TrimSpace(in.TargetCycleID)
		}
		rec, err := s.createApprovalProposal(ctx, p, ApprovalKindWorkItemReschedule, extsdk.RiskL2,
			it.OrgID, it.SpaceID, it.BoardID, "work_item", it.ID, expVer, patch,
			fmt.Sprintf("工作项 %s 调期至 %s：%s", it.ItemKey, in.NewDueDate, in.Reason))
		if err != nil {
			return nil, err
		}
		s.emitEvent(ctx, "ext.pm.reschedule.proposed", it.OrgID, it.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/item/%s", it.SpaceID, it.ID), map[string]any{
			"approval_id": rec.ApprovalID, "target_type": "work_item", "target_id": it.ID, "new_due_date": in.NewDueDate,
		})
		return rec, nil

	case "milestone":
		ms, err := s.store.GetMilestone(ctx, in.TargetID)
		if err != nil {
			return nil, err
		}
		if _, err := s.requireBoardWrite(ctx, p, ms.BoardID); err != nil {
			return nil, err
		}
		expVer := in.ExpectedVersion
		if expVer == 0 {
			expVer = ms.Version
		}
		patch := map[string]any{
			"target_date": strings.TrimSpace(in.NewDueDate),
			"status":      "delayed",
			"reason":      strings.TrimSpace(in.Reason),
		}
		rec, err := s.createApprovalProposal(ctx, p, ApprovalKindMilestoneReschedule, extsdk.RiskL2,
			ms.OrgID, ms.SpaceID, ms.BoardID, "milestone", ms.ID, expVer, patch,
			fmt.Sprintf("里程碑「%s」调期至 %s：%s", ms.Title, in.NewDueDate, in.Reason))
		if err != nil {
			return nil, err
		}
		s.emitEvent(ctx, "ext.pm.reschedule.proposed", ms.OrgID, ms.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/milestone/%s", ms.SpaceID, ms.ID), map[string]any{
			"approval_id": rec.ApprovalID, "target_type": "milestone", "target_id": ms.ID, "new_due_date": in.NewDueDate,
		})
		return rec, nil
	default:
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "仅支持对 work_item 或 milestone 发起调期提案")
	}
}

func (s *Service) createApprovalProposal(
	ctx context.Context,
	p extsdk.Principal,
	kind string,
	risk extsdk.RiskLevel,
	orgID, spaceID, boardID, targetType, targetID string,
	expectedVersion int,
	patch map[string]any,
	summary string,
) (*PendingApprovalRecord, error) {
	subjectKind := "item"
	if targetType == "milestone" {
		subjectKind = "milestone"
	}
	subjectURI := fmt.Sprintf("fdb://%s/ext:ext-pm/%s/%s", spaceID, subjectKind, targetID)
	payloadBytes, _ := json.Marshal(map[string]any{
		"board_id":         boardID,
		"target_type":      targetType,
		"target_id":        targetID,
		"expected_version": expectedVersion,
		"patch":            patch,
	})
	summaryBytes, _ := json.Marshal(map[string]any{"summary": summary, "kind": kind})

	approvalID := newID("appr")
	status := "pending"
	if s.approvals != nil {
		resp, err := s.approvals.CreateApproval(ctx, extsdk.ApprovalCreateRequest{
			OrgID:          orgID,
			SpaceID:        spaceID,
			SpaceSlug:      spaceID,
			Kind:           kind,
			RiskLevel:      risk,
			Principal:      p,
			SubjectURI:     subjectURI,
			ContextSummary: summaryBytes,
			Payload:        payloadBytes,
		})
		if err != nil {
			return nil, fmt.Errorf("create L1 approval: %w", err)
		}
		if resp != nil && strings.TrimSpace(resp.ApprovalID) != "" {
			approvalID = resp.ApprovalID
		}
		if resp != nil && strings.TrimSpace(resp.Status) != "" {
			status = resp.Status
		}
	}

	now := s.now()
	act := &ActivityLog{
		OrgID:       orgID,
		SpaceID:     spaceID,
		BoardID:     boardID,
		ItemID:      targetID,
		ItemVersion: expectedVersion,
		Action:      "approval.proposed",
		ActorType:   "user",
		ActorID:     p.UserID,
		ApprovalID:  approvalID,
		AfterDiff: map[string]any{
			"kind":             kind,
			"target_type":      targetType,
			"target_id":        targetID,
			"expected_version": expectedVersion,
			"patch":            patch,
			"summary":          summary,
			"status":           status,
		},
		CreatedAt: now,
	}
	if err := s.store.AppendActivity(ctx, act); err != nil {
		return nil, err
	}
	return &PendingApprovalRecord{
		ApprovalID:      approvalID,
		Kind:            kind,
		OrgID:           orgID,
		SpaceID:         spaceID,
		BoardID:         boardID,
		TargetType:      targetType,
		TargetID:        targetID,
		ExpectedVersion: expectedVersion,
		Patch:           patch,
		Summary:         summary,
		RequestedBy:     p.UserID,
		Status:          status,
		CreatedAt:       now,
	}, nil
}

// HandleApprovalDecided processes the host's `approval.decided` callback idempotently.
// When approved, it atomically applies the proposed schedule/delete change and appends an audit log.
func (s *Service) HandleApprovalDecided(ctx context.Context, note extsdk.ApprovalDecidedNotification) error {
	if strings.TrimSpace(note.ApprovalID) == "" {
		return newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "approval_id is required")
	}
	acts, err := s.store.ListActivitiesByApprovalID(ctx, note.ApprovalID)
	if err != nil {
		return err
	}
	var proposal *ActivityLog
	for i := range acts {
		switch acts[i].Action {
		case "approval.applied", "approval.rejected":
			// Single-use replay protection: already decided.
			return nil
		case "approval.proposed":
			proposal = &acts[i]
		}
	}
	if proposal == nil {
		return ErrNotFound
	}
	now := s.now()
	status := strings.ToLower(strings.TrimSpace(note.Status))
	if status != "approved" {
		return s.store.AppendActivity(ctx, &ActivityLog{
			OrgID:      proposal.OrgID,
			SpaceID:    proposal.SpaceID,
			BoardID:    proposal.BoardID,
			ItemID:     proposal.ItemID,
			Action:     "approval.rejected",
			ActorType:  "approval_host",
			ActorID:    note.DecidedBy,
			ApprovalID: note.ApprovalID,
			AfterDiff:  map[string]any{"status": status},
			CreatedAt:  now,
		})
	}

	targetType, _ := proposal.AfterDiff["target_type"].(string)
	targetID, _ := proposal.AfterDiff["target_id"].(string)
	patch, _ := proposal.AfterDiff["patch"].(map[string]any)
	expVer := proposal.ItemVersion

	switch targetType {
	case "work_item":
		if op, _ := patch["operation"].(string); op == "delete" {
			if err := s.store.SoftDeleteWorkItem(ctx, targetID, expVer, now); err != nil {
				return err
			}
		} else {
			it, err := s.store.GetWorkItem(ctx, targetID)
			if err != nil {
				return err
			}
			before := map[string]any{"due_date": it.DueDate, "cycle_id": it.CycleID}
			if dd, ok := patch["due_date"].(string); ok && dd != "" {
				it.DueDate = dd
			}
			if cid, ok := patch["cycle_id"].(string); ok && cid != "" {
				it.CycleID = cid
			}
			it.UpdatedBy = note.DecidedBy
			it.UpdatedByType = "approval_host"
			it.UpdatedAt = now
			if err := s.store.UpdateWorkItem(ctx, it, expVer); err != nil {
				return err
			}
			_ = s.store.AppendActivity(ctx, &ActivityLog{
				OrgID:       it.OrgID,
				SpaceID:     it.SpaceID,
				BoardID:     it.BoardID,
				ItemID:      it.ID,
				ItemVersion: it.Version,
				Action:      "approval.applied",
				ActorType:   "approval_host",
				ActorID:     note.DecidedBy,
				ApprovalID:  note.ApprovalID,
				BeforeDiff:  before,
				AfterDiff:   map[string]any{"due_date": it.DueDate, "cycle_id": it.CycleID, "status": "approved"},
				CreatedAt:   now,
			})
			s.emitEvent(ctx, "ext.pm.work_item.updated", it.OrgID, it.SpaceID, fmt.Sprintf("fdb://%s/ext:ext-pm/item/%s", it.SpaceID, it.ID), map[string]any{
				"item_id": it.ID, "approval_id": note.ApprovalID, "due_date": it.DueDate, "cycle_id": it.CycleID,
			})
			return nil
		}
		return s.store.AppendActivity(ctx, &ActivityLog{
			OrgID:      proposal.OrgID,
			SpaceID:    proposal.SpaceID,
			BoardID:    proposal.BoardID,
			ItemID:     targetID,
			Action:     "approval.applied",
			ActorType:  "approval_host",
			ActorID:    note.DecidedBy,
			ApprovalID: note.ApprovalID,
			AfterDiff:  map[string]any{"operation": "delete", "status": "approved"},
			CreatedAt:  now,
		})

	case "milestone":
		ms, err := s.store.GetMilestone(ctx, targetID)
		if err != nil {
			return err
		}
		before := map[string]any{"target_date": ms.TargetDate, "status": ms.Status}
		if td, ok := patch["target_date"].(string); ok && td != "" {
			ms.TargetDate = td
		}
		if st, ok := patch["status"].(string); ok && IsValidMilestoneStatus(st) {
			ms.Status = st
		}
		ms.UpdatedAt = now
		if err := s.store.UpdateMilestone(ctx, ms, expVer); err != nil {
			return err
		}
		return s.store.AppendActivity(ctx, &ActivityLog{
			OrgID:       ms.OrgID,
			SpaceID:     ms.SpaceID,
			BoardID:     ms.BoardID,
			ItemID:      ms.ID,
			ItemVersion: ms.Version,
			Action:      "approval.applied",
			ActorType:   "approval_host",
			ActorID:     note.DecidedBy,
			ApprovalID:  note.ApprovalID,
			BeforeDiff:  before,
			AfterDiff:   map[string]any{"target_date": ms.TargetDate, "status": ms.Status},
			CreatedAt:   now,
		})
	default:
		return ErrInvalidInput
	}
}

// --- Views: Timeline, MyWork, Portfolio, Activity, External Links ---

func (s *Service) GetBoardTimeline(ctx context.Context, p extsdk.Principal, boardID string) (*TimelineResponse, error) {
	if _, err := s.requireBoardRead(ctx, p, boardID); err != nil {
		return nil, err
	}
	items, err := s.ListWorkItems(ctx, p, WorkItemFilter{BoardID: boardID})
	if err != nil {
		return nil, err
	}
	milestones, err := s.ListMilestones(ctx, p, boardID)
	if err != nil {
		return nil, err
	}
	deps, err := s.store.ListDependencies(ctx, boardID)
	if err != nil {
		return nil, err
	}
	snaps, _ := s.store.ListRiskSnapshots(ctx, boardID, 1)
	var latest *RiskSnapshot
	if len(snaps) > 0 {
		latest = &snaps[0]
	}
	return &TimelineResponse{
		BoardID:         boardID,
		Items:           items,
		Milestones:      milestones,
		Dependencies:    deps,
		CriticalPathIDs: ComputeCriticalPath(items, deps),
		LatestRisk:      latest,
	}, nil
}

func (s *Service) GetMyWork(ctx context.Context, p extsdk.Principal) (*MyWorkResponse, error) {
	allItems, err := s.ListWorkItems(ctx, p, WorkItemFilter{OrgID: p.OrgID})
	if err != nil {
		return nil, err
	}
	focus := make([]WorkItem, 0)
	for _, it := range allItems {
		if it.StatusCategory == StatusDone || it.StatusCategory == StatusCancelled {
			continue
		}
		if p.UserID == "" || it.AssigneeID == p.UserID || it.AssigneeID == "" {
			focus = append(focus, it)
		}
	}
	intakes, err := s.ListIntakeItems(ctx, p, "", "pending")
	if err != nil {
		return nil, err
	}
	acts, _ := s.store.ListPendingApprovalActivities(ctx, p.OrgID, "")
	pending := make([]PendingApprovalRecord, 0, len(acts))
	for _, a := range acts {
		b, bErr := s.store.GetBoard(ctx, a.BoardID)
		if bErr != nil || !canReadBoard(p, b) {
			continue
		}
		kind, _ := a.AfterDiff["kind"].(string)
		tt, _ := a.AfterDiff["target_type"].(string)
		tid, _ := a.AfterDiff["target_id"].(string)
		sum, _ := a.AfterDiff["summary"].(string)
		patch, _ := a.AfterDiff["patch"].(map[string]any)
		pending = append(pending, PendingApprovalRecord{
			ApprovalID:      a.ApprovalID,
			Kind:            kind,
			OrgID:           a.OrgID,
			SpaceID:         a.SpaceID,
			BoardID:         a.BoardID,
			TargetType:      tt,
			TargetID:        tid,
			ExpectedVersion: a.ItemVersion,
			Patch:           patch,
			Summary:         sum,
			RequestedBy:     a.ActorID,
			Status:          "pending",
			CreatedAt:       a.CreatedAt,
		})
	}
	return &MyWorkResponse{
		FocusItems:       focus,
		PendingIntake:    intakes,
		PendingApprovals: pending,
	}, nil
}

func (s *Service) GetPortfolio(ctx context.Context, p extsdk.Principal) (*PortfolioResponse, error) {
	boards, err := s.ListBoards(ctx, p, "")
	if err != nil {
		return nil, err
	}
	today := s.now().Format("2006-01-02")
	resp := &PortfolioResponse{
		OrgID:            effectiveOrgID(p),
		TotalBoards:      len(boards),
		Boards:           make([]PortfolioBoardRow, 0, len(boards)),
		TopBlockers:      make([]RiskItemAlert, 0),
		AssigneeWorkload: make([]WorkloadMetric, 0),
	}
	workload := make(map[string]*WorkloadMetric)
	var sumProgress float64
	for _, b := range boards {
		items, _ := s.store.ListWorkItems(ctx, WorkItemFilter{BoardID: b.ID})
		milestones, _ := s.store.ListMilestones(ctx, b.ID)
		openCnt, blockedCnt, overdueCnt := 0, 0, 0
		for _, it := range items {
			if it.StatusCategory == StatusDone || it.StatusCategory == StatusCancelled {
				continue
			}
			openCnt++
			if it.StatusCategory == StatusBlocked {
				blockedCnt++
				resp.TopBlockers = append(resp.TopBlockers, RiskItemAlert{
					ItemID: it.ID, ItemKey: it.ItemKey, Title: it.Title, Priority: it.Priority, DueDate: it.DueDate, Status: it.StatusCategory, Reason: "阻塞中",
				})
			}
			if it.DueDate != "" && it.DueDate < today {
				overdueCnt++
			}
			as := it.AssigneeID
			if as == "" {
				as = "unassigned"
			}
			wm, ok := workload[as]
			if !ok {
				wm = &WorkloadMetric{AssigneeID: as}
				workload[as] = wm
			}
			wm.ActiveCount++
			wm.StoryPoints += it.StoryPoints
		}
		for _, ms := range milestones {
			if ms.Status == "at_risk" || ms.Status == "delayed" {
				resp.AtRiskMilestones++
			}
		}
		health := "on_track"
		if blockedCnt > 0 {
			health = "blocked"
		} else if overdueCnt > 0 {
			health = "at_risk"
		}
		resp.ActiveItems += openCnt
		resp.BlockedItems += blockedCnt
		resp.OverdueItems += overdueCnt
		sumProgress += b.ProgressPct
		resp.Boards = append(resp.Boards, PortfolioBoardRow{
			BoardID:      b.ID,
			KeyPrefix:    b.KeyPrefix,
			Name:         b.Name,
			Status:       b.Status,
			Visibility:   b.Visibility,
			OwnerID:      b.OwnerID,
			OpenItems:    openCnt,
			BlockedItems: blockedCnt,
			OverdueItems: overdueCnt,
			ProgressPct:  b.ProgressPct,
			Health:       health,
		})
	}
	if len(boards) > 0 {
		resp.AvgProgressPct = math.Round(sumProgress/float64(len(boards))*100) / 100
	}
	if len(resp.TopBlockers) > 5 {
		resp.TopBlockers = resp.TopBlockers[:5]
	}
	for _, wm := range workload {
		resp.AssigneeWorkload = append(resp.AssigneeWorkload, *wm)
	}
	sort.Slice(resp.AssigneeWorkload, func(i, j int) bool {
		return resp.AssigneeWorkload[i].ActiveCount > resp.AssigneeWorkload[j].ActiveCount
	})
	return resp, nil
}

func (s *Service) ExportBoardICS(ctx context.Context, p extsdk.Principal, boardID string) (string, error) {
	b, err := s.requireBoardRead(ctx, p, boardID)
	if err != nil {
		return "", err
	}
	milestones, err := s.ListMilestones(ctx, p, b.ID)
	if err != nil {
		return "", err
	}
	items, err := s.ListWorkItems(ctx, p, WorkItemFilter{BoardID: b.ID})
	if err != nil {
		return "", err
	}
	return RenderBoardICS(b, milestones, items, s.now()), nil
}

func (s *Service) ResolveExternalLink(ctx context.Context, p extsdk.Principal, sourceSystem, externalKey string) (*ExternalLink, error) {
	link, err := s.store.ResolveExternalLink(ctx, p.OrgID, "", normalizeExternalSourceSystem(sourceSystem), externalKey)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireBoardRead(ctx, p, link.BoardID); err != nil {
		return nil, err
	}
	return link, nil
}

// --- Inbound Host Events & Space Lifecycle ---

// HandleDomainEvent reacts to subscribed host CloudEvents (`ext.meetings.enhanced`, `vfs.file.deleted`).
func (s *Service) HandleDomainEvent(ctx context.Context, evt *extsdk.DomainEvent) error {
	if evt == nil {
		return nil
	}
	switch evt.Type {
	case "ext.meetings.enhanced":
		var payload struct {
			BoardID     string `json:"board_id"`
			SpaceID     string `json:"space_id"`
			OrgID       string `json:"org_id"`
			MeetingURI  string `json:"meeting_uri"`
			ActionItems []struct {
				Title       string  `json:"title"`
				AssigneeID  string  `json:"assignee_id"`
				DueDate     string  `json:"due_date"`
				Priority    string  `json:"priority"`
				Description string  `json:"description"`
				Confidence  float64 `json:"confidence"`
			} `json:"action_items"`
		}
		if len(evt.Data) > 0 {
			_ = json.Unmarshal(evt.Data, &payload)
		}
		if len(payload.ActionItems) == 0 {
			return nil
		}
		var targetBoard *Board
		if payload.BoardID != "" {
			targetBoard, _ = s.store.GetBoard(ctx, payload.BoardID)
		}
		if targetBoard == nil {
			spaceID := payload.SpaceID
			if spaceID == "" {
				spaceID = evt.SpaceID
			}
			boards, _ := s.store.ListBoards(ctx, payload.OrgID, spaceID)
			if len(boards) > 0 {
				targetBoard = &boards[0]
			}
		}
		if targetBoard == nil {
			return nil
		}
		srcURI := payload.MeetingURI
		if srcURI == "" {
			srcURI = evt.SubjectURI
		}
		for _, ai := range payload.ActionItems {
			if strings.TrimSpace(ai.Title) == "" {
				continue
			}
			_, _ = s.createIntakeInternal(ctx, targetBoard, CreateIntakeInput{
				BoardID:       targetBoard.ID,
				SourceType:    "meeting",
				SourceURI:     srcURI,
				ProposedTitle: ai.Title,
				Confidence:    ai.Confidence,
				ProposedPayload: map[string]any{
					"assignee_id":    ai.AssigneeID,
					"due_date":       ai.DueDate,
					"priority":       ai.Priority,
					"description_md": ai.Description,
				},
			})
		}
		return nil

	case "vfs.file.deleted":
		uri := strings.TrimSpace(evt.SubjectURI)
		if uri == "" && len(evt.Data) > 0 {
			var d struct {
				URI string `json:"uri"`
			}
			if json.Unmarshal(evt.Data, &d) == nil {
				uri = strings.TrimSpace(d.URI)
			}
		}
		if uri == "" {
			return nil
		}
		items, _ := s.store.ListWorkItems(ctx, WorkItemFilter{SpaceID: evt.SpaceID})
		for i := range items {
			it := items[i]
			if !containsString(it.LinkedURIs, uri) {
				continue
			}
			next := removeString(it.LinkedURIs, uri)
			it.LinkedURIs = next
			it.UpdatedAt = s.now()
			it.UpdatedByType = "system_event"
			_ = s.store.UpdateWorkItem(ctx, &it, it.Version)
			_ = s.store.AppendActivity(ctx, &ActivityLog{
				OrgID:      it.OrgID,
				SpaceID:    it.SpaceID,
				BoardID:    it.BoardID,
				ItemID:     it.ID,
				Action:     "evidence.unlinked_vfs_deleted",
				ActorType:  "system_event",
				BeforeDiff: map[string]any{"removed_uri": uri},
				CreatedAt:  s.now(),
			})
		}
		return nil
	}
	return nil
}

// HandleSpaceLifecycle cleans up or archives space-scoped PM state on `space.archived`/`space.deleted`.
func (s *Service) HandleSpaceLifecycle(ctx context.Context, evt extsdk.SpaceLifecycleEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	hardDelete := evt.Action == extsdk.SpaceLifecycleDeleted
	count, err := s.store.CleanupSpace(ctx, evt.OrgID, evt.SpaceID, hardDelete)
	if err != nil {
		return err
	}
	_ = s.store.AppendActivity(ctx, &ActivityLog{
		OrgID:     evt.OrgID,
		SpaceID:   evt.SpaceID,
		Action:    string(evt.Action),
		ActorType: "host_lifecycle",
		AfterDiff: map[string]any{"affected_records": count, "hard_delete": hardDelete},
		CreatedAt: s.now(),
	})
	return nil
}

// --- Helpers ---

func (s *Service) recomputeBoardProgress(ctx context.Context, boardID string) error {
	b, err := s.store.GetBoard(ctx, boardID)
	if err != nil {
		return err
	}
	items, err := s.store.ListWorkItems(ctx, WorkItemFilter{BoardID: boardID})
	if err != nil {
		return err
	}
	pct := computeGroupProgress(items, func(WorkItem) bool { return true })
	if b.ProgressPct == pct {
		return nil
	}
	b.ProgressPct = pct
	b.UpdatedAt = s.now()
	return s.store.UpdateBoard(ctx, b, b.Version)
}

func computeGroupProgress(items []WorkItem, pred func(WorkItem) bool) float64 {
	total := 0
	done := 0
	for _, it := range items {
		if it.DeletedAt != nil || it.StatusCategory == StatusCancelled || !pred(it) {
			continue
		}
		total++
		if it.StatusCategory == StatusDone {
			done++
		}
	}
	if total == 0 {
		return 0
	}
	return math.Round(float64(done)/float64(total)*10000) / 100
}

func appendUniqueString(slice []string, val string) []string {
	for _, x := range slice {
		if x == val {
			return slice
		}
	}
	return append(slice, val)
}

func containsString(slice []string, val string) bool {
	for _, x := range slice {
		if x == val {
			return true
		}
	}
	return false
}

func removeString(slice []string, val string) []string {
	out := make([]string, 0, len(slice))
	for _, x := range slice {
		if x != val {
			out = append(out, x)
		}
	}
	return out
}
