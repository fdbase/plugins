package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 10 * time.Second

// PGStore persists all 4 ERP sync tables exclusively inside isolated PostgreSQL 17 schema `app_erp_sync`.
// Plaintext secrets are kept strictly in process memory (never stored in SQL display columns).
type PGStore struct {
	pool    *pgxpool.Pool
	credsMu sync.RWMutex
	creds   map[string]ConnectionCredentials
}

// NewPGStore connects to PostgreSQL 17 using FDBASE_PLUGIN_DATABASE_URL / FDBASE_APP_DSN,
// pins `search_path=app_erp_sync`, and executes embedded idempotent migrations.
func NewPGStore(ctx context.Context, databaseURL string) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-erp-sync: database URL is empty")
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-erp-sync: parse database url: %s", ScrubSecrets(err.Error(), dsn))
	}
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	// Pin search_path strictly to app_erp_sync (zero public schema access).
	poolCfg.ConnConfig.RuntimeParams["search_path"] = AppERPSyncSchemaName
	poolCfg.MaxConns = 16
	poolCfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("ext-erp-sync: open pgxpool: %s", ScrubSecrets(err.Error(), dsn))
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-erp-sync: ping pg17 %s: %s", AppERPSyncSchemaName, ScrubSecrets(err.Error(), dsn))
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PGStore{
		pool:  pool,
		creds: make(map[string]ConnectionCredentials),
	}, nil
}

func (s *PGStore) StorageMode() string { return "pg17" }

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

func marshalJSONDefault(v any, fallback string) []byte {
	if v == nil {
		return []byte(fallback)
	}
	raw, err := json.Marshal(v)
	if err != nil || string(raw) == "null" {
		return []byte(fallback)
	}
	return raw
}

func (s *PGStore) UpsertConnection(ctx context.Context, conn *ERPConnection, creds *ConnectionCredentials) (*ERPConnection, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	fmJSON := marshalJSONDefault(conn.FieldMapping, "{}")
	const q = `
INSERT INTO erp_connections (
	connection_id, name, adapter_kind, endpoint_url, database_label, account_id,
	username, secret_ref, secret_mask, has_secret, default_entity, source_view_or_form,
	cursor_field, field_mapping, rate_limit_rpm, timeout_seconds, enabled,
	last_test_status, last_test_message, last_tested_at, created_by, created_at, updated_at
) VALUES (
	$1, $2, $3, $4, $5, $6,
	$7, $8, $9, $10, $11, $12,
	$13, $14::jsonb, $15, $16, $17,
	$18, $19, $20, $21, $22, $23
)
ON CONFLICT (connection_id) DO UPDATE SET
	name = EXCLUDED.name,
	adapter_kind = EXCLUDED.adapter_kind,
	endpoint_url = EXCLUDED.endpoint_url,
	database_label = EXCLUDED.database_label,
	account_id = EXCLUDED.account_id,
	username = EXCLUDED.username,
	secret_ref = CASE WHEN EXCLUDED.secret_ref <> '' THEN EXCLUDED.secret_ref ELSE erp_connections.secret_ref END,
	secret_mask = CASE WHEN EXCLUDED.has_secret THEN EXCLUDED.secret_mask ELSE erp_connections.secret_mask END,
	has_secret = (erp_connections.has_secret OR EXCLUDED.has_secret),
	default_entity = EXCLUDED.default_entity,
	source_view_or_form = EXCLUDED.source_view_or_form,
	cursor_field = EXCLUDED.cursor_field,
	field_mapping = EXCLUDED.field_mapping,
	rate_limit_rpm = EXCLUDED.rate_limit_rpm,
	timeout_seconds = EXCLUDED.timeout_seconds,
	enabled = EXCLUDED.enabled,
	updated_at = EXCLUDED.updated_at`

	_, err := s.pool.Exec(opCtx, q,
		conn.ConnectionID, conn.Name, conn.AdapterKind, conn.EndpointURL, conn.DatabaseLabel, conn.AccountID,
		conn.Username, conn.SecretRef, conn.SecretMask, conn.HasSecret, conn.DefaultEntity, conn.SourceViewOrForm,
		conn.CursorField, fmJSON, conn.RateLimitRPM, conn.TimeoutSeconds, conn.Enabled,
		conn.LastTestStatus, conn.LastTestMessage, conn.LastTestedAt, conn.CreatedBy, conn.CreatedAt, conn.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("upsert erp_connection: %w", err)
	}
	if creds != nil {
		s.credsMu.Lock()
		s.creds[conn.ConnectionID] = *creds
		s.credsMu.Unlock()
	}
	saved, _, err := s.GetConnection(ctx, conn.ConnectionID)
	return saved, err
}

const connSelectCols = `
	connection_id, name, adapter_kind, endpoint_url, database_label, account_id,
	username, secret_ref, secret_mask, has_secret, default_entity, source_view_or_form,
	cursor_field, field_mapping, rate_limit_rpm, timeout_seconds, enabled,
	last_test_status, last_test_message, last_tested_at, created_by, created_at, updated_at`

func scanConnectionRow(row pgx.Row) (*ERPConnection, error) {
	var c ERPConnection
	var fmRaw []byte
	err := row.Scan(
		&c.ConnectionID, &c.Name, &c.AdapterKind, &c.EndpointURL, &c.DatabaseLabel, &c.AccountID,
		&c.Username, &c.SecretRef, &c.SecretMask, &c.HasSecret, &c.DefaultEntity, &c.SourceViewOrForm,
		&c.CursorField, &fmRaw, &c.RateLimitRPM, &c.TimeoutSeconds, &c.Enabled,
		&c.LastTestStatus, &c.LastTestMessage, &c.LastTestedAt, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if len(fmRaw) > 0 {
		_ = json.Unmarshal(fmRaw, &c.FieldMapping)
	}
	return &c, nil
}

func (s *PGStore) loadCursorsForConnection(ctx context.Context, connID string) ([]SyncCursor, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT connection_id, entity_type, last_cursor, last_synced_at, last_run_id, records_total, updated_at
		FROM erp_cursors
		WHERE connection_id = $1
		ORDER BY entity_type ASC`, connID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncCursor
	for rows.Next() {
		var cur SyncCursor
		if err := rows.Scan(&cur.ConnectionID, &cur.EntityType, &cur.LastCursor, &cur.LastSyncedAt, &cur.LastRunID, &cur.RecordsTotal, &cur.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, cur)
	}
	return out, rows.Err()
}

func (s *PGStore) GetConnection(ctx context.Context, connectionID string) (*ERPConnection, ConnectionCredentials, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	c, err := scanConnectionRow(s.pool.QueryRow(opCtx, "SELECT "+connSelectCols+" FROM erp_connections WHERE connection_id = $1", connectionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ConnectionCredentials{}, fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	if err != nil {
		return nil, ConnectionCredentials{}, err
	}
	curs, err := s.loadCursorsForConnection(opCtx, connectionID)
	if err == nil {
		c.Cursors = curs
	}
	s.credsMu.RLock()
	creds := s.creds[connectionID]
	s.credsMu.RUnlock()
	return c, creds, nil
}

func (s *PGStore) ListConnections(ctx context.Context) ([]ERPConnection, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	rows, err := s.pool.Query(opCtx, "SELECT "+connSelectCols+" FROM erp_connections ORDER BY updated_at DESC, connection_id ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ERPConnection
	for rows.Next() {
		c, err := scanConnectionRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		curs, err := s.loadCursorsForConnection(opCtx, out[i].ConnectionID)
		if err == nil {
			out[i].Cursors = curs
		}
	}
	return out, nil
}

func (s *PGStore) DeleteConnection(ctx context.Context, connectionID string) error {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	tag, err := s.pool.Exec(opCtx, "DELETE FROM erp_connections WHERE connection_id = $1", connectionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	s.credsMu.Lock()
	delete(s.creds, connectionID)
	s.credsMu.Unlock()
	return nil
}

func (s *PGStore) UpdateConnectionTestStatus(ctx context.Context, connectionID, status, msg string, testedAt time.Time) error {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	t := testedAt.UTC()
	tag, err := s.pool.Exec(opCtx, `
		UPDATE erp_connections
		SET last_test_status = $2, last_test_message = $3, last_tested_at = $4, updated_at = $4
		WHERE connection_id = $1`, connectionID, status, msg, t)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	return nil
}

func (s *PGStore) GetCursor(ctx context.Context, connectionID, entityType string) (*SyncCursor, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var cur SyncCursor
	err := s.pool.QueryRow(opCtx, `
		SELECT connection_id, entity_type, last_cursor, last_synced_at, last_run_id, records_total, updated_at
		FROM erp_cursors
		WHERE connection_id = $1 AND entity_type = $2`, connectionID, entityType).Scan(
		&cur.ConnectionID, &cur.EntityType, &cur.LastCursor, &cur.LastSyncedAt, &cur.LastRunID, &cur.RecordsTotal, &cur.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cur, nil
}

const recordSelectCols = `
	record_id, connection_id, entity_type, external_id, code, name, status, currency,
	amount_cents, quantity, record_date, source_updated_at, content_sha256, version,
	local_modified, payload, conflict_state, conflict_reason, conflict_payload,
	conflict_amount_cents, conflict_sha256, conflict_detected_at, resolved_at,
	resolved_by, resolution, last_run_id, created_at, updated_at`

func scanRecordRow(row pgx.Row) (*SyncedRecord, error) {
	var r SyncedRecord
	var payloadRaw, conflictPayloadRaw []byte
	err := row.Scan(
		&r.RecordID, &r.ConnectionID, &r.EntityType, &r.ExternalID, &r.Code, &r.Name, &r.Status, &r.Currency,
		&r.AmountCents, &r.Quantity, &r.RecordDate, &r.SourceUpdatedAt, &r.ContentSHA256, &r.Version,
		&r.LocalModified, &payloadRaw, &r.ConflictState, &r.ConflictReason, &conflictPayloadRaw,
		&r.ConflictAmountCents, &r.ConflictSHA256, &r.ConflictDetectedAt, &r.ResolvedAt,
		&r.ResolvedBy, &r.Resolution, &r.LastRunID, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.AmountDisplay = FormatCents(r.AmountCents)
	if len(payloadRaw) > 0 {
		_ = json.Unmarshal(payloadRaw, &r.Payload)
	}
	if len(conflictPayloadRaw) > 0 {
		_ = json.Unmarshal(conflictPayloadRaw, &r.ConflictPayload)
	}
	return &r, nil
}

func (s *PGStore) GetRecordByExternalID(ctx context.Context, connectionID, entityType, externalID string) (*SyncedRecord, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	r, err := scanRecordRow(s.pool.QueryRow(opCtx,
		"SELECT "+recordSelectCols+" FROM erp_records WHERE connection_id = $1 AND entity_type = $2 AND external_id = $3",
		connectionID, entityType, externalID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

func (s *PGStore) GetRecordByID(ctx context.Context, recordID string) (*SyncedRecord, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	r, err := scanRecordRow(s.pool.QueryRow(opCtx,
		"SELECT "+recordSelectCols+" FROM erp_records WHERE record_id = $1", recordID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
	}
	return r, err
}

func (s *PGStore) CommitSyncBatch(ctx context.Context, run *SyncRunReport, upserts []*SyncedRecord, nextCursor *SyncCursor) error {
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	tx, err := s.pool.Begin(opCtx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(opCtx) }()

	const insertRun = `
INSERT INTO erp_sync_runs (
	run_id, connection_id, connection_name, adapter_kind, entity_type, dry_run, status,
	cursor_before, cursor_after, created_count, updated_count, unchanged_count,
	conflict_count, error_count, sample_diffs, row_errors, reconciliation,
	triggered_by, started_at, finished_at
) VALUES (
	$1, $2, $3, $4, $5, $6, $7,
	$8, $9, $10, $11, $12,
	$13, $14, $15::jsonb, $16::jsonb, $17::jsonb,
	$18, $19, $20
)`
	if _, err := tx.Exec(opCtx, insertRun,
		run.RunID, run.ConnectionID, run.ConnectionName, run.AdapterKind, run.EntityType, run.DryRun, run.Status,
		run.CursorBefore, run.CursorAfter, run.CreatedCount, run.UpdatedCount, run.UnchangedCount,
		run.ConflictCount, run.ErrorCount,
		marshalJSONDefault(run.SampleDiffs, "[]"),
		marshalJSONDefault(run.RowErrors, "[]"),
		marshalJSONDefault(run.Reconciliation, "{}"),
		run.TriggeredBy, run.StartedAt, run.FinishedAt,
	); err != nil {
		return fmt.Errorf("insert erp_sync_runs: %w", err)
	}

	if !run.DryRun {
		const upsertRec = `
INSERT INTO erp_records (
	record_id, connection_id, entity_type, external_id, code, name, status, currency,
	amount_cents, quantity, record_date, source_updated_at, content_sha256, version,
	local_modified, payload, conflict_state, conflict_reason, conflict_payload,
	conflict_amount_cents, conflict_sha256, conflict_detected_at, resolved_at,
	resolved_by, resolution, last_run_id, created_at, updated_at
) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8,
	$9, $10, $11, $12, $13, $14,
	$15, $16::jsonb, $17, $18, $19::jsonb,
	$20, $21, $22, $23,
	$24, $25, $26, $27, $28
)
ON CONFLICT (connection_id, entity_type, external_id) DO UPDATE SET
	code = EXCLUDED.code,
	name = EXCLUDED.name,
	status = EXCLUDED.status,
	currency = EXCLUDED.currency,
	amount_cents = EXCLUDED.amount_cents,
	quantity = EXCLUDED.quantity,
	record_date = EXCLUDED.record_date,
	source_updated_at = EXCLUDED.source_updated_at,
	content_sha256 = EXCLUDED.content_sha256,
	version = EXCLUDED.version,
	local_modified = EXCLUDED.local_modified,
	payload = EXCLUDED.payload,
	conflict_state = EXCLUDED.conflict_state,
	conflict_reason = EXCLUDED.conflict_reason,
	conflict_payload = EXCLUDED.conflict_payload,
	conflict_amount_cents = EXCLUDED.conflict_amount_cents,
	conflict_sha256 = EXCLUDED.conflict_sha256,
	conflict_detected_at = EXCLUDED.conflict_detected_at,
	last_run_id = EXCLUDED.last_run_id,
	updated_at = EXCLUDED.updated_at`

		for _, rec := range upserts {
			var conflictJSON any
			if rec.ConflictPayload != nil {
				conflictJSON = marshalJSONDefault(rec.ConflictPayload, "{}")
			}
			if _, err := tx.Exec(opCtx, upsertRec,
				rec.RecordID, rec.ConnectionID, rec.EntityType, rec.ExternalID, rec.Code, rec.Name, rec.Status, rec.Currency,
				rec.AmountCents, rec.Quantity, rec.RecordDate, rec.SourceUpdatedAt, rec.ContentSHA256, rec.Version,
				rec.LocalModified, marshalJSONDefault(rec.Payload, "{}"), rec.ConflictState, rec.ConflictReason, conflictJSON,
				rec.ConflictAmountCents, rec.ConflictSHA256, rec.ConflictDetectedAt, rec.ResolvedAt,
				rec.ResolvedBy, rec.Resolution, rec.LastRunID, rec.CreatedAt, rec.UpdatedAt,
			); err != nil {
				return fmt.Errorf("upsert erp_records (%s): %w", rec.ExternalID, err)
			}
		}

		if nextCursor != nil {
			var total int64
			if err := tx.QueryRow(opCtx,
				"SELECT COUNT(*) FROM erp_records WHERE connection_id = $1 AND entity_type = $2",
				nextCursor.ConnectionID, nextCursor.EntityType).Scan(&total); err != nil {
				return err
			}
			const upsertCur = `
INSERT INTO erp_cursors (connection_id, entity_type, last_cursor, last_synced_at, last_run_id, records_total, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (connection_id, entity_type) DO UPDATE SET
	last_cursor = EXCLUDED.last_cursor,
	last_synced_at = EXCLUDED.last_synced_at,
	last_run_id = EXCLUDED.last_run_id,
	records_total = EXCLUDED.records_total,
	updated_at = EXCLUDED.updated_at`
			if _, err := tx.Exec(opCtx, upsertCur,
				nextCursor.ConnectionID, nextCursor.EntityType, nextCursor.LastCursor,
				nextCursor.LastSyncedAt, nextCursor.LastRunID, total, nextCursor.UpdatedAt,
			); err != nil {
				return fmt.Errorf("upsert erp_cursors: %w", err)
			}
		}
	}

	return tx.Commit(opCtx)
}

func scanSyncRunRow(row pgx.Row) (*SyncRunReport, error) {
	var r SyncRunReport
	var diffsRaw, errsRaw, recRaw []byte
	err := row.Scan(
		&r.RunID, &r.ConnectionID, &r.ConnectionName, &r.AdapterKind, &r.EntityType, &r.DryRun, &r.Status,
		&r.CursorBefore, &r.CursorAfter, &r.CreatedCount, &r.UpdatedCount, &r.UnchangedCount,
		&r.ConflictCount, &r.ErrorCount, &diffsRaw, &errsRaw, &recRaw,
		&r.TriggeredBy, &r.StartedAt, &r.FinishedAt,
	)
	if err != nil {
		return nil, err
	}
	if len(diffsRaw) > 0 {
		_ = json.Unmarshal(diffsRaw, &r.SampleDiffs)
	}
	if r.SampleDiffs == nil {
		r.SampleDiffs = []DiffSample{}
	}
	if len(errsRaw) > 0 {
		_ = json.Unmarshal(errsRaw, &r.RowErrors)
	}
	if len(recRaw) > 0 {
		_ = json.Unmarshal(recRaw, &r.Reconciliation)
	}
	return &r, nil
}

const syncRunSelectCols = `
	run_id, connection_id, connection_name, adapter_kind, entity_type, dry_run, status,
	cursor_before, cursor_after, created_count, updated_count, unchanged_count,
	conflict_count, error_count, sample_diffs, row_errors, reconciliation,
	triggered_by, started_at, finished_at`

func (s *PGStore) ListSyncRuns(ctx context.Context, connectionID string, limit int) ([]SyncRunReport, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows pgx.Rows
		err  error
	)
	if connectionID != "" {
		rows, err = s.pool.Query(opCtx, "SELECT "+syncRunSelectCols+" FROM erp_sync_runs WHERE connection_id = $1 ORDER BY started_at DESC LIMIT $2", connectionID, limit)
	} else {
		rows, err = s.pool.Query(opCtx, "SELECT "+syncRunSelectCols+" FROM erp_sync_runs ORDER BY started_at DESC LIMIT $1", limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SyncRunReport, 0, limit)
	for rows.Next() {
		r, err := scanSyncRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *PGStore) GetSyncRun(ctx context.Context, runID string) (*SyncRunReport, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()
	r, err := scanSyncRunRow(s.pool.QueryRow(opCtx, "SELECT "+syncRunSelectCols+" FROM erp_sync_runs WHERE run_id = $1", runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: sync run %s", ErrNotFound, runID)
	}
	return r, err
}

func (s *PGStore) ListRecords(ctx context.Context, filter ListRecordsFilter) ([]SyncedRecord, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var conds []string
	var args []any
	idx := 1
	if filter.ConnectionID != "" {
		conds = append(conds, fmt.Sprintf("connection_id = $%d", idx))
		args = append(args, filter.ConnectionID)
		idx++
	}
	if filter.EntityType != "" {
		conds = append(conds, fmt.Sprintf("entity_type = $%d", idx))
		args = append(args, filter.EntityType)
		idx++
	}
	if filter.ConflictState != "" {
		conds = append(conds, fmt.Sprintf("conflict_state = $%d", idx))
		args = append(args, filter.ConflictState)
		idx++
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		conds = append(conds, fmt.Sprintf("(external_id ILIKE $%d OR code ILIKE $%d OR name ILIKE $%d)", idx, idx, idx))
		args = append(args, "%"+q+"%")
		idx++
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	query := fmt.Sprintf("SELECT %s FROM erp_records%s ORDER BY updated_at DESC LIMIT $%d", recordSelectCols, where, idx)
	rows, err := s.pool.Query(opCtx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncedRecord
	for rows.Next() {
		r, err := scanRecordRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *PGStore) ResolveConflict(ctx context.Context, recordID, resolution, resolvedBy, note string, now time.Time) (*SyncedRecord, error) {
	rec, err := s.GetRecordByID(ctx, recordID)
	if err != nil {
		return nil, err
	}
	if err := applyConflictResolutionToRecord(rec, resolution, resolvedBy, note, now); err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()
	_, err = s.pool.Exec(opCtx, `
		UPDATE erp_records SET
			code = $2, name = $3, status = $4, currency = $5, amount_cents = $6,
			quantity = $7, record_date = $8, source_updated_at = $9, content_sha256 = $10,
			version = $11, local_modified = $12, payload = $13::jsonb,
			conflict_state = $14, conflict_reason = $15, conflict_payload = NULL,
			conflict_amount_cents = 0, conflict_sha256 = '',
			resolved_at = $16, resolved_by = $17, resolution = $18, updated_at = $19
		WHERE record_id = $1`,
		rec.RecordID, rec.Code, rec.Name, rec.Status, rec.Currency, rec.AmountCents,
		rec.Quantity, rec.RecordDate, rec.SourceUpdatedAt, rec.ContentSHA256,
		rec.Version, rec.LocalModified, marshalJSONDefault(rec.Payload, "{}"),
		rec.ConflictState, rec.ConflictReason,
		rec.ResolvedAt, rec.ResolvedBy, rec.Resolution, rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *PGStore) MarkRecordLocalModified(ctx context.Context, recordID string, payloadPatch map[string]any, amountCents *int64, now time.Time) (*SyncedRecord, error) {
	rec, err := s.GetRecordByID(ctx, recordID)
	if err != nil {
		return nil, err
	}
	if rec.Payload == nil {
		rec.Payload = map[string]any{}
	}
	for k, v := range payloadPatch {
		rec.Payload[k] = v
		if k == "name" {
			rec.Name = fmt.Sprint(v)
		}
	}
	if amountCents != nil {
		rec.AmountCents = *amountCents
		rec.AmountDisplay = FormatCents(*amountCents)
	}
	rec.LocalModified = true
	rec.Version++
	rec.ContentSHA256 = ComputeRecordSHA256(rec)
	rec.UpdatedAt = now.UTC()

	opCtx, cancel := pgContext(ctx)
	defer cancel()
	_, err = s.pool.Exec(opCtx, `
		UPDATE erp_records SET
			name = $2, amount_cents = $3, content_sha256 = $4, version = $5,
			local_modified = TRUE, payload = $6::jsonb, updated_at = $7
		WHERE record_id = $1`,
		rec.RecordID, rec.Name, rec.AmountCents, rec.ContentSHA256, rec.Version,
		marshalJSONDefault(rec.Payload, "{}"), rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *PGStore) Summary(ctx context.Context) (ERPSummary, error) {
	opCtx, cancel := pgContext(ctx)
	defer cancel()
	var sum ERPSummary
	_ = s.pool.QueryRow(opCtx, "SELECT COUNT(*) FROM erp_connections").Scan(&sum.ConnectionsTotal)
	_ = s.pool.QueryRow(opCtx, "SELECT COUNT(*) FROM erp_sync_runs").Scan(&sum.ActiveRunsTotal)
	_ = s.pool.QueryRow(opCtx, `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN conflict_state = 'conflict' THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(amount_cents), 0)
		FROM erp_records`).Scan(&sum.RecordsTotal, &sum.ConflictsOpen, &sum.TotalAmountCents)
	return sum, nil
}
