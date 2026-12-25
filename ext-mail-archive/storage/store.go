package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

var (
	ErrNotFound          = errors.New("storage: record not found")
	ErrUnderLegalHold    = errors.New("storage: object under active legal hold (409)")
	ErrInvalidArgument   = errors.New("storage: invalid argument")
	ErrActiveColdSlice   = errors.New("storage: folder already has an active cold_backfill slice")
)

// Store defines the persistence contract for app_ext_mail_archive (implemented by PGStore and MemStore).
type Store interface {
	// Accounts & Folders
	UpsertAccount(ctx context.Context, acc MailAccount) (*MailAccount, error)
	GetAccount(ctx context.Context, orgID, accountID string) (*MailAccount, error)
	UpsertFolder(ctx context.Context, folder MailFolder) (*MailFolder, error)
	ListFolders(ctx context.Context, orgID, accountID string) ([]MailFolder, error)
	UpdateFolderCursor(ctx context.Context, folder MailFolder) error

	// Ingestion, Deduplication, Anti-Spoof Collision, BCC Enrichment & DKIM Upgrade
	IngestMessage(ctx context.Context, in IngestInput) (*IngestResult, error)
	GetMessage(ctx context.Context, orgID, messageID string) (*MailMessage, error)
	GetThread(ctx context.Context, orgID, threadID string) (*MailThread, error)
	ListMessagesByThread(ctx context.Context, orgID, threadID string) ([]MailMessage, error)
	ListBCCSecrets(ctx context.Context, orgID, messageID string) ([]MailBCCSecret, error)
	ListACLPrincipals(ctx context.Context, orgID, messageID string) ([]MailACLPrincipal, error)
	ListMessageRefs(ctx context.Context, orgID, messageID string) ([]MailMessageRef, error)
	ListAttachments(ctx context.Context, orgID, messageID string) ([]MailAttachment, error)
	GetEvidenceReceipt(ctx context.Context, orgID, messageID string) (*MailEvidenceReceipt, error)

	// ACL-scoped Search (zero pg_trgm hard dependency)
	SearchMessages(ctx context.Context, q SearchQuery) ([]MailMessage, error)

	// Dynamic Monthly Partition Management
	EnsurePartitionForTime(ctx context.Context, ts time.Time) (PartitionRange, error)
	EnsurePartitionWindow(ctx context.Context, now time.Time, futureMonths int) ([]PartitionRange, error)
	EnsuredPartitions() []string
	DefaultPartitionRowCount() int

	// 24h CAS GC Cooldown State Machine (TOCTOU-safe)
	AcquireBlobRef(ctx context.Context, orgID, sha256Hex, blobKey, blobKind string, sizeBytes int64) (needForcePut bool, err error)
	ReleaseBlobRef(ctx context.Context, orgID, sha256Hex string, now time.Time) error
	SetBlobLegalHold(ctx context.Context, orgID, sha256Hex string, delta int) error
	ClaimExpiredBlobsForGC(ctx context.Context, orgID string, now time.Time, cooldown time.Duration, limit int) ([]MailBlobLedger, error)
	FinalizeGCBlob(ctx context.Context, orgID, sha256Hex string) (deleted bool, err error)
	GetBlobLedger(ctx context.Context, orgID, sha256Hex string) (*MailBlobLedger, error)

	// PG17 Chained Single-Slice Sync Job Queue (FOR UPDATE SKIP LOCKED)
	EnqueueJob(ctx context.Context, job MailSyncJob) (*MailSyncJob, bool, error)
	DequeueJob(ctx context.Context, minPriority int16, workerID string, lease time.Duration, now time.Time) (*MailSyncJob, error)
	CompleteJobAndChainNext(ctx context.Context, jobID int64, nextSlice *MailSyncJob) error
	FailJob(ctx context.Context, jobID int64, errMsg string, retryAfter time.Time) error
	ReclaimExpiredLeases(ctx context.Context, now time.Time) (int, error)
}

func sha256Hex(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{'|'})
		}
		_, _ = h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}
