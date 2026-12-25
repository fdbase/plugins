package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore persists all 10 PM tables exclusively inside isolated PostgreSQL 17 schema `app_pm`.
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore connects using the host-injected FDBASE_PLUGIN_DATABASE_URL, pins `search_path=app_pm`,
// and applies embedded migrations without ever touching `public`.
func NewPGStore(ctx context.Context, databaseURL string) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-pm: FDBASE_PLUGIN_DATABASE_URL is empty")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-pm: parse database url: %w", err)
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	// Pin search_path strictly to app_pm on every pooled connection (zero public access).
	cfg.ConnConfig.RuntimeParams["search_path"] = AppPMSchemaName
	cfg.MaxConns = 16
	cfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("ext-pm: open pgxpool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-pm: ping pg17 app_pm: %w", err)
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
	_, err := s.pool.Exec(ctx, `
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
		b.ID, b.OrgID, b.SpaceID, b.Slug, b.KeyPrefix, b.Name, b.Description, b.Status, b.Visibility,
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
	row := s.pool.QueryRow(ctx, `
		SELECT id, org_id, space_id, slug, key_prefix, name, description, status, visibility,
		       owner_id, department, start_date, target_date, progress_pct, context_project_uri,
		       workflow_states, default_approval_policy, member_roles, external_binding_id,
		       budget_cents, actual_cost_cents, last_item_number, version, created_at, updated_at, deleted_at
		FROM pm_boards WHERE id = $1 AND deleted_at IS NULL`, id)
	return scanBoardRow(row)
}

func (s *PGStore) ListBoards(ctx context.Context, orgID, spaceID string) ([]Board, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, slug, key_prefix, name, description, status, visibility,
		       owner_id, department, start_date, target_date, progress_pct, context_project_uri,
		       workflow_states, default_approval_policy, member_roles, external_binding_id,
		       budget_cents, actual_cost_cents, last_item_number, version, created_at, updated_at, deleted_at
		FROM pm_boards
		WHERE deleted_at IS NULL
		  AND ($1 = '' OR org_id = $1)
		  AND ($2 = '' OR space_id = $2)
		ORDER BY created_at ASC, id ASC`, orgID, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Board, 0)
	for rows.Next() {
		b, err := scanBoardRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (s *PGStore) UpdateBoard(ctx context.Context, b *Board, expectedVersion int) error {
	var newVer int
	err := s.pool.QueryRow(ctx, `
		UPDATE pm_boards
		SET name=$2, description=$3, status=$4, visibility=$5, owner_id=$6, department=$7,
		    start_date=$8, target_date=$9, progress_pct=$10, context_project_uri=$11,
		    workflow_states=$12, default_approval_policy=$13, member_roles=$14,
		    budget_cents=$15, actual_cost_cents=$16, version=version+1, updated_at=$17
		WHERE id=$1 AND deleted_at IS NULL AND ($18 = 0 OR version = $18)
		RETURNING version`,
		b.ID, b.Name, b.Description, b.Status, b.Visibility, b.OwnerID, b.Department,
		b.StartDate, b.TargetDate, b.ProgressPct, b.ContextProjectURI,
		marshalJSONOrDefault(b.WorkflowStates, "[]"),
		marshalJSONOrDefault(b.DefaultApprovalPolicy, "{}"),
		marshalJSONOrDefault(b.MemberRoles, "{}"),
		b.BudgetCents, b.ActualCostCents, b.UpdatedAt, expectedVersion,
	).Scan(&newVer)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gErr := s.GetBoard(ctx, b.ID); gErr != nil {
			return ErrNotFound
		}
		return ErrConflictVersion
	}
	if err != nil {
		return err
	}
	b.Version = newVer
	return nil
}

func (s *PGStore) SoftDeleteBoard(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pm_boards SET deleted_at=$2, version=version+1, updated_at=$2
		WHERE id=$1 AND deleted_at IS NULL AND ($3 = 0 OR version = $3)`,
		id, deletedAt, expectedVersion)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, gErr := s.GetBoard(ctx, id); gErr != nil {
			return ErrNotFound
		}
		return ErrConflictVersion
	}
	return nil
}

func (s *PGStore) NextItemNumber(ctx context.Context, boardID string) (int64, string, error) {
	var num int64
	var prefix string
	err := s.pool.QueryRow(ctx, `
		UPDATE pm_boards
		SET last_item_number = last_item_number + 1
		WHERE id = $1 AND deleted_at IS NULL
		RETURNING last_item_number, key_prefix`, boardID).Scan(&num, &prefix)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", ErrNotFound
	}
	if err != nil {
		return 0, "", err
	}
	return num, fmt.Sprintf("%s-%d", prefix, num), nil
}

// --- Cycles ---

func (s *PGStore) CreateCycle(ctx context.Context, c *Cycle) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO pm_cycles (
			id, org_id, space_id, board_id, name, goal, status, owner_id,
			start_date, end_date, capacity_points, progress_pct, metrics_snapshot,
			version, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		c.ID, c.OrgID, c.SpaceID, c.BoardID, c.Name, c.Goal, c.Status, c.OwnerID,
		c.StartDate, c.EndDate, c.CapacityPoints, c.ProgressPct,
		marshalJSONOrDefault(c.MetricsSnapshot, "{}"),
		c.Version, c.CreatedAt, c.UpdatedAt,
	)
	return err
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
	row := s.pool.QueryRow(ctx, `
		SELECT id, org_id, space_id, board_id, name, goal, status, owner_id,
		       start_date, end_date, capacity_points, progress_pct, metrics_snapshot,
		       version, created_at, updated_at, deleted_at
		FROM pm_cycles WHERE id = $1 AND deleted_at IS NULL`, id)
	return scanCycleRow(row)
}

func (s *PGStore) ListCycles(ctx context.Context, boardID string) ([]Cycle, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, name, goal, status, owner_id,
		       start_date, end_date, capacity_points, progress_pct, metrics_snapshot,
		       version, created_at, updated_at, deleted_at
		FROM pm_cycles
		WHERE deleted_at IS NULL AND ($1 = '' OR board_id = $1)
		ORDER BY start_date ASC, id ASC`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Cycle, 0)
	for rows.Next() {
		c, err := scanCycleRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *PGStore) UpdateCycle(ctx context.Context, c *Cycle, expectedVersion int) error {
	var newVer int
	err := s.pool.QueryRow(ctx, `
		UPDATE pm_cycles
		SET name=$2, goal=$3, status=$4, owner_id=$5, start_date=$6, end_date=$7,
		    capacity_points=$8, progress_pct=$9, metrics_snapshot=$10,
		    version=version+1, updated_at=$11
		WHERE id=$1 AND deleted_at IS NULL AND ($12 = 0 OR version = $12)
		RETURNING version`,
		c.ID, c.Name, c.Goal, c.Status, c.OwnerID, c.StartDate, c.EndDate,
		c.CapacityPoints, c.ProgressPct, marshalJSONOrDefault(c.MetricsSnapshot, "{}"),
		c.UpdatedAt, expectedVersion,
	).Scan(&newVer)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gErr := s.GetCycle(ctx, c.ID); gErr != nil {
			return ErrNotFound
		}
		return ErrConflictVersion
	}
	if err != nil {
		return err
	}
	c.Version = newVer
	return nil
}

// --- Milestones ---

func (s *PGStore) CreateMilestone(ctx context.Context, m *Milestone) error {
	uris := m.LinkedURIs
	if uris == nil {
		uris = []string{}
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO pm_milestones (
			id, org_id, space_id, board_id, title, description, status, target_date,
			completed_at, owner_id, progress_pct, linked_uris, version, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		m.ID, m.OrgID, m.SpaceID, m.BoardID, m.Title, m.Description, m.Status, m.TargetDate,
		m.CompletedAt, m.OwnerID, m.ProgressPct, uris, m.Version, m.CreatedAt, m.UpdatedAt,
	)
	return err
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
	row := s.pool.QueryRow(ctx, `
		SELECT id, org_id, space_id, board_id, title, description, status, target_date,
		       completed_at, owner_id, progress_pct, linked_uris, version, created_at, updated_at, deleted_at
		FROM pm_milestones WHERE id = $1 AND deleted_at IS NULL`, id)
	return scanMilestoneRow(row)
}

func (s *PGStore) ListMilestones(ctx context.Context, boardID string) ([]Milestone, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, title, description, status, target_date,
		       completed_at, owner_id, progress_pct, linked_uris, version, created_at, updated_at, deleted_at
		FROM pm_milestones
		WHERE deleted_at IS NULL AND ($1 = '' OR board_id = $1)
		ORDER BY target_date ASC, id ASC`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Milestone, 0)
	for rows.Next() {
		m, err := scanMilestoneRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

func (s *PGStore) UpdateMilestone(ctx context.Context, m *Milestone, expectedVersion int) error {
	uris := m.LinkedURIs
	if uris == nil {
		uris = []string{}
	}
	var newVer int
	err := s.pool.QueryRow(ctx, `
		UPDATE pm_milestones
		SET title=$2, description=$3, status=$4, target_date=$5, completed_at=$6,
		    owner_id=$7, progress_pct=$8, linked_uris=$9, version=version+1, updated_at=$10
		WHERE id=$1 AND deleted_at IS NULL AND ($11 = 0 OR version = $11)
		RETURNING version`,
		m.ID, m.Title, m.Description, m.Status, m.TargetDate, m.CompletedAt,
		m.OwnerID, m.ProgressPct, uris, m.UpdatedAt, expectedVersion,
	).Scan(&newVer)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gErr := s.GetMilestone(ctx, m.ID); gErr != nil {
			return ErrNotFound
		}
		return ErrConflictVersion
	}
	if err != nil {
		return err
	}
	m.Version = newVer
	return nil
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
	_, err := s.pool.Exec(ctx, `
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
		it.ID, it.OrgID, it.SpaceID, it.BoardID, it.ItemNumber, it.ItemKey,
		nullIfEmpty(it.ParentID), nullIfEmpty(it.CycleID), nullIfEmpty(it.MilestoneID),
		it.Kind, it.Title, it.DescriptionMD, it.StatusRaw, it.StatusCategory, it.Priority, it.AssigneeID, it.ReporterID,
		it.StoryPoints, it.LoggedHours, it.HourlyCostCents, it.CostCents, it.InternalRiskNote,
		it.StartDate, it.DueDate, it.CompletedAt, it.RankLex, labels, uris, marshalJSONOrDefault(it.CustomFields, "{}"),
		it.Visibility, it.ExternalPartyRef, it.SourceSystem, it.SourcePK, it.SourceETag, it.SyncMode, it.SyncedAt,
		it.ContextProjectURI, it.Version, it.IdempotencyKey, it.CreatedBy, it.UpdatedBy, it.UpdatedByType,
		it.CreatedAt, it.UpdatedAt,
	)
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
	row := s.pool.QueryRow(ctx, "SELECT "+workItemSelectCols+" FROM pm_work_items WHERE id=$1 AND deleted_at IS NULL", id)
	return scanWorkItemRow(row)
}

func (s *PGStore) GetWorkItemByIdempotencyKey(ctx context.Context, orgID, spaceID, key string) (*WorkItem, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrNotFound
	}
	row := s.pool.QueryRow(ctx,
		"SELECT "+workItemSelectCols+" FROM pm_work_items WHERE org_id=$1 AND space_id=$2 AND idempotency_key=$3 AND deleted_at IS NULL",
		orgID, spaceID, key)
	return scanWorkItemRow(row)
}

func (s *PGStore) ListWorkItems(ctx context.Context, flt WorkItemFilter) ([]WorkItem, error) {
	var conds []string
	var args []any
	addCond := func(expr string, val any) {
		args = append(args, val)
		conds = append(conds, fmt.Sprintf(expr, len(args)))
	}
	if !flt.IncludeDeleted {
		conds = append(conds, "deleted_at IS NULL")
	}
	if flt.OrgID != "" {
		addCond("org_id = $%d", flt.OrgID)
	}
	if flt.SpaceID != "" {
		addCond("space_id = $%d", flt.SpaceID)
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
	query := "SELECT " + workItemSelectCols + " FROM pm_work_items"
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY rank_lex ASC, item_number ASC, id ASC"
	if flt.Limit > 0 {
		args = append(args, flt.Limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	if flt.Offset > 0 {
		args = append(args, flt.Offset)
		query += fmt.Sprintf(" OFFSET $%d", len(args))
	}

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkItem, 0)
	for rows.Next() {
		it, err := scanWorkItemRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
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
	var newVer int
	err := s.pool.QueryRow(ctx, `
		UPDATE pm_work_items
		SET parent_id=$2, cycle_id=$3, milestone_id=$4, kind=$5, title=$6, description_md=$7,
		    status_raw=$8, status_category=$9, priority=$10, assignee_id=$11,
		    story_points=$12, logged_hours=$13, hourly_cost_cents=$14, cost_cents=$15, internal_risk_note=$16,
		    start_date=$17, due_date=$18, completed_at=$19, rank_lex=$20, labels=$21, linked_uris=$22,
		    custom_fields=$23, visibility=$24, external_party_ref=$25, source_etag=$26,
		    context_project_uri=$27, updated_by=$28, updated_by_type=$29,
		    version=version+1, updated_at=$30
		WHERE id=$1 AND deleted_at IS NULL AND ($31 = 0 OR version = $31)
		RETURNING version`,
		it.ID, nullIfEmpty(it.ParentID), nullIfEmpty(it.CycleID), nullIfEmpty(it.MilestoneID),
		it.Kind, it.Title, it.DescriptionMD,
		it.StatusRaw, it.StatusCategory, it.Priority, it.AssigneeID,
		it.StoryPoints, it.LoggedHours, it.HourlyCostCents, it.CostCents, it.InternalRiskNote,
		it.StartDate, it.DueDate, it.CompletedAt, it.RankLex, labels, uris,
		marshalJSONOrDefault(it.CustomFields, "{}"), it.Visibility, it.ExternalPartyRef, it.SourceETag,
		it.ContextProjectURI, it.UpdatedBy, it.UpdatedByType, it.UpdatedAt, expectedVersion,
	).Scan(&newVer)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gErr := s.GetWorkItem(ctx, it.ID); gErr != nil {
			return ErrNotFound
		}
		return ErrConflictVersion
	}
	if err != nil {
		return err
	}
	it.Version = newVer
	return nil
}

func (s *PGStore) SoftDeleteWorkItem(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pm_work_items SET deleted_at=$2, version=version+1, updated_at=$2
		WHERE id=$1 AND deleted_at IS NULL AND ($3 = 0 OR version = $3)`,
		id, deletedAt, expectedVersion)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, gErr := s.GetWorkItem(ctx, id); gErr != nil {
			return ErrNotFound
		}
		return ErrConflictVersion
	}
	return nil
}

// --- Dependencies ---

func (s *PGStore) CreateDependency(ctx context.Context, dep *Dependency) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO pm_dependencies (id, org_id, space_id, board_id, from_item_id, to_item_id, relation, lag_days, created_by, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (from_item_id, to_item_id, relation) DO NOTHING`,
		dep.ID, dep.OrgID, dep.SpaceID, dep.BoardID, dep.FromItemID, dep.ToItemID, dep.Relation, dep.LagDays, dep.CreatedBy, dep.CreatedAt)
	return err
}

func (s *PGStore) DeleteDependency(ctx context.Context, boardID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM pm_dependencies WHERE id = $1 AND board_id = $2`, id, boardID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PGStore) ListDependencies(ctx context.Context, boardID string) ([]Dependency, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, from_item_id, to_item_id, relation, lag_days, created_by, created_at
		FROM pm_dependencies
		WHERE ($1 = '' OR board_id = $1)
		ORDER BY id ASC`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Dependency, 0)
	for rows.Next() {
		var d Dependency
		if err := rows.Scan(&d.ID, &d.OrgID, &d.SpaceID, &d.BoardID, &d.FromItemID, &d.ToItemID, &d.Relation, &d.LagDays, &d.CreatedBy, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// --- Comments ---

func (s *PGStore) CreateComment(ctx context.Context, c *Comment) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO pm_comments (
			id, org_id, space_id, board_id, item_id, author_id, external_author_name,
			body_md, source_system, source_comment_id, source_etag, version, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		c.ID, c.OrgID, c.SpaceID, c.BoardID, c.ItemID, c.AuthorID, c.ExternalAuthorName,
		c.BodyMD, c.SourceSystem, c.SourceCommentID, c.SourceETag, c.Version, c.CreatedAt, c.UpdatedAt)
	return err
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
	row := s.pool.QueryRow(ctx, `
		SELECT id, org_id, space_id, board_id, item_id, author_id, external_author_name,
		       body_md, source_system, source_comment_id, source_etag, version, created_at, updated_at, deleted_at
		FROM pm_comments WHERE id = $1 AND deleted_at IS NULL`, id)
	return scanCommentRow(row)
}

func (s *PGStore) ListComments(ctx context.Context, itemID string) ([]Comment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, item_id, author_id, external_author_name,
		       body_md, source_system, source_comment_id, source_etag, version, created_at, updated_at, deleted_at
		FROM pm_comments WHERE deleted_at IS NULL AND ($1 = '' OR item_id = $1)
		ORDER BY created_at ASC`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Comment, 0)
	for rows.Next() {
		c, err := scanCommentRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *PGStore) ListBoardComments(ctx context.Context, boardID string) ([]Comment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, item_id, author_id, external_author_name,
		       body_md, source_system, source_comment_id, source_etag, version, created_at, updated_at, deleted_at
		FROM pm_comments WHERE deleted_at IS NULL AND ($1 = '' OR board_id = $1)
		ORDER BY created_at ASC`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Comment, 0)
	for rows.Next() {
		c, err := scanCommentRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *PGStore) UpdateComment(ctx context.Context, c *Comment, expectedVersion int) error {
	var newVer int
	err := s.pool.QueryRow(ctx, `
		UPDATE pm_comments SET body_md=$2, version=version+1, updated_at=$3
		WHERE id=$1 AND deleted_at IS NULL AND ($4 = 0 OR version = $4)
		RETURNING version`, c.ID, c.BodyMD, c.UpdatedAt, expectedVersion).Scan(&newVer)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gErr := s.GetComment(ctx, c.ID); gErr != nil {
			return ErrNotFound
		}
		return ErrConflictVersion
	}
	if err != nil {
		return err
	}
	c.Version = newVer
	return nil
}

func (s *PGStore) SoftDeleteComment(ctx context.Context, id string, expectedVersion int, deletedAt time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pm_comments SET deleted_at=$2, version=version+1, updated_at=$2
		WHERE id=$1 AND deleted_at IS NULL AND ($3 = 0 OR version = $3)`, id, deletedAt, expectedVersion)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, gErr := s.GetComment(ctx, id); gErr != nil {
			return ErrNotFound
		}
		return ErrConflictVersion
	}
	return nil
}

// --- Intake Items ---

func (s *PGStore) CreateIntakeItem(ctx context.Context, in *IntakeItem) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO pm_intake_items (
			id, org_id, space_id, board_id, source_type, source_uri, proposed_title,
			proposed_payload, confidence, dedupe_hash, status, target_item_id,
			reviewed_by, reviewed_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		in.ID, in.OrgID, in.SpaceID, in.BoardID, in.SourceType, in.SourceURI, in.ProposedTitle,
		marshalJSONOrDefault(in.ProposedPayload, "{}"), in.Confidence, in.DedupeHash, in.Status,
		nullIfEmpty(in.TargetItemID), in.ReviewedBy, in.ReviewedAt, in.CreatedAt, in.UpdatedAt)
	return err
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
	row := s.pool.QueryRow(ctx, `
		SELECT id, org_id, space_id, board_id, source_type, source_uri, proposed_title,
		       proposed_payload, confidence, dedupe_hash, status, target_item_id,
		       reviewed_by, reviewed_at, created_at, updated_at
		FROM pm_intake_items WHERE id = $1`, id)
	return scanIntakeRow(row)
}

func (s *PGStore) GetIntakeByDedupeHash(ctx context.Context, orgID, spaceID, boardID, hash string) (*IntakeItem, error) {
	if hash == "" {
		return nil, ErrNotFound
	}
	row := s.pool.QueryRow(ctx, `
		SELECT id, org_id, space_id, board_id, source_type, source_uri, proposed_title,
		       proposed_payload, confidence, dedupe_hash, status, target_item_id,
		       reviewed_by, reviewed_at, created_at, updated_at
		FROM pm_intake_items
		WHERE org_id=$1 AND space_id=$2 AND board_id=$3 AND dedupe_hash=$4
		LIMIT 1`, orgID, spaceID, boardID, hash)
	return scanIntakeRow(row)
}

func (s *PGStore) ListIntakeItems(ctx context.Context, orgID, spaceID, boardID, status string) ([]IntakeItem, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, source_type, source_uri, proposed_title,
		       proposed_payload, confidence, dedupe_hash, status, target_item_id,
		       reviewed_by, reviewed_at, created_at, updated_at
		FROM pm_intake_items
		WHERE ($1 = '' OR org_id = $1)
		  AND ($2 = '' OR space_id = $2)
		  AND ($3 = '' OR board_id = $3)
		  AND ($4 = '' OR status = $4)
		ORDER BY created_at DESC`, orgID, spaceID, boardID, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]IntakeItem, 0)
	for rows.Next() {
		in, err := scanIntakeRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *in)
	}
	return out, rows.Err()
}

func (s *PGStore) UpdateIntakeItem(ctx context.Context, in *IntakeItem) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pm_intake_items
		SET status=$2, target_item_id=$3, reviewed_by=$4, reviewed_at=$5, updated_at=$6
		WHERE id=$1`,
		in.ID, in.Status, nullIfEmpty(in.TargetItemID), in.ReviewedBy, in.ReviewedAt, in.UpdatedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// --- External Links ---

func (s *PGStore) UpsertExternalLink(ctx context.Context, link *ExternalLink) error {
	_, err := s.pool.Exec(ctx, `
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
		link.ID, link.OrgID, link.SpaceID, link.BoardID, nullIfEmpty(link.ItemID),
		link.SourceSystem, link.SourcePK, link.ExternalKey, link.ExternalURL, link.LinkKind,
		link.SourceETag, marshalJSONOrDefault(link.Metadata, "{}"), link.CreatedAt, link.UpdatedAt)
	return err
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
	row := s.pool.QueryRow(ctx, `
		SELECT id, org_id, space_id, board_id, item_id, source_system, source_pk,
		       external_key, external_url, link_kind, source_etag, metadata, created_at, updated_at
		FROM pm_external_links
		WHERE ($1 = '' OR org_id = $1)
		  AND ($2 = '' OR space_id = $2)
		  AND lower(source_system) = lower($3)
		  AND lower(external_key) = lower($4)
		LIMIT 1`, orgID, spaceID, sourceSystem, externalKey)
	return scanExtLinkRow(row)
}

func (s *PGStore) ListExternalLinks(ctx context.Context, boardID string) ([]ExternalLink, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, item_id, source_system, source_pk,
		       external_key, external_url, link_kind, source_etag, metadata, created_at, updated_at
		FROM pm_external_links
		WHERE ($1 = '' OR board_id = $1)
		ORDER BY created_at ASC`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ExternalLink, 0)
	for rows.Next() {
		l, err := scanExtLinkRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// --- Risk Snapshots ---

func (s *PGStore) CreateRiskSnapshot(ctx context.Context, snap *RiskSnapshot) error {
	cp := snap.CriticalPathIDs
	if cp == nil {
		cp = []string{}
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO pm_risk_snapshots (
			id, org_id, space_id, board_id, summary, at_risk_milestones,
			blocked_items, overdue_items, critical_path_ids, proposed_reschedules, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		snap.ID, snap.OrgID, snap.SpaceID, snap.BoardID, snap.Summary,
		marshalJSONOrDefault(snap.AtRiskMilestones, "[]"),
		marshalJSONOrDefault(snap.BlockedItems, "[]"),
		marshalJSONOrDefault(snap.OverdueItems, "[]"),
		cp,
		marshalJSONOrDefault(snap.ProposedReschedules, "[]"),
		snap.CreatedAt)
	return err
}

func (s *PGStore) ListRiskSnapshots(ctx context.Context, boardID string, limit int) ([]RiskSnapshot, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, summary, at_risk_milestones,
		       blocked_items, overdue_items, critical_path_ids, proposed_reschedules, created_at
		FROM pm_risk_snapshots
		WHERE ($1 = '' OR board_id = $1)
		ORDER BY created_at DESC LIMIT $2`, boardID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RiskSnapshot, 0)
	for rows.Next() {
		var r RiskSnapshot
		var msRaw, blkRaw, ovRaw, prRaw []byte
		if err := rows.Scan(&r.ID, &r.OrgID, &r.SpaceID, &r.BoardID, &r.Summary, &msRaw, &blkRaw, &ovRaw, &r.CriticalPathIDs, &prRaw, &r.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(msRaw, &r.AtRiskMilestones)
		_ = json.Unmarshal(blkRaw, &r.BlockedItems)
		_ = json.Unmarshal(ovRaw, &r.OverdueItems)
		_ = json.Unmarshal(prRaw, &r.ProposedReschedules)
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- Activity Logs ---

func (s *PGStore) AppendActivity(ctx context.Context, log *ActivityLog) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO pm_activity_log (
			org_id, space_id, board_id, item_id, item_version, action,
			actor_type, actor_id, approval_id, before_diff, after_diff, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		RETURNING id`,
		log.OrgID, log.SpaceID, log.BoardID, log.ItemID, log.ItemVersion, log.Action,
		log.ActorType, log.ActorID, log.ApprovalID,
		marshalJSONOrDefault(log.BeforeDiff, "{}"),
		marshalJSONOrDefault(log.AfterDiff, "{}"),
		log.CreatedAt).Scan(&log.ID)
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
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, item_id, item_version, action,
		       actor_type, actor_id, approval_id, before_diff, after_diff, created_at
		FROM pm_activity_log
		WHERE ($1 = '' OR board_id = $1) AND ($2 = '' OR item_id = $2)
		ORDER BY created_at DESC, id DESC LIMIT $3`, boardID, itemID, limit)
	if err != nil {
		return nil, err
	}
	return scanActivityRows(rows)
}

func (s *PGStore) ListActivitiesByApprovalID(ctx context.Context, approvalID string) ([]ActivityLog, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, item_id, item_version, action,
		       actor_type, actor_id, approval_id, before_diff, after_diff, created_at
		FROM pm_activity_log
		WHERE approval_id = $1 ORDER BY id ASC`, approvalID)
	if err != nil {
		return nil, err
	}
	return scanActivityRows(rows)
}

func (s *PGStore) ListPendingApprovalActivities(ctx context.Context, orgID, spaceID string) ([]ActivityLog, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, space_id, board_id, item_id, item_version, action,
		       actor_type, actor_id, approval_id, before_diff, after_diff, created_at
		FROM pm_activity_log p
		WHERE p.action = 'approval.proposed'
		  AND p.approval_id <> ''
		  AND ($1 = '' OR p.org_id = $1)
		  AND ($2 = '' OR p.space_id = $2)
		  AND NOT EXISTS (
		      SELECT 1 FROM pm_activity_log d
		      WHERE d.approval_id = p.approval_id
		        AND d.action IN ('approval.applied', 'approval.rejected')
		  )
		ORDER BY p.created_at DESC`, orgID, spaceID)
	if err != nil {
		return nil, err
	}
	return scanActivityRows(rows)
}

// --- Space Lifecycle Cleanup ---

func (s *PGStore) CleanupSpace(ctx context.Context, orgID, spaceID string, hardDelete bool) (int, error) {
	if hardDelete {
		tag, err := s.pool.Exec(ctx, `DELETE FROM pm_boards WHERE space_id = $1 AND ($2 = '' OR org_id = $2)`, spaceID, orgID)
		if err != nil {
			return 0, err
		}
		return int(tag.RowsAffected()), nil
	}
	now := time.Now().UTC()
	var total int64
	for _, stmt := range []string{
		`UPDATE pm_boards SET deleted_at=$3, status='cancelled', updated_at=$3 WHERE space_id=$1 AND ($2='' OR org_id=$2) AND deleted_at IS NULL`,
		`UPDATE pm_cycles SET deleted_at=$3, updated_at=$3 WHERE space_id=$1 AND ($2='' OR org_id=$2) AND deleted_at IS NULL`,
		`UPDATE pm_milestones SET deleted_at=$3, updated_at=$3 WHERE space_id=$1 AND ($2='' OR org_id=$2) AND deleted_at IS NULL`,
		`UPDATE pm_work_items SET deleted_at=$3, updated_at=$3 WHERE space_id=$1 AND ($2='' OR org_id=$2) AND deleted_at IS NULL`,
	} {
		tag, err := s.pool.Exec(ctx, stmt, spaceID, orgID, now)
		if err != nil {
			return int(total), err
		}
		total += tag.RowsAffected()
	}
	return int(total), nil
}
