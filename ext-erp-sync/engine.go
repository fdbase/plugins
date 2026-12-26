package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

// SyncEngine coordinates connection validation, incremental cursor extraction,
// SHA-256 content diffing, conflict detection, and reconciliation reporting.
type SyncEngine struct {
	store          ERPStore
	adapters       *AdapterRegistry
	secOpts        URLSecurityOptions
	defaultBatch   int
	defaultTimeout int
	defaultCreds   map[string]ConnectionCredentials
	now            func() time.Time
	wireMu         sync.RWMutex
	wire           *wireclient.Client
}

// SetWireClient attaches a live Wire v2 host client for `host.vault.{put,get,delete}`
// credential management and `event.emit` Ontology sync change events.
func (e *SyncEngine) SetWireClient(c *wireclient.Client) {
	e.wireMu.Lock()
	defer e.wireMu.Unlock()
	e.wire = c
}

func (e *SyncEngine) wireClient() *wireclient.Client {
	e.wireMu.RLock()
	defer e.wireMu.RUnlock()
	return e.wire
}

type SyncEngineConfig struct {
	Store          ERPStore
	SecOpts        URLSecurityOptions
	DefaultBatch   int
	DefaultTimeout int
	DefaultCreds   map[string]ConnectionCredentials
	Now            func() time.Time
}

func NewSyncEngine(cfg SyncEngineConfig) *SyncEngine {
	batch := cfg.DefaultBatch
	if batch <= 0 || batch > MaxBatchLimit {
		batch = DefaultBatchLimit
	}
	timeout := cfg.DefaultTimeout
	if timeout <= 0 || timeout > MaxTimeoutSeconds {
		timeout = DefaultTimeoutSeconds
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &SyncEngine{
		store:          cfg.Store,
		adapters:       NewAdapterRegistry(cfg.SecOpts),
		secOpts:        cfg.SecOpts,
		defaultBatch:   batch,
		defaultTimeout: timeout,
		defaultCreds:   cfg.DefaultCreds,
		now:            nowFn,
	}
}

// UpsertConnection validates security, SSRF, and read-only SQL constraints before storing a connection.
func (e *SyncEngine) UpsertConnection(ctx context.Context, in UpsertConnectionInput) (*ERPConnection, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, fmt.Errorf("%w: connection name is required", ErrInvalidInput)
	}
	kind := strings.TrimSpace(strings.ToLower(in.AdapterKind))
	if !IsValidAdapterKind(kind) {
		return nil, fmt.Errorf("%w: unsupported adapter_kind %q", ErrInvalidInput, in.AdapterKind)
	}
	entity := strings.TrimSpace(strings.ToLower(in.DefaultEntity))
	if entity == "" {
		entity = EntityCustomers
	}
	if !IsValidEntityType(entity) {
		return nil, fmt.Errorf("%w: unsupported default_entity %q", ErrInvalidInput, in.DefaultEntity)
	}

	// SSRF & scheme validation for HTTP-based adapters.
	if err := ValidateEndpointURL(kind, in.EndpointURL, e.secOpts); err != nil {
		return nil, err
	}

	// Read-only SQL & DSN validation for PostgreSQL adapter.
	preset := FindMappingPreset(kind, entity)
	sourceObj := strings.TrimSpace(in.SourceViewOrForm)
	if sourceObj == "" {
		sourceObj = preset.SourceObject
	}
	cursorCol := strings.TrimSpace(in.CursorField)
	if cursorCol == "" {
		cursorCol = preset.CursorField
	}
	if kind == AdapterPostgresReadOnly {
		if strings.TrimSpace(in.DSN) != "" {
			if err := ValidatePostgresDSN(in.DSN, e.secOpts); err != nil {
				return nil, err
			}
		}
		if err := ValidateReadOnlySQLConfig(sourceObj, cursorCol, in.FieldMapping); err != nil {
			return nil, err
		}
	}

	connID := strings.TrimSpace(in.ConnectionID)
	if connID == "" {
		connID = generateID("conn")
	}

	// Prevent arbitrary Vault key hijacking/deletion via caller-supplied `secret_ref: "vault:..."`.
	trimmedSecretRef := strings.TrimSpace(in.SecretRef)
	if strings.HasPrefix(strings.ToLower(trimmedSecretRef), erpVaultRefPrefix) {
		canonicalRef := erpVaultRefPrefix + erpVaultKey(connID)
		if trimmedSecretRef != canonicalRef {
			return nil, fmt.Errorf("%w: secret_ref %q cannot reference another connection's host vault key", ErrInvalidInput, trimmedSecretRef)
		}
	}

	rateLimit := in.RateLimitRPM
	if rateLimit <= 0 {
		rateLimit = DefaultRateLimitRPM
	}
	timeout := in.TimeoutSeconds
	if timeout <= 0 {
		timeout = e.defaultTimeout
	}
	if timeout > MaxTimeoutSeconds {
		timeout = MaxTimeoutSeconds
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	var credsPtr *ConnectionCredentials
	if strings.TrimSpace(in.AppSecret) != "" || strings.TrimSpace(in.Password) != "" ||
		strings.TrimSpace(in.Token) != "" || strings.TrimSpace(in.DSN) != "" ||
		strings.TrimSpace(in.AppKey) != "" {
		c := ConnectionCredentials{
			AppKey:    strings.TrimSpace(in.AppKey),
			AppSecret: strings.TrimSpace(in.AppSecret),
			Password:  strings.TrimSpace(in.Password),
			Token:     strings.TrimSpace(in.Token),
			DSN:       strings.TrimSpace(in.DSN),
		}
		credsPtr = &c
	}

	now := e.now().UTC()
	conn := &ERPConnection{
		ConnectionID:     connID,
		Name:             name,
		AdapterKind:      kind,
		EndpointURL:      strings.TrimSpace(in.EndpointURL),
		DatabaseLabel:    strings.TrimSpace(in.DatabaseLabel),
		AccountID:        strings.TrimSpace(in.AccountID),
		Username:         strings.TrimSpace(in.Username),
		SecretRef:        strings.TrimSpace(in.SecretRef),
		DefaultEntity:    entity,
		SourceViewOrForm: sourceObj,
		CursorField:      cursorCol,
		FieldMapping:     cloneStringMap(in.FieldMapping),
		RateLimitRPM:     rateLimit,
		TimeoutSeconds:   timeout,
		Enabled:          enabled,
		LastTestStatus:   "untested",
		CreatedBy:        in.CreatedBy,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if credsPtr != nil && credsPtr.PrimarySecret() != "" {
		conn.HasSecret = true
		conn.SecretMask = MaskSecret(credsPtr.PrimarySecret())
		// Prefer host microkernel Vault (`host.vault.put`) when a live Wire host client is attached;
		// fall back transparently to AES-256-GCM SecretBox in PG/memory when offline.
		if vaultRef, storedInVault := e.storeCredentialsInHostVault(ctx, conn.ConnectionID, *credsPtr); storedInVault {
			conn.SecretRef = vaultRef
			credsPtr = nil
		}
	} else if conn.SecretRef != "" {
		conn.HasSecret = true
		conn.SecretMask = "ref:" + conn.SecretRef
	}

	return e.store.UpsertConnection(ctx, conn, credsPtr)
}

func (e *SyncEngine) resolveCredentials(ctx context.Context, conn *ERPConnection, stored ConnectionCredentials) ConnectionCredentials {
	out := stored
	if out.PrimarySecret() == "" && conn != nil && strings.HasPrefix(conn.SecretRef, erpVaultRefPrefix) {
		if vaultCreds, ok := e.loadCredentialsFromHostVault(ctx, conn); ok {
			out = vaultCreds
		}
	}
	if def, ok := e.defaultCreds[conn.AdapterKind]; ok {
		if out.AppKey == "" {
			out.AppKey = def.AppKey
		}
		if out.AppSecret == "" {
			out.AppSecret = def.AppSecret
		}
		if out.Password == "" {
			out.Password = def.Password
		}
		if out.Token == "" {
			out.Token = def.Token
		}
		if out.DSN == "" {
			out.DSN = def.DSN
		}
	}
	return out
}

// TestConnection runs read-only security, SQL safety, and adapter reachability checks.
func (e *SyncEngine) TestConnection(ctx context.Context, connectionID string) (TestConnectionResult, error) {
	conn, storedCreds, err := e.store.GetConnection(ctx, strings.TrimSpace(connectionID))
	if err != nil {
		return TestConnectionResult{}, err
	}
	adapter, err := e.adapters.Get(conn.AdapterKind)
	if err != nil {
		return TestConnectionResult{}, err
	}
	creds := e.resolveCredentials(ctx, conn, storedCreds)
	res, testErr := adapter.TestConnection(ctx, conn, creds)
	res.Message = ScrubSecrets(res.Message, creds.RawSecretValues()...)

	status := "ok"
	if testErr != nil || !res.OK {
		status = "failed"
	}
	_ = e.store.UpdateConnectionTestStatus(ctx, conn.ConnectionID, status, res.Message, e.now().UTC())
	if testErr != nil {
		return res, fmt.Errorf("%s", ScrubSecrets(testErr.Error(), creds.RawSecretValues()...))
	}
	return res, nil
}

// RunSync executes incremental extraction, exact integer-cent normalization, SHA-256 diffing,
// conflict detection, dry-run preview (zero mutation), or atomic commit with cursor advance.
func (e *SyncEngine) RunSync(ctx context.Context, in SyncRunInput) (*SyncRunReport, error) {
	connID := strings.TrimSpace(in.ConnectionID)
	if connID == "" {
		return nil, fmt.Errorf("%w: connection_id is required", ErrInvalidInput)
	}
	conn, storedCreds, err := e.store.GetConnection(ctx, connID)
	if err != nil {
		return nil, err
	}
	entity := strings.TrimSpace(strings.ToLower(in.EntityType))
	if entity == "" {
		entity = conn.DefaultEntity
	}
	if !IsValidEntityType(entity) {
		return nil, fmt.Errorf("%w: unsupported entity_type %q", ErrInvalidInput, entity)
	}
	limit := in.BatchLimit
	if limit <= 0 {
		limit = e.defaultBatch
	}
	if limit > MaxBatchLimit {
		limit = MaxBatchLimit
	}

	adapter, err := e.adapters.Get(conn.AdapterKind)
	if err != nil {
		return nil, err
	}
	creds := e.resolveCredentials(ctx, conn, storedCreds)

	cursorBefore := ""
	if !in.ResetCursor {
		if strings.TrimSpace(in.CursorOverride) != "" {
			cursorBefore = strings.TrimSpace(in.CursorOverride)
		} else if existingCur, err := e.store.GetCursor(ctx, conn.ConnectionID, entity); err == nil && existingCur != nil {
			cursorBefore = existingCur.LastCursor
		}
	}

	startedAt := e.now().UTC()
	batch, err := adapter.FetchBatch(ctx, conn, creds, entity, cursorBefore, limit, in)
	if err != nil {
		return nil, fmt.Errorf("fetch batch (%s/%s): %s", conn.AdapterKind, entity, ScrubSecrets(err.Error(), creds.RawSecretValues()...))
	}

	preset := FindMappingPreset(conn.AdapterKind, entity)
	fieldMap := mergeFieldMappings(preset.Fields, conn.FieldMapping)
	cursorCol := resolveCursorField(conn, entity)
	runID := generateID("run")

	report := &SyncRunReport{
		RunID:          runID,
		ConnectionID:   conn.ConnectionID,
		ConnectionName: conn.Name,
		AdapterKind:    conn.AdapterKind,
		EntityType:     entity,
		DryRun:         in.DryRun,
		Status:         SyncStatusCompleted,
		CursorBefore:   cursorBefore,
		CursorAfter:    cursorBefore,
		SampleDiffs:    make([]DiffSample, 0, 8),
		TriggeredBy:    in.TriggeredBy,
		StartedAt:      startedAt,
		Reconciliation: ReconciliationSummary{
			SourceRowCount:     len(batch.Rows),
			CurrencyTotals:     make(map[string]int64),
			DryRunZeroMutation: in.DryRun,
		},
	}

	upserts := make([]*SyncedRecord, 0, len(batch.Rows))
	// Track duplicates within the same batch deterministically.
	batchSeen := make(map[string]*SyncedRecord, len(batch.Rows))
	highCursor := cursorBefore

	for idx, rawRow := range batch.Rows {
		cand, normErr := normalizeRowToRecord(conn.ConnectionID, entity, fieldMap, cursorCol, rawRow, runID, startedAt)
		if normErr != nil {
			report.ErrorCount++
			report.RowErrors = append(report.RowErrors, RowError{
				RowIndex:   idx,
				ExternalID: extractMappedString(rawRow, fieldMap, "external_id", "id"),
				Message:    normErr.Error(),
			})
			if len(report.SampleDiffs) < MaxSampleDiffs {
				report.SampleDiffs = append(report.SampleDiffs, DiffSample{
					ExternalID: extractMappedString(rawRow, fieldMap, "external_id", "id"),
					Action:     "error",
					Reason:     normErr.Error(),
				})
			}
			continue
		}

		report.Reconciliation.ValidRowCount++
		report.Reconciliation.SourceAmountCents += cand.AmountCents
		report.Reconciliation.CurrencyTotals[cand.Currency] += cand.AmountCents

		if cand.SourceUpdatedAt != "" && cand.SourceUpdatedAt > highCursor {
			highCursor = cand.SourceUpdatedAt
		}

		existing := batchSeen[cand.ExternalID]
		if existing == nil {
			existing, err = e.store.GetRecordByExternalID(ctx, conn.ConnectionID, entity, cand.ExternalID)
			if err != nil {
				return nil, err
			}
		}

		if existing == nil {
			// New record.
			report.CreatedCount++
			report.Reconciliation.SyncedAmountCents += cand.AmountCents
			upserts = append(upserts, cand)
			batchSeen[cand.ExternalID] = cand
			if len(report.SampleDiffs) < MaxSampleDiffs {
				report.SampleDiffs = append(report.SampleDiffs, DiffSample{
					ExternalID:      cand.ExternalID,
					Code:            cand.Code,
					Name:            cand.Name,
					Action:          "created",
					AmountAfter:     cand.AmountCents,
					SourceUpdatedAt: cand.SourceUpdatedAt,
				})
			}
			continue
		}

		// Identical content checksum and clean state -> skip as unchanged.
		if existing.ContentSHA256 == cand.ContentSHA256 && existing.ConflictState == ConflictNone {
			report.UnchangedCount++
			report.Reconciliation.SyncedAmountCents += existing.AmountCents
			continue
		}

		// Check conflict guardrails (NEVER silently clobber!).
		conflictReason := detectConflictReason(existing, cand, in.ConflictPolicy)
		if conflictReason != "" {
			report.ConflictCount++
			report.Reconciliation.SyncedAmountCents += existing.AmountCents
			flagged := cloneRecord(existing)
			t := startedAt
			flagged.ConflictState = ConflictPending
			flagged.ConflictReason = conflictReason
			flagged.ConflictPayload = buildConflictPayload(cand)
			flagged.ConflictAmountCents = cand.AmountCents
			flagged.ConflictSHA256 = cand.ContentSHA256
			flagged.ConflictDetectedAt = &t
			flagged.LastRunID = runID
			flagged.UpdatedAt = t
			upserts = append(upserts, flagged)
			batchSeen[cand.ExternalID] = flagged
			if len(report.SampleDiffs) < MaxSampleDiffs {
				report.SampleDiffs = append(report.SampleDiffs, DiffSample{
					ExternalID:      cand.ExternalID,
					Code:            cand.Code,
					Name:            cand.Name,
					Action:          "conflict",
					Reason:          conflictReason,
					AmountBefore:    existing.AmountCents,
					AmountAfter:     cand.AmountCents,
					FieldChanges:    computeFieldChanges(existing, cand),
					SourceUpdatedAt: cand.SourceUpdatedAt,
				})
			}
			continue
		}

		// Safe update.
		report.UpdatedCount++
		report.Reconciliation.SyncedAmountCents += cand.AmountCents
		updated := cloneRecord(existing)
		updated.Code = cand.Code
		updated.Name = cand.Name
		updated.Status = cand.Status
		updated.Currency = cand.Currency
		updated.AmountCents = cand.AmountCents
		updated.AmountDisplay = FormatCents(cand.AmountCents)
		updated.Quantity = cand.Quantity
		updated.RecordDate = cand.RecordDate
		updated.SourceUpdatedAt = cand.SourceUpdatedAt
		updated.ContentSHA256 = cand.ContentSHA256
		updated.Payload = cand.Payload
		updated.Version = existing.Version + 1
		updated.LastRunID = runID
		updated.UpdatedAt = startedAt
		upserts = append(upserts, updated)
		batchSeen[cand.ExternalID] = updated
		if len(report.SampleDiffs) < MaxSampleDiffs {
			report.SampleDiffs = append(report.SampleDiffs, DiffSample{
				ExternalID:      cand.ExternalID,
				Code:            cand.Code,
				Name:            cand.Name,
				Action:          "updated",
				AmountBefore:    existing.AmountCents,
				AmountAfter:     cand.AmountCents,
				FieldChanges:    computeFieldChanges(existing, cand),
				SourceUpdatedAt: cand.SourceUpdatedAt,
			})
		}
	}

	if batch.NextCursor != "" && batch.NextCursor > highCursor {
		highCursor = batch.NextCursor
	}
	report.Reconciliation.DeltaAmountCents = report.Reconciliation.SourceAmountCents - report.Reconciliation.SyncedAmountCents
	report.FinishedAt = e.now().UTC()

	if in.DryRun {
		report.Status = SyncStatusDryRun
		// Dry-run reports what cursor WOULD become, while keeping stored cursor untouched.
		report.CursorAfter = highCursor
	} else {
		report.CursorAfter = highCursor
		if report.ErrorCount > 0 {
			report.Status = SyncStatusPartial
		}
	}

	var nextCursor *SyncCursor
	if !in.DryRun {
		fin := report.FinishedAt
		nextCursor = &SyncCursor{
			ConnectionID: conn.ConnectionID,
			EntityType:   entity,
			LastCursor:   highCursor,
			LastSyncedAt: &fin,
			LastRunID:    runID,
			UpdatedAt:    fin,
		}
	}

	if err := e.store.CommitSyncBatch(ctx, report, upserts, nextCursor); err != nil {
		return nil, err
	}
	e.emitOntologySyncEvent(ctx, report)
	return report, nil
}

// ResolveConflict resolves a flagged conflict via keep_source, keep_local, or skip.
func (e *SyncEngine) ResolveConflict(ctx context.Context, in ResolveConflictInput) (*SyncedRecord, error) {
	recID := strings.TrimSpace(in.RecordID)
	if recID == "" {
		return nil, fmt.Errorf("%w: record_id is required", ErrInvalidInput)
	}
	res := strings.TrimSpace(strings.ToLower(in.Resolution))
	if !IsValidResolution(res) {
		return nil, fmt.Errorf("%w: resolution must be keep_source, keep_local, or skip", ErrInvalidInput)
	}
	rec, err := e.store.ResolveConflict(ctx, recID, res, in.ResolvedBy, strings.TrimSpace(in.Note), e.now().UTC())
	if err != nil {
		return nil, err
	}
	e.emitOntologyConflictResolvedEvent(ctx, rec)
	return rec, nil
}

func detectConflictReason(existing, incoming *SyncedRecord, policy string) string {
	if existing.ConflictState == ConflictPending {
		return "已有待处理冲突，拒绝静默覆盖"
	}
	if existing.LocalModified {
		return "本地台账已手工修改，与源系统哈希不一致"
	}
	if existing.SourceUpdatedAt != "" && incoming.SourceUpdatedAt != "" && incoming.SourceUpdatedAt < existing.SourceUpdatedAt {
		return fmt.Sprintf("源记录时间戳倒退 (%s < %s)，疑似乱序回放", incoming.SourceUpdatedAt, existing.SourceUpdatedAt)
	}
	if strings.TrimSpace(strings.ToLower(policy)) == "flag_all_updates" {
		return "策略要求人工确认所有差异更新"
	}
	return ""
}

func buildConflictPayload(cand *SyncedRecord) map[string]any {
	out := cloneMap(cand.Payload)
	if out == nil {
		out = map[string]any{}
	}
	out["code"] = cand.Code
	out["name"] = cand.Name
	out["status"] = cand.Status
	out["currency"] = cand.Currency
	out["amount_cents"] = cand.AmountCents
	out["quantity"] = cand.Quantity
	out["record_date"] = cand.RecordDate
	out["source_updated_at"] = cand.SourceUpdatedAt
	return out
}

func computeFieldChanges(before, after *SyncedRecord) map[string]FieldChange {
	changes := make(map[string]FieldChange)
	if before.Code != after.Code {
		changes["code"] = FieldChange{Before: before.Code, After: after.Code}
	}
	if before.Name != after.Name {
		changes["name"] = FieldChange{Before: before.Name, After: after.Name}
	}
	if before.Status != after.Status {
		changes["status"] = FieldChange{Before: before.Status, After: after.Status}
	}
	if before.Currency != after.Currency {
		changes["currency"] = FieldChange{Before: before.Currency, After: after.Currency}
	}
	if before.AmountCents != after.AmountCents {
		changes["amount_cents"] = FieldChange{Before: before.AmountCents, After: after.AmountCents}
	}
	if before.Quantity != after.Quantity {
		changes["quantity"] = FieldChange{Before: before.Quantity, After: after.Quantity}
	}
	if before.RecordDate != after.RecordDate {
		changes["record_date"] = FieldChange{Before: before.RecordDate, After: after.RecordDate}
	}
	return changes
}

func normalizeRowToRecord(connID, entityType string, fieldMap map[string]string, cursorCol string, raw map[string]any, runID string, now time.Time) (*SyncedRecord, error) {
	extID := extractMappedString(raw, fieldMap, "external_id", "id")
	if extID == "" {
		return nil, fmt.Errorf("%w: missing required external_id", ErrInvalidInput)
	}
	code := extractMappedString(raw, fieldMap, "code", "code")
	if code == "" {
		code = extID
	}
	name := extractMappedString(raw, fieldMap, "name", "name")
	if name == "" {
		name = code
	}
	status := extractMappedString(raw, fieldMap, "status", "status")
	if status == "" {
		status = "active"
	}
	currency := strings.ToUpper(extractMappedString(raw, fieldMap, "currency", "currency"))
	if currency == "" {
		currency = "CNY"
	}
	recordDate := extractMappedString(raw, fieldMap, "record_date", "record_date")
	sourceUpdated := extractMappedString(raw, fieldMap, "updated_at", cursorCol)
	if sourceUpdated == "" && cursorCol != "" {
		sourceUpdated = extractStringValue(raw, cursorCol)
	}

	var amountCents int64
	var err error
	if centsVal, hasCents := extractMappedRaw(raw, fieldMap, "amount_cents", "amount_cents"); hasCents && centsVal != nil && strings.TrimSpace(fmt.Sprint(centsVal)) != "" {
		amountCents, err = ParseExactInt64(centsVal)
		if err != nil {
			return nil, fmt.Errorf("amount_cents: %w", err)
		}
	} else if amtVal, hasAmt := extractMappedRaw(raw, fieldMap, "amount", "amount"); hasAmt && amtVal != nil && strings.TrimSpace(fmt.Sprint(amtVal)) != "" {
		amountCents, err = ParseAmountCents(amtVal)
		if err != nil {
			return nil, fmt.Errorf("amount: %w", err)
		}
	}

	var quantity int64
	if qtyVal, hasQty := extractMappedRaw(raw, fieldMap, "quantity", "quantity"); hasQty && qtyVal != nil && strings.TrimSpace(fmt.Sprint(qtyVal)) != "" {
		quantity, err = ParseExactInt64(qtyVal)
		if err != nil {
			return nil, fmt.Errorf("quantity: %w", err)
		}
	}

	payload := sanitizeRecordPayload(raw)
	rec := &SyncedRecord{
		RecordID:        generateID("rec"),
		ConnectionID:    connID,
		EntityType:      entityType,
		ExternalID:      extID,
		Code:            code,
		Name:            name,
		Status:          status,
		Currency:        currency,
		AmountCents:     amountCents,
		AmountDisplay:   FormatCents(amountCents),
		Quantity:        quantity,
		RecordDate:      recordDate,
		SourceUpdatedAt: sourceUpdated,
		Version:         1,
		Payload:         payload,
		ConflictState:   ConflictNone,
		LastRunID:       runID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	rec.ContentSHA256 = ComputeRecordSHA256(rec)
	return rec, nil
}

func extractMappedString(raw map[string]any, fieldMap map[string]string, canonicalKey, fallbackKey string) string {
	if mapped := fieldMap[canonicalKey]; mapped != "" {
		if v := extractStringValue(raw, mapped); v != "" {
			return v
		}
	}
	if v := extractStringValue(raw, canonicalKey); v != "" {
		return v
	}
	if fallbackKey != "" && fallbackKey != canonicalKey {
		if v := extractStringValue(raw, fallbackKey); v != "" {
			return v
		}
	}
	return ""
}

func extractMappedRaw(raw map[string]any, fieldMap map[string]string, canonicalKey, fallbackKey string) (any, bool) {
	if mapped := fieldMap[canonicalKey]; mapped != "" {
		if v, ok := raw[mapped]; ok {
			return v, true
		}
	}
	if v, ok := raw[canonicalKey]; ok {
		return v, true
	}
	if fallbackKey != "" && fallbackKey != canonicalKey {
		if v, ok := raw[fallbackKey]; ok {
			return v, true
		}
	}
	return nil, false
}

// sanitizeRecordPayload strips any accidentally embedded secret-like keys from raw source payloads.
func sanitizeRecordPayload(raw map[string]any) map[string]any {
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		lower := strings.ToLower(k)
		if strings.Contains(lower, "password") || strings.Contains(lower, "secret") || strings.Contains(lower, "token") || strings.Contains(lower, "dsn") {
			continue
		}
		out[k] = v
	}
	return out
}
