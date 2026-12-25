package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	DefaultPluginSlug    = "ext-pm"
	DefaultPluginVersion = "1.0.0"
)

// Canonical work item status categories.
const (
	StatusBacklog    = "backlog"
	StatusTodo       = "todo"
	StatusInProgress = "in_progress"
	StatusInReview   = "in_review"
	StatusBlocked    = "blocked"
	StatusDone       = "done"
	StatusCancelled  = "cancelled"
)

// Canonical work item priorities.
const (
	PriorityP0 = "P0"
	PriorityP1 = "P1"
	PriorityP2 = "P2"
	PriorityP3 = "P3"
)

// Canonical work item kinds.
const (
	KindEpic    = "epic"
	KindStory   = "story"
	KindTask    = "task"
	KindBug     = "bug"
	KindSubtask = "subtask"
	KindRisk    = "risk"
)

// Canonical dependency relations.
const (
	RelationBlocks     = "blocks"
	RelationRelatesTo  = "relates_to"
	RelationDuplicates = "duplicates"
)

// Canonical HITL approval kinds for ext-pm.
const (
	ApprovalKindMilestoneReschedule = "ext.pm:milestone_reschedule"
	ApprovalKindCycleScopeChange    = "ext.pm:cycle_scope_change"
	ApprovalKindWorkItemReschedule  = "ext.pm:work_item_reschedule"
	ApprovalKindBatchMutate         = "ext.pm:batch_mutate"
	ApprovalKindItemDelete          = "ext.pm:item_delete"
)

// APIError carries an HTTP status, machine-readable error code, and human-friendly message.
type APIError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func newAPIError(status int, code, msg string) *APIError {
	return &APIError{Status: status, Code: code, Message: msg}
}

var (
	ErrNotFound          = newAPIError(http.StatusNotFound, "PM_NOT_FOUND", "请求的资源不存在或已被移除")
	ErrForbidden         = newAPIError(http.StatusForbidden, "PM_FORBIDDEN", "当前身份无权访问或修改此项目资源")
	ErrConflictVersion   = newAPIError(http.StatusConflict, "PM_CONFLICT_VERSION", "数据已被其他成员更新，请刷新后重试")
	ErrDependencyCycle   = newAPIError(http.StatusUnprocessableEntity, "DEPENDENCY_CYCLE_DETECTED", "检测到依赖循环，无法创建会形成闭环的前置依赖")
	ErrInvalidTransition = newAPIError(http.StatusBadRequest, "PM_INVALID_TRANSITION", "当前状态不允许直接流转到目标状态")
	ErrInvalidInput      = newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "请求参数不完整或格式不正确")
	ErrDuplicateKey      = newAPIError(http.StatusConflict, "PM_DUPLICATE_KEY", "项目代号或唯一键已存在")
)

func httpStatusForError(err error) (int, string, string) {
	if err == nil {
		return http.StatusOK, "", ""
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status, ae.Code, ae.Message
	}
	return http.StatusInternalServerError, "PM_INTERNAL_ERROR", err.Error()
}

// IsValidStatusCategory reports whether s is one of the 7 canonical PM statuses.
func IsValidStatusCategory(s string) bool {
	switch s {
	case StatusBacklog, StatusTodo, StatusInProgress, StatusInReview, StatusBlocked, StatusDone, StatusCancelled:
		return true
	default:
		return false
	}
}

// IsValidPriority reports whether p is P0..P3.
func IsValidPriority(p string) bool {
	switch p {
	case PriorityP0, PriorityP1, PriorityP2, PriorityP3:
		return true
	default:
		return false
	}
}

// IsValidKind reports whether k is a canonical work item kind.
func IsValidKind(k string) bool {
	switch k {
	case KindEpic, KindStory, KindTask, KindBug, KindSubtask, KindRisk:
		return true
	default:
		return false
	}
}

// IsValidRelation reports whether r is a canonical dependency relation.
func IsValidRelation(r string) bool {
	switch r {
	case RelationBlocks, RelationRelatesTo, RelationDuplicates:
		return true
	default:
		return false
	}
}

// IsValidBoardStatus reports whether s is a canonical board status.
func IsValidBoardStatus(s string) bool {
	switch s {
	case "planned", "active", "on_hold", "completed", "cancelled":
		return true
	default:
		return false
	}
}

// IsValidCycleStatus reports whether s is a canonical cycle status.
func IsValidCycleStatus(s string) bool {
	switch s {
	case "planned", "active", "completed", "cancelled":
		return true
	default:
		return false
	}
}

// IsValidMilestoneStatus reports whether s is a canonical milestone status.
func IsValidMilestoneStatus(s string) bool {
	switch s {
	case "planned", "on_track", "at_risk", "delayed", "achieved", "cancelled":
		return true
	default:
		return false
	}
}

// AllowedStatusTransitions enforces the PM work item state machine.
var AllowedStatusTransitions = map[string]map[string]bool{
	StatusBacklog: {
		StatusTodo:       true,
		StatusInProgress: true,
		StatusBlocked:    true,
		StatusCancelled:  true,
	},
	StatusTodo: {
		StatusBacklog:    true,
		StatusInProgress: true,
		StatusBlocked:    true,
		StatusDone:       true,
		StatusCancelled:  true,
	},
	StatusInProgress: {
		StatusTodo:      true,
		StatusInReview:  true,
		StatusBlocked:   true,
		StatusDone:      true,
		StatusCancelled: true,
	},
	StatusInReview: {
		StatusInProgress: true,
		StatusBlocked:    true,
		StatusDone:       true,
		StatusCancelled:  true,
	},
	StatusBlocked: {
		StatusTodo:       true,
		StatusInProgress: true,
		StatusInReview:   true,
		StatusCancelled:  true,
	},
	StatusDone: {
		StatusInProgress: true,
		StatusTodo:       true,
	},
	StatusCancelled: {
		StatusBacklog: true,
		StatusTodo:    true,
	},
}

// CanTransitionStatus reports whether moving from -> to is permitted by the state machine.
func CanTransitionStatus(from, to string) bool {
	if from == to {
		return IsValidStatusCategory(to)
	}
	next, ok := AllowedStatusTransitions[from]
	if !ok {
		return false
	}
	return next[to]
}

// Board models app_pm.pm_boards.
type Board struct {
	ID                    string            `json:"id"`
	OrgID                 string            `json:"org_id"`
	SpaceID               string            `json:"space_id"`
	Slug                  string            `json:"slug"`
	KeyPrefix             string            `json:"key_prefix"`
	Name                  string            `json:"name"`
	Description           string            `json:"description"`
	Status                string            `json:"status"`
	Visibility            string            `json:"visibility"` // "space" | "private"
	OwnerID               string            `json:"owner_id"`
	Department            string            `json:"department"`
	StartDate             string            `json:"start_date,omitempty"`
	TargetDate            string            `json:"target_date,omitempty"`
	ProgressPct           float64           `json:"progress_pct"`
	ContextProjectURI     string            `json:"context_project_uri,omitempty"`
	WorkflowStates        []string          `json:"workflow_states,omitempty"`
	DefaultApprovalPolicy map[string]any    `json:"default_approval_policy,omitempty"`
	MemberRoles           map[string]string `json:"member_roles,omitempty"`
	ExternalBindingID     string            `json:"external_binding_id,omitempty"`
	BudgetCents           *int64            `json:"budget_cents,omitempty"`
	ActualCostCents       *int64            `json:"actual_cost_cents,omitempty"`
	LastItemNumber        int64             `json:"last_item_number"`
	Version               int               `json:"version"`
	CreatedAt             time.Time         `json:"created_at"`
	UpdatedAt             time.Time         `json:"updated_at"`
	DeletedAt             *time.Time        `json:"deleted_at,omitempty"`
}

// Cycle models app_pm.pm_cycles.
type Cycle struct {
	ID              string         `json:"id"`
	OrgID           string         `json:"org_id"`
	SpaceID         string         `json:"space_id"`
	BoardID         string         `json:"board_id"`
	Name            string         `json:"name"`
	Goal            string         `json:"goal"`
	Status          string         `json:"status"`
	OwnerID         string         `json:"owner_id"`
	StartDate       string         `json:"start_date"`
	EndDate         string         `json:"end_date"`
	CapacityPoints  float64        `json:"capacity_points"`
	ProgressPct     float64        `json:"progress_pct"`
	MetricsSnapshot map[string]any `json:"metrics_snapshot,omitempty"`
	Version         int            `json:"version"`
	CreatedAt       time.Time      `json:"created_at"`
	UpdatedAt       time.Time      `json:"updated_at"`
	DeletedAt       *time.Time     `json:"deleted_at,omitempty"`
}

// Milestone models app_pm.pm_milestones.
type Milestone struct {
	ID          string     `json:"id"`
	OrgID       string     `json:"org_id"`
	SpaceID     string     `json:"space_id"`
	BoardID     string     `json:"board_id"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Status      string     `json:"status"`
	TargetDate  string     `json:"target_date"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	OwnerID     string     `json:"owner_id"`
	ProgressPct float64    `json:"progress_pct"`
	LinkedURIs  []string   `json:"linked_uris,omitempty"`
	Version     int        `json:"version"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	DeletedAt   *time.Time `json:"deleted_at,omitempty"`
}

// WorkItem models app_pm.pm_work_items.
type WorkItem struct {
	ID                string         `json:"id"`
	OrgID             string         `json:"org_id"`
	SpaceID           string         `json:"space_id"`
	BoardID           string         `json:"board_id"`
	ItemNumber        int64          `json:"item_number"`
	ItemKey           string         `json:"item_key"`
	ParentID          string         `json:"parent_id,omitempty"`
	CycleID           string         `json:"cycle_id,omitempty"`
	MilestoneID       string         `json:"milestone_id,omitempty"`
	Kind              string         `json:"kind"`
	Title             string         `json:"title"`
	DescriptionMD     string         `json:"description_md"`
	StatusRaw         string         `json:"status_raw"`
	StatusCategory    string         `json:"status_category"`
	Priority          string         `json:"priority"`
	AssigneeID        string         `json:"assignee_id,omitempty"`
	ReporterID        string         `json:"reporter_id,omitempty"`
	StoryPoints       float64        `json:"story_points"`
	LoggedHours       float64        `json:"logged_hours"`
	HourlyCostCents   *int64         `json:"hourly_cost_cents,omitempty"`
	CostCents         *int64         `json:"cost_cents,omitempty"`
	InternalRiskNote  string         `json:"internal_risk_note,omitempty"`
	StartDate         string         `json:"start_date,omitempty"`
	DueDate           string         `json:"due_date,omitempty"`
	CompletedAt       *time.Time     `json:"completed_at,omitempty"`
	RankLex           string         `json:"rank_lex"`
	Labels            []string       `json:"labels,omitempty"`
	LinkedURIs        []string       `json:"linked_uris,omitempty"`
	CustomFields      map[string]any `json:"custom_fields,omitempty"`
	Visibility        string         `json:"visibility"`
	ExternalPartyRef  string         `json:"external_party_ref,omitempty"`
	SourceSystem      string         `json:"source_system"`
	SourcePK          string         `json:"source_pk,omitempty"`
	SourceETag        string         `json:"source_etag,omitempty"`
	SyncMode          string         `json:"sync_mode"`
	SyncedAt          *time.Time     `json:"synced_at,omitempty"`
	ContextProjectURI string         `json:"context_project_uri,omitempty"`
	Version           int            `json:"version"`
	IdempotencyKey    string         `json:"idempotency_key,omitempty"`
	CreatedBy         string         `json:"created_by,omitempty"`
	UpdatedBy         string         `json:"updated_by,omitempty"`
	UpdatedByType     string         `json:"updated_by_type"`
	CreatedAt         time.Time      `json:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
	DeletedAt         *time.Time     `json:"deleted_at,omitempty"`

	// Computed WBS rollup fields (not stored as DB columns).
	SubtaskTotal int     `json:"subtask_total,omitempty"`
	SubtaskDone  int     `json:"subtask_done,omitempty"`
	ProgressPct  float64 `json:"progress_pct,omitempty"`
}

// Dependency models app_pm.pm_dependencies.
type Dependency struct {
	ID         string    `json:"id"`
	OrgID      string    `json:"org_id"`
	SpaceID    string    `json:"space_id"`
	BoardID    string    `json:"board_id"`
	FromItemID string    `json:"from_item_id"`
	ToItemID   string    `json:"to_item_id"`
	Relation   string    `json:"relation"`
	LagDays    int       `json:"lag_days"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Comment models app_pm.pm_comments.
type Comment struct {
	ID                 string     `json:"id"`
	OrgID              string     `json:"org_id"`
	SpaceID            string     `json:"space_id"`
	BoardID            string     `json:"board_id"`
	ItemID             string     `json:"item_id"`
	AuthorID           string     `json:"author_id"`
	ExternalAuthorName string     `json:"external_author_name,omitempty"`
	BodyMD             string     `json:"body_md"`
	SourceSystem       string     `json:"source_system"`
	SourceCommentID    string     `json:"source_comment_id,omitempty"`
	SourceETag         string     `json:"source_etag,omitempty"`
	Version            int        `json:"version"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	DeletedAt          *time.Time `json:"deleted_at,omitempty"`
}

// IntakeItem models app_pm.pm_intake_items.
type IntakeItem struct {
	ID              string         `json:"id"`
	OrgID           string         `json:"org_id"`
	SpaceID         string         `json:"space_id"`
	BoardID         string         `json:"board_id"`
	SourceType      string         `json:"source_type"`
	SourceURI       string         `json:"source_uri,omitempty"`
	ProposedTitle   string         `json:"proposed_title"`
	ProposedPayload map[string]any `json:"proposed_payload,omitempty"`
	Confidence      float64        `json:"confidence"`
	DedupeHash      string         `json:"dedupe_hash,omitempty"`
	Status          string         `json:"status"`
	TargetItemID    string         `json:"target_item_id,omitempty"`
	ReviewedBy      string         `json:"reviewed_by,omitempty"`
	ReviewedAt      *time.Time     `json:"reviewed_at,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
	UpdatedAt       time.Time      `json:"updated_at"`

	// DuplicateCandidates are computed on read/create via title similarity check.
	DuplicateCandidates []DuplicateCandidate `json:"duplicate_candidates,omitempty"`
}

// DuplicateCandidate identifies a potentially matching existing work item for triage review.
type DuplicateCandidate struct {
	ItemID     string  `json:"item_id"`
	ItemKey    string  `json:"item_key"`
	Title      string  `json:"title"`
	Similarity float64 `json:"similarity"`
}

// ExternalLink models app_pm.pm_external_links.
type ExternalLink struct {
	ID           string         `json:"id"`
	OrgID        string         `json:"org_id"`
	SpaceID      string         `json:"space_id"`
	BoardID      string         `json:"board_id"`
	ItemID       string         `json:"item_id,omitempty"`
	SourceSystem string         `json:"source_system"`
	SourcePK     string         `json:"source_pk"`
	ExternalKey  string         `json:"external_key"`
	ExternalURL  string         `json:"external_url,omitempty"`
	LinkKind     string         `json:"link_kind"` // sync | migrated_redirect | reference
	SourceETag   string         `json:"source_etag,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

// RiskSnapshot models app_pm.pm_risk_snapshots.
type RiskSnapshot struct {
	ID                  string               `json:"id"`
	OrgID               string               `json:"org_id"`
	SpaceID             string               `json:"space_id"`
	BoardID             string               `json:"board_id"`
	Summary             string               `json:"summary"`
	AtRiskMilestones    []RiskMilestoneAlert `json:"at_risk_milestones"`
	BlockedItems        []RiskItemAlert      `json:"blocked_items"`
	OverdueItems        []RiskItemAlert      `json:"overdue_items"`
	CriticalPathIDs     []string             `json:"critical_path_ids"`
	ProposedReschedules []RescheduleProposal `json:"proposed_reschedules"`
	CreatedAt           time.Time            `json:"created_at"`
}

// RiskMilestoneAlert summarizes a milestone at schedule risk.
type RiskMilestoneAlert struct {
	MilestoneID string `json:"milestone_id"`
	Title       string `json:"title"`
	TargetDate  string `json:"target_date"`
	OpenItems   int    `json:"open_items"`
	Reason      string `json:"reason"`
}

// RiskItemAlert summarizes a blocked or overdue work item.
type RiskItemAlert struct {
	ItemID      string `json:"item_id"`
	ItemKey     string `json:"item_key"`
	Title       string `json:"title"`
	Priority    string `json:"priority"`
	DueDate     string `json:"due_date,omitempty"`
	Status      string `json:"status"`
	DaysOverdue int    `json:"days_overdue,omitempty"`
	Reason      string `json:"reason"`
}

// RescheduleProposal represents an AI/user schedule adjustment suggestion.
type RescheduleProposal struct {
	TargetType       string `json:"target_type"` // "work_item" | "milestone"
	TargetID         string `json:"target_id"`
	TargetKey        string `json:"target_key,omitempty"`
	TargetTitle      string `json:"target_title"`
	CurrentDueDate   string `json:"current_due_date,omitempty"`
	ProposedDueDate  string `json:"proposed_due_date"`
	TargetCycleID    string `json:"target_cycle_id,omitempty"`
	DelayDays        int    `json:"delay_days"`
	Reason           string `json:"reason"`
	ApprovalID       string `json:"approval_id,omitempty"`
	ApprovalStatus   string `json:"approval_status,omitempty"`
	ExpectedVersion  int    `json:"expected_version,omitempty"`
}

// ActivityLog models app_pm.pm_activity_log.
type ActivityLog struct {
	ID          int64          `json:"id"`
	OrgID       string         `json:"org_id"`
	SpaceID     string         `json:"space_id"`
	BoardID     string         `json:"board_id,omitempty"`
	ItemID      string         `json:"item_id,omitempty"`
	ItemVersion int            `json:"item_version,omitempty"`
	Action      string         `json:"action"`
	ActorType   string         `json:"actor_type"`
	ActorID     string         `json:"actor_id"`
	ApprovalID  string         `json:"approval_id,omitempty"`
	BeforeDiff  map[string]any `json:"before_diff,omitempty"`
	AfterDiff   map[string]any `json:"after_diff,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
}

// PendingApprovalRecord is reconstructed from pm_activity_log (`action = "approval.proposed"`).
type PendingApprovalRecord struct {
	ApprovalID      string         `json:"approval_id"`
	Kind            string         `json:"kind"`
	OrgID           string         `json:"org_id"`
	SpaceID         string         `json:"space_id"`
	BoardID         string         `json:"board_id"`
	TargetType      string         `json:"target_type"`
	TargetID        string         `json:"target_id"`
	ExpectedVersion int            `json:"expected_version"`
	Patch           map[string]any `json:"patch"`
	Summary         string         `json:"summary"`
	RequestedBy     string         `json:"requested_by"`
	Status          string         `json:"status"`
	CreatedAt       time.Time      `json:"created_at"`
}

// TimelineResponse provides data for the lightweight SVG Gantt timeline view.
type TimelineResponse struct {
	BoardID         string         `json:"board_id"`
	Items           []WorkItem     `json:"items"`
	Milestones      []Milestone    `json:"milestones"`
	Dependencies    []Dependency   `json:"dependencies"`
	CriticalPathIDs []string       `json:"critical_path_ids"`
	LatestRisk      *RiskSnapshot  `json:"latest_risk,omitempty"`
}

// MyWorkResponse powers the 3-tab My Work view (Today Focus / Pending Intake / Awaiting Approval).
type MyWorkResponse struct {
	FocusItems       []WorkItem              `json:"focus_items"`
	PendingIntake    []IntakeItem            `json:"pending_intake"`
	PendingApprovals []PendingApprovalRecord `json:"pending_approvals"`
}

// PortfolioResponse powers the single-org Portfolio health overview.
type PortfolioResponse struct {
	OrgID              string                `json:"org_id"`
	TotalBoards        int                   `json:"total_boards"`
	ActiveItems        int                   `json:"active_items"`
	BlockedItems       int                   `json:"blocked_items"`
	OverdueItems       int                   `json:"overdue_items"`
	AtRiskMilestones   int                   `json:"at_risk_milestones"`
	AvgProgressPct     float64               `json:"avg_progress_pct"`
	Boards             []PortfolioBoardRow   `json:"boards"`
	TopBlockers        []RiskItemAlert       `json:"top_blockers"`
	AssigneeWorkload   []WorkloadMetric      `json:"assignee_workload"`
}

// PortfolioBoardRow summarizes one board in the portfolio overview.
type PortfolioBoardRow struct {
	BoardID      string  `json:"board_id"`
	KeyPrefix    string  `json:"key_prefix"`
	Name         string  `json:"name"`
	Status       string  `json:"status"`
	Visibility   string  `json:"visibility"`
	OwnerID      string  `json:"owner_id"`
	OpenItems    int     `json:"open_items"`
	BlockedItems int     `json:"blocked_items"`
	OverdueItems int     `json:"overdue_items"`
	ProgressPct  float64 `json:"progress_pct"`
	Health       string  `json:"health"` // "on_track" | "at_risk" | "blocked"
}

// WorkloadMetric summarizes active work count per assignee.
type WorkloadMetric struct {
	AssigneeID  string  `json:"assignee_id"`
	ActiveCount int     `json:"active_count"`
	StoryPoints float64 `json:"story_points"`
}

// newID generates a collision-resistant random identifier with the given prefix.
func newID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

// validateFDBURIs checks every linked_uris entry with extsdk.ParseURI.
func validateFDBURIs(uris []string) error {
	for _, raw := range uris {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if _, err := extsdk.ParseURI(u); err != nil {
			return newAPIError(http.StatusBadRequest, "PM_INVALID_URI", fmt.Sprintf("无效的证据链接 %q：%v", u, err))
		}
	}
	return nil
}

// --- Principal Authorization, Public Channel Downgrade & PSP Field Masking ---

func effectiveOrgID(p extsdk.Principal) string {
	if s := strings.TrimSpace(p.OrgID); s != "" {
		return s
	}
	return "default-org"
}

func effectiveSpaceID(p extsdk.Principal, requestedSpace string) string {
	if s := strings.TrimSpace(requestedSpace); s != "" {
		return s
	}
	if s := strings.TrimSpace(p.SpaceSlug); s != "" {
		return s
	}
	if p.Attrs != nil {
		if sid, ok := p.Attrs["public_space_id"].(string); ok && strings.TrimSpace(sid) != "" {
			return strings.TrimSpace(sid)
		}
	}
	for k := range p.SpaceRoles {
		if strings.TrimSpace(k) != "" {
			return strings.TrimSpace(k)
		}
	}
	return "default-space"
}

func isAdminPrincipal(p extsdk.Principal) bool {
	if p.IsPublicChannelPrincipal() {
		return false
	}
	return strings.EqualFold(p.Role, extsdk.RoleAdmin) || strings.EqualFold(p.Role, extsdk.RoleOwner)
}

func hasSpaceAccess(p extsdk.Principal, spaceID string) bool {
	if strings.TrimSpace(spaceID) == "" {
		return false
	}
	if p.IsPublicChannelPrincipal() {
		if p.Attrs != nil {
			if pubSpace, ok := p.Attrs["public_space_id"].(string); ok && strings.TrimSpace(pubSpace) != "" {
				return pubSpace == spaceID
			}
		}
		_, ok := p.SpaceRoles[spaceID]
		return ok
	}
	if isAdminPrincipal(p) {
		return true
	}
	if len(p.SpaceRoles) > 0 {
		role, ok := p.SpaceRoles[spaceID]
		return ok && strings.TrimSpace(role) != ""
	}
	if strings.TrimSpace(p.SpaceSlug) != "" {
		return p.SpaceSlug == spaceID
	}
	return strings.TrimSpace(p.UserID) != ""
}

func canWriteSpace(p extsdk.Principal, spaceID string) bool {
	if p.IsPublicChannelPrincipal() {
		return false
	}
	if strings.TrimSpace(p.UserID) == "" {
		return false
	}
	if isAdminPrincipal(p) {
		return true
	}
	if strings.EqualFold(p.Role, extsdk.RoleViewer) {
		return false
	}
	if len(p.SpaceRoles) > 0 {
		role, ok := p.SpaceRoles[spaceID]
		if !ok {
			return false
		}
		r := strings.ToLower(strings.TrimSpace(role))
		return r != "" && r != "read" && r != "viewer"
	}
	return hasSpaceAccess(p, spaceID)
}

func canReadBoard(p extsdk.Principal, b *Board) bool {
	if b == nil || b.DeletedAt != nil {
		return false
	}
	if p.OrgID != "" && b.OrgID != "" && p.OrgID != b.OrgID {
		return false
	}
	if !hasSpaceAccess(p, b.SpaceID) {
		return false
	}
	// Public #channel downgrade (DECISIONS #20 / L2-06): NEVER expose private boards.
	if p.IsPublicChannelPrincipal() {
		return b.Visibility == "space"
	}
	if b.Visibility == "space" {
		return true
	}
	if isAdminPrincipal(p) || (p.UserID != "" && b.OwnerID == p.UserID) {
		return true
	}
	if b.MemberRoles != nil && p.UserID != "" {
		if role := strings.TrimSpace(b.MemberRoles[p.UserID]); role != "" {
			return true
		}
	}
	if attrBoardIDs := principalBoardIDs(p); len(attrBoardIDs) > 0 {
		for _, bid := range attrBoardIDs {
			if bid == b.ID {
				return true
			}
		}
	}
	return false
}

func canWriteBoard(p extsdk.Principal, b *Board) bool {
	if !canReadBoard(p, b) || !canWriteSpace(p, b.SpaceID) {
		return false
	}
	if b.Visibility == "private" {
		if isAdminPrincipal(p) || b.OwnerID == p.UserID {
			return true
		}
		role := strings.ToLower(strings.TrimSpace(b.MemberRoles[p.UserID]))
		return role == "owner" || role == "maintainer" || role == "contributor"
	}
	return true
}

func principalBoardIDs(p extsdk.Principal) []string {
	if p.Attrs == nil {
		return nil
	}
	raw, ok := p.Attrs["board_ids"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func canViewSensitiveCost(p extsdk.Principal) bool {
	if p.IsPublicChannelPrincipal() {
		return false
	}
	if isAdminPrincipal(p) {
		return true
	}
	if p.Attrs == nil {
		return false
	}
	dept, _ := p.Attrs["department"].(string)
	d := strings.ToLower(strings.TrimSpace(dept))
	return d == "finance" || d == "pmo"
}

func canViewInternalRiskNote(p extsdk.Principal) bool {
	if p.IsPublicChannelPrincipal() {
		return false
	}
	if isAdminPrincipal(p) {
		return true
	}
	if p.Attrs == nil {
		return false
	}
	cl, _ := p.Attrs["clearance"].(string)
	c := strings.ToLower(strings.TrimSpace(cl))
	return c == "manager" || c == "pmo"
}

// maskBoardForPrincipal applies PSP masking to sensitive budget/cost fields.
func maskBoardForPrincipal(p extsdk.Principal, b Board) Board {
	if !canViewSensitiveCost(p) {
		b.BudgetCents = nil
		b.ActualCostCents = nil
	}
	return b
}

// maskWorkItemForPrincipal applies PSP masking to sensitive cost and internal risk fields.
func maskWorkItemForPrincipal(p extsdk.Principal, it WorkItem) WorkItem {
	if !canViewSensitiveCost(p) {
		it.HourlyCostCents = nil
		it.CostCents = nil
	}
	if !canViewInternalRiskNote(p) {
		it.InternalRiskNote = ""
	}
	return it
}
