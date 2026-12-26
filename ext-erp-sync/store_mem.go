package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type erpMemTenantPartition struct {
	connections map[string]*ERPConnection
	encCreds    map[string]string // sealed "enc:v1:..." ciphertext or serialized via SecretBox
	rawCreds    map[string]ConnectionCredentials
	cursors     map[string]*SyncCursor // key: connID + "|" + entityType
	runs        map[string]*SyncRunReport
	records     map[string]*SyncedRecord // key: recordID
	extIndex    map[string]string        // key: connID + "|" + entityType + "|" + externalID -> recordID
}

func newERPMemTenantPartition() *erpMemTenantPartition {
	return &erpMemTenantPartition{
		connections: make(map[string]*ERPConnection),
		encCreds:    make(map[string]string),
		rawCreds:    make(map[string]ConnectionCredentials),
		cursors:     make(map[string]*SyncCursor),
		runs:        make(map[string]*SyncRunReport),
		records:     make(map[string]*SyncedRecord),
		extIndex:    make(map[string]string),
	}
}

// MemStore is a concurrency-safe, tenant-partitioned in-memory ERPStore used when --dev-ephemeral is set.
type MemStore struct {
	mu        sync.RWMutex
	secretBox *appstorekit.SecretBox
	tenants   map[string]*erpMemTenantPartition
}

func NewMemStore() *MemStore {
	return &MemStore{
		tenants: make(map[string]*erpMemTenantPartition),
	}
}

func NewMemStoreWithSecretBox(box *appstorekit.SecretBox) *MemStore {
	return &MemStore{
		secretBox: box,
		tenants:   make(map[string]*erpMemTenantPartition),
	}
}

func (s *MemStore) StorageMode() string { return appstorekit.StorageModeMemory }
func (s *MemStore) Close()              {}

func erpTenantKey(scope appstorekit.TenantScope) string {
	norm := scope.Normalized()
	return norm.OrgID + "\x00" + norm.SpaceID
}

func (s *MemStore) partitionLocked(scope appstorekit.TenantScope) *erpMemTenantPartition {
	k := erpTenantKey(scope)
	p, ok := s.tenants[k]
	if !ok {
		p = newERPMemTenantPartition()
		s.tenants[k] = p
	}
	return p
}

func (s *MemStore) partitionReadLocked(scope appstorekit.TenantScope) *erpMemTenantPartition {
	return s.tenants[erpTenantKey(scope)]
}

func cursorKey(connID, entity string) string {
	return connID + "|" + entity
}

func extRecordKey(connID, entity, extID string) string {
	return connID + "|" + entity + "|" + extID
}

func (s *MemStore) UpsertConnection(ctx context.Context, conn *ERPConnection, creds *ConnectionCredentials) (*ERPConnection, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionLocked(scope)
	cp := cloneConnection(conn)
	if existing, ok := part.connections[cp.ConnectionID]; ok {
		cp.CreatedAt = existing.CreatedAt
		if cp.CreatedBy == "" {
			cp.CreatedBy = existing.CreatedBy
		}
		if creds == nil {
			cp.HasSecret = existing.HasSecret
			cp.SecretMask = existing.SecretMask
		}
	}
	if creds != nil {
		if s.secretBox != nil {
			sealed, sealErr := sealERPCredentials(s.secretBox, *creds)
			if sealErr != nil {
				return nil, sealErr
			}
			part.encCreds[cp.ConnectionID] = sealed
			delete(part.rawCreds, cp.ConnectionID)
		} else {
			part.rawCreds[cp.ConnectionID] = *creds
		}
	}
	part.connections[cp.ConnectionID] = cp
	return s.attachCursorsLocked(part, cloneConnection(cp)), nil
}

func (s *MemStore) GetConnection(ctx context.Context, connectionID string) (*ERPConnection, ConnectionCredentials, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, ConnectionCredentials{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, ConnectionCredentials{}, fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	conn, ok := part.connections[connectionID]
	if !ok {
		return nil, ConnectionCredentials{}, fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	var creds ConnectionCredentials
	if enc := part.encCreds[connectionID]; enc != "" && s.secretBox != nil {
		unsealed, unsealErr := unsealERPCredentials(s.secretBox, enc)
		if unsealErr != nil {
			return nil, ConnectionCredentials{}, unsealErr
		}
		creds = unsealed
	} else {
		creds = part.rawCreds[connectionID]
	}
	return s.attachCursorsLocked(part, cloneConnection(conn)), creds, nil
}

func (s *MemStore) ListConnections(ctx context.Context) ([]ERPConnection, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return []ERPConnection{}, nil
	}
	out := make([]ERPConnection, 0, len(part.connections))
	for _, conn := range part.connections {
		out = append(out, *s.attachCursorsLocked(part, cloneConnection(conn)))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].ConnectionID < out[j].ConnectionID
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

func (s *MemStore) attachCursorsLocked(part *erpMemTenantPartition, conn *ERPConnection) *ERPConnection {
	var curs []SyncCursor
	prefix := conn.ConnectionID + "|"
	for k, c := range part.cursors {
		if strings.HasPrefix(k, prefix) {
			curs = append(curs, cloneCursor(*c))
		}
	}
	sort.Slice(curs, func(i, j int) bool { return curs[i].EntityType < curs[j].EntityType })
	conn.Cursors = curs
	return conn
}

func (s *MemStore) DeleteConnection(ctx context.Context, connectionID string) error {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	if _, ok := part.connections[connectionID]; !ok {
		return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	delete(part.connections, connectionID)
	delete(part.encCreds, connectionID)
	delete(part.rawCreds, connectionID)
	prefix := connectionID + "|"
	for k := range part.cursors {
		if strings.HasPrefix(k, prefix) {
			delete(part.cursors, k)
		}
	}
	for id, run := range part.runs {
		if run.ConnectionID == connectionID {
			delete(part.runs, id)
		}
	}
	for id, rec := range part.records {
		if rec.ConnectionID == connectionID {
			delete(part.extIndex, extRecordKey(rec.ConnectionID, rec.EntityType, rec.ExternalID))
			delete(part.records, id)
		}
	}
	return nil
}

func (s *MemStore) UpdateConnectionTestStatus(ctx context.Context, connectionID, status, msg string, testedAt time.Time) error {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	conn, ok := part.connections[connectionID]
	if !ok {
		return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	t := testedAt.UTC()
	conn.LastTestStatus = status
	conn.LastTestMessage = msg
	conn.LastTestedAt = &t
	conn.UpdatedAt = t
	return nil
}

func (s *MemStore) GetCursor(ctx context.Context, connectionID, entityType string) (*SyncCursor, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, nil
	}
	cur, ok := part.cursors[cursorKey(connectionID, entityType)]
	if !ok {
		return nil, nil
	}
	cp := cloneCursor(*cur)
	return &cp, nil
}

func (s *MemStore) GetRecordByExternalID(ctx context.Context, connectionID, entityType, externalID string) (*SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, nil
	}
	id, ok := part.extIndex[extRecordKey(connectionID, entityType, externalID)]
	if !ok {
		return nil, nil
	}
	rec, ok := part.records[id]
	if !ok {
		return nil, nil
	}
	return cloneRecord(rec), nil
}

func (s *MemStore) GetRecordByID(ctx context.Context, recordID string) (*SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
	}
	rec, ok := part.records[recordID]
	if !ok {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
	}
	return cloneRecord(rec), nil
}

func (s *MemStore) CommitSyncBatch(ctx context.Context, run *SyncRunReport, upserts []*SyncedRecord, nextCursor *SyncCursor) error {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionLocked(scope)
	part.runs[run.RunID] = cloneSyncRun(run)
	if run.DryRun {
		// Mandatory dry-run zero-mutation invariant: NEVER touch erp_records or erp_cursors.
		return nil
	}
	for _, rec := range upserts {
		cp := cloneRecord(rec)
		part.records[cp.RecordID] = cp
		part.extIndex[extRecordKey(cp.ConnectionID, cp.EntityType, cp.ExternalID)] = cp.RecordID
	}
	if nextCursor != nil {
		var total int64
		for _, rec := range part.records {
			if rec.ConnectionID == nextCursor.ConnectionID && rec.EntityType == nextCursor.EntityType {
				total++
			}
		}
		curCopy := cloneCursor(*nextCursor)
		curCopy.RecordsTotal = total
		part.cursors[cursorKey(curCopy.ConnectionID, curCopy.EntityType)] = &curCopy
	}
	return nil
}

func (s *MemStore) ListSyncRuns(ctx context.Context, connectionID string, limit int) ([]SyncRunReport, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 || limit > 200 {
		limit = 50
	}
	part := s.partitionReadLocked(scope)
	if part == nil {
		return []SyncRunReport{}, nil
	}
	out := make([]SyncRunReport, 0, len(part.runs))
	for _, run := range part.runs {
		if connectionID != "" && run.ConnectionID != connectionID {
			continue
		}
		out = append(out, *cloneSyncRun(run))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].RunID > out[j].RunID
		}
		return out[i].StartedAt.After(out[j].StartedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemStore) GetSyncRun(ctx context.Context, runID string) (*SyncRunReport, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, fmt.Errorf("%w: sync run %s", ErrNotFound, runID)
	}
	run, ok := part.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: sync run %s", ErrNotFound, runID)
	}
	return cloneSyncRun(run), nil
}

func (s *MemStore) ListRecords(ctx context.Context, filter ListRecordsFilter) ([]SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	part := s.partitionReadLocked(scope)
	if part == nil {
		return []SyncedRecord{}, nil
	}
	q := strings.ToLower(strings.TrimSpace(filter.Query))
	out := make([]SyncedRecord, 0, len(part.records))
	for _, rec := range part.records {
		if filter.ConnectionID != "" && rec.ConnectionID != filter.ConnectionID {
			continue
		}
		if filter.EntityType != "" && rec.EntityType != filter.EntityType {
			continue
		}
		if filter.ConflictState != "" && rec.ConflictState != filter.ConflictState {
			continue
		}
		if q != "" {
			hay := strings.ToLower(rec.ExternalID + " " + rec.Code + " " + rec.Name + " " + rec.Status)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, *cloneRecord(rec))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].RecordID < out[j].RecordID
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemStore) ResolveConflict(ctx context.Context, recordID, resolution, resolvedBy, note string, now time.Time) (*SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
	}
	rec, ok := part.records[recordID]
	if !ok {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
	}
	if err := applyConflictResolutionToRecord(rec, resolution, resolvedBy, note, now); err != nil {
		return nil, err
	}
	return cloneRecord(rec), nil
}

func (s *MemStore) MarkRecordLocalModified(ctx context.Context, recordID string, payloadPatch map[string]any, amountCents *int64, now time.Time) (*SyncedRecord, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	part := s.partitionReadLocked(scope)
	if part == nil {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
	}
	rec, ok := part.records[recordID]
	if !ok {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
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
	return cloneRecord(rec), nil
}

func (s *MemStore) Summary(ctx context.Context) (ERPSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if scope, ok := appstorekit.TenantFromContext(ctx); ok {
		part := s.partitionReadLocked(scope)
		if part == nil {
			return ERPSummary{}, nil
		}
		return summarizePartition(part), nil
	}
	// Healthcheck aggregate when called without tenant context.
	var sum ERPSummary
	for _, part := range s.tenants {
		ps := summarizePartition(part)
		sum.ConnectionsTotal += ps.ConnectionsTotal
		sum.ActiveRunsTotal += ps.ActiveRunsTotal
		sum.RecordsTotal += ps.RecordsTotal
		sum.ConflictsOpen += ps.ConflictsOpen
		sum.TotalAmountCents += ps.TotalAmountCents
	}
	return sum, nil
}

func summarizePartition(part *erpMemTenantPartition) ERPSummary {
	sum := ERPSummary{
		ConnectionsTotal: len(part.connections),
		ActiveRunsTotal:  len(part.runs),
		RecordsTotal:     len(part.records),
	}
	for _, rec := range part.records {
		sum.TotalAmountCents += rec.AmountCents
		if rec.ConflictState == ConflictPending {
			sum.ConflictsOpen++
		}
	}
	return sum
}
