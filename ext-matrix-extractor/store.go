package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

var (
	// ErrMatrixNotFound is returned when a matrix_id does not exist in the store.
	ErrMatrixNotFound = errors.New("matrix not found")
	// ErrRowNotFound is returned when doc_id is not found in a matrix.
	ErrRowNotFound = errors.New("document row not found")
	// ErrColumnNotFound is returned when column_key is not defined in a matrix.
	ErrColumnNotFound = errors.New("column not found")
)

// MatrixStorage defines the tenant-scoped persistence contract implemented by both in-memory
// and isolated PostgreSQL 17 (`app_matrix_extractor`) backends.
type MatrixStorage interface {
	StorageMode() string
	Put(ctx context.Context, scope appstorekit.TenantScope, task *MatrixTask) error
	Get(ctx context.Context, scope appstorekit.TenantScope, matrixID string) (*MatrixTask, bool)
	Count() int
	List(ctx context.Context, scope appstorekit.TenantScope) []MatrixSummary
	SaveAudit(ctx context.Context, scope appstorekit.TenantScope, matrixID string, report *AuditReport) error
	UpdateCell(ctx context.Context, scope appstorekit.TenantScope, in UpdateCellInput) (*CellValue, error)
	Close()
}

// applyCellUpdate applies a manual cell edit consistently across memory and PG17 stores.
func applyCellUpdate(cell *CellValue, in UpdateCellInput, now time.Time) {
	cell.Value = strings.TrimSpace(in.Value)
	cell.Found = cell.Value != ""
	if in.NormalizedNumber != nil {
		v := *in.NormalizedNumber
		cell.NormalizedNumber = &v
	} else if cell.Value == "" {
		cell.NormalizedNumber = nil
	} else if parsed, ok := parseLooseNumber(cell.Value); ok && cell.NormalizedNumber != nil {
		cell.NormalizedNumber = &parsed
	}
	if in.Currency != nil {
		cell.Currency = strings.TrimSpace(*in.Currency)
	}
	if in.ClausePresent != nil {
		b := *in.ClausePresent
		cell.ClausePresent = &b
	}
	if in.Confidence != nil {
		c := *in.Confidence
		if c < 0 {
			c = 0
		}
		if c > 1 {
			c = 1
		}
		cell.Confidence = c
	} else if cell.Found {
		cell.Confidence = 1.0
	}
	if in.PageNumber != nil {
		cell.PageNumber = *in.PageNumber
	}
	if in.CharStart != nil {
		cell.CharStart = *in.CharStart
	}
	if in.CharEnd != nil {
		cell.CharEnd = *in.CharEnd
	}
	if in.SourceSnippet != nil {
		cell.SourceSnippet = *in.SourceSnippet
	}

	utcNow := now.UTC()
	cell.ManuallyEdited = true
	cell.EditNote = strings.TrimSpace(in.EditNote)
	cell.EditedBy = strings.TrimSpace(in.EditedBy)
	cell.EditedAt = &utcNow
}

func normalizeRiskLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case RiskHigh:
		return RiskHigh
	case RiskMedium:
		return RiskMedium
	case RiskLow:
		return RiskLow
	default:
		return RiskNone
	}
}
