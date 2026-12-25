package main

import (
	"context"
	"time"
)

// WorkItemFilter controls listing and push-down querying of work items.
type WorkItemFilter struct {
	OrgID          string
	SpaceID        string
	BoardID        string
	CycleID        string
	MilestoneID    string
	ParentID       string
	StatusCategory string
	Priority       string
	Kind           string
	AssigneeID     string
	Query          string
	SourceSystem   string
	SourcePK       string
	IncludeDeleted bool
	Limit          int
	Offset         int
}

// Store abstracts dual-mode storage (production PG17 `app_pm` schema + full in-memory test backend).
type Store interface {
	Close()

	// Boards
	CreateBoard(ctx context.Context, b *Board) error
	GetBoard(ctx context.Context, id string) (*Board, error)
	ListBoards(ctx context.Context, orgID, spaceID string) ([]Board, error)
	UpdateBoard(ctx context.Context, b *Board, expectedVersion int) error
	SoftDeleteBoard(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error
	NextItemNumber(ctx context.Context, boardID string) (int64, string, error)

	// Cycles
	CreateCycle(ctx context.Context, c *Cycle) error
	GetCycle(ctx context.Context, id string) (*Cycle, error)
	ListCycles(ctx context.Context, boardID string) ([]Cycle, error)
	UpdateCycle(ctx context.Context, c *Cycle, expectedVersion int) error

	// Milestones
	CreateMilestone(ctx context.Context, m *Milestone) error
	GetMilestone(ctx context.Context, id string) (*Milestone, error)
	ListMilestones(ctx context.Context, boardID string) ([]Milestone, error)
	UpdateMilestone(ctx context.Context, m *Milestone, expectedVersion int) error

	// Work Items
	CreateWorkItem(ctx context.Context, it *WorkItem) error
	GetWorkItem(ctx context.Context, id string) (*WorkItem, error)
	GetWorkItemByIdempotencyKey(ctx context.Context, orgID, spaceID, key string) (*WorkItem, error)
	ListWorkItems(ctx context.Context, flt WorkItemFilter) ([]WorkItem, error)
	UpdateWorkItem(ctx context.Context, it *WorkItem, expectedVersion int) error
	SoftDeleteWorkItem(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error

	// Dependencies
	CreateDependency(ctx context.Context, dep *Dependency) error
	DeleteDependency(ctx context.Context, boardID, id string) error
	ListDependencies(ctx context.Context, boardID string) ([]Dependency, error)

	// Comments
	CreateComment(ctx context.Context, c *Comment) error
	GetComment(ctx context.Context, id string) (*Comment, error)
	ListComments(ctx context.Context, itemID string) ([]Comment, error)
	ListBoardComments(ctx context.Context, boardID string) ([]Comment, error)
	UpdateComment(ctx context.Context, c *Comment, expectedVersion int) error
	SoftDeleteComment(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error

	// Intake Triage Inbox
	CreateIntakeItem(ctx context.Context, in *IntakeItem) error
	GetIntakeItem(ctx context.Context, id string) (*IntakeItem, error)
	GetIntakeByDedupeHash(ctx context.Context, orgID, spaceID, boardID, hash string) (*IntakeItem, error)
	ListIntakeItems(ctx context.Context, orgID, spaceID, boardID, status string) ([]IntakeItem, error)
	UpdateIntakeItem(ctx context.Context, in *IntakeItem) error

	// External Links (sync & migrated redirects)
	UpsertExternalLink(ctx context.Context, link *ExternalLink) error
	ResolveExternalLink(ctx context.Context, orgID, spaceID, sourceSystem, externalKey string) (*ExternalLink, error)
	ListExternalLinks(ctx context.Context, boardID string) ([]ExternalLink, error)

	// Risk Snapshots
	CreateRiskSnapshot(ctx context.Context, snap *RiskSnapshot) error
	ListRiskSnapshots(ctx context.Context, boardID string, limit int) ([]RiskSnapshot, error)

	// Activity Logs (also persists approval proposals & decisions)
	AppendActivity(ctx context.Context, log *ActivityLog) error
	ListActivities(ctx context.Context, boardID, itemID string, limit int) ([]ActivityLog, error)
	ListActivitiesByApprovalID(ctx context.Context, approvalID string) ([]ActivityLog, error)
	ListPendingApprovalActivities(ctx context.Context, orgID, spaceID string) ([]ActivityLog, error)

	// Space Lifecycle Cleanup
	CleanupSpace(ctx context.Context, orgID, spaceID string, hardDelete bool) (int, error)
}
