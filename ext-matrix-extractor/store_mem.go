package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type tenantMatrixKey struct {
	OrgID    string
	SpaceID  string
	MatrixID string
}

// MatrixStore is a concurrency-safe, tenant-partitioned in-memory store for matrix tasks.
type MatrixStore struct {
	mu       sync.RWMutex
	maxTasks int
	tasks    map[tenantMatrixKey]*MatrixTask
	order    []tenantMatrixKey
	now      func() time.Time
}

var _ MatrixStorage = (*MatrixStore)(nil)

// NewMatrixStore creates a new RWMutex-protected task store with bounded capacity.
func NewMatrixStore(maxTasks int, now func() time.Time) *MatrixStore {
	if maxTasks <= 0 {
		maxTasks = defaultMaxTasks
	}
	if now == nil {
		now = time.Now
	}
	return &MatrixStore{
		maxTasks: maxTasks,
		tasks:    make(map[tenantMatrixKey]*MatrixTask),
		now:      now,
	}
}

// StorageMode identifies this backend as in-memory.
func (s *MatrixStore) StorageMode() string { return appstorekit.StorageModeMemory }

// Close is a no-op for the in-memory backend.
func (s *MatrixStore) Close() {}

func makeTenantMatrixKey(scope appstorekit.TenantScope, matrixID string) (tenantMatrixKey, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return tenantMatrixKey{}, err
	}
	return tenantMatrixKey{
		OrgID:    norm.OrgID,
		SpaceID:  norm.SpaceID,
		MatrixID: strings.TrimSpace(matrixID),
	}, nil
}

// Put stores a deep copy of task under (org_id, space_id, matrix_id), evicting the oldest entry if capacity is exceeded.
func (s *MatrixStore) Put(_ context.Context, scope appstorekit.TenantScope, task *MatrixTask) error {
	if task == nil {
		return nil
	}
	key, err := makeTenantMatrixKey(scope, task.MatrixID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cp := task.Clone()
	cp.OrgID = key.OrgID
	cp.SpaceID = key.SpaceID
	if _, exists := s.tasks[key]; !exists {
		for len(s.order) >= s.maxTasks && len(s.order) > 0 {
			oldest := s.order[0]
			s.order = s.order[1:]
			delete(s.tasks, oldest)
		}
		s.order = append(s.order, key)
	}
	s.tasks[key] = cp
	return nil
}

// Get returns a deep copy of the task scoped strictly to (org_id, space_id).
func (s *MatrixStore) Get(_ context.Context, scope appstorekit.TenantScope, matrixID string) (*MatrixTask, bool) {
	key, err := makeTenantMatrixKey(scope, matrixID)
	if err != nil || key.MatrixID == "" {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tasks[key]
	if !ok {
		return nil, false
	}
	return t.Clone(), true
}

// Count returns the total number of stored matrix tasks across all tenants (health telemetry only).
func (s *MatrixStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tasks)
}

// List returns lightweight summaries strictly scoped to (org_id, space_id), sorted by UpdatedAt descending.
func (s *MatrixStore) List(_ context.Context, scope appstorekit.TenantScope) []MatrixSummary {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return []MatrixSummary{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]MatrixSummary, 0, len(s.tasks))
	for k, t := range s.tasks {
		if k.OrgID != norm.OrgID || k.SpaceID != norm.SpaceID {
			continue
		}
		highRisk := 0
		for _, r := range t.Rows {
			if r.RiskLevel == RiskHigh {
				highRisk++
			}
		}
		out = append(out, MatrixSummary{
			MatrixID:      t.MatrixID,
			Name:          t.Name,
			Status:        t.Status,
			DocumentCount: len(t.Rows),
			ColumnCount:   len(t.Columns),
			HighRiskRows:  highRisk,
			CreatedAt:     t.CreatedAt,
			UpdatedAt:     t.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].MatrixID > out[j].MatrixID
	})
	return out
}

// SaveAudit atomically stores the latest audit report and refreshes each row's risk level for the tenant's matrix.
func (s *MatrixStore) SaveAudit(_ context.Context, scope appstorekit.TenantScope, matrixID string, report *AuditReport) error {
	key, err := makeTenantMatrixKey(scope, matrixID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	t, ok := s.tasks[key]
	if !ok {
		return fmt.Errorf("%w: %s", ErrMatrixNotFound, matrixID)
	}
	cp := report.Clone()
	t.LastAudit = cp
	for _, r := range t.Rows {
		if lvl, exists := cp.RowRiskSummary[r.DocID]; exists {
			r.RiskLevel = normalizeRiskLevel(lvl)
		} else {
			r.RiskLevel = RiskNone
		}
	}
	t.UpdatedAt = s.now().UTC()
	return nil
}

// UpdateCell updates a single cell in a tenant's stored matrix and recalculates extraction stats.
func (s *MatrixStore) UpdateCell(_ context.Context, scope appstorekit.TenantScope, in UpdateCellInput) (*CellValue, error) {
	key, err := makeTenantMatrixKey(scope, in.MatrixID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	t, ok := s.tasks[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrMatrixNotFound, in.MatrixID)
	}

	colExists := false
	for _, col := range t.Columns {
		if col.Key == in.ColumnKey {
			colExists = true
			break
		}
	}
	if !colExists {
		return nil, fmt.Errorf("%w: %s", ErrColumnNotFound, in.ColumnKey)
	}

	var targetRow *MatrixRow
	for _, row := range t.Rows {
		if row.DocID == in.DocID {
			targetRow = row
			break
		}
	}
	if targetRow == nil {
		return nil, fmt.Errorf("%w: %s", ErrRowNotFound, in.DocID)
	}

	if targetRow.Cells == nil {
		targetRow.Cells = make(map[string]*CellValue)
	}
	cell := targetRow.Cells[in.ColumnKey]
	if cell == nil {
		cell = &CellValue{ColumnKey: in.ColumnKey}
		targetRow.Cells[in.ColumnKey] = cell
	}

	now := s.now().UTC()
	applyCellUpdate(cell, in, now)

	// Refresh extraction counts.
	extracted := 0
	for _, row := range t.Rows {
		for _, col := range t.Columns {
			if c := row.Cells[col.Key]; c != nil && c.Found {
				extracted++
			}
		}
	}
	t.Stats.ExtractedCells = extracted
	t.Stats.MissingCells = t.Stats.TotalCells - extracted
	t.UpdatedAt = now

	return cell.Clone(), nil
}
