package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 10 * time.Second

// sealedCredentialsPayload is the internal JSON representation encrypted by appstorekit.SecretBox
// before writing to erp_connections.encrypted_credentials (ConnectionCredentials fields remain json:"-").
type sealedCredentialsPayload struct {
	AppKey    string `json:"app_key,omitempty"`
	AppSecret string `json:"app_secret,omitempty"`
	Password  string `json:"password,omitempty"`
	Token     string `json:"token,omitempty"`
	DSN       string `json:"dsn,omitempty"`
}

func sealERPCredentials(box *appstorekit.SecretBox, creds ConnectionCredentials) (string, error) {
	if strings.TrimSpace(creds.AppKey) == "" &&
		strings.TrimSpace(creds.AppSecret) == "" &&
		strings.TrimSpace(creds.Password) == "" &&
		strings.TrimSpace(creds.Token) == "" &&
		strings.TrimSpace(creds.DSN) == "" {
		return "", nil
	}
	if box == nil {
		return "", appstorekit.ErrEmptySecretKey
	}
	return box.EncryptJSON(sealedCredentialsPayload{
		AppKey:    creds.AppKey,
		AppSecret: creds.AppSecret,
		Password:  creds.Password,
		Token:     creds.Token,
		DSN:       creds.DSN,
	})
}

func unsealERPCredentials(box *appstorekit.SecretBox, encrypted string) (ConnectionCredentials, error) {
	trimmed := strings.TrimSpace(encrypted)
	if trimmed == "" {
		return ConnectionCredentials{}, nil
	}
	if box == nil {
		return ConnectionCredentials{}, appstorekit.ErrEmptySecretKey
	}
	var payload sealedCredentialsPayload
	if err := box.DecryptJSON(trimmed, &payload); err != nil {
		return ConnectionCredentials{}, err
	}
	return ConnectionCredentials{
		AppKey:    payload.AppKey,
		AppSecret: payload.AppSecret,
		Password:  payload.Password,
		Token:     payload.Token,
		DSN:       payload.DSN,
	}, nil
}

// PGStore persists all 4 ERP sync tables exclusively inside isolated PostgreSQL 17 schema `app_erp_sync`
// with PG17 RLS and AES-256-GCM encrypted credential persistence (zero plaintext secrets in SQL/DB).
type PGStore struct {
	pool      *pgxpool.Pool
	secretBox *appstorekit.SecretBox
	credsMu   sync.RWMutex
	creds     map[string]ConnectionCredentials // key: org_id + "\x00" + space_id + "\x00" + connection_id
}

// NewPGStore connects via appstorekit.OpenPool (bounded MaxConns=3, MinConns=0),
// pins `search_path=app_erp_sync`, runs versioned migrations, and seals credentials using SecretBox.
func NewPGStore(ctx context.Context, databaseURL string, secretBox *appstorekit.SecretBox) (*PGStore, error) {
	if secretBox == nil {
		return nil, appstorekit.ErrEmptySecretKey
	}
	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppERPSyncSchemaName)
	if err != nil {
		return nil, err
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PGStore{
		pool:      pool,
		secretBox: secretBox,
		creds:     make(map[string]ConnectionCredentials),
	}, nil
}

func (s *PGStore) StorageMode() string { return appstorekit.StorageModePG17 }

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

func tenantCredCacheKey(scope appstorekit.TenantScope, connectionID string) string {
	norm := scope.Normalized()
	return norm.OrgID + "\x00" + norm.SpaceID + "\x00" + connectionID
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
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	var encryptedCreds string
	if creds != nil {
		sealed, sealErr := sealERPCredentials(s.secretBox, *creds)
		if sealErr != nil {
			return nil, fmt.Errorf("seal erp credentials: %w", sealErr)
		}
		encryptedCreds = sealed
	}

	opCtx, cancel := pgContext(ctx)
	defer cancel()

	fmJSON := marshalJSONDefault(conn.FieldMapping, "{}")
	const q = `
INSERT INTO erp_connections (
	org_id, space_id, connection_id, name, adapter_kind, endpoint_url, database_label, account_id,
	username, secret_ref, secret_mask, has_secret, encrypted_credentials, default_entity, source_view_or_form,
	cursor_field, field_mapping, rate_limit_rpm, timeout_seconds, enabled,
	last_test_status, last_test_message, last_tested_at, created_by, created_at, updated_at
) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8,
	$9, $10, $11, $12, $13, $14, $15,
	$16, $17::jsonb, $18, $19, $20,
	$21, $22, $23, $24, $25, $26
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
	encrypted_credentials = CASE WHEN EXCLUDED.encrypted_credentials <> '' THEN EXCLUDED.encrypted_credentials ELSE erp_connections.encrypted_credentials END,
	default_entity = EXCLUDED.default_entity,
	source_view_or_form = EXCLUDED.source_view_or_form,
	cursor_field = EXCLUDED.cursor_field,
	field_mapping = EXCLUDED.field_mapping,
	rate_limit_rpm = EXCLUDED.rate_limit_rpm,
	timeout_seconds = EXCLUDED.timeout_seconds,
	enabled = EXCLUDED.enabled,
	updated_at = EXCLUDED.updated_at
WHERE erp_connections.org_id = EXCLUDED.org_id
  AND erp_connections.space_id = EXCLUDED.space_id`

	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, q,
			scope.OrgID, scope.SpaceID,
			conn.ConnectionID, conn.Name, conn.AdapterKind, conn.EndpointURL, conn.DatabaseLabel, conn.AccountID,
			conn.Username, conn.SecretRef, conn.SecretMask, conn.HasSecret, encryptedCreds, conn.DefaultEntity, conn.SourceViewOrForm,
			conn.CursorField, fmJSON, conn.RateLimitRPM, conn.TimeoutSeconds, conn.Enabled,
			conn.LastTestStatus, conn.LastTestMessage, conn.LastTestedAt, conn.CreatedBy, conn.CreatedAt, conn.UpdatedAt,
		)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("upsert erp_connection: %w", err)
	}
	if creds != nil {
		s.credsMu.Lock()
		s.creds[tenantCredCacheKey(scope, conn.ConnectionID)] = *creds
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

const connSelectColsWithSecret = connSelectCols + `, encrypted_credentials`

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

func scanConnectionRowWithSecret(row pgx.Row) (*ERPConnection, string, error) {
	var c ERPConnection
	var fmRaw []byte
	var encCreds string
	err := row.Scan(
		&c.ConnectionID, &c.Name, &c.AdapterKind, &c.EndpointURL, &c.DatabaseLabel, &c.AccountID,
		&c.Username, &c.SecretRef, &c.SecretMask, &c.HasSecret, &c.DefaultEntity, &c.SourceViewOrForm,
		&c.CursorField, &fmRaw, &c.RateLimitRPM, &c.TimeoutSeconds, &c.Enabled,
		&c.LastTestStatus, &c.LastTestMessage, &c.LastTestedAt, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt,
		&encCreds,
	)
	if err != nil {
		return nil, "", err
	}
	if len(fmRaw) > 0 {
		_ = json.Unmarshal(fmRaw, &c.FieldMapping)
	}
	return &c, encCreds, nil
}

func (s *PGStore) loadCursorsForConnectionTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, connID string) ([]SyncCursor, error) {
	rows, err := tx.Query(ctx, `
		SELECT connection_id, entity_type, last_cursor, last_synced_at, last_run_id, records_total, updated_at
		FROM erp_cursors
		WHERE org_id = $1 AND space_id = $2 AND connection_id = $3
		ORDER BY entity_type ASC`, scope.OrgID, scope.SpaceID, connID)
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

// GetCredentials decrypts and returns persisted credentials for connectionID on demand (cold-start safe).
func (s *PGStore) GetCredentials(ctx context.Context, connectionID string) (ConnectionCredentials, error) {
	_, creds, err := s.GetConnection(ctx, connectionID)
	return creds, err
}

func (s *PGStore) GetConnection(ctx context.Context, connectionID string) (*ERPConnection, ConnectionCredentials, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, ConnectionCredentials{}, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var (
		c        *ERPConnection
		encCreds string
	)
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		conn, enc, err := scanConnectionRowWithSecret(tx.QueryRow(txCtx,
			"SELECT "+connSelectColsWithSecret+" FROM erp_connections WHERE org_id = $1 AND space_id = $2 AND connection_id = $3",
			scope.OrgID, scope.SpaceID, connectionID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
		}
		if err != nil {
			return err
		}
		curs, err := s.loadCursorsForConnectionTx(txCtx, tx, scope, connectionID)
		if err == nil {
			conn.Cursors = curs
		}
		c = conn
		encCreds = enc
		return nil
	})
	if err != nil {
		return nil, ConnectionCredentials{}, err
	}

	cacheKey := tenantCredCacheKey(scope, connectionID)
	if strings.TrimSpace(encCreds) != "" {
		unsealed, unsealErr := unsealERPCredentials(s.secretBox, encCreds)
		if unsealErr != nil {
			return nil, ConnectionCredentials{}, fmt.Errorf("unseal erp credentials: %w", unsealErr)
		}
		s.credsMu.Lock()
		s.creds[cacheKey] = unsealed
		s.credsMu.Unlock()
		return c, unsealed, nil
	}

	s.credsMu.RLock()
	creds := s.creds[cacheKey]
	s.credsMu.RUnlock()
	return c, creds, nil
}

func (s *PGStore) ListConnections(ctx context.Context) ([]ERPConnection, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out []ERPConnection
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx,
			"SELECT "+connSelectCols+" FROM erp_connections WHERE org_id = $1 AND space_id = $2 ORDER BY updated_at DESC, connection_id ASC",
			scope.OrgID, scope.SpaceID,
		)
		if err != nil {
			return err
		}
		out = make([]ERPConnection, 0)
		for rows.Next() {
			c, err := scanConnectionRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, *c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range out {
			curs, err := s.loadCursorsForConnectionTx(txCtx, tx, scope, out[i].ConnectionID)
			if err == nil {
				out[i].Cursors = curs
			}
		}
		return nil
	})
	return out, err
}

func (s *PGStore) DeleteConnection(ctx context.Context, connectionID string) error {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(txCtx,
			"DELETE FROM erp_connections WHERE org_id = $1 AND space_id = $2 AND connection_id = $3",
			scope.OrgID, scope.SpaceID, connectionID,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.credsMu.Lock()
	delete(s.creds, tenantCredCacheKey(scope, connectionID))
	s.credsMu.Unlock()
	return nil
}

func (s *PGStore) UpdateConnectionTestStatus(ctx context.Context, connectionID, status, msg string, testedAt time.Time) error {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	t := testedAt.UTC()
	return appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE erp_connections
			SET last_test_status = $4, last_test_message = $5, last_tested_at = $6, updated_at = $6
			WHERE org_id = $1 AND space_id = $2 AND connection_id = $3`,
			scope.OrgID, scope.SpaceID, connectionID, status, msg, t,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
		}
		return nil
	})
}

func (s *PGStore) GetCursor(ctx context.Context, connectionID, entityType string) (*SyncCursor, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var cur *SyncCursor
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var c SyncCursor
		err := tx.QueryRow(txCtx, `
			SELECT connection_id, entity_type, last_cursor, last_synced_at, last_run_id, records_total, updated_at
			FROM erp_cursors
			WHERE org_id = $1 AND space_id = $2 AND connection_id = $3 AND entity_type = $4`,
			scope.OrgID, scope.SpaceID, connectionID, entityType,
		).Scan(&c.ConnectionID, &c.EntityType, &c.LastCursor, &c.LastSyncedAt, &c.LastRunID, &c.RecordsTotal, &c.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		cur = &c
		return nil
	})
	return cur, err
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
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out *SyncedRecord
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		r, err := scanRecordRow(tx.QueryRow(txCtx,
			"SELECT "+recordSelectCols+" FROM erp_records WHERE org_id = $1 AND space_id = $2 AND connection_id = $3 AND entity_type = $4 AND external_id = $5",
			scope.OrgID, scope.SpaceID, connectionID, entityType, externalID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

func (s *PGStore) GetRecordByID(ctx context.Context, recordID string) (*SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out *SyncedRecord
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		r, err := scanRecordRow(tx.QueryRow(txCtx,
			"SELECT "+recordSelectCols+" FROM erp_records WHERE org_id = $1 AND space_id = $2 AND record_id = $3",
			scope.OrgID, scope.SpaceID, recordID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: record %s", ErrNotFound, recordID)
		}
		if err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

func (s *PGStore) CommitSyncBatch(ctx context.Context, run *SyncRunReport, upserts []*SyncedRecord, nextCursor *SyncCursor) error {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	return appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		const insertRun = `
INSERT INTO erp_sync_runs (
	org_id, space_id, run_id, connection_id, connection_name, adapter_kind, entity_type, dry_run, status,
	cursor_before, cursor_after, created_count, updated_count, unchanged_count,
	conflict_count, error_count, sample_diffs, row_errors, reconciliation,
	triggered_by, started_at, finished_at
) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8, $9,
	$10, $11, $12, $13, $14,
	$15, $16, $17::jsonb, $18::jsonb, $19::jsonb,
	$20, $21, $22
)`
		if _, err := tx.Exec(txCtx, insertRun,
			scope.OrgID, scope.SpaceID,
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
	org_id, space_id, record_id, connection_id, entity_type, external_id, code, name, status, currency,
	amount_cents, quantity, record_date, source_updated_at, content_sha256, version,
	local_modified, payload, conflict_state, conflict_reason, conflict_payload,
	conflict_amount_cents, conflict_sha256, conflict_detected_at, resolved_at,
	resolved_by, resolution, last_run_id, created_at, updated_at
) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
	$11, $12, $13, $14, $15, $16,
	$17, $18::jsonb, $19, $20, $21::jsonb,
	$22, $23, $24, $25,
	$26, $27, $28, $29, $30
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
	updated_at = EXCLUDED.updated_at
WHERE erp_records.org_id = EXCLUDED.org_id
  AND erp_records.space_id = EXCLUDED.space_id`

			for _, rec := range upserts {
				var conflictJSON any
				if rec.ConflictPayload != nil {
					conflictJSON = marshalJSONDefault(rec.ConflictPayload, "{}")
				}
				if _, err := tx.Exec(txCtx, upsertRec,
					scope.OrgID, scope.SpaceID,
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
				if err := tx.QueryRow(txCtx,
					"SELECT COUNT(*) FROM erp_records WHERE org_id = $1 AND space_id = $2 AND connection_id = $3 AND entity_type = $4",
					scope.OrgID, scope.SpaceID, nextCursor.ConnectionID, nextCursor.EntityType).Scan(&total); err != nil {
					return err
				}
				const upsertCur = `
INSERT INTO erp_cursors (org_id, space_id, connection_id, entity_type, last_cursor, last_synced_at, last_run_id, records_total, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (connection_id, entity_type) DO UPDATE SET
	last_cursor = EXCLUDED.last_cursor,
	last_synced_at = EXCLUDED.last_synced_at,
	last_run_id = EXCLUDED.last_run_id,
	records_total = EXCLUDED.records_total,
	updated_at = EXCLUDED.updated_at
WHERE erp_cursors.org_id = EXCLUDED.org_id
  AND erp_cursors.space_id = EXCLUDED.space_id`
				if _, err := tx.Exec(txCtx, upsertCur,
					scope.OrgID, scope.SpaceID,
					nextCursor.ConnectionID, nextCursor.EntityType, nextCursor.LastCursor,
					nextCursor.LastSyncedAt, nextCursor.LastRunID, total, nextCursor.UpdatedAt,
				); err != nil {
					return fmt.Errorf("upsert erp_cursors: %w", err)
				}
			}
		}
		return nil
	})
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
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	var out []SyncRunReport
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var (
			rows pgx.Rows
			err  error
		)
		if connectionID != "" {
			rows, err = tx.Query(txCtx,
				"SELECT "+syncRunSelectCols+" FROM erp_sync_runs WHERE org_id = $1 AND space_id = $2 AND connection_id = $3 ORDER BY started_at DESC LIMIT $4",
				scope.OrgID, scope.SpaceID, connectionID, limit,
			)
		} else {
			rows, err = tx.Query(txCtx,
				"SELECT "+syncRunSelectCols+" FROM erp_sync_runs WHERE org_id = $1 AND space_id = $2 ORDER BY started_at DESC LIMIT $3",
				scope.OrgID, scope.SpaceID, limit,
			)
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		out = make([]SyncRunReport, 0, limit)
		for rows.Next() {
			r, err := scanSyncRunRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *r)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) GetSyncRun(ctx context.Context, runID string) (*SyncRunReport, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out *SyncRunReport
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		r, err := scanSyncRunRow(tx.QueryRow(txCtx,
			"SELECT "+syncRunSelectCols+" FROM erp_sync_runs WHERE org_id = $1 AND space_id = $2 AND run_id = $3",
			scope.OrgID, scope.SpaceID, runID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: sync run %s", ErrNotFound, runID)
		}
		if err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

func (s *PGStore) ListRecords(ctx context.Context, filter ListRecordsFilter) ([]SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}

	var out []SyncedRecord
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		conds := []string{"org_id = $1", "space_id = $2"}
		args := []any{scope.OrgID, scope.SpaceID}
		idx := 3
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
		where := " WHERE " + strings.Join(conds, " AND ")
		args = append(args, limit)
		query := fmt.Sprintf("SELECT %s FROM erp_records%s ORDER BY updated_at DESC LIMIT $%d", recordSelectCols, where, idx)
		rows, err := tx.Query(txCtx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = make([]SyncedRecord, 0)
		for rows.Next() {
			r, err := scanRecordRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *r)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) ResolveConflict(ctx context.Context, recordID, resolution, resolvedBy, note string, now time.Time) (*SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var rec *SyncedRecord
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		r, err := scanRecordRow(tx.QueryRow(txCtx,
			"SELECT "+recordSelectCols+" FROM erp_records WHERE org_id = $1 AND space_id = $2 AND record_id = $3 FOR UPDATE",
			scope.OrgID, scope.SpaceID, recordID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: record %s", ErrNotFound, recordID)
		}
		if err != nil {
			return err
		}
		if err := applyConflictResolutionToRecord(r, resolution, resolvedBy, note, now); err != nil {
			return err
		}
		_, err = tx.Exec(txCtx, `
			UPDATE erp_records SET
				code = $4, name = $5, status = $6, currency = $7, amount_cents = $8,
				quantity = $9, record_date = $10, source_updated_at = $11, content_sha256 = $12,
				version = $13, local_modified = $14, payload = $15::jsonb,
				conflict_state = $16, conflict_reason = $17, conflict_payload = NULL,
				conflict_amount_cents = 0, conflict_sha256 = '',
				resolved_at = $18, resolved_by = $19, resolution = $20, updated_at = $21
			WHERE org_id = $1 AND space_id = $2 AND record_id = $3`,
			scope.OrgID, scope.SpaceID, r.RecordID,
			r.Code, r.Name, r.Status, r.Currency, r.AmountCents,
			r.Quantity, r.RecordDate, r.SourceUpdatedAt, r.ContentSHA256,
			r.Version, r.LocalModified, marshalJSONDefault(r.Payload, "{}"),
			r.ConflictState, r.ConflictReason,
			r.ResolvedAt, r.ResolvedBy, r.Resolution, r.UpdatedAt,
		)
		if err != nil {
			return err
		}
		rec = r
		return nil
	})
	return rec, err
}

func (s *PGStore) MarkRecordLocalModified(ctx context.Context, recordID string, payloadPatch map[string]any, amountCents *int64, now time.Time) (*SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var rec *SyncedRecord
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		r, err := scanRecordRow(tx.QueryRow(txCtx,
			"SELECT "+recordSelectCols+" FROM erp_records WHERE org_id = $1 AND space_id = $2 AND record_id = $3 FOR UPDATE",
			scope.OrgID, scope.SpaceID, recordID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: record %s", ErrNotFound, recordID)
		}
		if err != nil {
			return err
		}
		if r.Payload == nil {
			r.Payload = map[string]any{}
		}
		for k, v := range payloadPatch {
			r.Payload[k] = v
			if k == "name" {
				r.Name = fmt.Sprint(v)
			}
		}
		if amountCents != nil {
			r.AmountCents = *amountCents
			r.AmountDisplay = FormatCents(*amountCents)
		}
		r.LocalModified = true
		r.Version++
		r.ContentSHA256 = ComputeRecordSHA256(r)
		r.UpdatedAt = now.UTC()

		_, err = tx.Exec(txCtx, `
			UPDATE erp_records SET
				name = $4, amount_cents = $5, content_sha256 = $6, version = $7,
				local_modified = TRUE, payload = $8::jsonb, updated_at = $9
			WHERE org_id = $1 AND space_id = $2 AND record_id = $3`,
			scope.OrgID, scope.SpaceID, r.RecordID,
			r.Name, r.AmountCents, r.ContentSHA256, r.Version,
			marshalJSONDefault(r.Payload, "{}"), r.UpdatedAt,
		)
		if err != nil {
			return err
		}
		rec = r
		return nil
	})
	return rec, err
}

func (s *PGStore) Summary(ctx context.Context) (ERPSummary, error) {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return ERPSummary{}, nil
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var sum ERPSummary
	err := appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		_ = tx.QueryRow(txCtx, "SELECT COUNT(*) FROM erp_connections WHERE org_id = $1 AND space_id = $2", scope.OrgID, scope.SpaceID).Scan(&sum.ConnectionsTotal)
		_ = tx.QueryRow(txCtx, "SELECT COUNT(*) FROM erp_sync_runs WHERE org_id = $1 AND space_id = $2", scope.OrgID, scope.SpaceID).Scan(&sum.ActiveRunsTotal)
		_ = tx.QueryRow(txCtx, `
			SELECT COUNT(*),
			       COALESCE(SUM(CASE WHEN conflict_state = 'conflict' THEN 1 ELSE 0 END), 0),
			       COALESCE(SUM(amount_cents), 0)
			FROM erp_records
			WHERE org_id = $1 AND space_id = $2`,
			scope.OrgID, scope.SpaceID,
		).Scan(&sum.RecordsTotal, &sum.ConflictsOpen, &sum.TotalAmountCents)
		return nil
	})
	return sum, err
}
