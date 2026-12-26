package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/migrations"
	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore provides PostgreSQL 17 persistence strictly pinned to schema app_ext_mail_archive
// (advisory-locked versioned migrations, dynamic monthly PartitionManager, PG17 FORCE RLS
// tenant GUC binding, 24h CAS GC cooldown state machine, and FOR UPDATE SKIP LOCKED sync jobs).
// Zero queries touch schema `public`.
type PGStore struct {
	pool       *pgxpool.Pool
	partitions *PartitionManager
}

type pgPartitionExec struct {
	pool *pgxpool.Pool
}

func (e *pgPartitionExec) CreateMonthlyPartition(ctx context.Context, pr PartitionRange) error {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin partition tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+migrations.SchemaName); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", pr.AdvisoryLockKey()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, pr.PartitionDDL()); err != nil {
		return fmt.Errorf("create partition %s: %w", pr.Name, err)
	}
	return tx.Commit(ctx)
}

// NewPGStore initializes a PG17 store pinned to app_ext_mail_archive.
func NewPGStore(pool *pgxpool.Pool) (*PGStore, error) {
	if pool == nil {
		return nil, errors.New("storage: pgxpool is nil")
	}
	return &PGStore{
		pool:       pool,
		partitions: NewPartitionManager(&pgPartitionExec{pool: pool}),
	}, nil
}

// RunMigrations applies all embedded SQL migrations strictly inside app_ext_mail_archive
// using advisory locking and a versioned schema_migrations ledger, and pre-creates
// the current + next 3 monthly partitions.
func (s *PGStore) RunMigrations(ctx context.Context) error {
	files, err := migrations.Load()
	if err != nil {
		return err
	}
	kitFiles := make([]appstorekit.MigrationFile, 0, len(files))
	for _, f := range files {
		kitFiles = append(kitFiles, appstorekit.MigrationFile{Name: f.Name, SQL: f.SQL})
	}
	if err := appstorekit.RunMigrations(ctx, s.pool, migrations.SchemaName, kitFiles); err != nil {
		return err
	}
	_, err = s.partitions.EnsureWindow(ctx, time.Now().UTC(), DefaultFuturePrecreateMonths)
	return err
}

func resolveMailTenant(ctx context.Context, orgID, spaceID string) (appstorekit.TenantScope, error) {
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
	if scope.SpaceID == "" && scope.OrgID != "" {
		// Org-wide mail archive operations without an explicit space default to org-scoped space marker.
		scope.SpaceID = "org:" + scope.OrgID
	}
	if err := scope.Validate(); err != nil {
		return appstorekit.TenantScope{}, err
	}
	return scope, nil
}

func (s *PGStore) withTenantTx(ctx context.Context, orgID, spaceID string, fn func(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error) error {
	scope, err := resolveMailTenant(ctx, orgID, spaceID)
	if err != nil {
		return err
	}
	return appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		return fn(txCtx, tx, scope)
	})
}

func (s *PGStore) EnsurePartitionForTime(ctx context.Context, ts time.Time) (PartitionRange, error) {
	return s.partitions.EnsureMonth(ctx, ts)
}

func (s *PGStore) EnsurePartitionWindow(ctx context.Context, now time.Time, futureMonths int) ([]PartitionRange, error) {
	return s.partitions.EnsureWindow(ctx, now, futureMonths)
}

func (s *PGStore) EnsuredPartitions() []string {
	return s.partitions.EnsuredPartitions()
}

// DequeueJobSQL returns the canonical PG17 FOR UPDATE SKIP LOCKED dequeue query
// with per-folder single-flight exclusion and explicit org_id/space_id tenant filters.
const DequeueJobSQL = `
WITH next_job AS (
    SELECT j.id
    FROM mail_sync_jobs j
    WHERE j.org_id = $5::uuid
      AND (j.space_id = $6 OR j.space_id = '')
      AND j.status = 'queued'
      AND j.run_after <= $1
      AND j.priority >= $2
      AND (
          j.folder_id IS NULL
          OR NOT EXISTS (
              SELECT 1 FROM mail_sync_jobs r
              WHERE r.org_id = j.org_id
                AND r.folder_id = j.folder_id
                AND r.status = 'running'
                AND r.locked_until > $1
          )
      )
    ORDER BY j.priority DESC, j.run_after ASC, j.id ASC
    LIMIT 1
    FOR UPDATE SKIP LOCKED
)
UPDATE mail_sync_jobs j
SET status = 'running',
    locked_by = $3,
    locked_until = $1 + ($4 * interval '1 millisecond'),
    attempt = j.attempt + 1,
    updated_at = $1
FROM next_job
WHERE j.id = next_job.id AND j.org_id = $5::uuid
RETURNING j.id, j.org_id::text, COALESCE(j.account_id::text, ''), COALESCE(j.folder_id::text, ''),
          j.provider_bucket, j.job_type, j.priority, j.payload_json, COALESCE(j.dedupe_key, ''),
          j.status, j.run_after, j.locked_by, j.locked_until, j.attempt, j.max_attempts,
          j.last_error, j.created_at, j.updated_at
`

// ClaimExpiredGCBlobsSQL returns the canonical 24h cooldown CAS GC claim SQL (FOR UPDATE SKIP LOCKED).
const ClaimExpiredGCBlobsSQL = `
WITH candidates AS (
    SELECT org_id, blob_sha256
    FROM mail_blob_ledger
    WHERE org_id = $1::uuid
      AND (space_id = $5 OR space_id = '')
      AND ref_count = 0
      AND legal_hold_count = 0
      AND gc_state = 'active'
      AND zero_ref_since IS NOT NULL
      AND zero_ref_since <= $2
      AND (retain_until IS NULL OR retain_until <= $3)
    ORDER BY zero_ref_since ASC
    LIMIT $4
    FOR UPDATE SKIP LOCKED
)
UPDATE mail_blob_ledger b
SET gc_state = 'deleting', updated_at = $3
FROM candidates c
WHERE b.org_id = c.org_id AND b.blob_sha256 = c.blob_sha256
RETURNING b.org_id::text, b.blob_sha256, b.blob_key, b.blob_kind, b.size_bytes,
          b.ref_count, b.gc_state, b.zero_ref_since, b.retain_until, b.legal_hold_count,
          b.created_at, b.updated_at
`

// AcquireBlobRef atomically increments ref_count using concurrency-safe INSERT ... ON CONFLICT DO NOTHING
// inside a tenant-scoped RLS transaction, preventing 23505 unique_violation under concurrent workers.
func (s *PGStore) AcquireBlobRef(ctx context.Context, orgID, sha256Hex, blobKey, blobKind string, sizeBytes int64) (bool, error) {
	var needForcePut bool
	err := s.withTenantTx(ctx, orgID, "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			INSERT INTO mail_blob_ledger (org_id, space_id, blob_sha256, blob_key, blob_kind, size_bytes, ref_count, gc_state)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, 1, 'active')
			ON CONFLICT (org_id, blob_sha256) DO NOTHING
		`, scope.OrgID, scope.SpaceID, sha256Hex, blobKey, blobKind, sizeBytes)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			return nil
		}

		var prevState string
		if err := tx.QueryRow(txCtx, `
			SELECT gc_state FROM mail_blob_ledger
			WHERE org_id = $1::uuid AND (space_id = $2 OR space_id = '') AND blob_sha256 = $3
			FOR UPDATE
		`, scope.OrgID, scope.SpaceID, sha256Hex).Scan(&prevState); err != nil {
			return err
		}

		if _, err := tx.Exec(txCtx, `
			UPDATE mail_blob_ledger
			SET ref_count = ref_count + 1, gc_state = 'active', zero_ref_since = NULL, space_id = CASE WHEN space_id = '' THEN $2 ELSE space_id END, updated_at = now()
			WHERE org_id = $1::uuid AND (space_id = $2 OR space_id = '') AND blob_sha256 = $3
		`, scope.OrgID, scope.SpaceID, sha256Hex); err != nil {
			return err
		}
		needForcePut = (prevState == GCStateDeleting)
		return nil
	})
	return needForcePut, err
}

// ReleaseBlobRef decrements ref_count and stamps zero_ref_since when reaching 0.
func (s *PGStore) ReleaseBlobRef(ctx context.Context, orgID, sha256Hex string, now time.Time) error {
	return s.withTenantTx(ctx, orgID, "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE mail_blob_ledger
			SET ref_count = GREATEST(ref_count - 1, 0),
			    zero_ref_since = CASE WHEN GREATEST(ref_count - 1, 0) = 0 THEN COALESCE(zero_ref_since, $4) ELSE zero_ref_since END,
			    updated_at = $4
			WHERE org_id = $1::uuid AND (space_id = $2 OR space_id = '') AND blob_sha256 = $3
		`, scope.OrgID, scope.SpaceID, sha256Hex, now.UTC())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ClaimExpiredBlobsForGC transitions cooldown-elapsed zero-ref blobs to 'deleting'.
func (s *PGStore) ClaimExpiredBlobsForGC(ctx context.Context, orgID string, now time.Time, cooldown time.Duration, limit int) ([]MailBlobLedger, error) {
	if cooldown <= 0 {
		cooldown = DefaultGCCooldown
	}
	if limit <= 0 {
		limit = 100
	}
	cutoff := now.UTC().Add(-cooldown)
	var out []MailBlobLedger
	err := s.withTenantTx(ctx, orgID, "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, ClaimExpiredGCBlobsSQL, scope.OrgID, cutoff, now.UTC(), limit, scope.SpaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b MailBlobLedger
			if err := rows.Scan(
				&b.OrgID, &b.BlobSHA256, &b.BlobKey, &b.BlobKind, &b.SizeBytes,
				&b.RefCount, &b.GCState, &b.ZeroRefSince, &b.RetainUntil, &b.LegalHoldCount,
				&b.CreatedAt, &b.UpdatedAt,
			); err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// FinalizeGCBlob removes the ledger row ONLY if still in 'deleting' with zero refs and zero legal holds.
func (s *PGStore) FinalizeGCBlob(ctx context.Context, orgID, sha256Hex string) (bool, error) {
	var deleted bool
	err := s.withTenantTx(ctx, orgID, "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			DELETE FROM mail_blob_ledger
			WHERE org_id = $1::uuid AND (space_id = $2 OR space_id = '') AND blob_sha256 = $3
			  AND gc_state = 'deleting' AND ref_count = 0 AND legal_hold_count = 0
		`, scope.OrgID, scope.SpaceID, sha256Hex)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected() > 0
		return nil
	})
	return deleted, err
}

// DequeueJob claims the next highest-priority runnable job using FOR UPDATE SKIP LOCKED within tenant RLS scope.
func (s *PGStore) DequeueJob(ctx context.Context, minPriority int16, workerID string, lease time.Duration, now time.Time) (*MailSyncJob, error) {
	if lease <= 0 {
		lease = 120 * time.Second
	}
	var out *MailSyncJob
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		var j MailSyncJob
		err := tx.QueryRow(txCtx, DequeueJobSQL, now.UTC(), minPriority, workerID, lease.Milliseconds(), scope.OrgID, scope.SpaceID).Scan(
			&j.ID, &j.OrgID, &j.AccountID, &j.FolderID,
			&j.ProviderBucket, &j.JobType, &j.Priority, &j.Payload, &j.DedupeKey,
			&j.Status, &j.RunAfter, &j.LockedBy, &j.LockedUntil, &j.Attempt, &j.MaxAttempts,
			&j.LastError, &j.CreatedAt, &j.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &j
		return nil
	})
	return out, err
}

// CompleteJobAndChainNext atomically marks jobID completed and optionally enqueues the next chained cold_backfill slice.
func (s *PGStore) CompleteJobAndChainNext(ctx context.Context, jobID int64, nextSlice *MailSyncJob) error {
	orgHint := ""
	if nextSlice != nil {
		orgHint = nextSlice.OrgID
	}
	return s.withTenantTx(ctx, orgHint, "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		if _, err := tx.Exec(txCtx, `
			UPDATE mail_sync_jobs SET status = 'completed', locked_until = NULL, updated_at = now()
			WHERE id = $1 AND org_id = $2::uuid AND (space_id = $3 OR space_id = '')
		`, jobID, scope.OrgID, scope.SpaceID); err != nil {
			return err
		}
		if nextSlice != nil {
			payload := nextSlice.Payload
			if len(payload) == 0 {
				payload = json.RawMessage(`{}`)
			}
			var dedupe any
			if strings.TrimSpace(nextSlice.DedupeKey) != "" {
				dedupe = strings.TrimSpace(nextSlice.DedupeKey)
			}
			_, err := tx.Exec(txCtx, `
				INSERT INTO mail_sync_jobs (org_id, space_id, account_id, folder_id, provider_bucket, job_type, priority, payload_json, dedupe_key, run_after, max_attempts)
				VALUES ($1::uuid, $2, NULLIF($3,'')::uuid, NULLIF($4,'')::uuid, $5, $6, $7, $8::jsonb, $9, COALESCE($10, now()), GREATEST($11, 1))
				ON CONFLICT DO NOTHING
			`, scope.OrgID, scope.SpaceID, nextSlice.AccountID, nextSlice.FolderID, nextSlice.ProviderBucket, nextSlice.JobType,
				nextSlice.Priority, string(payload), dedupe, nextSlice.RunAfter, nextSlice.MaxAttempts)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// ReclaimExpiredLeases returns stale running jobs to 'queued' or 'dead_letter' within tenant RLS scope.
func (s *PGStore) ReclaimExpiredLeases(ctx context.Context, now time.Time) (int, error) {
	var count int
	err := s.withTenantTx(ctx, "", "", func(txCtx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE mail_sync_jobs
			SET status = CASE WHEN attempt >= max_attempts THEN 'dead_letter' ELSE 'queued' END,
			    run_after = CASE WHEN attempt >= max_attempts THEN run_after ELSE $1 END,
			    locked_until = NULL,
			    updated_at = $1
			WHERE org_id = $2::uuid AND (space_id = $3 OR space_id = '')
			  AND status = 'running' AND locked_until <= $1
		`, now.UTC(), scope.OrgID, scope.SpaceID)
		if err != nil {
			return err
		}
		count = int(tag.RowsAffected())
		return nil
	})
	return count, err
}
