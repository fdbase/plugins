package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore persists all 10 PM tables exclusively inside isolated PostgreSQL 17 schema `app_pm`
// with bounded pool connections, transaction-local RLS tenant GUC binding, and explicit org/space WHERE predicates.
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore connects via appstorekit.OpenPool (MaxConns=3, MinConns=0, pinned `search_path=app_pm`)
// and runs advisory-locked versioned migrations without ever touching `public`.
func NewPGStore(ctx context.Context, databaseURL string) (*PGStore, error) {
	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppPMSchemaName)
	if err != nil {
		return nil, fmt.Errorf("ext-pm: %w", err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PGStore{pool: pool}, nil
}

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func resolvePMTenant(ctx context.Context, orgID, spaceID string) (appstorekit.TenantScope, error) {
	scope := appstorekit.TenantScope{
		OrgID:   strings.TrimSpace(orgID),
		SpaceID: strings.TrimSpace(spaceID),
	}
	if ctxScope, ok := appstorekit.TenantFromContext(ctx); ok {
		if scope.OrgID == "" {
			scope.OrgID = ctxScope.OrgID
		}
		if scope.SpaceID == "" {
			scope.SpaceID = ctxScope.SpaceID
		}
	}
	if err := scope.Validate(); err != nil {
		return appstorekit.TenantScope{}, err
	}
	return scope, nil
}

func (s *PGStore) withTenantTx(ctx context.Context, orgID, spaceID string, fn func(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error) error {
	scope, err := resolvePMTenant(ctx, orgID, spaceID)
	if err != nil {
		return err
	}
	return appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		return fn(txCtx, tx, scope)
	})
}

func isPGUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func marshalJSONOrDefault(v any, fallback string) []byte {
	if v == nil {
		return []byte(fallback)
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return []byte(fallback)
	}
	return b
}

func nullIfEmpty(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := s
	return &v
}

// --- Boards ---

func (s *PGStore) CreateBoard(ctx context.Context, b *Board) error {
	return s.withTenantTx(ctx, b.OrgID, b.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		b.OrgID = scope.OrgID
		b.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_boards (
				id, org_id, space_id, slug, key_prefix, name, description, status, visibility,
				owner_id, department, start_date, target_date, progress_pct, context_project_uri,
				workflow_states, default_approval_policy, member_roles, external_binding_id,
				budget_cents, actual_cost_cents, last_item_number, version, created_at, updated_at
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,
				$10,$11,$12,$13,$14,$15,
				$16,$17,$18,$19,
				$20,$21,$22,$23,$24,$25
			)`,
			b.ID, scope.OrgID, scope.SpaceID, b.Slug, b.KeyPrefix, b.Name, b.Description, b.Status, b.Visibility,
			b.OwnerID, b.Department, b.StartDate, b.TargetDate, b.ProgressPct, b.ContextProjectURI,
			marshalJSONOrDefault(b.WorkflowStates, "[]"),
			marshalJSONOrDefault(b.DefaultApprovalPolicy, "{}"),
			marshalJSONOrDefault(b.MemberRoles, "{}"),
			b.ExternalBindingID,
			b.BudgetCents, b.ActualCostCents, b.LastItemNumber, b.Version, b.CreatedAt, b.UpdatedAt,
		)
		if isPGUniqueViolation(err) {
			return ErrDuplicateKey
		}
		return err
	})
}

func scanBoardRow(row pgx.Row) (*Board, error) {
	var b Board
	var wfRaw, polRaw, memRaw []byte
	err := row.Scan(
		&b.ID, &b.OrgID, &b.SpaceID, &b.Slug, &b.KeyPrefix, &b.Name, &b.Description, &b.Status, &b.Visibility,
		&b.OwnerID, &b.Department, &b.StartDate, &b.TargetDate, &b.ProgressPct, &b.ContextProjectURI,
		&wfRaw, &polRaw, &memRaw, &b.ExternalBindingID,
		&b.BudgetCents, &b.ActualCostCents, &b.LastItemNumber, &b.Version, &b.CreatedAt, &b.UpdatedAt, &b.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(wfRaw, &b.WorkflowStates)
	_ = json.Unmarshal(polRaw, &b.DefaultApprovalPolicy)
	_ = json.Unmarshal(memRaw, &b.MemberRoles)
	return &b, nil
}

func (s *PGStore) GetBoard(ctx context.Context, id string) (*Board, error) {
	var out *Board
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, slug, key_prefix, name, description, status, visibility,
			       owner_id, department, start_date, target_date, progress_pct, context_project_uri,
			       workflow_states, default_approval_policy, member_roles, external_binding_id,
			       budget_cents, actual_cost_cents, last_item_number, version, created_at, updated_at, deleted_at
			FROM pm_boards
			WHERE org_id = $1 AND space_id = $2 AND id = $3 AND deleted_at IS NULL`,
			scope.OrgID, scope.SpaceID, id)
		b, err := scanBoardRow(row)
		if err != nil {
			return err
		}
		out = b
		return nil
	})
	return out, err
}

func (s *PGStore) ListBoards(ctx context.Context, orgID, spaceID string) ([]Board, error) {
	out := make([]Board, 0)
	err := s.withTenantTx(ctx, orgID, spaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, slug, key_prefix, name, description, status, visibility,
			       owner_id, department, start_date, target_date, progress_pct, context_project_uri,
			       workflow_states, default_approval_policy, member_roles, external_binding_id,
			       budget_cents, actual_cost_cents, last_item_number, version, created_at, updated_at, deleted_at
			FROM pm_boards
			WHERE org_id = $1 AND space_id = $2 AND deleted_at IS NULL
			ORDER BY created_at ASC, id ASC`,
			scope.OrgID, scope.SpaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			b, err := scanBoardRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *b)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) UpdateBoard(ctx context.Context, b *Board, expectedVersion int) error {
	return s.withTenantTx(ctx, b.OrgID, b.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var newVer int
		err := tx.QueryRow(txCtx, `
			UPDATE pm_boards
			SET name=$4, description=$5, status=$6, visibility=$7, owner_id=$8, department=$9,
			    start_date=$10, target_date=$11, progress_pct=$12, context_project_uri=$13,
			    workflow_states=$14, default_approval_policy=$15, member_roles=$16,
			    budget_cents=$17, actual_cost_cents=$18, version=version+1, updated_at=$19
			WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL AND ($20 = 0 OR version = $20)
			RETURNING version`,
			scope.OrgID, scope.SpaceID, b.ID, b.Name, b.Description, b.Status, b.Visibility, b.OwnerID, b.Department,
			b.StartDate, b.TargetDate, b.ProgressPct, b.ContextProjectURI,
			marshalJSONOrDefault(b.WorkflowStates, "[]"),
			marshalJSONOrDefault(b.DefaultApprovalPolicy, "{}"),
			marshalJSONOrDefault(b.MemberRoles, "{}"),
			b.BudgetCents, b.ActualCostCents, b.UpdatedAt, expectedVersion,
		).Scan(&newVer)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			_ = tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM pm_boards WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL)`,
				scope.OrgID, scope.SpaceID, b.ID).Scan(&exists)
			if !exists {
				return ErrNotFound
			}
			return ErrConflictVersion
		}
		if err != nil {
			return err
		}
		b.Version = newVer
		return nil
	})
}

func (s *PGStore) SoftDeleteBoard(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	return s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE pm_boards SET deleted_at=$4, version=version+1, updated_at=$4
			WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL AND ($5 = 0 OR version = $5)`,
			scope.OrgID, scope.SpaceID, id, deletedAt, expectedVersion)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var exists bool
			_ = tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM pm_boards WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL)`,
				scope.OrgID, scope.SpaceID, id).Scan(&exists)
			if !exists {
				return ErrNotFound
			}
			return ErrConflictVersion
		}
		return nil
	})
}

func (s *PGStore) NextItemNumber(ctx context.Context, boardID string) (int64, string, error) {
	var num int64
	var prefix string
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		err := tx.QueryRow(txCtx, `
			UPDATE pm_boards
			SET last_item_number = last_item_number + 1
			WHERE org_id = $1 AND space_id = $2 AND id = $3 AND deleted_at IS NULL
			RETURNING last_item_number, key_prefix`, scope.OrgID, scope.SpaceID, boardID).Scan(&num, &prefix)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	if err != nil {
		return 0, "", err
	}
	return num, fmt.Sprintf("%s-%d", prefix, num), nil
}

// --- Cycles ---

func (s *PGStore) CreateCycle(ctx context.Context, c *Cycle) error {
	return s.withTenantTx(ctx, c.OrgID, c.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		c.OrgID = scope.OrgID
		c.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_cycles (
				id, org_id, space_id, board_id, name, goal, status, owner_id,
				start_date, end_date, capacity_points, progress_pct, metrics_snapshot,
				version, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
			c.ID, scope.OrgID, scope.SpaceID, c.BoardID, c.Name, c.Goal, c.Status, c.OwnerID,
			c.StartDate, c.EndDate, c.CapacityPoints, c.ProgressPct,
			marshalJSONOrDefault(c.MetricsSnapshot, "{}"),
			c.Version, c.CreatedAt, c.UpdatedAt,
		)
		return err
	})
}

func scanCycleRow(row pgx.Row) (*Cycle, error) {
	var c Cycle
	var snapRaw []byte
	err := row.Scan(
		&c.ID, &c.OrgID, &c.SpaceID, &c.BoardID, &c.Name, &c.Goal, &c.Status, &c.OwnerID,
		&c.StartDate, &c.EndDate, &c.CapacityPoints, &c.ProgressPct, &snapRaw,
		&c.Version, &c.CreatedAt, &c.UpdatedAt, &c.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(snapRaw, &c.MetricsSnapshot)
	return &c, nil
}

func (s *PGStore) GetCycle(ctx context.Context, id string) (*Cycle, error) {
	var out *Cycle
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, board_id, name, goal, status, owner_id,
			       start_date, end_date, capacity_points, progress_pct, metrics_snapshot,
			       version, created_at, updated_at, deleted_at
			FROM pm_cycles
			WHERE org_id = $1 AND space_id = $2 AND id = $3 AND deleted_at IS NULL`,
			scope.OrgID, scope.SpaceID, id)
		c, err := scanCycleRow(row)
		if err != nil {
			return err
		}
		out = c
		return nil
	})
	return out, err
}

func (s *PGStore) ListCycles(ctx context.Context, boardID string) ([]Cycle, error) {
	out := make([]Cycle, 0)
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, name, goal, status, owner_id,
			       start_date, end_date, capacity_points, progress_pct, metrics_snapshot,
			       version, created_at, updated_at, deleted_at
			FROM pm_cycles
			WHERE org_id = $1 AND space_id = $2 AND deleted_at IS NULL AND ($3 = '' OR board_id = $3)
			ORDER BY start_date ASC, id ASC`,
			scope.OrgID, scope.SpaceID, boardID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCycleRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *c)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) UpdateCycle(ctx context.Context, c *Cycle, expectedVersion int) error {
	return s.withTenantTx(ctx, c.OrgID, c.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var newVer int
		err := tx.QueryRow(txCtx, `
			UPDATE pm_cycles
			SET name=$4, goal=$5, status=$6, owner_id=$7, start_date=$8, end_date=$9,
			    capacity_points=$10, progress_pct=$11, metrics_snapshot=$12,
			    version=version+1, updated_at=$13
			WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL AND ($14 = 0 OR version = $14)
			RETURNING version`,
			scope.OrgID, scope.SpaceID, c.ID, c.Name, c.Goal, c.Status, c.OwnerID, c.StartDate, c.EndDate,
			c.CapacityPoints, c.ProgressPct, marshalJSONOrDefault(c.MetricsSnapshot, "{}"),
			c.UpdatedAt, expectedVersion,
		).Scan(&newVer)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			_ = tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM pm_cycles WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL)`,
				scope.OrgID, scope.SpaceID, c.ID).Scan(&exists)
			if !exists {
				return ErrNotFound
			}
			return ErrConflictVersion
		}
		if err != nil {
			return err
		}
		c.Version = newVer
		return nil
	})
}

// --- Milestones ---

func (s *PGStore) CreateMilestone(ctx context.Context, m *Milestone) error {
	uris := m.LinkedURIs
	if uris == nil {
		uris = []string{}
	}
	return s.withTenantTx(ctx, m.OrgID, m.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		m.OrgID = scope.OrgID
		m.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_milestones (
				id, org_id, space_id, board_id, title, description, status, target_date,
				completed_at, owner_id, progress_pct, linked_uris, version, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
			m.ID, scope.OrgID, scope.SpaceID, m.BoardID, m.Title, m.Description, m.Status, m.TargetDate,
			m.CompletedAt, m.OwnerID, m.ProgressPct, uris, m.Version, m.CreatedAt, m.UpdatedAt,
		)
		return err
	})
}

func scanMilestoneRow(row pgx.Row) (*Milestone, error) {
	var m Milestone
	err := row.Scan(
		&m.ID, &m.OrgID, &m.SpaceID, &m.BoardID, &m.Title, &m.Description, &m.Status, &m.TargetDate,
		&m.CompletedAt, &m.OwnerID, &m.ProgressPct, &m.LinkedURIs, &m.Version, &m.CreatedAt, &m.UpdatedAt, &m.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &m, err
}

func (s *PGStore) GetMilestone(ctx context.Context, id string) (*Milestone, error) {
	var out *Milestone
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, board_id, title, description, status, target_date,
			       completed_at, owner_id, progress_pct, linked_uris, version, created_at, updated_at, deleted_at
			FROM pm_milestones
			WHERE org_id = $1 AND space_id = $2 AND id = $3 AND deleted_at IS NULL`,
			scope.OrgID, scope.SpaceID, id)
		m, err := scanMilestoneRow(row)
		if err != nil {
			return err
		}
		out = m
		return nil
	})
	return out, err
}

func (s *PGStore) ListMilestones(ctx context.Context, boardID string) ([]Milestone, error) {
	out := make([]Milestone, 0)
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, title, description, status, target_date,
			       completed_at, owner_id, progress_pct, linked_uris, version, created_at, updated_at, deleted_at
			FROM pm_milestones
			WHERE org_id = $1 AND space_id = $2 AND deleted_at IS NULL AND ($3 = '' OR board_id = $3)
			ORDER BY target_date ASC, id ASC`,
			scope.OrgID, scope.SpaceID, boardID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanMilestoneRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *m)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) UpdateMilestone(ctx context.Context, m *Milestone, expectedVersion int) error {
	uris := m.LinkedURIs
	if uris == nil {
		uris = []string{}
	}
	return s.withTenantTx(ctx, m.OrgID, m.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var newVer int
		err := tx.QueryRow(txCtx, `
			UPDATE pm_milestones
			SET title=$4, description=$5, status=$6, target_date=$7, completed_at=$8,
			    owner_id=$9, progress_pct=$10, linked_uris=$11, version=version+1, updated_at=$12
			WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL AND ($13 = 0 OR version = $13)
			RETURNING version`,
			scope.OrgID, scope.SpaceID, m.ID, m.Title, m.Description, m.Status, m.TargetDate, m.CompletedAt,
			m.OwnerID, m.ProgressPct, uris, m.UpdatedAt, expectedVersion,
		).Scan(&newVer)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			_ = tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM pm_milestones WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL)`,
				scope.OrgID, scope.SpaceID, m.ID).Scan(&exists)
			if !exists {
				return ErrNotFound
			}
			return ErrConflictVersion
		}
		if err != nil {
			return err
		}
		m.Version = newVer
		return nil
	})
}

// --- Work Items ---

func (s *PGStore) CreateWorkItem(ctx context.Context, it *WorkItem) error {
	labels := it.Labels
	if labels == nil {
		labels = []string{}
	}
	uris := it.LinkedURIs
	if uris == nil {
		uris = []string{}
	}
	err := s.withTenantTx(ctx, it.OrgID, it.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		it.OrgID = scope.OrgID
		it.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_work_items (
				id, org_id, space_id, board_id, item_number, item_key, parent_id, cycle_id, milestone_id,
				kind, title, description_md, status_raw, status_category, priority, assignee_id, reporter_id,
				story_points, logged_hours, hourly_cost_cents, cost_cents, internal_risk_note,
				start_date, due_date, completed_at, rank_lex, labels, linked_uris, custom_fields,
				visibility, external_party_ref, source_system, source_pk, source_etag, sync_mode, synced_at,
				context_project_uri, version, idempotency_key, created_by, updated_by, updated_by_type,
				created_at, updated_at
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,
				$10,$11,$12,$13,$14,$15,$16,$17,
				$18,$19,$20,$21,$22,
				$23,$24,$25,$26,$27,$28,$29,
				$30,$31,$32,$33,$34,$35,$36,
				$37,$38,$39,$40,$41,$42,
				$43,$44
			)`,
			it.ID, scope.OrgID, scope.SpaceID, it.BoardID, it.ItemNumber, it.ItemKey,
			nullIfEmpty(it.ParentID), nullIfEmpty(it.CycleID), nullIfEmpty(it.MilestoneID),
			it.Kind, it.Title, it.DescriptionMD, it.StatusRaw, it.StatusCategory, it.Priority, it.AssigneeID, it.ReporterID,
			it.StoryPoints, it.LoggedHours, it.HourlyCostCents, it.CostCents, it.InternalRiskNote,
			it.StartDate, it.DueDate, it.CompletedAt, it.RankLex, labels, uris, marshalJSONOrDefault(it.CustomFields, "{}"),
			it.Visibility, it.ExternalPartyRef, it.SourceSystem, it.SourcePK, it.SourceETag, it.SyncMode, it.SyncedAt,
			it.ContextProjectURI, it.Version, it.IdempotencyKey, it.CreatedBy, it.UpdatedBy, it.UpdatedByType,
			it.CreatedAt, it.UpdatedAt,
		)
		return err
	})
	if isPGUniqueViolation(err) && it.IdempotencyKey != "" {
		existing, gErr := s.GetWorkItemByIdempotencyKey(ctx, it.OrgID, it.SpaceID, it.IdempotencyKey)
		if gErr == nil {
			*it = *existing
			return nil
		}
	}
	return err
}

func scanWorkItemRow(row pgx.Row) (*WorkItem, error) {
	var it WorkItem
	var parentID, cycleID, milestoneID *string
	var cfRaw []byte
	err := row.Scan(
		&it.ID, &it.OrgID, &it.SpaceID, &it.BoardID, &it.ItemNumber, &it.ItemKey,
		&parentID, &cycleID, &milestoneID,
		&it.Kind, &it.Title, &it.DescriptionMD, &it.StatusRaw, &it.StatusCategory, &it.Priority, &it.AssigneeID, &it.ReporterID,
		&it.StoryPoints, &it.LoggedHours, &it.HourlyCostCents, &it.CostCents, &it.InternalRiskNote,
		&it.StartDate, &it.DueDate, &it.CompletedAt, &it.RankLex, &it.Labels, &it.LinkedURIs, &cfRaw,
		&it.Visibility, &it.ExternalPartyRef, &it.SourceSystem, &it.SourcePK, &it.SourceETag, &it.SyncMode, &it.SyncedAt,
		&it.ContextProjectURI, &it.Version, &it.IdempotencyKey, &it.CreatedBy, &it.UpdatedBy, &it.UpdatedByType,
		&it.CreatedAt, &it.UpdatedAt, &it.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if parentID != nil {
		it.ParentID = *parentID
	}
	if cycleID != nil {
		it.CycleID = *cycleID
	}
	if milestoneID != nil {
		it.MilestoneID = *milestoneID
	}
	_ = json.Unmarshal(cfRaw, &it.CustomFields)
	return &it, nil
}

const workItemSelectCols = `
	id, org_id, space_id, board_id, item_number, item_key, parent_id, cycle_id, milestone_id,
	kind, title, description_md, status_raw, status_category, priority, assignee_id, reporter_id,
	story_points, logged_hours, hourly_cost_cents, cost_cents, internal_risk_note,
	start_date, due_date, completed_at, rank_lex, labels, linked_uris, custom_fields,
	visibility, external_party_ref, source_system, source_pk, source_etag, sync_mode, synced_at,
	context_project_uri, version, idempotency_key, created_by, updated_by, updated_by_type,
	created_at, updated_at, deleted_at`

func (s *PGStore) GetWorkItem(ctx context.Context, id string) (*WorkItem, error) {
	var out *WorkItem
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx,
			"SELECT "+workItemSelectCols+" FROM pm_work_items WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL",
			scope.OrgID, scope.SpaceID, id)
		it, err := scanWorkItemRow(row)
		if err != nil {
			return err
		}
		out = it
		return nil
	})
	return out, err
}

func (s *PGStore) GetWorkItemByIdempotencyKey(ctx context.Context, orgID, spaceID, key string) (*WorkItem, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrNotFound
	}
	var out *WorkItem
	err := s.withTenantTx(ctx, orgID, spaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx,
			"SELECT "+workItemSelectCols+" FROM pm_work_items WHERE org_id=$1 AND space_id=$2 AND idempotency_key=$3 AND deleted_at IS NULL",
			scope.OrgID, scope.SpaceID, key)
		it, err := scanWorkItemRow(row)
		if err != nil {
			return err
		}
		out = it
		return nil
	})
	return out, err
}

func (s *PGStore) ListWorkItems(ctx context.Context, flt WorkItemFilter) ([]WorkItem, error) {
	out := make([]WorkItem, 0)
	err := s.withTenantTx(ctx, flt.OrgID, flt.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var conds []string
		var args []any
		addCond := func(expr string, val any) {
			args = append(args, val)
			conds = append(conds, fmt.Sprintf(expr, len(args)))
		}
		addCond("org_id = $%d", scope.OrgID)
		addCond("space_id = $%d", scope.SpaceID)
		if !flt.IncludeDeleted {
			conds = append(conds, "deleted_at IS NULL")
		}
		if flt.BoardID != "" {
			addCond("board_id = $%d", flt.BoardID)
		}
		if flt.CycleID != "" {
			addCond("cycle_id = $%d", flt.CycleID)
		}
		if flt.MilestoneID != "" {
			addCond("milestone_id = $%d", flt.MilestoneID)
		}
		if flt.ParentID != "" {
			addCond("parent_id = $%d", flt.ParentID)
		}
		if flt.StatusCategory != "" {
			addCond("status_category = $%d", flt.StatusCategory)
		}
		if flt.Priority != "" {
			addCond("priority = $%d", flt.Priority)
		}
		if flt.Kind != "" {
			addCond("kind = $%d", flt.Kind)
		}
		if flt.AssigneeID != "" {
			addCond("assignee_id = $%d", flt.AssigneeID)
		}
		if flt.SourceSystem != "" {
			addCond("source_system = $%d", flt.SourceSystem)
		}
		if flt.SourcePK != "" {
			addCond("source_pk = $%d", flt.SourcePK)
		}
		if q := strings.TrimSpace(flt.Query); q != "" {
			args = append(args, "%"+q+"%")
			n := len(args)
			conds = append(conds, fmt.Sprintf("(title ILIKE $%d OR item_key ILIKE $%d OR description_md ILIKE $%d)", n, n, n))
		}
		query := "SELECT " + workItemSelectCols + " FROM pm_work_items WHERE " + strings.Join(conds, " AND ")
		query += " ORDER BY rank_lex ASC, item_number ASC, id ASC"
		if flt.Limit > 0 {
			args = append(args, flt.Limit)
			query += fmt.Sprintf(" LIMIT $%d", len(args))
		}
		if flt.Offset > 0 {
			args = append(args, flt.Offset)
			query += fmt.Sprintf(" OFFSET $%d", len(args))
		}

		rows, err := tx.Query(txCtx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			it, err := scanWorkItemRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *it)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) UpdateWorkItem(ctx context.Context, it *WorkItem, expectedVersion int) error {
	labels := it.Labels
	if labels == nil {
		labels = []string{}
	}
	uris := it.LinkedURIs
	if uris == nil {
		uris = []string{}
	}
	return s.withTenantTx(ctx, it.OrgID, it.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var newVer int
		err := tx.QueryRow(txCtx, `
			UPDATE pm_work_items
			SET parent_id=$4, cycle_id=$5, milestone_id=$6, kind=$7, title=$8, description_md=$9,
			    status_raw=$10, status_category=$11, priority=$12, assignee_id=$13,
			    story_points=$14, logged_hours=$15, hourly_cost_cents=$16, cost_cents=$17, internal_risk_note=$18,
			    start_date=$19, due_date=$20, completed_at=$21, rank_lex=$22, labels=$23, linked_uris=$24,
			    custom_fields=$25, visibility=$26, external_party_ref=$27, source_etag=$28,
			    context_project_uri=$29, updated_by=$30, updated_by_type=$31,
			    version=version+1, updated_at=$32
			WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL AND ($33 = 0 OR version = $33)
			RETURNING version`,
			scope.OrgID, scope.SpaceID, it.ID, nullIfEmpty(it.ParentID), nullIfEmpty(it.CycleID), nullIfEmpty(it.MilestoneID),
			it.Kind, it.Title, it.DescriptionMD,
			it.StatusRaw, it.StatusCategory, it.Priority, it.AssigneeID,
			it.StoryPoints, it.LoggedHours, it.HourlyCostCents, it.CostCents, it.InternalRiskNote,
			it.StartDate, it.DueDate, it.CompletedAt, it.RankLex, labels, uris,
			marshalJSONOrDefault(it.CustomFields, "{}"), it.Visibility, it.ExternalPartyRef, it.SourceETag,
			it.ContextProjectURI, it.UpdatedBy, it.UpdatedByType, it.UpdatedAt, expectedVersion,
		).Scan(&newVer)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			_ = tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM pm_work_items WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL)`,
				scope.OrgID, scope.SpaceID, it.ID).Scan(&exists)
			if !exists {
				return ErrNotFound
			}
			return ErrConflictVersion
		}
		if err != nil {
			return err
		}
		it.Version = newVer
		return nil
	})
}

func (s *PGStore) SoftDeleteWorkItem(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	return s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE pm_work_items SET deleted_at=$4, version=version+1, updated_at=$4
			WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL AND ($5 = 0 OR version = $5)`,
			scope.OrgID, scope.SpaceID, id, deletedAt, expectedVersion)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var exists bool
			_ = tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM pm_work_items WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL)`,
				scope.OrgID, scope.SpaceID, id).Scan(&exists)
			if !exists {
				return ErrNotFound
			}
			return ErrConflictVersion
		}
		return nil
	})
}

// --- Dependencies ---

func (s *PGStore) CreateDependency(ctx context.Context, dep *Dependency) error {
	return s.withTenantTx(ctx, dep.OrgID, dep.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		dep.OrgID = scope.OrgID
		dep.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_dependencies (id, org_id, space_id, board_id, from_item_id, to_item_id, relation, lag_days, created_by, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (from_item_id, to_item_id, relation) DO NOTHING`,
			dep.ID, scope.OrgID, scope.SpaceID, dep.BoardID, dep.FromItemID, dep.ToItemID, dep.Relation, dep.LagDays, dep.CreatedBy, dep.CreatedAt)
		return err
	})
}

func (s *PGStore) DeleteDependency(ctx context.Context, boardID, id string) error {
	return s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `DELETE FROM pm_dependencies WHERE org_id = $1 AND space_id = $2 AND id = $3 AND board_id = $4`,
			scope.OrgID, scope.SpaceID, id, boardID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *PGStore) ListDependencies(ctx context.Context, boardID string) ([]Dependency, error) {
	out := make([]Dependency, 0)
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, from_item_id, to_item_id, relation, lag_days, created_by, created_at
			FROM pm_dependencies
			WHERE org_id = $1 AND space_id = $2 AND ($3 = '' OR board_id = $3)
			ORDER BY id ASC`, scope.OrgID, scope.SpaceID, boardID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d Dependency
			if err := rows.Scan(&d.ID, &d.OrgID, &d.SpaceID, &d.BoardID, &d.FromItemID, &d.ToItemID, &d.Relation, &d.LagDays, &d.CreatedBy, &d.CreatedAt); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// --- Comments ---

func (s *PGStore) CreateComment(ctx context.Context, c *Comment) error {
	return s.withTenantTx(ctx, c.OrgID, c.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		c.OrgID = scope.OrgID
		c.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_comments (
				id, org_id, space_id, board_id, item_id, author_id, external_author_name,
				body_md, source_system, source_comment_id, source_etag, version, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
			c.ID, scope.OrgID, scope.SpaceID, c.BoardID, c.ItemID, c.AuthorID, c.ExternalAuthorName,
			c.BodyMD, c.SourceSystem, c.SourceCommentID, c.SourceETag, c.Version, c.CreatedAt, c.UpdatedAt)
		return err
	})
}

func scanCommentRow(row pgx.Row) (*Comment, error) {
	var c Comment
	err := row.Scan(
		&c.ID, &c.OrgID, &c.SpaceID, &c.BoardID, &c.ItemID, &c.AuthorID, &c.ExternalAuthorName,
		&c.BodyMD, &c.SourceSystem, &c.SourceCommentID, &c.SourceETag, &c.Version, &c.CreatedAt, &c.UpdatedAt, &c.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &c, err
}

func (s *PGStore) GetComment(ctx context.Context, id string) (*Comment, error) {
	var out *Comment
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, board_id, item_id, author_id, external_author_name,
			       body_md, source_system, source_comment_id, source_etag, version, created_at, updated_at, deleted_at
			FROM pm_comments
			WHERE org_id = $1 AND space_id = $2 AND id = $3 AND deleted_at IS NULL`,
			scope.OrgID, scope.SpaceID, id)
		c, err := scanCommentRow(row)
		if err != nil {
			return err
		}
		out = c
		return nil
	})
	return out, err
}

func (s *PGStore) ListComments(ctx context.Context, itemID string) ([]Comment, error) {
	out := make([]Comment, 0)
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, item_id, author_id, external_author_name,
			       body_md, source_system, source_comment_id, source_etag, version, created_at, updated_at, deleted_at
			FROM pm_comments
			WHERE org_id = $1 AND space_id = $2 AND deleted_at IS NULL AND ($3 = '' OR item_id = $3)
			ORDER BY created_at ASC`, scope.OrgID, scope.SpaceID, itemID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCommentRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *c)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) ListBoardComments(ctx context.Context, boardID string) ([]Comment, error) {
	out := make([]Comment, 0)
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, item_id, author_id, external_author_name,
			       body_md, source_system, source_comment_id, source_etag, version, created_at, updated_at, deleted_at
			FROM pm_comments
			WHERE org_id = $1 AND space_id = $2 AND deleted_at IS NULL AND ($3 = '' OR board_id = $3)
			ORDER BY created_at ASC`, scope.OrgID, scope.SpaceID, boardID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCommentRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *c)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) UpdateComment(ctx context.Context, c *Comment, expectedVersion int) error {
	return s.withTenantTx(ctx, c.OrgID, c.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var newVer int
		err := tx.QueryRow(txCtx, `
			UPDATE pm_comments SET body_md=$4, version=version+1, updated_at=$5
			WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL AND ($6 = 0 OR version = $6)
			RETURNING version`, scope.OrgID, scope.SpaceID, c.ID, c.BodyMD, c.UpdatedAt, expectedVersion).Scan(&newVer)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			_ = tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM pm_comments WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL)`,
				scope.OrgID, scope.SpaceID, c.ID).Scan(&exists)
			if !exists {
				return ErrNotFound
			}
			return ErrConflictVersion
		}
		if err != nil {
			return err
		}
		c.Version = newVer
		return nil
	})
}

func (s *PGStore) SoftDeleteComment(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	return s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE pm_comments SET deleted_at=$4, version=version+1, updated_at=$4
			WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL AND ($5 = 0 OR version = $5)`,
			scope.OrgID, scope.SpaceID, id, deletedAt, expectedVersion)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var exists bool
			_ = tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM pm_comments WHERE org_id=$1 AND space_id=$2 AND id=$3 AND deleted_at IS NULL)`,
				scope.OrgID, scope.SpaceID, id).Scan(&exists)
			if !exists {
				return ErrNotFound
			}
			return ErrConflictVersion
		}
		return nil
	})
}

// --- Intake Items ---

func (s *PGStore) CreateIntakeItem(ctx context.Context, in *IntakeItem) error {
	return s.withTenantTx(ctx, in.OrgID, in.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		in.OrgID = scope.OrgID
		in.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_intake_items (
				id, org_id, space_id, board_id, source_type, source_uri, proposed_title,
				proposed_payload, confidence, dedupe_hash, status, target_item_id,
				reviewed_by, reviewed_at, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
			in.ID, scope.OrgID, scope.SpaceID, in.BoardID, in.SourceType, in.SourceURI, in.ProposedTitle,
			marshalJSONOrDefault(in.ProposedPayload, "{}"), in.Confidence, in.DedupeHash, in.Status,
			nullIfEmpty(in.TargetItemID), in.ReviewedBy, in.ReviewedAt, in.CreatedAt, in.UpdatedAt)
		return err
	})
}

func scanIntakeRow(row pgx.Row) (*IntakeItem, error) {
	var in IntakeItem
	var payloadRaw []byte
	var targetID *string
	err := row.Scan(
		&in.ID, &in.OrgID, &in.SpaceID, &in.BoardID, &in.SourceType, &in.SourceURI, &in.ProposedTitle,
		&payloadRaw, &in.Confidence, &in.DedupeHash, &in.Status, &targetID,
		&in.ReviewedBy, &in.ReviewedAt, &in.CreatedAt, &in.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if targetID != nil {
		in.TargetItemID = *targetID
	}
	_ = json.Unmarshal(payloadRaw, &in.ProposedPayload)
	return &in, nil
}

func (s *PGStore) GetIntakeItem(ctx context.Context, id string) (*IntakeItem, error) {
	var out *IntakeItem
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, board_id, source_type, source_uri, proposed_title,
			       proposed_payload, confidence, dedupe_hash, status, target_item_id,
			       reviewed_by, reviewed_at, created_at, updated_at
			FROM pm_intake_items WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			scope.OrgID, scope.SpaceID, id)
		in, err := scanIntakeRow(row)
		if err != nil {
			return err
		}
		out = in
		return nil
	})
	return out, err
}

func (s *PGStore) GetIntakeByDedupeHash(ctx context.Context, orgID, spaceID, boardID, hash string) (*IntakeItem, error) {
	if hash == "" {
		return nil, ErrNotFound
	}
	var out *IntakeItem
	err := s.withTenantTx(ctx, orgID, spaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, board_id, source_type, source_uri, proposed_title,
			       proposed_payload, confidence, dedupe_hash, status, target_item_id,
			       reviewed_by, reviewed_at, created_at, updated_at
			FROM pm_intake_items
			WHERE org_id=$1 AND space_id=$2 AND board_id=$3 AND dedupe_hash=$4
			LIMIT 1`, scope.OrgID, scope.SpaceID, boardID, hash)
		in, err := scanIntakeRow(row)
		if err != nil {
			return err
		}
		out = in
		return nil
	})
	return out, err
}

func (s *PGStore) ListIntakeItems(ctx context.Context, orgID, spaceID, boardID, status string) ([]IntakeItem, error) {
	out := make([]IntakeItem, 0)
	err := s.withTenantTx(ctx, orgID, spaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, source_type, source_uri, proposed_title,
			       proposed_payload, confidence, dedupe_hash, status, target_item_id,
			       reviewed_by, reviewed_at, created_at, updated_at
			FROM pm_intake_items
			WHERE org_id = $1
			  AND space_id = $2
			  AND ($3 = '' OR board_id = $3)
			  AND ($4 = '' OR status = $4)
			ORDER BY created_at DESC`, scope.OrgID, scope.SpaceID, boardID, status)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			in, err := scanIntakeRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *in)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) UpdateIntakeItem(ctx context.Context, in *IntakeItem) error {
	return s.withTenantTx(ctx, in.OrgID, in.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE pm_intake_items
			SET status=$4, target_item_id=$5, reviewed_by=$6, reviewed_at=$7, updated_at=$8
			WHERE org_id=$1 AND space_id=$2 AND id=$3`,
			scope.OrgID, scope.SpaceID, in.ID, in.Status, nullIfEmpty(in.TargetItemID), in.ReviewedBy, in.ReviewedAt, in.UpdatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// --- External Links ---

func (s *PGStore) UpsertExternalLink(ctx context.Context, link *ExternalLink) error {
	return s.withTenantTx(ctx, link.OrgID, link.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		link.OrgID = scope.OrgID
		link.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_external_links (
				id, org_id, space_id, board_id, item_id, source_system, source_pk,
				external_key, external_url, link_kind, source_etag, metadata, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (org_id, space_id, source_system, external_key) DO UPDATE SET
				item_id = EXCLUDED.item_id,
				source_pk = EXCLUDED.source_pk,
				external_url = EXCLUDED.external_url,
				link_kind = EXCLUDED.link_kind,
				source_etag = EXCLUDED.source_etag,
				metadata = EXCLUDED.metadata,
				updated_at = EXCLUDED.updated_at`,
			link.ID, scope.OrgID, scope.SpaceID, link.BoardID, nullIfEmpty(link.ItemID),
			link.SourceSystem, link.SourcePK, link.ExternalKey, link.ExternalURL, link.LinkKind,
			link.SourceETag, marshalJSONOrDefault(link.Metadata, "{}"), link.CreatedAt, link.UpdatedAt)
		return err
	})
}

func scanExtLinkRow(row pgx.Row) (*ExternalLink, error) {
	var l ExternalLink
	var itemID *string
	var metaRaw []byte
	err := row.Scan(
		&l.ID, &l.OrgID, &l.SpaceID, &l.BoardID, &itemID, &l.SourceSystem, &l.SourcePK,
		&l.ExternalKey, &l.ExternalURL, &l.LinkKind, &l.SourceETag, &metaRaw, &l.CreatedAt, &l.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if itemID != nil {
		l.ItemID = *itemID
	}
	_ = json.Unmarshal(metaRaw, &l.Metadata)
	return &l, nil
}

func (s *PGStore) ResolveExternalLink(ctx context.Context, orgID, spaceID, sourceSystem, externalKey string) (*ExternalLink, error) {
	var out *ExternalLink
	err := s.withTenantTx(ctx, orgID, spaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, board_id, item_id, source_system, source_pk,
			       external_key, external_url, link_kind, source_etag, metadata, created_at, updated_at
			FROM pm_external_links
			WHERE org_id = $1
			  AND space_id = $2
			  AND lower(source_system) = lower($3)
			  AND lower(external_key) = lower($4)
			LIMIT 1`, scope.OrgID, scope.SpaceID, sourceSystem, externalKey)
		l, err := scanExtLinkRow(row)
		if err != nil {
			return err
		}
		out = l
		return nil
	})
	return out, err
}

func (s *PGStore) ListExternalLinks(ctx context.Context, boardID string) ([]ExternalLink, error) {
	out := make([]ExternalLink, 0)
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, item_id, source_system, source_pk,
			       external_key, external_url, link_kind, source_etag, metadata, created_at, updated_at
			FROM pm_external_links
			WHERE org_id = $1 AND space_id = $2 AND ($3 = '' OR board_id = $3)
			ORDER BY created_at ASC`, scope.OrgID, scope.SpaceID, boardID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanExtLinkRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *l)
		}
		return rows.Err()
	})
	return out, err
}

// --- Risk Snapshots ---

func (s *PGStore) CreateRiskSnapshot(ctx context.Context, snap *RiskSnapshot) error {
	cp := snap.CriticalPathIDs
	if cp == nil {
		cp = []string{}
	}
	return s.withTenantTx(ctx, snap.OrgID, snap.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		snap.OrgID = scope.OrgID
		snap.SpaceID = scope.SpaceID
		_, err := tx.Exec(txCtx, `
			INSERT INTO pm_risk_snapshots (
				id, org_id, space_id, board_id, summary, at_risk_milestones,
				blocked_items, overdue_items, critical_path_ids, proposed_reschedules, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			snap.ID, scope.OrgID, scope.SpaceID, snap.BoardID, snap.Summary,
			marshalJSONOrDefault(snap.AtRiskMilestones, "[]"),
			marshalJSONOrDefault(snap.BlockedItems, "[]"),
			marshalJSONOrDefault(snap.OverdueItems, "[]"),
			cp,
			marshalJSONOrDefault(snap.ProposedReschedules, "[]"),
			snap.CreatedAt)
		return err
	})
}

func (s *PGStore) ListRiskSnapshots(ctx context.Context, boardID string, limit int) ([]RiskSnapshot, error) {
	if limit <= 0 {
		limit = 20
	}
	out := make([]RiskSnapshot, 0)
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, summary, at_risk_milestones,
			       blocked_items, overdue_items, critical_path_ids, proposed_reschedules, created_at
			FROM pm_risk_snapshots
			WHERE org_id = $1 AND space_id = $2 AND ($3 = '' OR board_id = $3)
			ORDER BY created_at DESC LIMIT $4`, scope.OrgID, scope.SpaceID, boardID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r RiskSnapshot
			var msRaw, blkRaw, ovRaw, prRaw []byte
			if err := rows.Scan(&r.ID, &r.OrgID, &r.SpaceID, &r.BoardID, &r.Summary, &msRaw, &blkRaw, &ovRaw, &r.CriticalPathIDs, &prRaw, &r.CreatedAt); err != nil {
				return err
			}
			_ = json.Unmarshal(msRaw, &r.AtRiskMilestones)
			_ = json.Unmarshal(blkRaw, &r.BlockedItems)
			_ = json.Unmarshal(ovRaw, &r.OverdueItems)
			_ = json.Unmarshal(prRaw, &r.ProposedReschedules)
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// --- Activity Logs ---

func (s *PGStore) AppendActivity(ctx context.Context, log *ActivityLog) error {
	return s.withTenantTx(ctx, log.OrgID, log.SpaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		log.OrgID = scope.OrgID
		log.SpaceID = scope.SpaceID
		return tx.QueryRow(txCtx, `
			INSERT INTO pm_activity_log (
				org_id, space_id, board_id, item_id, item_version, action,
				actor_type, actor_id, approval_id, before_diff, after_diff, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			RETURNING id`,
			scope.OrgID, scope.SpaceID, log.BoardID, log.ItemID, log.ItemVersion, log.Action,
			log.ActorType, log.ActorID, log.ApprovalID,
			marshalJSONOrDefault(log.BeforeDiff, "{}"),
			marshalJSONOrDefault(log.AfterDiff, "{}"),
			log.CreatedAt).Scan(&log.ID)
	})
}

func scanActivityRows(rows pgx.Rows) ([]ActivityLog, error) {
	defer rows.Close()
	out := make([]ActivityLog, 0)
	for rows.Next() {
		var a ActivityLog
		var befRaw, aftRaw []byte
		if err := rows.Scan(&a.ID, &a.OrgID, &a.SpaceID, &a.BoardID, &a.ItemID, &a.ItemVersion,
			&a.Action, &a.ActorType, &a.ActorID, &a.ApprovalID, &befRaw, &aftRaw, &a.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(befRaw, &a.BeforeDiff)
		_ = json.Unmarshal(aftRaw, &a.AfterDiff)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *PGStore) ListActivities(ctx context.Context, boardID, itemID string, limit int) ([]ActivityLog, error) {
	if limit <= 0 {
		limit = 50
	}
	var out []ActivityLog
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, item_id, item_version, action,
			       actor_type, actor_id, approval_id, before_diff, after_diff, created_at
			FROM pm_activity_log
			WHERE org_id = $1 AND space_id = $2
			  AND ($3 = '' OR board_id = $3)
			  AND ($4 = '' OR item_id = $4)
			ORDER BY created_at DESC, id DESC LIMIT $5`,
			scope.OrgID, scope.SpaceID, boardID, itemID, limit)
		if err != nil {
			return err
		}
		var scanErr error
		out, scanErr = scanActivityRows(rows)
		return scanErr
	})
	return out, err
}

func (s *PGStore) ListActivitiesByApprovalID(ctx context.Context, approvalID string) ([]ActivityLog, error) {
	var out []ActivityLog
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, item_id, item_version, action,
			       actor_type, actor_id, approval_id, before_diff, after_diff, created_at
			FROM pm_activity_log
			WHERE org_id = $1 AND space_id = $2 AND approval_id = $3
			ORDER BY id ASC`, scope.OrgID, scope.SpaceID, approvalID)
		if err != nil {
			return err
		}
		var scanErr error
		out, scanErr = scanActivityRows(rows)
		return scanErr
	})
	return out, err
}

func (s *PGStore) ListPendingApprovalActivities(ctx context.Context, orgID, spaceID string) ([]ActivityLog, error) {
	var out []ActivityLog
	err := s.withTenantTx(ctx, orgID, spaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, board_id, item_id, item_version, action,
			       actor_type, actor_id, approval_id, before_diff, after_diff, created_at
			FROM pm_activity_log p
			WHERE p.action = 'approval.proposed'
			  AND p.approval_id <> ''
			  AND p.org_id = $1
			  AND p.space_id = $2
			  AND NOT EXISTS (
			      SELECT 1 FROM pm_activity_log d
			      WHERE d.org_id = p.org_id
			        AND d.space_id = p.space_id
			        AND d.approval_id = p.approval_id
			        AND d.action IN ('approval.applied', 'approval.rejected')
			  )
			ORDER BY p.created_at DESC`, scope.OrgID, scope.SpaceID)
		if err != nil {
			return err
		}
		var scanErr error
		out, scanErr = scanActivityRows(rows)
		return scanErr
	})
	return out, err
}

// --- Space Lifecycle Cleanup ---

func (s *PGStore) CleanupSpace(ctx context.Context, orgID, spaceID string, hardDelete bool) (int, error) {
	var total int64
	err := s.withTenantTx(ctx, orgID, spaceID, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		if hardDelete {
			tag, err := tx.Exec(txCtx, `DELETE FROM pm_boards WHERE org_id = $1 AND space_id = $2`, scope.OrgID, scope.SpaceID)
			if err != nil {
				return err
			}
			total = tag.RowsAffected()
			return nil
		}
		now := time.Now().UTC()
		for _, stmt := range []string{
			`UPDATE pm_boards SET deleted_at=$3, status='cancelled', updated_at=$3 WHERE org_id=$1 AND space_id=$2 AND deleted_at IS NULL`,
			`UPDATE pm_cycles SET deleted_at=$3, updated_at=$3 WHERE org_id=$1 AND space_id=$2 AND deleted_at IS NULL`,
			`UPDATE pm_milestones SET deleted_at=$3, updated_at=$3 WHERE org_id=$1 AND space_id=$2 AND deleted_at IS NULL`,
			`UPDATE pm_work_items SET deleted_at=$3, updated_at=$3 WHERE org_id=$1 AND space_id=$2 AND deleted_at IS NULL`,
		} {
			tag, err := tx.Exec(txCtx, stmt, scope.OrgID, scope.SpaceID, now)
			if err != nil {
				return err
			}
			total += tag.RowsAffected()
		}
		return nil
	})
	return int(total), err
}
