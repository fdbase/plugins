package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/internal/appstorekit"
)

type memorySnapshot struct {
	Bindings map[string]SyncBinding         `json:"bindings"`
	Meetings map[string]MeetingImportRecord `json:"meetings"`
	Webhooks map[string]WebhookEventRecord  `json:"webhooks"`
	Jobs     map[string]IngestJobRecord     `json:"jobs"`
}

// MemoryStore is an in-memory Store with optional atomic JSON file persistence.
type MemoryStore struct {
	mu       sync.RWMutex
	jsonPath string
	bindings map[string]SyncBinding         // keyed by space_slug
	meetings map[string]MeetingImportRecord // keyed by id
	webhooks map[string]WebhookEventRecord  // keyed by trace_id
	jobs     map[string]IngestJobRecord     // keyed by id
	uploads  *uploadBuffer
}

var _ Store = (*MemoryStore)(nil)

// NewMemoryStore initializes a memory-backed Store. If jsonPath is non-empty,
// existing state is loaded and subsequent mutations are persisted atomically.
func NewMemoryStore(jsonPath string) (*MemoryStore, error) {
	s := &MemoryStore{
		jsonPath: strings.TrimSpace(jsonPath),
		bindings: make(map[string]SyncBinding),
		meetings: make(map[string]MeetingImportRecord),
		webhooks: make(map[string]WebhookEventRecord),
		jobs:     make(map[string]IngestJobRecord),
		uploads:  newUploadBuffer(),
	}
	if s.jsonPath != "" {
		if raw, err := os.ReadFile(s.jsonPath); err == nil && len(raw) > 0 {
			var snap memorySnapshot
			if err := json.Unmarshal(raw, &snap); err != nil {
				return nil, fmt.Errorf("load memory store json: %w", err)
			}
			if snap.Bindings != nil {
				s.bindings = snap.Bindings
			}
			if snap.Meetings != nil {
				s.meetings = snap.Meetings
			}
			if snap.Webhooks != nil {
				s.webhooks = snap.Webhooks
			}
			if snap.Jobs != nil {
				s.jobs = snap.Jobs
			}
		} else if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("read memory store json: %w", err)
		}
	}
	return s, nil
}

func (s *MemoryStore) Mode() string {
	if s.jsonPath != "" {
		return StorageModeJSON
	}
	return StorageModeMemory
}

func (s *MemoryStore) Close() {}

func (s *MemoryStore) persistLocked() error {
	if s.jsonPath == "" {
		return nil
	}
	snap := memorySnapshot{
		Bindings: s.bindings,
		Meetings: s.meetings,
		Webhooks: s.webhooks,
		Jobs:     s.jobs,
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.jsonPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp := s.jsonPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.jsonPath)
}

func memTenantFromCtx(ctx context.Context, orgHint, spaceHint string) (string, string) {
	org := strings.TrimSpace(orgHint)
	space := strings.TrimSpace(spaceHint)
	if scope, ok := appstorekit.TenantFromContext(ctx); ok {
		if org == "" {
			org = scope.OrgID
		}
		if space == "" {
			space = scope.SpaceID
		}
	}
	return org, space
}

func (s *MemoryStore) UpsertSyncBinding(ctx context.Context, b SyncBinding) (SyncBinding, error) {
	org, space := memTenantFromCtx(ctx, b.OrgID, firstNonEmptyStr(b.SpaceSlug, b.SpaceID))
	if space == "" {
		return SyncBinding{}, fmt.Errorf("%w: space_slug is required", ErrInvalidInput)
	}
	b.OrgID = org
	b.SpaceID = space
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	key := bindingKey(org, space)
	existing, exists := s.bindings[key]
	if !exists && org != "" {
		existing, exists = s.bindings[space]
	}
	if exists {
		if b.ID == "" {
			b.ID = existing.ID
		}
		if b.CreatedAt.IsZero() {
			b.CreatedAt = existing.CreatedAt
		}
		if b.QuotaBlockedUntil == nil {
			b.QuotaBlockedUntil = existing.QuotaBlockedUntil
		}
	} else {
		if b.ID == "" {
			b.ID = newID("bnd")
		}
		b.CreatedAt = now
	}
	b.SpaceSlug = space
	if b.AuthMode == "" {
		b.AuthMode = "manual_only"
	}
	if b.Status == "" {
		b.Status = "active"
	}
	b.ConfigMeta = sanitizeConfigMeta(b.ConfigMeta)
	b.UpdatedAt = now
	s.bindings[key] = b
	if err := s.persistLocked(); err != nil {
		return SyncBinding{}, err
	}
	return b, nil
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func bindingKey(orgID, spaceSlug string) string {
	if orgID != "" {
		return orgID + "::" + spaceSlug
	}
	return spaceSlug
}

func (s *MemoryStore) GetSyncBinding(ctx context.Context, spaceSlug string) (*SyncBinding, error) {
	org, space := memTenantFromCtx(ctx, "", spaceSlug)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if org != "" {
		if b, ok := s.bindings[bindingKey(org, space)]; ok {
			cp := b
			return &cp, nil
		}
		return nil, ErrNotFound
	}
	b, ok := s.bindings[space]
	if !ok {
		return nil, ErrNotFound
	}
	cp := b
	return &cp, nil
}

func (s *MemoryStore) ListSyncBindings(ctx context.Context) ([]SyncBinding, error) {
	org, space := memTenantFromCtx(ctx, "", "")
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SyncBinding, 0, len(s.bindings))
	for _, b := range s.bindings {
		if org != "" && b.OrgID != org {
			continue
		}
		if space != "" && b.SpaceSlug != space && b.SpaceID != space {
			continue
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SpaceSlug < out[j].SpaceSlug })
	return out, nil
}

func (s *MemoryStore) SetQuotaBlockedUntil(ctx context.Context, spaceSlug string, until time.Time) error {
	org, space := memTenantFromCtx(ctx, "", spaceSlug)
	if space == "" {
		space = "default"
	}
	now := time.Now().UTC()
	u := until.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	key := bindingKey(org, space)
	b, ok := s.bindings[key]
	if !ok {
		b = SyncBinding{
			ID:        newID("bnd"),
			OrgID:     org,
			SpaceID:   space,
			SpaceSlug: space,
			AuthMode:  "tmeet_cli",
			CreatedAt: now,
		}
	}
	b.QuotaBlockedUntil = &u
	b.Status = "quota_blocked"
	b.UpdatedAt = now
	s.bindings[key] = b
	return s.persistLocked()
}

func (s *MemoryStore) findAliasLocked(orgID, spaceSlug, canonicalKey, recordFileID, sharingID string) *MeetingImportRecord {
	org := strings.TrimSpace(orgID)
	space := strings.TrimSpace(spaceSlug)
	ck := strings.TrimSpace(canonicalKey)
	rf := strings.TrimSpace(recordFileID)
	sh := strings.TrimSpace(sharingID)
	for _, rec := range s.meetings {
		if org != "" && rec.OrgID != org {
			continue
		}
		if space != "" && rec.SpaceSlug != space {
			continue
		}
		if rf != "" && rec.RecordFileID == rf {
			cp := rec
			return &cp
		}
		if sh != "" && rec.SharingID == sh {
			cp := rec
			return &cp
		}
		if ck != "" && rec.CanonicalKey == ck {
			cp := rec
			return &cp
		}
	}
	return nil
}

func (s *MemoryStore) FindMeetingByAlias(ctx context.Context, spaceSlug, canonicalKey, recordFileID, sharingID string) (*MeetingImportRecord, error) {
	org, space := memTenantFromCtx(ctx, "", spaceSlug)
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec := s.findAliasLocked(org, space, canonicalKey, recordFileID, sharingID)
	if rec == nil {
		return nil, ErrNotFound
	}
	return rec, nil
}

func (s *MemoryStore) UpsertMeetingImport(ctx context.Context, spaceSlug string, payload normalizer.CanonicalMeetingPayload, force bool) (UpsertMeetingResult, error) {
	org, space := memTenantFromCtx(ctx, "", firstNonEmptyStr(spaceSlug, payload.SpaceSlug))
	if space == "" {
		space = "default"
	}
	if err := normalizer.NormalizePayload(&payload, space); err != nil {
		return UpsertMeetingResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existing := s.findAliasLocked(org, space, payload.DedupeKey, payload.ExternalIDs.RecordFileID, payload.ExternalIDs.SharingID)
	var existingPayload *normalizer.CanonicalMeetingPayload
	if existing != nil {
		p := existing.Payload
		existingPayload = &p
	}

	merged, err := normalizer.MergeUpgrade(existingPayload, payload, force)
	if err != nil {
		return UpsertMeetingResult{}, err
	}

	now := time.Now().UTC()
	if existing == nil {
		rec := MeetingImportRecord{
			ID:            newID("mtg"),
			OrgID:         org,
			SpaceID:       space,
			SpaceSlug:     space,
			CanonicalKey:  merged.Merged.DedupeKey,
			RecordFileID:  merged.Merged.ExternalIDs.RecordFileID,
			SharingID:     merged.Merged.ExternalIDs.SharingID,
			MeetingID:     merged.Merged.ExternalIDs.MeetingID,
			QualityRank:   merged.Merged.QualityRank,
			ContentSHA256: merged.Merged.ContentSHA256,
			KBExternalRev: 1,
			FDBMeetingID:  merged.Merged.FDBMeetingID,
			Payload:       merged.Merged,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		s.meetings[rec.ID] = rec
		if err := s.persistLocked(); err != nil {
			return UpsertMeetingResult{}, err
		}
		return UpsertMeetingResult{Record: rec, Action: merged.Action, Changed: true}, nil
	}

	rec := *existing
	if merged.Changed {
		rec.CanonicalKey = merged.Merged.DedupeKey
		rec.RecordFileID = merged.Merged.ExternalIDs.RecordFileID
		rec.SharingID = merged.Merged.ExternalIDs.SharingID
		rec.MeetingID = merged.Merged.ExternalIDs.MeetingID
		rec.QualityRank = merged.Merged.QualityRank
		rec.ContentSHA256 = merged.Merged.ContentSHA256
		rec.KBExternalRev++
		if merged.Merged.FDBMeetingID != "" {
			rec.FDBMeetingID = merged.Merged.FDBMeetingID
		}
		rec.Payload = merged.Merged
		rec.UpdatedAt = now
		s.meetings[rec.ID] = rec
		if err := s.persistLocked(); err != nil {
			return UpsertMeetingResult{}, err
		}
	}
	return UpsertMeetingResult{Record: rec, Action: merged.Action, Changed: merged.Changed}, nil
}

func (s *MemoryStore) GetMeetingImport(ctx context.Context, id string) (*MeetingImportRecord, error) {
	org, space := memTenantFromCtx(ctx, "", "")
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.meetings[strings.TrimSpace(id)]
	if !ok {
		return nil, ErrNotFound
	}
	if org != "" && rec.OrgID != org {
		return nil, ErrNotFound
	}
	if space != "" && rec.SpaceSlug != space && rec.SpaceID != space {
		return nil, ErrNotFound
	}
	cp := rec
	return &cp, nil
}

func (s *MemoryStore) ListMeetingImports(ctx context.Context, filter ListMeetingsFilter) ([]MeetingImportRecord, string, error) {
	org, space := memTenantFromCtx(ctx, filter.OrgID, firstNonEmptyStr(filter.SpaceID, filter.SpaceSlug))
	s.mu.RLock()
	defer s.mu.RUnlock()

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
	query := strings.ToLower(strings.TrimSpace(filter.Query))

	all := make([]MeetingImportRecord, 0, len(s.meetings))
	for _, rec := range s.meetings {
		if org != "" && rec.OrgID != org {
			continue
		}
		if space != "" && rec.SpaceSlug != space && rec.SpaceID != space {
			continue
		}
		if query != "" && !matchesMeetingQuery(rec, query) {
			continue
		}
		all = append(all, rec)
	}

	sort.Slice(all, func(i, j int) bool {
		if !all[i].UpdatedAt.Equal(all[j].UpdatedAt) {
			return all[i].UpdatedAt.After(all[j].UpdatedAt)
		}
		return all[i].ID > all[j].ID
	})

	if offset >= len(all) {
		return []MeetingImportRecord{}, "", nil
	}
	end := offset + limit
	nextCursor := ""
	if end < len(all) {
		nextCursor = strconv.Itoa(end)
	} else {
		end = len(all)
	}
	return all[offset:end], nextCursor, nil
}

func matchesMeetingQuery(rec MeetingImportRecord, lowerQuery string) bool {
	if strings.Contains(strings.ToLower(rec.Payload.Title), lowerQuery) ||
		strings.Contains(strings.ToLower(rec.CanonicalKey), lowerQuery) ||
		strings.Contains(strings.ToLower(rec.RecordFileID), lowerQuery) ||
		strings.Contains(strings.ToLower(rec.SharingID), lowerQuery) {
		return true
	}
	if rec.Payload.AISummary != nil && strings.Contains(strings.ToLower(rec.Payload.AISummary.Overview), lowerQuery) {
		return true
	}
	for _, seg := range rec.Payload.Segments {
		if strings.Contains(strings.ToLower(seg.Text), lowerQuery) ||
			strings.Contains(strings.ToLower(seg.SpeakerName), lowerQuery) {
			return true
		}
	}
	return false
}

func (s *MemoryStore) UpdateMeetingSinkState(_ context.Context, id, vfsRelPath, vfsSHA256, fdbMeetingID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.meetings[strings.TrimSpace(id)]
	if !ok {
		return ErrNotFound
	}
	if strings.TrimSpace(vfsRelPath) != "" {
		rec.VFSRelPath = strings.TrimSpace(vfsRelPath)
	}
	if strings.TrimSpace(vfsSHA256) != "" {
		rec.VFSSHA256 = strings.TrimSpace(vfsSHA256)
	}
	if strings.TrimSpace(fdbMeetingID) != "" {
		rec.FDBMeetingID = strings.TrimSpace(fdbMeetingID)
		rec.Payload.FDBMeetingID = rec.FDBMeetingID
	}
	rec.UpdatedAt = time.Now().UTC()
	s.meetings[rec.ID] = rec
	return s.persistLocked()
}

func (s *MemoryStore) RecordWebhookEvent(_ context.Context, traceID, eventType string) (bool, error) {
	tid := strings.TrimSpace(traceID)
	if tid == "" {
		return false, fmt.Errorf("%w: trace_id is required", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.webhooks[tid]; exists {
		return false, nil
	}
	s.webhooks[tid] = WebhookEventRecord{
		TraceID:    tid,
		EventType:  strings.TrimSpace(eventType),
		ReceivedAt: time.Now().UTC(),
		Status:     "received",
	}
	if err := s.persistLocked(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *MemoryStore) UpdateWebhookEventStatus(_ context.Context, traceID, status, errSummary string) error {
	tid := strings.TrimSpace(traceID)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.webhooks[tid]
	if !ok {
		return ErrNotFound
	}
	now := time.Now().UTC()
	rec.Status = strings.TrimSpace(status)
	rec.ErrorSummary = strings.TrimSpace(errSummary)
	rec.ProcessedAt = &now
	s.webhooks[tid] = rec
	return s.persistLocked()
}

func (s *MemoryStore) CreateIngestJob(ctx context.Context, job IngestJobRecord) (IngestJobRecord, error) {
	org, space := memTenantFromCtx(ctx, job.OrgID, firstNonEmptyStr(job.SpaceID, job.SpaceSlug))
	job.OrgID = org
	if space != "" {
		job.SpaceID = space
		job.SpaceSlug = space
	}
	now := time.Now().UTC()
	if strings.TrimSpace(job.ID) == "" {
		job.ID = newID("job")
	}
	if job.Status == "" {
		job.Status = "queued"
	}
	job.CreatedAt = now
	job.UpdatedAt = now
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[job.ID] = job
	if err := s.persistLocked(); err != nil {
		return IngestJobRecord{}, err
	}
	return job, nil
}

func (s *MemoryStore) UpdateIngestJob(_ context.Context, job IngestJobRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.jobs[strings.TrimSpace(job.ID)]
	if !ok {
		return ErrNotFound
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = existing.CreatedAt
	}
	job.UpdatedAt = time.Now().UTC()
	s.jobs[job.ID] = job
	return s.persistLocked()
}

func (s *MemoryStore) GetIngestJob(_ context.Context, id string) (*IngestJobRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j, ok := s.jobs[strings.TrimSpace(id)]
	if !ok {
		return nil, ErrNotFound
	}
	cp := j
	return &cp, nil
}

func (s *MemoryStore) ListIngestJobs(ctx context.Context, spaceSlug string, limit int) ([]IngestJobRecord, error) {
	org, space := memTenantFromCtx(ctx, "", spaceSlug)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	out := make([]IngestJobRecord, 0, len(s.jobs))
	for _, j := range s.jobs {
		if org != "" && j.OrgID != org {
			continue
		}
		if space != "" && j.SpaceSlug != space && j.SpaceID != space {
			continue
		}
		out = append(out, j)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemoryStore) InitUploadSession(_ context.Context, spaceSlug, filename string, totalChunks int, totalBytes int64, consent normalizer.ConsentMeta) (UploadSession, error) {
	return s.uploads.Init(spaceSlug, filename, totalChunks, totalBytes, consent)
}

func (s *MemoryStore) PutUploadChunk(_ context.Context, uploadID string, chunkIndex int, data []byte) (UploadSession, error) {
	return s.uploads.Put(uploadID, chunkIndex, data)
}

func (s *MemoryStore) CompleteUploadSession(_ context.Context, uploadID string) (UploadSession, []byte, error) {
	return s.uploads.Complete(uploadID)
}

func (s *MemoryStore) AbortUploadSession(_ context.Context, uploadID string) error {
	return s.uploads.Abort(uploadID)
}
