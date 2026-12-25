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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 15 * time.Second

// DefaultInitSQL is applied when NewPGStore is called without explicit migration SQL scripts.
const DefaultInitSQL = `
CREATE TABLE IF NOT EXISTS sync_bindings (
    id                  TEXT PRIMARY KEY,
    org_id              TEXT NOT NULL DEFAULT '',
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
CREATE INDEX IF NOT EXISTS idx_meeting_imports_space_updated ON meeting_imports (space_slug, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_meeting_imports_record_file_id ON meeting_imports (space_slug, record_file_id) WHERE record_file_id <> '';
CREATE INDEX IF NOT EXISTS idx_meeting_imports_sharing_id ON meeting_imports (space_slug, sharing_id) WHERE sharing_id <> '';
CREATE TABLE IF NOT EXISTS webhook_events (
    trace_id      TEXT PRIMARY KEY,
    event_type    TEXT NOT NULL DEFAULT '',
    received_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    processed_at  TIMESTAMPTZ,
    status        TEXT NOT NULL DEFAULT 'received',
    error_summary TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_webhook_events_received_at ON webhook_events (received_at DESC);
CREATE TABLE IF NOT EXISTS ingest_jobs (
    id                TEXT PRIMARY KEY,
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
CREATE INDEX IF NOT EXISTS idx_ingest_jobs_space_updated ON ingest_jobs (space_slug, updated_at DESC);
`

// PGStore persists all plugin tables exclusively inside isolated PostgreSQL 17 schema `app_tencent_meeting`.
type PGStore struct {
	pool    *pgxpool.Pool
	uploads *uploadBuffer
}

var _ Store = (*PGStore)(nil)

// NewPGStore connects using FDBASE_PLUGIN_DATABASE_URL, pins `search_path=app_tencent_meeting`,
// and applies idempotent DDL migrations.
func NewPGStore(ctx context.Context, databaseURL string, migrationSQLs ...string) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-tencent-meeting: database URL is empty")
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-tencent-meeting: parse database url: %w", err)
	}
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = SchemaName
	poolCfg.MaxConns = 16
	poolCfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("ext-tencent-meeting: open pgxpool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-tencent-meeting: ping pg17 %s: %w", SchemaName, err)
	}

	sqls := migrationSQLs
	if len(sqls) == 0 {
		sqls = []string{DefaultInitSQL}
	}
	if err := runMigrations(ctx, pool, sqls); err != nil {
		pool.Close()
		return nil, err
	}
	return &PGStore{
		pool:    pool,
		uploads: newUploadBuffer(),
	}, nil
}

func runMigrations(ctx context.Context, pool *pgxpool.Pool, sqls []string) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for migrations: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SET search_path TO "+SchemaName); err != nil {
		return fmt.Errorf("pin search_path to %s: %w", SchemaName, err)
	}
	for idx, stmt := range sqls {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("apply migration #%d: %w", idx+1, err)
		}
	}
	return nil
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

	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()

	var out SyncBinding
	var rawMeta []byte
	err := s.pool.QueryRow(qCtx, `
		INSERT INTO sync_bindings (id, org_id, space_slug, auth_mode, sync_cursor, last_sync_at, quota_blocked_until, status, config_meta, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, NOW(), NOW())
		ON CONFLICT (space_slug) DO UPDATE SET
			org_id = EXCLUDED.org_id,
			auth_mode = EXCLUDED.auth_mode,
			sync_cursor = EXCLUDED.sync_cursor,
			last_sync_at = COALESCE(EXCLUDED.last_sync_at, sync_bindings.last_sync_at),
			quota_blocked_until = COALESCE(EXCLUDED.quota_blocked_until, sync_bindings.quota_blocked_until),
			status = EXCLUDED.status,
			config_meta = EXCLUDED.config_meta,
			updated_at = NOW()
		RETURNING id, org_id, space_slug, auth_mode, sync_cursor, last_sync_at, quota_blocked_until, status, config_meta, created_at, updated_at
	`, b.ID, b.OrgID, b.SpaceSlug, b.AuthMode, b.SyncCursor, b.LastSyncAt, b.QuotaBlockedUntil, b.Status, string(metaJSON)).Scan(
		&out.ID, &out.OrgID, &out.SpaceSlug, &out.AuthMode, &out.SyncCursor,
		&out.LastSyncAt, &out.QuotaBlockedUntil, &out.Status, &rawMeta, &out.CreatedAt, &out.UpdatedAt,
	)
	if err != nil {
		return SyncBinding{}, err
	}
	_ = json.Unmarshal(rawMeta, &out.ConfigMeta)
	return out, nil
}

func (s *PGStore) GetSyncBinding(ctx context.Context, spaceSlug string) (*SyncBinding, error) {
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	var out SyncBinding
	var rawMeta []byte
	err := s.pool.QueryRow(qCtx, `
		SELECT id, org_id, space_slug, auth_mode, sync_cursor, last_sync_at, quota_blocked_until, status, config_meta, created_at, updated_at
		FROM sync_bindings WHERE space_slug = $1
	`, strings.TrimSpace(spaceSlug)).Scan(
		&out.ID, &out.OrgID, &out.SpaceSlug, &out.AuthMode, &out.SyncCursor,
		&out.LastSyncAt, &out.QuotaBlockedUntil, &out.Status, &rawMeta, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(rawMeta, &out.ConfigMeta)
	return &out, nil
}

func (s *PGStore) ListSyncBindings(ctx context.Context) ([]SyncBinding, error) {
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(qCtx, `
		SELECT id, org_id, space_slug, auth_mode, sync_cursor, last_sync_at, quota_blocked_until, status, config_meta, created_at, updated_at
		FROM sync_bindings ORDER BY space_slug ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SyncBinding, 0)
	for rows.Next() {
		var b SyncBinding
		var rawMeta []byte
		if err := rows.Scan(
			&b.ID, &b.OrgID, &b.SpaceSlug, &b.AuthMode, &b.SyncCursor,
			&b.LastSyncAt, &b.QuotaBlockedUntil, &b.Status, &rawMeta, &b.CreatedAt, &b.UpdatedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(rawMeta, &b.ConfigMeta)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *PGStore) SetQuotaBlockedUntil(ctx context.Context, spaceSlug string, until time.Time) error {
	space := strings.TrimSpace(spaceSlug)
	if space == "" {
		space = "default"
	}
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	_, err := s.pool.Exec(qCtx, `
		INSERT INTO sync_bindings (id, space_slug, auth_mode, quota_blocked_until, status, created_at, updated_at)
		VALUES ($1, $2, 'tmeet_cli', $3, 'quota_blocked', NOW(), NOW())
		ON CONFLICT (space_slug) DO UPDATE SET
			quota_blocked_until = EXCLUDED.quota_blocked_until,
			status = 'quota_blocked',
			updated_at = NOW()
	`, newID("bnd"), space, until.UTC())
	return err
}

func scanMeetingImport(row pgx.Row) (*MeetingImportRecord, error) {
	var rec MeetingImportRecord
	var rank int
	var payloadRaw []byte
	err := row.Scan(
		&rec.ID, &rec.SpaceSlug, &rec.CanonicalKey, &rec.RecordFileID, &rec.SharingID, &rec.MeetingID,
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
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	row := s.pool.QueryRow(qCtx, `
		SELECT id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
		       quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
		       payload_jsonb, created_at, updated_at
		FROM meeting_imports
		WHERE ($1 = '' OR space_slug = $1)
		  AND (
		      ($2 <> '' AND record_file_id = $2)
		      OR ($3 <> '' AND sharing_id = $3)
		      OR ($4 <> '' AND canonical_key = $4)
		  )
		ORDER BY quality_rank DESC, updated_at DESC
		LIMIT 1
	`, strings.TrimSpace(spaceSlug), strings.TrimSpace(recordFileID), strings.TrimSpace(sharingID), strings.TrimSpace(canonicalKey))
	return scanMeetingImport(row)
}

func (s *PGStore) UpsertMeetingImport(ctx context.Context, spaceSlug string, payload normalizer.CanonicalMeetingPayload, force bool) (UpsertMeetingResult, error) {
	space := strings.TrimSpace(spaceSlug)
	if space == "" {
		space = strings.TrimSpace(payload.SpaceSlug)
	}
	if space == "" {
		space = "default"
	}
	if err := normalizer.NormalizePayload(&payload, space); err != nil {
		return UpsertMeetingResult{}, err
	}

	existing, err := s.FindMeetingByAlias(ctx, space, payload.DedupeKey, payload.ExternalIDs.RecordFileID, payload.ExternalIDs.SharingID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return UpsertMeetingResult{}, err
	}
	var existingPayload *normalizer.CanonicalMeetingPayload
	if existing != nil {
		p := existing.Payload
		existingPayload = &p
	}

	merged, err := normalizer.MergeUpgrade(existingPayload, payload, force)
	if err != nil {
		return UpsertMeetingResult{}, err
	}

	payloadJSON, err := json.Marshal(merged.Merged)
	if err != nil {
		return UpsertMeetingResult{}, err
	}

	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()

	if existing == nil {
		id := newID("mtg")
		row := s.pool.QueryRow(qCtx, `
			INSERT INTO meeting_imports (
				id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
				quality_rank, content_sha256, kb_external_rev, fdb_meeting_id, payload_jsonb, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,1,$9,$10::jsonb,NOW(),NOW())
			RETURNING id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
			          quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
			          payload_jsonb, created_at, updated_at
		`, id, space, merged.Merged.DedupeKey, merged.Merged.ExternalIDs.RecordFileID,
			merged.Merged.ExternalIDs.SharingID, merged.Merged.ExternalIDs.MeetingID,
			int(merged.Merged.QualityRank), merged.Merged.ContentSHA256, merged.Merged.FDBMeetingID, string(payloadJSON))
		rec, err := scanMeetingImport(row)
		if err != nil {
			return UpsertMeetingResult{}, err
		}
		return UpsertMeetingResult{Record: *rec, Action: merged.Action, Changed: true}, nil
	}

	if !merged.Changed {
		return UpsertMeetingResult{Record: *existing, Action: merged.Action, Changed: false}, nil
	}

	row := s.pool.QueryRow(qCtx, `
		UPDATE meeting_imports
		SET canonical_key = $2,
		    record_file_id = $3,
		    sharing_id = $4,
		    meeting_id = $5,
		    quality_rank = $6,
		    content_sha256 = $7,
		    kb_external_rev = kb_external_rev + 1,
		    fdb_meeting_id = CASE WHEN $8 <> '' THEN $8 ELSE fdb_meeting_id END,
		    payload_jsonb = $9::jsonb,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
		          quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
		          payload_jsonb, created_at, updated_at
	`, existing.ID, merged.Merged.DedupeKey, merged.Merged.ExternalIDs.RecordFileID,
		merged.Merged.ExternalIDs.SharingID, merged.Merged.ExternalIDs.MeetingID,
		int(merged.Merged.QualityRank), merged.Merged.ContentSHA256, merged.Merged.FDBMeetingID, string(payloadJSON))
	rec, err := scanMeetingImport(row)
	if err != nil {
		return UpsertMeetingResult{}, err
	}
	return UpsertMeetingResult{Record: *rec, Action: merged.Action, Changed: true}, nil
}

func (s *PGStore) GetMeetingImport(ctx context.Context, id string) (*MeetingImportRecord, error) {
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	row := s.pool.QueryRow(qCtx, `
		SELECT id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
		       quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
		       payload_jsonb, created_at, updated_at
		FROM meeting_imports WHERE id = $1
	`, strings.TrimSpace(id))
	return scanMeetingImport(row)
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
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()

	rows, err := s.pool.Query(qCtx, `
		SELECT id, space_slug, canonical_key, record_file_id, sharing_id, meeting_id,
		       quality_rank, content_sha256, kb_external_rev, vfs_rel_path, vfs_sha256, fdb_meeting_id,
		       payload_jsonb, created_at, updated_at
		FROM meeting_imports
		WHERE ($1 = '' OR space_slug = $1)
		  AND ($2 = '' OR payload_jsonb::text ILIKE '%' || $2 || '%' OR canonical_key ILIKE '%' || $2 || '%')
		ORDER BY updated_at DESC, id DESC
		LIMIT $3 OFFSET $4
	`, strings.TrimSpace(filter.SpaceSlug), strings.TrimSpace(filter.Query), limit+1, offset)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	out := make([]MeetingImportRecord, 0, limit)
	for rows.Next() {
		var rec MeetingImportRecord
		var rank int
		var payloadRaw []byte
		if err := rows.Scan(
			&rec.ID, &rec.SpaceSlug, &rec.CanonicalKey, &rec.RecordFileID, &rec.SharingID, &rec.MeetingID,
			&rank, &rec.ContentSHA256, &rec.KBExternalRev, &rec.VFSRelPath, &rec.VFSSHA256, &rec.FDBMeetingID,
			&payloadRaw, &rec.CreatedAt, &rec.UpdatedAt,
		); err != nil {
			return nil, "", err
		}
		rec.QualityRank = normalizer.SourceQualityRank(rank)
		_ = json.Unmarshal(payloadRaw, &rec.Payload)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = strconv.Itoa(offset + limit)
	}
	return out, nextCursor, nil
}

func (s *PGStore) UpdateMeetingSinkState(ctx context.Context, id, vfsRelPath, vfsSHA256, fdbMeetingID string) error {
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	tag, err := s.pool.Exec(qCtx, `
		UPDATE meeting_imports
		SET vfs_rel_path = CASE WHEN $2 <> '' THEN $2 ELSE vfs_rel_path END,
		    vfs_sha256 = CASE WHEN $3 <> '' THEN $3 ELSE vfs_sha256 END,
		    fdb_meeting_id = CASE WHEN $4 <> '' THEN $4 ELSE fdb_meeting_id END,
		    updated_at = NOW()
		WHERE id = $1
	`, strings.TrimSpace(id), strings.TrimSpace(vfsRelPath), strings.TrimSpace(vfsSHA256), strings.TrimSpace(fdbMeetingID))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PGStore) RecordWebhookEvent(ctx context.Context, traceID, eventType string) (bool, error) {
	tid := strings.TrimSpace(traceID)
	if tid == "" {
		return false, fmt.Errorf("%w: trace_id is required", ErrInvalidInput)
	}
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	tag, err := s.pool.Exec(qCtx, `
		INSERT INTO webhook_events (trace_id, event_type, received_at, status)
		VALUES ($1, $2, NOW(), 'received')
		ON CONFLICT (trace_id) DO NOTHING
	`, tid, strings.TrimSpace(eventType))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *PGStore) UpdateWebhookEventStatus(ctx context.Context, traceID, status, errSummary string) error {
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	tag, err := s.pool.Exec(qCtx, `
		UPDATE webhook_events
		SET status = $2, error_summary = $3, processed_at = NOW()
		WHERE trace_id = $1
	`, strings.TrimSpace(traceID), strings.TrimSpace(status), strings.TrimSpace(errSummary))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PGStore) CreateIngestJob(ctx context.Context, job IngestJobRecord) (IngestJobRecord, error) {
	if strings.TrimSpace(job.ID) == "" {
		job.ID = newID("job")
	}
	if job.Status == "" {
		job.Status = "queued"
	}
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	var out IngestJobRecord
	err := s.pool.QueryRow(qCtx, `
		INSERT INTO ingest_jobs (id, space_slug, channel, status, progress_pct, retry_count, next_run_at, last_error, meeting_import_id, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NOW(),NOW())
		RETURNING id, space_slug, channel, status, progress_pct, retry_count, next_run_at, last_error, meeting_import_id, created_at, updated_at
	`, job.ID, job.SpaceSlug, job.Channel, job.Status, job.ProgressPct, job.RetryCount, job.NextRunAt, job.LastError, job.MeetingImportID).Scan(
		&out.ID, &out.SpaceSlug, &out.Channel, &out.Status, &out.ProgressPct, &out.RetryCount,
		&out.NextRunAt, &out.LastError, &out.MeetingImportID, &out.CreatedAt, &out.UpdatedAt,
	)
	return out, err
}

func (s *PGStore) UpdateIngestJob(ctx context.Context, job IngestJobRecord) error {
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	tag, err := s.pool.Exec(qCtx, `
		UPDATE ingest_jobs
		SET status = $2, progress_pct = $3, retry_count = $4, next_run_at = $5,
		    last_error = $6, meeting_import_id = $7, updated_at = NOW()
		WHERE id = $1
	`, strings.TrimSpace(job.ID), job.Status, job.ProgressPct, job.RetryCount, job.NextRunAt, job.LastError, job.MeetingImportID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PGStore) GetIngestJob(ctx context.Context, id string) (*IngestJobRecord, error) {
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	var out IngestJobRecord
	err := s.pool.QueryRow(qCtx, `
		SELECT id, space_slug, channel, status, progress_pct, retry_count, next_run_at, last_error, meeting_import_id, created_at, updated_at
		FROM ingest_jobs WHERE id = $1
	`, strings.TrimSpace(id)).Scan(
		&out.ID, &out.SpaceSlug, &out.Channel, &out.Status, &out.ProgressPct, &out.RetryCount,
		&out.NextRunAt, &out.LastError, &out.MeetingImportID, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &out, err
}

func (s *PGStore) ListIngestJobs(ctx context.Context, spaceSlug string, limit int) ([]IngestJobRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	qCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(qCtx, `
		SELECT id, space_slug, channel, status, progress_pct, retry_count, next_run_at, last_error, meeting_import_id, created_at, updated_at
		FROM ingest_jobs
		WHERE ($1 = '' OR space_slug = $1)
		ORDER BY updated_at DESC
		LIMIT $2
	`, strings.TrimSpace(spaceSlug), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]IngestJobRecord, 0, limit)
	for rows.Next() {
		var j IngestJobRecord
		if err := rows.Scan(
			&j.ID, &j.SpaceSlug, &j.Channel, &j.Status, &j.ProgressPct, &j.RetryCount,
			&j.NextRunAt, &j.LastError, &j.MeetingImportID, &j.CreatedAt, &j.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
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
