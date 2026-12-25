package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// ERPStore abstracts persistence for ext-erp-sync across isolated PG17 (`app_erp_sync`) and in-memory fallback.
type ERPStore interface {
	StorageMode() string
	Close()

	UpsertConnection(ctx context.Context, conn *ERPConnection, creds *ConnectionCredentials) (*ERPConnection, error)
	GetConnection(ctx context.Context, connectionID string) (*ERPConnection, ConnectionCredentials, error)
	ListConnections(ctx context.Context) ([]ERPConnection, error)
	DeleteConnection(ctx context.Context, connectionID string) error
	UpdateConnectionTestStatus(ctx context.Context, connectionID, status, msg string, testedAt time.Time) error

	GetCursor(ctx context.Context, connectionID, entityType string) (*SyncCursor, error)
	GetRecordByExternalID(ctx context.Context, connectionID, entityType, externalID string) (*SyncedRecord, error)
	GetRecordByID(ctx context.Context, recordID string) (*SyncedRecord, error)

	// CommitSyncBatch persists the sync run audit log.
	// When run.DryRun is true, it MUST NOT mutate erp_records or erp_cursors.
	CommitSyncBatch(ctx context.Context, run *SyncRunReport, upserts []*SyncedRecord, nextCursor *SyncCursor) error

	ListSyncRuns(ctx context.Context, connectionID string, limit int) ([]SyncRunReport, error)
	GetSyncRun(ctx context.Context, runID string) (*SyncRunReport, error)
	ListRecords(ctx context.Context, filter ListRecordsFilter) ([]SyncedRecord, error)
	ResolveConflict(ctx context.Context, recordID, resolution, resolvedBy, note string, now time.Time) (*SyncedRecord, error)
	MarkRecordLocalModified(ctx context.Context, recordID string, payloadPatch map[string]any, amountCents *int64, now time.Time) (*SyncedRecord, error)
	Summary(ctx context.Context) (ERPSummary, error)
}

func generateID(prefix string) string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(buf[:]))
}

func cloneConnection(in *ERPConnection) *ERPConnection {
	if in == nil {
		return nil
	}
	cp := *in
	cp.FieldMapping = cloneStringMap(in.FieldMapping)
	if in.LastTestedAt != nil {
		t := *in.LastTestedAt
		cp.LastTestedAt = &t
	}
	if len(in.Cursors) > 0 {
		cp.Cursors = make([]SyncCursor, len(in.Cursors))
		for i, c := range in.Cursors {
			cp.Cursors[i] = cloneCursor(c)
		}
	}
	return &cp
}

func cloneCursor(in SyncCursor) SyncCursor {
	cp := in
	if in.LastSyncedAt != nil {
		t := *in.LastSyncedAt
		cp.LastSyncedAt = &t
	}
	return cp
}

func cloneRecord(in *SyncedRecord) *SyncedRecord {
	if in == nil {
		return nil
	}
	cp := *in
	cp.AmountDisplay = FormatCents(cp.AmountCents)
	cp.Payload = cloneMap(in.Payload)
	cp.ConflictPayload = cloneMap(in.ConflictPayload)
	if in.ConflictDetectedAt != nil {
		t := *in.ConflictDetectedAt
		cp.ConflictDetectedAt = &t
	}
	if in.ResolvedAt != nil {
		t := *in.ResolvedAt
		cp.ResolvedAt = &t
	}
	return &cp
}

func cloneSyncRun(in *SyncRunReport) *SyncRunReport {
	if in == nil {
		return nil
	}
	cp := *in
	if in.SampleDiffs != nil {
		cp.SampleDiffs = make([]DiffSample, len(in.SampleDiffs))
		for i, d := range in.SampleDiffs {
			dCopy := d
			if d.FieldChanges != nil {
				dCopy.FieldChanges = make(map[string]FieldChange, len(d.FieldChanges))
				for k, v := range d.FieldChanges {
					dCopy.FieldChanges[k] = v
				}
			}
			cp.SampleDiffs[i] = dCopy
		}
	} else {
		cp.SampleDiffs = []DiffSample{}
	}
	if in.RowErrors != nil {
		cp.RowErrors = append([]RowError(nil), in.RowErrors...)
	}
	if in.Reconciliation.CurrencyTotals != nil {
		cp.Reconciliation.CurrencyTotals = make(map[string]int64, len(in.Reconciliation.CurrencyTotals))
		for k, v := range in.Reconciliation.CurrencyTotals {
			cp.Reconciliation.CurrencyTotals[k] = v
		}
	}
	return &cp
}

func applyConflictResolutionToRecord(rec *SyncedRecord, resolution, resolvedBy, note string, now time.Time) error {
	if rec.ConflictState != ConflictPending {
		return fmt.Errorf("%w: record %s has no pending conflict", ErrInvalidInput, rec.RecordID)
	}
	switch resolution {
	case ResolutionKeepSource:
		if rec.ConflictPayload != nil {
			rec.Payload = cloneMap(rec.ConflictPayload)
			if name, ok := rec.Payload["name"].(string); ok && name != "" {
				rec.Name = name
			}
			if code, ok := rec.Payload["code"].(string); ok && code != "" {
				rec.Code = code
			}
			if status, ok := rec.Payload["status"].(string); ok && status != "" {
				rec.Status = status
			}
			if cur, ok := rec.Payload["currency"].(string); ok && cur != "" {
				rec.Currency = cur
			}
			if dt, ok := rec.Payload["record_date"].(string); ok && dt != "" {
				rec.RecordDate = dt
			}
			if upd, ok := rec.Payload["source_updated_at"].(string); ok && upd != "" {
				rec.SourceUpdatedAt = upd
			}
			if qty, ok := rec.Payload["quantity"]; ok {
				if parsedQty, err := ParseExactInt64(qty); err == nil {
					rec.Quantity = parsedQty
				}
			}
		}
		rec.AmountCents = rec.ConflictAmountCents
		rec.AmountDisplay = FormatCents(rec.AmountCents)
		if rec.ConflictSHA256 != "" {
			rec.ContentSHA256 = rec.ConflictSHA256
		} else {
			rec.ContentSHA256 = ComputeRecordSHA256(rec)
		}
		rec.LocalModified = false
		rec.ConflictState = ConflictNone
		rec.ConflictReason = ""
		rec.ConflictPayload = nil
		rec.ConflictAmountCents = 0
		rec.ConflictSHA256 = ""
		rec.Version++
	case ResolutionKeepLocal:
		rec.ConflictState = ConflictNone
		rec.ConflictReason = ""
		rec.ConflictPayload = nil
		rec.ConflictAmountCents = 0
		rec.ConflictSHA256 = ""
		rec.LocalModified = false
		rec.ContentSHA256 = ComputeRecordSHA256(rec)
		rec.Version++
	case ResolutionSkip:
		rec.ConflictState = ConflictNone
		rec.ConflictPayload = nil
		rec.ConflictAmountCents = 0
		rec.ConflictSHA256 = ""
		if note != "" {
			rec.ConflictReason = "skipped: " + note
		} else {
			rec.ConflictReason = "skipped"
		}
	default:
		return fmt.Errorf("%w: unsupported resolution %q", ErrInvalidInput, resolution)
	}
	t := now.UTC()
	rec.ResolvedAt = &t
	rec.ResolvedBy = resolvedBy
	rec.Resolution = resolution
	rec.UpdatedAt = t
	return nil
}
