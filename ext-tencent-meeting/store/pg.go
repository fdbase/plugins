package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 15 * time.Second

// DefaultInitSQL is applied when NewPGStore is called without explicit migration SQL scripts.
const DefaultInitSQL = `
CREATE SCHEMA IF NOT EXISTS app_tencent_meeting;
CREATE TABLE IF NOT EXISTS sync_bindings (
    id                  TEXT PRIMARY KEY,
    org_id              TEXT NOT NULL DEFAULT '',
    space_id            TEXT NOT NULL DEFAULT '',
    space_slug          TEXT NOT NULL UNIQUE,
    auth_mode           TEXT NOT NULL DEFAULT 'manual_only',
    sync_cursor         TEXT NOT NULL DEFAULT '',
    last_sync_at        TIMESTAMPTZ,
    quota_blocked_until TIMESTAMPTZ,
    status              TEXT NOT NULL DEFAULT 'active',
    config_meta         JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE IF NOT EXISTS meeting_imports (
    id              TEXT PRIMARY KEY,
    org_id          TEXT NOT NULL DEFAULT '',
    space_id        TEXT NOT NULL DEFAULT '',
    space_slug      TEXT NOT NULL,
    canonical_key   TEXT NOT NULL,
    record_file_id  TEXT NOT NULL DEFAULT '',
    sharing_id      TEXT NOT NULL DEFAULT '',
    meeting_id      TEXT NOT NULL DEFAULT '',
    quality_rank    INTEGER NOT NULL DEFAULT 0,
    content_sha256  TEXT NOT NULL DEFAULT '',
    kb_external_rev BIGINT NOT NULL DEFAULT 1,
    vfs_rel_path    TEXT NOT NULL DEFAULT '',
    vfs_sha256      TEXT NOT NULL DEFAULT '',
    fdb_meeting_id  TEXT NOT NULL DEFAULT '',
    payload_jsonb   JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (space_slug, canonical_key)
);
CREATE INDEX IF NOT EXISTS idx_meeting_imports_space_updated ON meeting_imports (org_id, space_id, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_meeting_imports_record_file_id ON meeting_imports (space_slug, record_file_id) WHERE record_file_id <> '';
CREATE INDEX IF NOT EXISTS idx_meeting_imports_sharing_id ON meeting_imports (space_slug, sharing_id) WHERE sharing_id <> '';
CREATE TABLE IF NOT EXISTS webhook_events (
    trace_id      TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL DEFAULT '',
    space_id      TEXT NOT NULL DEFAULT '',
    event_type    TEXT NOT NULL DEFAULT '',
    received_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    processed_at  TIMESTAMPTZ,
    status        TEXT NOT NULL DEFAULT 'received',
    error_summary TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_webhook_events_received_at ON webhook_events (org_id, space_id, received_at DESC);
CREATE TABLE IF NOT EXISTS ingest_jobs (
    id                TEXT PRIMARY KEY,
    org_id            TEXT NOT NULL DEFAULT '',
    space_id          TEXT NOT NULL DEFAULT '',
    space_slug        TEXT NOT NULL DEFAULT '',
    channel           TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'queued',
    progress_pct      INTEGER NOT NULL DEFAULT 0,
    retry_count       INTEGER NOT NULL DEFAULT 0,
    next_run_at       TIMESTAMPTZ,
    last_error        TEXT NOT NULL DEFAULT '',
    meeting_import_id TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_ingest_jobs_space_updated ON ingest_jobs (org_id, space_id, updated_at DESC);
`

// PGStore persists all plugin tables exclusively inside isolated PostgreSQL 17 schema `app_tencent_meeting`
// with bounded pool connections, transaction-local RLS GUC binding, and explicit org_id/space_id predicates.
type PGStore struct {
	pool    *pgxpool.Pool
	uploads *uploadBuffer
}

var _ Store = (*PGStore)(nil)

// NewPGStore connects via appstorekit.OpenPool (MaxConns=3, MinConns=0, pinned `search_path=app_tencent_meeting`)
// and applies advisory-locked versioned DDL migrations.
func NewPGStore(ctx context.Context, databaseURL string, migrationSQLs ...string) (*PGStore, error) {
	pool, err := appstorekit.OpenPool(ctx, databaseURL, SchemaName)
	if err != nil {
		return nil, fmt.Errorf("ext-tencent-meeting: %w", err)
	}

	sqls := migrationSQLs
	if len(sqls) == 0 {
		sqls = []string{DefaultInitSQL}
	}
	files := make([]appstorekit.MigrationFile, 0, len(sqls))
	for i, raw := range sqls {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		files = append(files, appstorekit.MigrationFile{
			Name: fmt.Sprintf("%04d_migration.sql", i+1),
			SQL:  raw,
		})
	}
	if err := appstorekit.RunMigrations(ctx, pool, SchemaName, files); err != nil {
		pool.Close()
		return nil, err
	}
	return &PGStore{
		pool:    pool,
		uploads: newUploadBuffer(),
	}, nil
}

func resolveWemeetTenant(ctx context.Context, orgID, spaceID string) (appstorekit.TenantScope, error) {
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
	scope, err := resolveWemeetTenant(ctx, orgID, spaceID)
	if err != nil {
		return err
	}
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	return appstorekit.WithTenantTx(qCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		return fn(txCtx, tx, scope)
	})
}

func (s *PGStore) Mode() string { return StorageModePG17 }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func (s *PGStore) UpsertSyncBinding(ctx context.Context, b SyncBinding) (SyncBinding, error) {
	space := strings.TrimSpace(b.SpaceSlug)
	if space == "" {
		space = strings.TrimSpace(b.SpaceID)
	}
	if space == "" {
		return SyncBinding{}, fmt.Errorf("%w: space_slug is required", ErrInvalidInput)
	}
	if b.ID == "" {
		b.ID = newID("bnd")
	}
	if b.AuthMode == "" {
		b.AuthMode = "manual_only"
	}
	if b.Status == "" {
		b.Status = "active"
	}
	b.SpaceSlug = space
	b.ConfigMeta = sanitizeConfigMeta(b.ConfigMeta)
	metaJSON, _ := json.Marshal(b.ConfigMeta)

	var out SyncBinding
	err := s.withTenantTx(ctx, b.OrgID, space, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var rawMeta []byte
		err := tx.QueryRow(txCtx, `
			INSERT INTO sync_bindings (id, org_id, space_id, space_slug, auth_mode, sync_cursor, last_sync_at, quota_blocked_until, status, config_meta, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, NOW(), NOW())
			ON CONFLICT (space_slug) DO UPDATE SET
				org_id = EXCLUDED.org_id,
				space_id = EXCLUDED.space_id,
				auth_mode = EXCLUDED.auth_mode,
				sync_cursor = EXCLUDED.sync_cursor,
				last_sync_at = COALESCE(EXCLUDED.last_sync_at, sync_bindings.last_sync_at),
				quota_blocked_until = COALESCE(EXCLUDED.quota_blocked_until, sync_bindings.quota_blocked_until),
				status = EXCLUDED.status,
				config_meta = EXCLUDED.config_meta,
				updated_at = NOW()
			WHERE sync_bindings.org_id = $2 AND sync_bindings.space_id = $3
			RETURNING id, org_id, space_id, space_slug, auth_mode, sync_cursor, last_sync_at, quota_blocked_until, status, config_meta, created_at, updated_at
		`, b.ID, scope.OrgID, scope.SpaceID, space, b.AuthMode, b.SyncCursor, b.LastSyncAt, b.QuotaBlockedUntil, b.Status, string(metaJSON)).Scan(
			&out.ID, &out.OrgID, &out.SpaceID, &out.SpaceSlug, &out.AuthMode, &out.SyncCursor,
			&out.LastSyncAt, &out.QuotaBlockedUntil, &out.Status, &rawMeta, &out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return err
		}
		_ = json.Unmarshal(rawMeta, &out.ConfigMeta)
		return nil
	})
	return out, err
}

func (s *PGStore) GetSyncBinding(ctx context.Context, spaceSlug string) (*SyncBinding, error) {
	var out SyncBinding
	err := s.withTenantTx(ctx, "", spaceSlug, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var rawMeta []byte
		err := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, space_slug, auth_mode, sync_cursor, last_sync_at, quota_blocked_until, status, config_meta, created_at, updated_at
			FROM sync_bindings
			WHERE org_id = $1 AND space_id = $2 AND space_slug = $3
		`, scope.OrgID, scope.SpaceID, scope.SpaceID).Scan(
			&out.ID, &out.OrgID, &out.SpaceID, &out.SpaceSlug, &out.AuthMode, &out.SyncCursor,
			&out.LastSyncAt, &out.QuotaBlockedUntil, &out.Status, &rawMeta, &out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		_ = json.Unmarshal(rawMeta, &out.ConfigMeta)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PGStore) ListSyncBindings(ctx context.Context) ([]SyncBinding, error) {
	out := make([]SyncBinding, 0)
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, space_slug, auth_mode, sync_cursor, last_sync_at, quota_blocked_until, status, config_meta, created_at, updated_at
			FROM sync_bindings
			WHERE org_id = $1 AND space_id = $2
			ORDER BY space_slug ASC
		`, scope.OrgID, scope.SpaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b SyncBinding
			var rawMeta []byte
			if err := rows.Scan(
				&b.ID, &b.OrgID, &b.SpaceID, &b.SpaceSlug, &b.AuthMode, &b.SyncCursor,
				&b.LastSyncAt, &b.QuotaBlockedUntil, &b.Status, &rawMeta, &b.CreatedAt, &b.UpdatedAt,
			); err != nil {
				return err
			}
			_ = json.Unmarshal(rawMeta, &b.ConfigMeta)
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) SetQuotaBlockedUntil(ctx context.Context, spaceSlug string, until time.Time) error {
	space := strings.TrimSpace(spaceSlug)
	return s.withTenantTx(ctx, "", space, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO sync_bindings (id, org_id, space_id, space_slug, auth_mode, quota_blocked_until, status, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'tmeet_cli', $5, 'quota_blocked', NOW(), NOW())
			ON CONFLICT (space_slug) DO UPDATE SET
				quota_blocked_until = EXCLUDED.quota_blocked_until,
				status = 'quota_blocked',
				updated_at = NOW()
			WHERE sync_bindings.org_id = $2 AND sync_bindings.space_id = $3
		`, newID("bnd"), scope.OrgID, scope.SpaceID, scope.SpaceID, until.UTC())
		return err
	})
}

func scanMeetingImport(row pgx.Row) (*MeetingImportRecord, error) {
	var rec MeetingImportRecord
	var rank int
	var payloadRaw []byte
	err := row.Scan(
		&rec.ID, &rec.OrgID, &rec.SpaceID, &rec.SpaceSlug, &rec.CanonicalKey, &rec.RecordFileID, &rec.SharingID, &rec.MeetingID,
		&rank, &rec.ContentSHA256, &rec.KBExternalRev, &rec.VFSRelPath, &rec.VFSSHA256, &rec.FDBMeetingID,
		&payloadRaw, &rec.CreatedAt, &rec.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.QualityRank = normalizer.SourceQualityRank(rank)
	_ = json.Unmarshal(payloadRaw, &rec.Payload)
	return &rec, nil
}

func (s *PGStore) FindMeetingByAlias(ctx context.Context, spaceSlug, canonicalKey, recordFileID, sharingID string) (*MeetingImportRecord, error) {
	var out *MeetingImportRecord
	err := s.withTenantTx(ctx, "", spaceSlug, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
			       quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
			       payload_jsonb, created_at, updated_at
			FROM meeting_imports
			WHERE org_id = $1 AND space_id = $2
			  AND (
			      ($3 <> '' AND record_file_id = $3)
			      OR ($4 <> '' AND sharing_id = $4)
			      OR ($5 <> '' AND canonical_key = $5)
			  )
			ORDER BY quality_rank DESC, updated_at DESC
			LIMIT 1
		`, scope.OrgID, scope.SpaceID, strings.TrimSpace(recordFileID), strings.TrimSpace(sharingID), strings.TrimSpace(canonicalKey))
		rec, err := scanMeetingImport(row)
		if err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

func (s *PGStore) UpsertMeetingImport(ctx context.Context, spaceSlug string, payload normalizer.CanonicalMeetingPayload, force bool) (UpsertMeetingResult, error) {
	space := strings.TrimSpace(spaceSlug)
	if space == "" {
		space = strings.TrimSpace(payload.SpaceSlug)
	}
	var result UpsertMeetingResult
	err := s.withTenantTx(ctx, "", space, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		if err := normalizer.NormalizePayload(&payload, scope.SpaceID); err != nil {
			return err
		}
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
			       quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
			       payload_jsonb, created_at, updated_at
			FROM meeting_imports
			WHERE org_id = $1 AND space_id = $2
			  AND (
			      ($3 <> '' AND record_file_id = $3)
			      OR ($4 <> '' AND sharing_id = $4)
			      OR ($5 <> '' AND canonical_key = $5)
			  )
			ORDER BY quality_rank DESC, updated_at DESC
			LIMIT 1
		`, scope.OrgID, scope.SpaceID, payload.ExternalIDs.RecordFileID, payload.ExternalIDs.SharingID, payload.DedupeKey)
		existing, err := scanMeetingImport(row)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		var existingPayload *normalizer.CanonicalMeetingPayload
		if existing != nil {
			p := existing.Payload
			existingPayload = &p
		}

		merged, err := normalizer.MergeUpgrade(existingPayload, payload, force)
		if err != nil {
			return err
		}
		payloadJSON, err := json.Marshal(merged.Merged)
		if err != nil {
			return err
		}

		if existing == nil {
			id := newID("mtg")
			insRow := tx.QueryRow(txCtx, `
				INSERT INTO meeting_imports (
					id, org_id, space_id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
					quality_rank, content_sha256, kb_external_rev, fdb_meeting_id, payload_jsonb, created_at, updated_at
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,1,$11,$12::jsonb,NOW(),NOW())
				RETURNING id, org_id, space_id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
				          quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
				          payload_jsonb, created_at, updated_at
			`, id, scope.OrgID, scope.SpaceID, scope.SpaceID, merged.Merged.DedupeKey, merged.Merged.ExternalIDs.RecordFileID,
				merged.Merged.ExternalIDs.SharingID, merged.Merged.ExternalIDs.MeetingID,
				int(merged.Merged.QualityRank), merged.Merged.ContentSHA256, merged.Merged.FDBMeetingID, string(payloadJSON))
			rec, err := scanMeetingImport(insRow)
			if err != nil {
				return err
			}
			result = UpsertMeetingResult{Record: *rec, Action: merged.Action, Changed: true}
			return nil
		}

		if !merged.Changed {
			result = UpsertMeetingResult{Record: *existing, Action: merged.Action, Changed: false}
			return nil
		}

		updRow := tx.QueryRow(txCtx, `
			UPDATE meeting_imports
			SET canonical_key = $4,
			    record_file_id = $5,
			    sharing_id = $6,
			    meeting_id = $7,
			    quality_rank = $8,
			    content_sha256 = $9,
			    kb_external_rev = kb_external_rev + 1,
			    fdb_meeting_id = CASE WHEN $10 <> '' THEN $10 ELSE fdb_meeting_id END,
			    payload_jsonb = $11::jsonb,
			    updated_at = NOW()
			WHERE org_id = $1 AND space_id = $2 AND id = $3
			RETURNING id, org_id, space_id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
			          quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
			          payload_jsonb, created_at, updated_at
		`, scope.OrgID, scope.SpaceID, existing.ID, merged.Merged.DedupeKey, merged.Merged.ExternalIDs.RecordFileID,
			merged.Merged.ExternalIDs.SharingID, merged.Merged.ExternalIDs.MeetingID,
			int(merged.Merged.QualityRank), merged.Merged.ContentSHA256, merged.Merged.FDBMeetingID, string(payloadJSON))
		rec, err := scanMeetingImport(updRow)
		if err != nil {
			return err
		}
		result = UpsertMeetingResult{Record: *rec, Action: merged.Action, Changed: true}
		return nil
	})
	return result, err
}

func (s *PGStore) GetMeetingImport(ctx context.Context, id string) (*MeetingImportRecord, error) {
	var out *MeetingImportRecord
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		row := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
			       quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
			       payload_jsonb, created_at, updated_at
			FROM meeting_imports WHERE org_id = $1 AND space_id = $2 AND id = $3
		`, scope.OrgID, scope.SpaceID, strings.TrimSpace(id))
		rec, err := scanMeetingImport(row)
		if err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

func (s *PGStore) ListMeetingImports(ctx context.Context, filter ListMeetingsFilter) ([]MeetingImportRecord, string, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	offset := 0
	if c := strings.TrimSpace(filter.Cursor); c != "" {
		if v, err := strconv.Atoi(c); err == nil && v >= 0 {
			offset = v
		}
	}
	spaceHint := strings.TrimSpace(filter.SpaceID)
	if spaceHint == "" {
		spaceHint = strings.TrimSpace(filter.SpaceSlug)
	}
	out := make([]MeetingImportRecord, 0, limit)
	nextCursor := ""
	err := s.withTenantTx(ctx, filter.OrgID, spaceHint, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
			       quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
			       payload_jsonb, created_at, updated_at
			FROM meeting_imports
			WHERE org_id = $1 AND space_id = $2
			  AND ($3 = '' OR payload_jsonb::text ILIKE '%' || $3 || '%' OR canonical_key ILIKE '%' || $3 || '%')
			ORDER BY updated_at DESC, id DESC
			LIMIT $4 OFFSET $5
		`, scope.OrgID, scope.SpaceID, strings.TrimSpace(filter.Query), limit+1, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec MeetingImportRecord
			var rank int
			var payloadRaw []byte
			if err := rows.Scan(
				&rec.ID, &rec.OrgID, &rec.SpaceID, &rec.SpaceSlug, &rec.CanonicalKey, &rec.RecordFileID, &rec.SharingID, &rec.MeetingID,
				&rank, &rec.ContentSHA256, &rec.KBExternalRev, &rec.VFSRelPath, &rec.VFSSHA256, &rec.FDBMeetingID,
				&payloadRaw, &rec.CreatedAt, &rec.UpdatedAt,
			); err != nil {
				return err
			}
			rec.QualityRank = normalizer.SourceQualityRank(rank)
			_ = json.Unmarshal(payloadRaw, &rec.Payload)
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out) > limit {
			out = out[:limit]
			nextCursor = strconv.Itoa(offset + limit)
		}
		return nil
	})
	return out, nextCursor, err
}

func (s *PGStore) UpdateMeetingSinkState(ctx context.Context, id, vfsRelPath, vfsSHA256, fdbMeetingID string) error {
	return s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE meeting_imports
			SET vfs_rel_path = CASE WHEN $4 <> '' THEN $4 ELSE vfs_rel_path END,
			    vfs_sha256 = CASE WHEN $5 <> '' THEN $5 ELSE vfs_sha256 END,
			    fdb_meeting_id = CASE WHEN $6 <> '' THEN $6 ELSE fdb_meeting_id END,
			    updated_at = NOW()
			WHERE org_id = $1 AND space_id = $2 AND id = $3
		`, scope.OrgID, scope.SpaceID, strings.TrimSpace(id), strings.TrimSpace(vfsRelPath), strings.TrimSpace(vfsSHA256), strings.TrimSpace(fdbMeetingID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *PGStore) RecordWebhookEvent(ctx context.Context, traceID, eventType string) (bool, error) {
	tid := strings.TrimSpace(traceID)
	if tid == "" {
		return false, fmt.Errorf("%w: trace_id is required", ErrInvalidInput)
	}
	var inserted bool
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			INSERT INTO webhook_events (trace_id, org_id, space_id, event_type, received_at, status)
			VALUES ($1, $2, $3, $4, NOW(), 'received')
			ON CONFLICT (trace_id) DO NOTHING
		`, tid, scope.OrgID, scope.SpaceID, strings.TrimSpace(eventType))
		if err != nil {
			return err
		}
		inserted = tag.RowsAffected() > 0
		return nil
	})
	return inserted, err
}

func (s *PGStore) UpdateWebhookEventStatus(ctx context.Context, traceID, status, errSummary string) error {
	return s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE webhook_events
			SET status = $4, error_summary = $5, processed_at = NOW()
			WHERE org_id = $1 AND space_id = $2 AND trace_id = $3
		`, scope.OrgID, scope.SpaceID, strings.TrimSpace(traceID), strings.TrimSpace(status), strings.TrimSpace(errSummary))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *PGStore) CreateIngestJob(ctx context.Context, job IngestJobRecord) (IngestJobRecord, error) {
	if strings.TrimSpace(job.ID) == "" {
		job.ID = newID("job")
	}
	if job.Status == "" {
		job.Status = "queued"
	}
	spaceHint := strings.TrimSpace(job.SpaceID)
	if spaceHint == "" {
		spaceHint = strings.TrimSpace(job.SpaceSlug)
	}
	var out IngestJobRecord
	err := s.withTenantTx(ctx, job.OrgID, spaceHint, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		return tx.QueryRow(txCtx, `
			INSERT INTO ingest_jobs (id, org_id, space_id, space_slug, channel, status, progress_pct, retry_count, next_run_at, last_error, meeting_import_id, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,NOW(),NOW())
			RETURNING id, org_id, space_id, space_slug, channel, status, progress_pct, retry_count, next_run_at, last_error, meeting_import_id, created_at, updated_at
		`, job.ID, scope.OrgID, scope.SpaceID, scope.SpaceID, job.Channel, job.Status, job.ProgressPct, job.RetryCount, job.NextRunAt, job.LastError, job.MeetingImportID).Scan(
			&out.ID, &out.OrgID, &out.SpaceID, &out.SpaceSlug, &out.Channel, &out.Status, &out.ProgressPct, &out.RetryCount,
			&out.NextRunAt, &out.LastError, &out.MeetingImportID, &out.CreatedAt, &out.UpdatedAt,
		)
	})
	return out, err
}

func (s *PGStore) UpdateIngestJob(ctx context.Context, job IngestJobRecord) error {
	spaceHint := strings.TrimSpace(job.SpaceID)
	if spaceHint == "" {
		spaceHint = strings.TrimSpace(job.SpaceSlug)
	}
	return s.withTenantTx(ctx, job.OrgID, spaceHint, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE ingest_jobs
			SET status = $4, progress_pct = $5, retry_count = $6, next_run_at = $7,
			    last_error = $8, meeting_import_id = $9, updated_at = NOW()
			WHERE org_id = $1 AND space_id = $2 AND id = $3
		`, scope.OrgID, scope.SpaceID, strings.TrimSpace(job.ID), job.Status, job.ProgressPct, job.RetryCount, job.NextRunAt, job.LastError, job.MeetingImportID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *PGStore) GetIngestJob(ctx context.Context, id string) (*IngestJobRecord, error) {
	var out IngestJobRecord
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		err := tx.QueryRow(txCtx, `
			SELECT id, org_id, space_id, space_slug, channel, status, progress_pct, retry_count, next_run_at, last_error, meeting_import_id, created_at, updated_at
			FROM ingest_jobs WHERE org_id = $1 AND space_id = $2 AND id = $3
		`, scope.OrgID, scope.SpaceID, strings.TrimSpace(id)).Scan(
			&out.ID, &out.OrgID, &out.SpaceID, &out.SpaceSlug, &out.Channel, &out.Status, &out.ProgressPct, &out.RetryCount,
			&out.NextRunAt, &out.LastError, &out.MeetingImportID, &out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PGStore) ListIngestJobs(ctx context.Context, spaceSlug string, limit int) ([]IngestJobRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	out := make([]IngestJobRecord, 0, limit)
	err := s.withTenantTx(ctx, "", spaceSlug, func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, space_slug, channel, status, progress_pct, retry_count, next_run_at, last_error, meeting_import_id, created_at, updated_at
			FROM ingest_jobs
			WHERE org_id = $1 AND space_id = $2
			ORDER BY updated_at DESC
			LIMIT $3
		`, scope.OrgID, scope.SpaceID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j IngestJobRecord
			if err := rows.Scan(
				&j.ID, &j.OrgID, &j.SpaceID, &j.SpaceSlug, &j.Channel, &j.Status, &j.ProgressPct, &j.RetryCount,
				&j.NextRunAt, &j.LastError, &j.MeetingImportID, &j.CreatedAt, &j.UpdatedAt,
			); err != nil {
				return err
			}
			out = append(out, j)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) InitUploadSession(_ context.Context, spaceSlug, filename string, totalChunks int, totalBytes int64, consent normalizer.ConsentMeta) (UploadSession, error) {
	return s.uploads.Init(spaceSlug, filename, totalChunks, totalBytes, consent)
}

func (s *PGStore) PutUploadChunk(_ context.Context, uploadID string, chunkIndex int, data []byte) (UploadSession, error) {
	return s.uploads.Put(uploadID, chunkIndex, data)
}

func (s *PGStore) CompleteUploadSession(_ context.Context, uploadID string) (UploadSession, []byte, error) {
	return s.uploads.Complete(uploadID)
}

func (s *PGStore) AbortUploadSession(_ context.Context, uploadID string) error {
	return s.uploads.Abort(uploadID)
}
