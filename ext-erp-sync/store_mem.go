package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemStore is a concurrency-safe in-memory ERPStore used when PostgreSQL 17 is not configured.
type MemStore struct {
	mu          sync.RWMutex
	connections map[string]*ERPConnection
	creds       map[string]ConnectionCredentials
	cursors     map[string]*SyncCursor   // key: connID + "|" + entityType
	runs        map[string]*SyncRunReport
	records     map[string]*SyncedRecord // key: recordID
	extIndex    map[string]string        // key: connID + "|" + entityType + "|" + externalID -> recordID
}

func NewMemStore() *MemStore {
	return &MemStore{
		connections: make(map[string]*ERPConnection),
		creds:       make(map[string]ConnectionCredentials),
		cursors:     make(map[string]*SyncCursor),
		runs:        make(map[string]*SyncRunReport),
		records:     make(map[string]*SyncedRecord),
		extIndex:    make(map[string]string),
	}
}

func (s *MemStore) StorageMode() string { return "memory" }
func (s *MemStore) Close()              {}

func cursorKey(connID, entity string) string {
	return connID + "|" + entity
}

func extRecordKey(connID, entity, extID string) string {
	return connID + "|" + entity + "|" + extID
}

func (s *MemStore) UpsertConnection(_ context.Context, conn *ERPConnection, creds *ConnectionCredentials) (*ERPConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cp := cloneConnection(conn)
	if existing, ok := s.connections[cp.ConnectionID]; ok {
		cp.CreatedAt = existing.CreatedAt
		if cp.CreatedBy == "" {
			cp.CreatedBy = existing.CreatedBy
		}
		if creds == nil {
			cp.HasSecret = existing.HasSecret
			cp.SecretMask = existing.SecretMask
		}
	}
	s.connections[cp.ConnectionID] = cp
	if creds != nil {
		s.creds[cp.ConnectionID] = *creds
	}
	return s.attachCursorsLocked(cloneConnection(cp)), nil
}

func (s *MemStore) GetConnection(_ context.Context, connectionID string) (*ERPConnection, ConnectionCredentials, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	conn, ok := s.connections[connectionID]
	if !ok {
		return nil, ConnectionCredentials{}, fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	return s.attachCursorsLocked(cloneConnection(conn)), s.creds[connectionID], nil
}

func (s *MemStore) ListConnections(_ context.Context) ([]ERPConnection, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]ERPConnection, 0, len(s.connections))
	for _, conn := range s.connections {
		out = append(out, *s.attachCursorsLocked(cloneConnection(conn)))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].ConnectionID < out[j].ConnectionID
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

func (s *MemStore) attachCursorsLocked(conn *ERPConnection) *ERPConnection {
	var curs []SyncCursor
	prefix := conn.ConnectionID + "|"
	for k, c := range s.cursors {
		if strings.HasPrefix(k, prefix) {
			curs = append(curs, cloneCursor(*c))
		}
	}
	sort.Slice(curs, func(i, j int) bool { return curs[i].EntityType < curs[j].EntityType })
	conn.Cursors = curs
	return conn
}

func (s *MemStore) DeleteConnection(_ context.Context, connectionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.connections[connectionID]; !ok {
		return fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	delete(s.connections, connectionID)
	delete(s.creds, connectionID)
	prefix := connectionID + "|"
	for k := range s.cursors {
		if strings.HasPrefix(k, prefix) {
			delete(s.cursors, k)
		}
	}
	for id, run := range s.runs {
		if run.ConnectionID == connectionID {
			delete(s.runs, id)
		}
	}
	for id, rec := range s.records {
		if rec.ConnectionID == connectionID {
			delete(s.extIndex, extRecordKey(rec.ConnectionID, rec.EntityType, rec.ExternalID))
			delete(s.records, id)
		}
	}
	return nil
}

func (s *MemStore) UpdateConnectionTestStatus(_ context.Context, connectionID, status, msg string, testedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	conn, ok := s.connections[connectionID]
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

func (s *MemStore) GetCursor(_ context.Context, connectionID, entityType string) (*SyncCursor, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	cur, ok := s.cursors[cursorKey(connectionID, entityType)]
	if !ok {
		return nil, nil
	}
	cp := cloneCursor(*cur)
	return &cp, nil
}

func (s *MemStore) GetRecordByExternalID(_ context.Context, connectionID, entityType, externalID string) (*SyncedRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	id, ok := s.extIndex[extRecordKey(connectionID, entityType, externalID)]
	if !ok {
		return nil, nil
	}
	rec, ok := s.records[id]
	if !ok {
		return nil, nil
	}
	return cloneRecord(rec), nil
}

func (s *MemStore) GetRecordByID(_ context.Context, recordID string) (*SyncedRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[recordID]
	if !ok {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
	}
	return cloneRecord(rec), nil
}

func (s *MemStore) CommitSyncBatch(_ context.Context, run *SyncRunReport, upserts []*SyncedRecord, nextCursor *SyncCursor) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.runs[run.RunID] = cloneSyncRun(run)
	if run.DryRun {
		// Mandatory dry-run zero-mutation invariant: NEVER touch erp_records or erp_cursors.
		return nil
	}
	for _, rec := range upserts {
		cp := cloneRecord(rec)
		s.records[cp.RecordID] = cp
		s.extIndex[extRecordKey(cp.ConnectionID, cp.EntityType, cp.ExternalID)] = cp.RecordID
	}
	if nextCursor != nil {
		// Recompute total records for (connection_id, entity_type).
		var total int64
		for _, rec := range s.records {
			if rec.ConnectionID == nextCursor.ConnectionID && rec.EntityType == nextCursor.EntityType {
				total++
			}
		}
		curCopy := cloneCursor(*nextCursor)
		curCopy.RecordsTotal = total
		s.cursors[cursorKey(curCopy.ConnectionID, curCopy.EntityType)] = &curCopy
	}
	return nil
}

func (s *MemStore) ListSyncRuns(_ context.Context, connectionID string, limit int) ([]SyncRunReport, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := make([]SyncRunReport, 0, len(s.runs))
	for _, run := range s.runs {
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

func (s *MemStore) GetSyncRun(_ context.Context, runID string) (*SyncRunReport, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	run, ok := s.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: sync run %s", ErrNotFound, runID)
	}
	return cloneSyncRun(run), nil
}

func (s *MemStore) ListRecords(_ context.Context, filter ListRecordsFilter) ([]SyncedRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := strings.ToLower(strings.TrimSpace(filter.Query))
	out := make([]SyncedRecord, 0, len(s.records))
	for _, rec := range s.records {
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

func (s *MemStore) ResolveConflict(_ context.Context, recordID, resolution, resolvedBy, note string, now time.Time) (*SyncedRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.records[recordID]
	if !ok {
		return nil, fmt.Errorf("%w: record %s", ErrNotFound, recordID)
	}
	if err := applyConflictResolutionToRecord(rec, resolution, resolvedBy, note, now); err != nil {
		return nil, err
	}
	return cloneRecord(rec), nil
}

func (s *MemStore) MarkRecordLocalModified(_ context.Context, recordID string, payloadPatch map[string]any, amountCents *int64, now time.Time) (*SyncedRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.records[recordID]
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

func (s *MemStore) Summary(_ context.Context) (ERPSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sum := ERPSummary{
		ConnectionsTotal: len(s.connections),
		ActiveRunsTotal:  len(s.runs),
		RecordsTotal:     len(s.records),
	}
	for _, rec := range s.records {
		sum.TotalAmountCents += rec.AmountCents
		if rec.ConflictState == ConflictPending {
			sum.ConflictsOpen++
		}
	}
	return sum, nil
}
