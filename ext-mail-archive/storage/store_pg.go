package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore provides PostgreSQL 17 persistence strictly pinned to schema app_ext_mail_archive
// (migrations, dynamic monthly PartitionManager, 24h CAS GC cooldown state machine, and
// FOR UPDATE SKIP LOCKED chained sync jobs). Zero queries touch schema `public`.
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
// and pre-creates the current + next 3 monthly partitions.
func (s *PGStore) RunMigrations(ctx context.Context) error {
	files, err := migrations.Load()
	if err != nil {
		return err
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration conn: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SET search_path TO "+migrations.SchemaName); err != nil {
		return fmt.Errorf("pin search_path to %s: %w", migrations.SchemaName, err)
	}
	for _, f := range files {
		if _, err := conn.Exec(ctx, f.SQL); err != nil {
			return fmt.Errorf("apply migration %s: %w", f.Name, err)
		}
	}
	_, err = s.partitions.EnsureWindow(ctx, time.Now().UTC(), DefaultFuturePrecreateMonths)
	return err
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
// with per-folder single-flight exclusion (exported for SQL contract verification).
const DequeueJobSQL = `
WITH next_job AS (
    SELECT j.id
    FROM mail_sync_jobs j
    WHERE j.status = 'queued'
      AND j.run_after <= $1
      AND j.priority >= $2
      AND (
          j.folder_id IS NULL
          OR NOT EXISTS (
              SELECT 1 FROM mail_sync_jobs r
              WHERE r.folder_id = j.folder_id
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
WHERE j.id = next_job.id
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
    WHERE ($1 = '' OR org_id = $1::uuid)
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
// before locking an existing row, preventing 23505 unique_violation under concurrent workers and signaling
// needForcePut=true if a concurrent GC had marked the row 'deleting'.
func (s *PGStore) AcquireBlobRef(ctx context.Context, orgID, sha256Hex, blobKey, blobKind string, sizeBytes int64) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		INSERT INTO mail_blob_ledger (org_id, blob_sha256, blob_key, blob_kind, size_bytes, ref_count, gc_state)
		VALUES ($1::uuid, $2, $3, $4, $5, 1, 'active')
		ON CONFLICT (org_id, blob_sha256) DO NOTHING
	`, orgID, sha256Hex, blobKey, blobKind, sizeBytes)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 1 {
		return false, tx.Commit(ctx)
	}

	var prevState string
	if err := tx.QueryRow(ctx, `
		SELECT gc_state FROM mail_blob_ledger
		WHERE org_id = $1::uuid AND blob_sha256 = $2
		FOR UPDATE
	`, orgID, sha256Hex).Scan(&prevState); err != nil {
		return false, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE mail_blob_ledger
		SET ref_count = ref_count + 1, gc_state = 'active', zero_ref_since = NULL, updated_at = now()
		WHERE org_id = $1::uuid AND blob_sha256 = $2
	`, orgID, sha256Hex); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return prevState == GCStateDeleting, nil
}

// ReleaseBlobRef decrements ref_count and stamps zero_ref_since when reaching 0.
func (s *PGStore) ReleaseBlobRef(ctx context.Context, orgID, sha256Hex string, now time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE mail_blob_ledger
		SET ref_count = GREATEST(ref_count - 1, 0),
		    zero_ref_since = CASE WHEN GREATEST(ref_count - 1, 0) = 0 THEN COALESCE(zero_ref_since, $3) ELSE zero_ref_since END,
		    updated_at = $3
		WHERE org_id = $1::uuid AND blob_sha256 = $2
	`, orgID, sha256Hex, now.UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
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
	rows, err := s.pool.Query(ctx, ClaimExpiredGCBlobsSQL, orgID, cutoff, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MailBlobLedger
	for rows.Next() {
		var b MailBlobLedger
		if err := rows.Scan(
			&b.OrgID, &b.BlobSHA256, &b.BlobKey, &b.BlobKind, &b.SizeBytes,
			&b.RefCount, &b.GCState, &b.ZeroRefSince, &b.RetainUntil, &b.LegalHoldCount,
			&b.CreatedAt, &b.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// FinalizeGCBlob removes the ledger row ONLY if still in 'deleting' with zero refs and zero legal holds.
func (s *PGStore) FinalizeGCBlob(ctx context.Context, orgID, sha256Hex string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM mail_blob_ledger
		WHERE org_id = $1::uuid AND blob_sha256 = $2
		  AND gc_state = 'deleting' AND ref_count = 0 AND legal_hold_count = 0
	`, orgID, sha256Hex)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// DequeueJob claims the next highest-priority runnable job using FOR UPDATE SKIP LOCKED.
func (s *PGStore) DequeueJob(ctx context.Context, minPriority int16, workerID string, lease time.Duration, now time.Time) (*MailSyncJob, error) {
	if lease <= 0 {
		lease = 120 * time.Second
	}
	var j MailSyncJob
	err := s.pool.QueryRow(ctx, DequeueJobSQL, now.UTC(), minPriority, workerID, lease.Milliseconds()).Scan(
		&j.ID, &j.OrgID, &j.AccountID, &j.FolderID,
		&j.ProviderBucket, &j.JobType, &j.Priority, &j.Payload, &j.DedupeKey,
		&j.Status, &j.RunAfter, &j.LockedBy, &j.LockedUntil, &j.Attempt, &j.MaxAttempts,
		&j.LastError, &j.CreatedAt, &j.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// CompleteJobAndChainNext atomically marks jobID completed and optionally enqueues the next chained cold_backfill slice.
func (s *PGStore) CompleteJobAndChainNext(ctx context.Context, jobID int64, nextSlice *MailSyncJob) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE mail_sync_jobs SET status = 'completed', locked_until = NULL, updated_at = now()
		WHERE id = $1
	`, jobID); err != nil {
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
		_, err := tx.Exec(ctx, `
			INSERT INTO mail_sync_jobs (org_id, account_id, folder_id, provider_bucket, job_type, priority, payload_json, dedupe_key, run_after, max_attempts)
			VALUES ($1::uuid, NULLIF($2,'')::uuid, NULLIF($3,'')::uuid, $4, $5, $6, $7::jsonb, $8, COALESCE($9, now()), GREATEST($10, 1))
			ON CONFLICT DO NOTHING
		`, nextSlice.OrgID, nextSlice.AccountID, nextSlice.FolderID, nextSlice.ProviderBucket, nextSlice.JobType,
			nextSlice.Priority, string(payload), dedupe, nextSlice.RunAfter, nextSlice.MaxAttempts)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ReclaimExpiredLeases returns stale running jobs to 'queued' or 'dead_letter'.
func (s *PGStore) ReclaimExpiredLeases(ctx context.Context, now time.Time) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE mail_sync_jobs
		SET status = CASE WHEN attempt >= max_attempts THEN 'dead_letter' ELSE 'queued' END,
		    run_after = CASE WHEN attempt >= max_attempts THEN run_after ELSE $1 END,
		    locked_until = NULL,
		    updated_at = $1
		WHERE status = 'running' AND locked_until <= $1
	`, now.UTC())
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}
