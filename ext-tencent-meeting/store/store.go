package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
)

const (
	// SchemaName is the isolated PostgreSQL 17 schema for ext-tencent-meeting.
	SchemaName = "app_tencent_meeting"

	StorageModeMemory = "memory"
	StorageModeJSON   = "json"
	StorageModePG17   = "pg17"

	// MaxUploadTotalBytes caps a single chunked upload session (256 MiB).
	MaxUploadTotalBytes = 256 << 20
	// MaxUploadChunkBytes caps a single chunk (4 MiB).
	MaxUploadChunkBytes = 4 << 20
	// MaxUploadChunks caps the number of chunks in one upload session.
	MaxUploadChunks = 256
)

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("record not found")
	// ErrInvalidInput is returned when arguments fail validation.
	ErrInvalidInput = errors.New("invalid input")
)

// TableNames lists all 4 tables provisioned inside schema `app_tencent_meeting`.
var TableNames = []string{
	"sync_bindings",
	"meeting_imports",
	"webhook_events",
	"ingest_jobs",
}

// SyncBinding stores Space-level sync metadata, cursor, and 500246 quota circuit breaker state.
// Zero plaintext secrets are stored here.
type SyncBinding struct {
	ID                string         `json:"id"`
	OrgID             string         `json:"org_id"`
	SpaceID           string         `json:"space_id,omitempty"`
	SpaceSlug         string         `json:"space_slug"`
	AuthMode          string         `json:"auth_mode"` // enterprise_aksk | tmeet_cli | manual_only
	SyncCursor        string         `json:"sync_cursor"`
	LastSyncAt        *time.Time     `json:"last_sync_at,omitempty"`
	QuotaBlockedUntil *time.Time     `json:"quota_blocked_until,omitempty"`
	Status            string         `json:"status"` // active | paused | quota_blocked | error
	ConfigMeta        map[string]any `json:"config_meta,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
}

// MeetingImportRecord is the canonical source-of-truth row for an imported Tencent Meeting.
type MeetingImportRecord struct {
	ID            string                             `json:"id"`
	OrgID         string                             `json:"org_id,omitempty"`
	SpaceID       string                             `json:"space_id,omitempty"`
	SpaceSlug     string                             `json:"space_slug"`
	CanonicalKey  string                             `json:"canonical_key"`
	RecordFileID  string                             `json:"record_file_id,omitempty"`
	SharingID     string                             `json:"sharing_id,omitempty"`
	MeetingID     string                             `json:"meeting_id,omitempty"`
	QualityRank   normalizer.SourceQualityRank       `json:"quality_rank"`
	ContentSHA256 string                             `json:"content_sha256"`
	KBExternalRev int64                              `json:"kb_external_rev"`
	VFSRelPath    string                             `json:"vfs_rel_path,omitempty"`
	VFSSHA256     string                             `json:"vfs_sha256,omitempty"`
	FDBMeetingID  string                             `json:"fdb_meeting_id,omitempty"`
	Payload       normalizer.CanonicalMeetingPayload `json:"payload"`
	CreatedAt     time.Time                          `json:"created_at"`
	UpdatedAt     time.Time                          `json:"updated_at"`
}

// WebhookEventRecord tracks Webhook/WSS trace_id deduplication.
type WebhookEventRecord struct {
	OrgID        string     `json:"org_id,omitempty"`
	SpaceID      string     `json:"space_id,omitempty"`
	TraceID      string     `json:"trace_id"`
	EventType    string     `json:"event_type"`
	ReceivedAt   time.Time  `json:"received_at"`
	ProcessedAt  *time.Time `json:"processed_at,omitempty"`
	Status       string     `json:"status"` // received | processed | failed
	ErrorSummary string     `json:"error_summary,omitempty"`
}

// IngestJobRecord tracks async transcript/audio/sink processing jobs.
type IngestJobRecord struct {
	ID              string     `json:"id"`
	OrgID           string     `json:"org_id,omitempty"`
	SpaceID         string     `json:"space_id,omitempty"`
	SpaceSlug       string     `json:"space_slug"`
	Channel         string     `json:"channel"`
	Status          string     `json:"status"` // queued | running | completed | failed
	ProgressPct     int        `json:"progress_pct"`
	RetryCount      int        `json:"retry_count"`
	NextRunAt       *time.Time `json:"next_run_at,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	MeetingImportID string     `json:"meeting_import_id,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// UploadSession tracks an active chunked file upload (for files > 4 MiB http.invoke cap).
type UploadSession struct {
	ID          string                 `json:"id"`
	SpaceSlug   string                 `json:"space_slug"`
	Filename    string                 `json:"filename"`
	TotalChunks int                    `json:"total_chunks"`
	TotalBytes  int64                  `json:"total_bytes"`
	Consent     normalizer.ConsentMeta `json:"consent"`
	Received    map[int]int            `json:"received_chunks"`
	CreatedAt   time.Time              `json:"created_at"`
	UpdatedAt   time.Time              `json:"updated_at"`
}

// ListMeetingsFilter filters and paginates meeting_imports.
type ListMeetingsFilter struct {
	OrgID     string
	SpaceID   string
	SpaceSlug string
	Cursor    string
	Limit     int
	Query     string
}

// UpsertMeetingResult describes the outcome of UpsertMeetingImport.
type UpsertMeetingResult struct {
	Record  MeetingImportRecord `json:"record"`
	Action  string              `json:"action"` // created | upgraded | patched | noop
	Changed bool                `json:"changed"`
}

// Store defines the persistence contract for ext-tencent-meeting (PG17 + memory/JSON fallback).
type Store interface {
	Mode() string
	Close()

	// Sync bindings
	UpsertSyncBinding(ctx context.Context, b SyncBinding) (SyncBinding, error)
	GetSyncBinding(ctx context.Context, spaceSlug string) (*SyncBinding, error)
	ListSyncBindings(ctx context.Context) ([]SyncBinding, error)
	SetQuotaBlockedUntil(ctx context.Context, spaceSlug string, until time.Time) error

	// Meeting imports (with alias lookup and monotonic upgrade)
	UpsertMeetingImport(ctx context.Context, spaceSlug string, payload normalizer.CanonicalMeetingPayload, force bool) (UpsertMeetingResult, error)
	GetMeetingImport(ctx context.Context, id string) (*MeetingImportRecord, error)
	FindMeetingByAlias(ctx context.Context, spaceSlug, canonicalKey, recordFileID, sharingID string) (*MeetingImportRecord, error)
	ListMeetingImports(ctx context.Context, filter ListMeetingsFilter) ([]MeetingImportRecord, string, error)
	UpdateMeetingSinkState(ctx context.Context, id, vfsRelPath, vfsSHA256, fdbMeetingID string) error

	// Webhook events (trace_id deduplication)
	RecordWebhookEvent(ctx context.Context, traceID, eventType string) (inserted bool, err error)
	UpdateWebhookEventStatus(ctx context.Context, traceID, status, errSummary string) error

	// Ingest jobs
	CreateIngestJob(ctx context.Context, job IngestJobRecord) (IngestJobRecord, error)
	UpdateIngestJob(ctx context.Context, job IngestJobRecord) error
	GetIngestJob(ctx context.Context, id string) (*IngestJobRecord, error)
	ListIngestJobs(ctx context.Context, spaceSlug string, limit int) ([]IngestJobRecord, error)

	// Chunked upload session buffer
	InitUploadSession(ctx context.Context, spaceSlug, filename string, totalChunks int, totalBytes int64, consent normalizer.ConsentMeta) (UploadSession, error)
	PutUploadChunk(ctx context.Context, uploadID string, chunkIndex int, data []byte) (UploadSession, error)
	CompleteUploadSession(ctx context.Context, uploadID string) (UploadSession, []byte, error)
	AbortUploadSession(ctx context.Context, uploadID string) error
}

// Open selects PG17 storage when databaseURL is non-empty, or falls back to
// atomic JSON / in-memory storage when databaseURL is empty.
func Open(ctx context.Context, databaseURL, jsonPath string, migrationSQLs ...string) (Store, error) {
	if strings.TrimSpace(databaseURL) != "" {
		return NewPGStore(ctx, databaseURL, migrationSQLs...)
	}
	return NewMemoryStore(jsonPath)
}

func newID(prefix string) string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	return prefix + "_" + hex.EncodeToString(buf[:])
}

// sanitizeConfigMeta drops any key that looks like a secret to guarantee zero plaintext secrets in DB.
func sanitizeConfigMeta(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		lk := strings.ToLower(strings.TrimSpace(k))
		if strings.Contains(lk, "secret") ||
			strings.Contains(lk, "token") ||
			strings.Contains(lk, "password") ||
			strings.Contains(lk, "passwd") ||
			strings.Contains(lk, "aes_key") ||
			strings.Contains(lk, "api_key") ||
			strings.Contains(lk, "pat") ||
			strings.Contains(lk, "cookie") {
			continue
		}
		out[k] = v
	}
	return out
}

// uploadBuffer manages ephemeral chunked upload sessions in memory (shared by PGStore & MemoryStore).
type uploadBuffer struct {
	mu       sync.Mutex
	sessions map[string]*uploadEntry
}

type uploadEntry struct {
	meta   UploadSession
	chunks map[int][]byte
	bytes  int64
}

func newUploadBuffer() *uploadBuffer {
	return &uploadBuffer{
		sessions: make(map[string]*uploadEntry),
	}
}

func (u *uploadBuffer) Init(spaceSlug, filename string, totalChunks int, totalBytes int64, consent normalizer.ConsentMeta) (UploadSession, error) {
	if strings.TrimSpace(filename) == "" {
		return UploadSession{}, fmt.Errorf("%w: filename is required", ErrInvalidInput)
	}
	if totalChunks <= 0 || totalChunks > MaxUploadChunks {
		return UploadSession{}, fmt.Errorf("%w: total_chunks must be between 1 and %d", ErrInvalidInput, MaxUploadChunks)
	}
	if totalBytes < 0 || totalBytes > MaxUploadTotalBytes {
		return UploadSession{}, fmt.Errorf("%w: total_bytes exceeds limit (%d)", ErrInvalidInput, MaxUploadTotalBytes)
	}
	now := time.Now().UTC()
	sess := UploadSession{
		ID:          newID("upl"),
		SpaceSlug:   strings.TrimSpace(spaceSlug),
		Filename:    strings.TrimSpace(filename),
		TotalChunks: totalChunks,
		TotalBytes:  totalBytes,
		Consent:     consent,
		Received:    make(map[int]int, totalChunks),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	u.mu.Lock()
	u.sessions[sess.ID] = &uploadEntry{
		meta:   sess,
		chunks: make(map[int][]byte, totalChunks),
	}
	u.mu.Unlock()
	return cloneUploadSession(sess), nil
}

func (u *uploadBuffer) Put(uploadID string, chunkIndex int, data []byte) (UploadSession, error) {
	if len(data) > MaxUploadChunkBytes {
		return UploadSession{}, fmt.Errorf("%w: chunk exceeds %d bytes", ErrInvalidInput, MaxUploadChunkBytes)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	entry, ok := u.sessions[strings.TrimSpace(uploadID)]
	if !ok {
		return UploadSession{}, ErrNotFound
	}
	if chunkIndex < 0 || chunkIndex >= entry.meta.TotalChunks {
		return UploadSession{}, fmt.Errorf("%w: chunk_index %d out of range [0,%d)", ErrInvalidInput, chunkIndex, entry.meta.TotalChunks)
	}
	prevLen := int64(len(entry.chunks[chunkIndex]))
	newTotal := entry.bytes - prevLen + int64(len(data))
	if newTotal > MaxUploadTotalBytes {
		return UploadSession{}, fmt.Errorf("%w: accumulated upload size exceeds %d bytes", ErrInvalidInput, MaxUploadTotalBytes)
	}
	cp := append([]byte(nil), data...)
	entry.chunks[chunkIndex] = cp
	entry.bytes = newTotal
	entry.meta.Received[chunkIndex] = len(cp)
	entry.meta.UpdatedAt = time.Now().UTC()
	return cloneUploadSession(entry.meta), nil
}

func (u *uploadBuffer) Complete(uploadID string) (UploadSession, []byte, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	id := strings.TrimSpace(uploadID)
	entry, ok := u.sessions[id]
	if !ok {
		return UploadSession{}, nil, ErrNotFound
	}
	if len(entry.chunks) != entry.meta.TotalChunks {
		return UploadSession{}, nil, fmt.Errorf("%w: received %d of %d chunks", ErrInvalidInput, len(entry.chunks), entry.meta.TotalChunks)
	}
	assembled := make([]byte, 0, entry.bytes)
	for i := 0; i < entry.meta.TotalChunks; i++ {
		chunk, ok := entry.chunks[i]
		if !ok {
			return UploadSession{}, nil, fmt.Errorf("%w: missing chunk %d", ErrInvalidInput, i)
		}
		assembled = append(assembled, chunk...)
	}
	meta := cloneUploadSession(entry.meta)
	delete(u.sessions, id)
	return meta, assembled, nil
}

func (u *uploadBuffer) Abort(uploadID string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.sessions, strings.TrimSpace(uploadID))
	return nil
}

func cloneUploadSession(s UploadSession) UploadSession {
	cp := s
	cp.Received = make(map[int]int, len(s.Received))
	for k, v := range s.Received {
		cp.Received[k] = v
	}
	return cp
}
