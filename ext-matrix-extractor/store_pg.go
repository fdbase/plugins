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
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 8 * time.Second

// PGStore persists matrix tasks, extracted rows/cells with exact citations, audit findings,
// and cell edit history inside isolated PostgreSQL 17 schema `app_matrix_extractor`,
// enforcing transaction-local RLS (`fdbase.org_id`, `fdbase.space_id`) and explicit tenant predicates.
type PGStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

var _ MatrixStorage = (*PGStore)(nil)

// NewPGStore connects using appstorekit.OpenPool (search_path=app_matrix_extractor, MaxConns=3, MinConns=0)
// and applies embedded SQL migrations.
func NewPGStore(ctx context.Context, databaseURL string, now func() time.Time) (*PGStore, error) {
	if now == nil {
		now = time.Now
	}
	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppMatrixSchemaName)
	if err != nil {
		return nil, err
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	return &PGStore{
		pool: pool,
		now:  now,
	}, nil
}

// StorageMode identifies this backend as isolated PostgreSQL 17.
func (s *PGStore) StorageMode() string { return appstorekit.StorageModePG17 }

// Close cleanly releases the underlying pgxpool.
func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func pgContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, pgOpTimeout)
}

// Put atomically persists a complete MatrixTask, its rows, cells, and optional audit findings under tenant RLS.
func (s *PGStore) Put(parent context.Context, scope appstorekit.TenantScope, task *MatrixTask) error {
	if task == nil {
		return nil
	}
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return err
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	colsJSON, err := json.Marshal(task.Columns)
	if err != nil {
		return fmt.Errorf("marshal columns: %w", err)
	}
	statsJSON, err := json.Marshal(task.Stats)
	if err != nil {
		return fmt.Errorf("marshal stats: %w", err)
	}
	var auditJSON []byte
	if task.LastAudit != nil {
		auditJSON, err = json.Marshal(task.LastAudit)
		if err != nil {
			return fmt.Errorf("marshal last_audit: %w", err)
		}
	}

	highRisk := 0
	for _, r := range task.Rows {
		if normalizeRiskLevel(r.RiskLevel) == RiskHigh {
			highRisk++
		}
	}

	return appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		_, err = tx.Exec(txCtx, `
			INSERT INTO matrix_tasks (
				matrix_id, org_id, space_id, name, description, status,
				columns_json, stats_json, last_audit_json,
				document_count, column_count, high_risk_rows, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT (matrix_id) DO UPDATE SET
				name = EXCLUDED.name,
				description = EXCLUDED.description,
				status = EXCLUDED.status,
				columns_json = EXCLUDED.columns_json,
				stats_json = EXCLUDED.stats_json,
				last_audit_json = EXCLUDED.last_audit_json,
				document_count = EXCLUDED.document_count,
				column_count = EXCLUDED.column_count,
				high_risk_rows = EXCLUDED.high_risk_rows,
				updated_at = EXCLUDED.updated_at
			WHERE matrix_tasks.org_id = EXCLUDED.org_id AND matrix_tasks.space_id = EXCLUDED.space_id`,
			task.MatrixID,
			scope.OrgID,
			scope.SpaceID,
			task.Name,
			task.Description,
			task.Status,
			colsJSON,
			statsJSON,
			auditJSON,
			len(task.Rows),
			len(task.Columns),
			highRisk,
			task.CreatedAt.UTC(),
			task.UpdatedAt.UTC(),
		)
		if err != nil {
			return fmt.Errorf("upsert matrix_tasks: %w", err)
		}

		if _, err := tx.Exec(txCtx,
			`DELETE FROM matrix_rows WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3`,
			task.MatrixID, scope.OrgID, scope.SpaceID); err != nil {
			return fmt.Errorf("reset matrix_rows: %w", err)
		}

		for idx, row := range task.Rows {
			metaJSON, err := json.Marshal(row.Metadata)
			if err != nil || len(row.Metadata) == 0 {
				metaJSON = []byte("{}")
			}
			_, err = tx.Exec(txCtx, `
				INSERT INTO matrix_rows (
					matrix_id, org_id, space_id, doc_id, row_order, filename, title, page_count, risk_level, metadata_json
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				task.MatrixID,
				scope.OrgID,
				scope.SpaceID,
				row.DocID,
				idx,
				row.Filename,
				row.Title,
				row.PageCount,
				normalizeRiskLevel(row.RiskLevel),
				metaJSON,
			)
			if err != nil {
				return fmt.Errorf("insert matrix_rows (%s): %w", row.DocID, err)
			}

			for colKey, cell := range row.Cells {
				if cell == nil {
					continue
				}
				key := cell.ColumnKey
				if key == "" {
					key = colKey
				}
				_, err = tx.Exec(txCtx, `
					INSERT INTO matrix_cells (
						matrix_id, org_id, space_id, doc_id, column_key, value, normalized_number, currency,
						clause_present, found, confidence, page_number, char_start, char_end,
						source_snippet, manually_edited, edit_note, edited_by, edited_at
					) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)`,
					task.MatrixID,
					scope.OrgID,
					scope.SpaceID,
					row.DocID,
					key,
					cell.Value,
					cell.NormalizedNumber,
					cell.Currency,
					cell.ClausePresent,
					cell.Found,
					cell.Confidence,
					cell.PageNumber,
					cell.CharStart,
					cell.CharEnd,
					cell.SourceSnippet,
					cell.ManuallyEdited,
					cell.EditNote,
					cell.EditedBy,
					cell.EditedAt,
				)
				if err != nil {
					return fmt.Errorf("insert matrix_cells (%s,%s): %w", row.DocID, key, err)
				}
			}
		}

		return replaceAuditFindingsTx(txCtx, tx, scope, task.MatrixID, task.LastAudit)
	})
}

// Get reconstructs a full MatrixTask snapshot from PG17 strictly within (org_id, space_id).
func (s *PGStore) Get(parent context.Context, scope appstorekit.TenantScope, matrixID string) (*MatrixTask, bool) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, false
	}
	id := strings.TrimSpace(matrixID)
	if id == "" {
		return nil, false
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	var task MatrixTask
	err := appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var (
			colsRaw  []byte
			statsRaw []byte
			auditRaw []byte
		)
		err := tx.QueryRow(txCtx, `
			SELECT matrix_id, org_id, space_id, name, description, status, columns_json, stats_json, last_audit_json, created_at, updated_at
			FROM matrix_tasks
			WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3`, id, scope.OrgID, scope.SpaceID).Scan(
			&task.MatrixID,
			&task.OrgID,
			&task.SpaceID,
			&task.Name,
			&task.Description,
			&task.Status,
			&colsRaw,
			&statsRaw,
			&auditRaw,
			&task.CreatedAt,
			&task.UpdatedAt,
		)
		if err != nil {
			return err
		}
		if len(colsRaw) > 0 {
			_ = json.Unmarshal(colsRaw, &task.Columns)
		}
		if len(statsRaw) > 0 {
			_ = json.Unmarshal(statsRaw, &task.Stats)
		}
		if len(auditRaw) > 0 {
			var audit AuditReport
			if err := json.Unmarshal(auditRaw, &audit); err == nil {
				task.LastAudit = &audit
			}
		}

		rowMap := make(map[string]*MatrixRow)
		pgRows, err := tx.Query(txCtx, `
			SELECT doc_id, filename, title, page_count, risk_level, metadata_json
			FROM matrix_rows
			WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3
			ORDER BY row_order ASC, doc_id ASC`, id, scope.OrgID, scope.SpaceID)
		if err != nil {
			return err
		}
		for pgRows.Next() {
			r := &MatrixRow{Cells: make(map[string]*CellValue)}
			var metaRaw []byte
			if err := pgRows.Scan(&r.DocID, &r.Filename, &r.Title, &r.PageCount, &r.RiskLevel, &metaRaw); err != nil {
				continue
			}
			if len(metaRaw) > 0 && string(metaRaw) != "{}" {
				var meta map[string]string
				if err := json.Unmarshal(metaRaw, &meta); err == nil && len(meta) > 0 {
					r.Metadata = meta
				}
			}
			task.Rows = append(task.Rows, r)
			rowMap[r.DocID] = r
		}
		pgRows.Close()

		cellRows, err := tx.Query(txCtx, `
			SELECT doc_id, column_key, value, normalized_number, currency, clause_present,
			       found, confidence, page_number, char_start, char_end, source_snippet,
			       manually_edited, edit_note, edited_by, edited_at
			FROM matrix_cells
			WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3`, id, scope.OrgID, scope.SpaceID)
		if err != nil {
			return err
		}
		for cellRows.Next() {
			var docID string
			c := &CellValue{}
			if err := cellRows.Scan(
				&docID, &c.ColumnKey, &c.Value, &c.NormalizedNumber, &c.Currency, &c.ClausePresent,
				&c.Found, &c.Confidence, &c.PageNumber, &c.CharStart, &c.CharEnd, &c.SourceSnippet,
				&c.ManuallyEdited, &c.EditNote, &c.EditedBy, &c.EditedAt,
			); err != nil {
				continue
			}
			if r, ok := rowMap[docID]; ok {
				r.Cells[c.ColumnKey] = c
			}
		}
		cellRows.Close()
		return nil
	})
	if err != nil {
		return nil, false
	}
	return &task, true
}

// Count returns total visible matrix tasks (non-tenant health telemetry).
func (s *PGStore) Count() int {
	ctx, cancel := pgContext(context.Background())
	defer cancel()
	var count int
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM matrix_tasks`).Scan(&count)
	return count
}

// List returns lightweight summaries strictly scoped to (org_id, space_id), sorted by UpdatedAt descending.
func (s *PGStore) List(parent context.Context, scope appstorekit.TenantScope) []MatrixSummary {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return []MatrixSummary{}
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	out := make([]MatrixSummary, 0, 16)
	_ = appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx, `
			SELECT matrix_id, name, status, document_count, column_count, high_risk_rows, created_at, updated_at
			FROM matrix_tasks
			WHERE org_id = $1 AND space_id = $2
			ORDER BY updated_at DESC, matrix_id DESC`, scope.OrgID, scope.SpaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item MatrixSummary
			if err := rows.Scan(
				&item.MatrixID, &item.Name, &item.Status,
				&item.DocumentCount, &item.ColumnCount, &item.HighRiskRows,
				&item.CreatedAt, &item.UpdatedAt,
			); err != nil {
				continue
			}
			out = append(out, item)
		}
		return rows.Err()
	})
	return out
}

// SaveAudit atomically persists the audit report, updates row risk levels, and records findings under tenant RLS.
func (s *PGStore) SaveAudit(parent context.Context, scope appstorekit.TenantScope, matrixID string, report *AuditReport) error {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return err
	}
	id := strings.TrimSpace(matrixID)
	ctx, cancel := pgContext(parent)
	defer cancel()

	auditJSON, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("marshal audit report: %w", err)
	}

	return appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(txCtx,
			`SELECT EXISTS(SELECT 1 FROM matrix_tasks WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3)`,
			id, scope.OrgID, scope.SpaceID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %s", ErrMatrixNotFound, matrixID)
		}

		if _, err := tx.Exec(txCtx,
			`UPDATE matrix_rows SET risk_level = 'none' WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3`,
			id, scope.OrgID, scope.SpaceID); err != nil {
			return err
		}
		highRisk := 0
		if report != nil {
			for docID, lvl := range report.RowRiskSummary {
				norm := normalizeRiskLevel(lvl)
				if norm == RiskHigh {
					highRisk++
				}
				if _, err := tx.Exec(txCtx,
					`UPDATE matrix_rows SET risk_level = $1 WHERE matrix_id = $2 AND doc_id = $3 AND org_id = $4 AND space_id = $5`,
					norm, id, docID, scope.OrgID, scope.SpaceID); err != nil {
					return err
				}
			}
		}

		if err := replaceAuditFindingsTx(txCtx, tx, scope, id, report); err != nil {
			return err
		}

		now := s.now().UTC()
		_, err := tx.Exec(txCtx, `
			UPDATE matrix_tasks
			SET last_audit_json = $1, high_risk_rows = $2, updated_at = $3
			WHERE matrix_id = $4 AND org_id = $5 AND space_id = $6`,
			auditJSON, highRisk, now, id, scope.OrgID, scope.SpaceID)
		return err
	})
}

// UpdateCell atomically updates a cell, logs an entry in matrix_cell_edits, and recalculates stats under tenant RLS.
func (s *PGStore) UpdateCell(parent context.Context, scope appstorekit.TenantScope, in UpdateCellInput) (*CellValue, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.MatrixID)
	ctx, cancel := pgContext(parent)
	defer cancel()

	var resultCell *CellValue
	err := appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var colsRaw, statsRaw []byte
		err := tx.QueryRow(txCtx,
			`SELECT columns_json, stats_json FROM matrix_tasks WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3 FOR UPDATE`,
			id, scope.OrgID, scope.SpaceID).Scan(&colsRaw, &statsRaw)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrMatrixNotFound, in.MatrixID)
		}
		if err != nil {
			return err
		}

		var cols []ColumnSpec
		_ = json.Unmarshal(colsRaw, &cols)
		colExists := false
		for _, col := range cols {
			if col.Key == in.ColumnKey {
				colExists = true
				break
			}
		}
		if !colExists {
			return fmt.Errorf("%w: %s", ErrColumnNotFound, in.ColumnKey)
		}

		var rowExists bool
		if err := tx.QueryRow(txCtx,
			`SELECT EXISTS(SELECT 1 FROM matrix_rows WHERE matrix_id = $1 AND doc_id = $2 AND org_id = $3 AND space_id = $4)`,
			id, in.DocID, scope.OrgID, scope.SpaceID).Scan(&rowExists); err != nil {
			return err
		}
		if !rowExists {
			return fmt.Errorf("%w: %s", ErrRowNotFound, in.DocID)
		}

		cell := &CellValue{ColumnKey: in.ColumnKey}
		prevValue := ""
		err = tx.QueryRow(txCtx, `
			SELECT value, normalized_number, currency, clause_present, found, confidence,
			       page_number, char_start, char_end, source_snippet, manually_edited,
			       edit_note, edited_by, edited_at
			FROM matrix_cells
			WHERE matrix_id = $1 AND doc_id = $2 AND column_key = $3 AND org_id = $4 AND space_id = $5`,
			id, in.DocID, in.ColumnKey, scope.OrgID, scope.SpaceID).Scan(
			&cell.Value, &cell.NormalizedNumber, &cell.Currency, &cell.ClausePresent,
			&cell.Found, &cell.Confidence, &cell.PageNumber, &cell.CharStart, &cell.CharEnd,
			&cell.SourceSnippet, &cell.ManuallyEdited, &cell.EditNote, &cell.EditedBy, &cell.EditedAt,
		)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			prevValue = cell.Value
		}

		now := s.now().UTC()
		applyCellUpdate(cell, in, now)

		_, err = tx.Exec(txCtx, `
			INSERT INTO matrix_cells (
				matrix_id, org_id, space_id, doc_id, column_key, value, normalized_number, currency,
				clause_present, found, confidence, page_number, char_start, char_end,
				source_snippet, manually_edited, edit_note, edited_by, edited_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
			ON CONFLICT (matrix_id, doc_id, column_key) DO UPDATE SET
				value = EXCLUDED.value,
				normalized_number = EXCLUDED.normalized_number,
				currency = EXCLUDED.currency,
				clause_present = EXCLUDED.clause_present,
				found = EXCLUDED.found,
				confidence = EXCLUDED.confidence,
				page_number = EXCLUDED.page_number,
				char_start = EXCLUDED.char_start,
				char_end = EXCLUDED.char_end,
				source_snippet = EXCLUDED.source_snippet,
				manually_edited = EXCLUDED.manually_edited,
				edit_note = EXCLUDED.edit_note,
				edited_by = EXCLUDED.edited_by,
				edited_at = EXCLUDED.edited_at
			WHERE matrix_cells.org_id = EXCLUDED.org_id AND matrix_cells.space_id = EXCLUDED.space_id`,
			id, scope.OrgID, scope.SpaceID, in.DocID, in.ColumnKey,
			cell.Value, cell.NormalizedNumber, cell.Currency,
			cell.ClausePresent, cell.Found, cell.Confidence,
			cell.PageNumber, cell.CharStart, cell.CharEnd,
			cell.SourceSnippet, cell.ManuallyEdited, cell.EditNote, cell.EditedBy, cell.EditedAt,
		)
		if err != nil {
			return fmt.Errorf("upsert matrix_cells: %w", err)
		}

		if _, err := tx.Exec(txCtx, `
			INSERT INTO matrix_cell_edits (
				org_id, space_id, matrix_id, doc_id, column_key, previous_value, new_value, edit_note, edited_by, edited_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			scope.OrgID, scope.SpaceID, id, in.DocID, in.ColumnKey, prevValue, cell.Value, cell.EditNote, cell.EditedBy, now,
		); err != nil {
			return fmt.Errorf("insert matrix_cell_edits: %w", err)
		}

		var stats ExtractionStats
		_ = json.Unmarshal(statsRaw, &stats)
		var extracted int
		if err := tx.QueryRow(txCtx,
			`SELECT COUNT(*) FROM matrix_cells WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3 AND found = TRUE`,
			id, scope.OrgID, scope.SpaceID).Scan(&extracted); err != nil {
			return err
		}
		stats.ExtractedCells = extracted
		if stats.TotalCells >= extracted {
			stats.MissingCells = stats.TotalCells - extracted
		} else {
			stats.MissingCells = 0
		}
		newStatsJSON, _ := json.Marshal(stats)
		if _, err := tx.Exec(txCtx,
			`UPDATE matrix_tasks SET stats_json = $1, updated_at = $2 WHERE matrix_id = $3 AND org_id = $4 AND space_id = $5`,
			newStatsJSON, now, id, scope.OrgID, scope.SpaceID); err != nil {
			return err
		}
		resultCell = cell.Clone()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resultCell, nil
}

func replaceAuditFindingsTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, matrixID string, report *AuditReport) error {
	if _, err := tx.Exec(ctx,
		`DELETE FROM matrix_audit_findings WHERE matrix_id = $1 AND org_id = $2 AND space_id = $3`,
		matrixID, scope.OrgID, scope.SpaceID); err != nil {
		return fmt.Errorf("clear matrix_audit_findings: %w", err)
	}
	if report == nil {
		return nil
	}
	genAt := report.GeneratedAt.UTC()
	if genAt.IsZero() {
		genAt = time.Now().UTC()
	}
	for _, f := range report.RiskFindings {
		if _, err := tx.Exec(ctx, `
			INSERT INTO matrix_audit_findings (
				org_id, space_id, matrix_id, rule_id, rule_name, doc_id, filename, column_key,
				severity, message, actual_value, normalized_number,
				page_number, char_start, char_end, source_snippet, generated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
			scope.OrgID, scope.SpaceID, matrixID, f.RuleID, f.RuleName, f.DocID, f.Filename, f.ColumnKey,
			normalizeSeverity(f.Severity), f.Message, f.ActualValue, f.NormalizedNumber,
			f.PageNumber, f.CharStart, f.CharEnd, f.SourceSnippet, genAt,
		); err != nil {
			return fmt.Errorf("insert matrix_audit_findings: %w", err)
		}
	}
	return nil
}
