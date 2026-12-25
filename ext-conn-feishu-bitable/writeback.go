package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	maxIdempotencyCacheSize       = 2048
	maxRecordIdempotencyCacheSize = 16384
)

type committedWriteRecord struct {
	RecordID     string    `json:"record_id"`
	AntiLoopHash string    `json:"anti_loop_hash"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func writebackItemIdemKey(reqID string, index int, recordID string, fields map[string]any) string {
	return fmt.Sprintf("%s\x00%d\x00%s\x00%s", strings.TrimSpace(reqID), index, strings.TrimSpace(recordID), ComputeFieldsChecksum(fields))
}

func (c *Connector) lookupCommittedWrite(key string) (committedWriteRecord, bool) {
	now := c.now().UTC()
	c.idemMu.Lock()
	defer c.idemMu.Unlock()
	rec, ok := c.recordIdemCache[key]
	if !ok {
		return committedWriteRecord{}, false
	}
	if !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt) {
		delete(c.recordIdemCache, key)
		return committedWriteRecord{}, false
	}
	return rec, true
}

func (c *Connector) recordCommittedWriteNoFlush(key string, rec committedWriteRecord) {
	if strings.TrimSpace(key) == "" || strings.TrimSpace(rec.RecordID) == "" {
		return
	}
	now := c.now().UTC()
	if rec.ExpiresAt.IsZero() {
		rec.ExpiresAt = now.Add(c.effectiveIdemTTL())
	}
	c.idemMu.Lock()
	defer c.idemMu.Unlock()
	if c.recordIdemCache == nil {
		c.recordIdemCache = make(map[string]committedWriteRecord)
	}
	if len(c.recordIdemCache) >= maxRecordIdempotencyCacheSize {
		for k, v := range c.recordIdemCache {
			if !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt) {
				delete(c.recordIdemCache, k)
			}
		}
		if len(c.recordIdemCache) >= maxRecordIdempotencyCacheSize {
			clear(c.recordIdemCache)
		}
	}
	c.recordIdemCache[key] = rec
}

func (c *Connector) recordCommittedWrite(key string, rec committedWriteRecord) {
	c.recordCommittedWriteNoFlush(key, rec)
	c.persistState()
}

func (c *Connector) lookupIdemWriteback(reqID string) (extsdk.WritebackResponse, bool) {
	now := c.now().UTC()
	c.idemMu.Lock()
	defer c.idemMu.Unlock()
	entry, ok := c.idemCache[reqID]
	if !ok {
		return extsdk.WritebackResponse{}, false
	}
	if !entry.ExpiresAt.IsZero() && !now.Before(entry.ExpiresAt) {
		delete(c.idemCache, reqID)
		return extsdk.WritebackResponse{}, false
	}
	return entry.Response, true
}

func (c *Connector) storeIdemWriteback(reqID string, resp extsdk.WritebackResponse) {
	now := c.now().UTC()
	c.idemMu.Lock()
	if c.idemCache == nil {
		c.idemCache = make(map[string]persistedIdemEntry)
	}
	if len(c.idemCache) >= maxIdempotencyCacheSize {
		for k, v := range c.idemCache {
			if !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt) {
				delete(c.idemCache, k)
			}
		}
		if len(c.idemCache) >= maxIdempotencyCacheSize {
			clear(c.idemCache)
		}
	}
	c.idemCache[reqID] = persistedIdemEntry{
		Response:  resp,
		ExpiresAt: now.Add(c.effectiveIdemTTL()),
	}
	c.idemMu.Unlock()
	c.persistState()
}

type writebackMediaUpload struct {
	FieldName     string `json:"field_name"`
	Filename      string `json:"filename"`
	ContentType   string `json:"content_type,omitempty"`
	ContentBase64 string `json:"content_base64"`
}

type writebackRecordItem struct {
	RecordID         string                 `json:"record_id,omitempty"`
	Fields           map[string]any         `json:"fields"`
	ExpectedChecksum string                 `json:"source_checksum,omitempty"`
	AltChecksum      string                 `json:"expected_checksum,omitempty"`
	MediaUploads     []writebackMediaUpload `json:"media_uploads,omitempty"`
}

func (w writebackRecordItem) checksum() string {
	if s := strings.TrimSpace(w.ExpectedChecksum); s != "" {
		return s
	}
	return strings.TrimSpace(w.AltChecksum)
}

type writebackPayload struct {
	AppToken     string                 `json:"app_token,omitempty"`
	TableID      string                 `json:"table_id,omitempty"`
	SourceURL    string                 `json:"source_url,omitempty"`
	SourceTable  string                 `json:"source_table,omitempty"`
	RecordID     string                 `json:"record_id,omitempty"`
	Fields       map[string]any         `json:"fields,omitempty"`
	SourceSum    string                 `json:"source_checksum,omitempty"`
	ExpectedSum  string                 `json:"expected_checksum,omitempty"`
	MediaUploads []writebackMediaUpload `json:"media_uploads,omitempty"`
	Records      []writebackRecordItem  `json:"records,omitempty"`
	Config       map[string]any         `json:"config,omitempty"`
	Secrets      map[string]string      `json:"secrets,omitempty"`
}

type writebackConflict struct {
	RecordID         string `json:"record_id"`
	ExpectedChecksum string `json:"expected_checksum"`
	ActualChecksum   string `json:"actual_checksum"`
}

// handleWriteback implements `connector.writeback` with mandatory HITL ApprovalID + RequestID guard,
// idempotency caching, source_checksum conflict detection, two-stage attachment upload, read-only
// column stripping, 500-row batch_create/batch_update amplification, and 30s anti-loop hash recording.
func (c *Connector) handleWriteback(ctx context.Context, _ extsdk.Principal, req extsdk.WritebackRequest) (*extsdk.WritebackResponse, error) {
	now := c.now().UTC()
	reqID := strings.TrimSpace(req.RequestID)
	approvalID := strings.TrimSpace(req.ApprovalID)

	// Mandatory HITL security guard: never allow writebacks without both RequestID and ApprovalID.
	if reqID == "" || approvalID == "" {
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			Retryable:   false,
			Message:     "writeback rejected: non-empty approval_id and request_id are mandatory (HITL approval required)",
			CompletedAt: now,
		}, nil
	}
	if err := req.Validate(); err != nil {
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			Retryable:   false,
			Message:     scrubSecrets(err.Error()),
			CompletedAt: now,
		}, nil
	}

	// Idempotent replay check by RequestID.
	if prev, ok := c.lookupIdemWriteback(reqID); ok {
		cp := prev
		return &cp, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var pl writebackPayload
	rawPayload, _ := json.Marshal(req.Payload)
	if err := json.Unmarshal(rawPayload, &pl); err != nil {
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			Retryable:   false,
			Message:     "invalid writeback payload: " + scrubSecrets(err.Error()),
			CompletedAt: now,
		}, nil
	}

	cfg := pl.Config
	if cfg == nil {
		cfg = map[string]any{}
	}
	if pl.AppToken != "" {
		cfg["app_token"] = pl.AppToken
	}
	if pl.TableID != "" {
		cfg["table_id"] = pl.TableID
	}
	if pl.SourceURL != "" {
		cfg["source_url"] = pl.SourceURL
	}
	secrets := mergeSecretsMaps(mergeSecretsFromConfig(cfg, pl.Secrets), req.Secrets)
	defer extsdk.ClearSecrets(secrets)
	secretVals := collectSecretValues(secrets)

	baseURL, err := c.resolveBaseURL(cfg)
	if err != nil {
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			Retryable:   false,
			Message:     scrubSecrets(err.Error(), secretVals...),
			CompletedAt: now,
		}, nil
	}
	tokRes, err := c.fetchTenantAccessToken(ctx, baseURL, cfg, secrets, true)
	if err != nil {
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			Retryable:   !tokRes.ReauthRequired,
			Message:     scrubSecrets(err.Error(), secretVals...),
			CompletedAt: now,
		}, nil
	}
	token := tokRes.Token
	secretVals = append(secretVals, token)
	ctx = c.withTokenRefresher(ctx, baseURL, cfg, secrets)

	appToken, tableID, err := c.resolveBitableTarget(ctx, baseURL, token, pl.SourceURL, pl.SourceTable, cfg, secretVals...)
	if err != nil || tableID == "" {
		msg := "writeback target app_token and table_id are required"
		if err != nil {
			msg = scrubSecrets(err.Error(), secretVals...)
		}
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			Retryable:   false,
			Message:     msg,
			CompletedAt: now,
		}, nil
	}

	items := pl.Records
	if len(items) == 0 && len(pl.Fields) > 0 {
		items = []writebackRecordItem{
			{
				RecordID:         strings.TrimSpace(pl.RecordID),
				Fields:           pl.Fields,
				ExpectedChecksum: pl.SourceSum,
				AltChecksum:      pl.ExpectedSum,
				MediaUploads:     pl.MediaUploads,
			},
		}
	}
	if len(items) == 0 {
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			Retryable:   false,
			Message:     "writeback payload contains no records to create or update",
			CompletedAt: now,
		}, nil
	}

	schemaByName, _, err := c.loadTableSchemaMap(ctx, baseURL, token, appToken, tableID, secretVals...)
	if err != nil {
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			Retryable:   true,
			Message:     scrubSecrets(err.Error(), secretVals...),
			CompletedAt: now,
		}, nil
	}

	normOpts := NormalizeFieldOptions{
		UserIdentityMap: extractStringMapFromConfig(cfg, "user_identity_map"),
		LinkRecordMap:   extractStringMapFromConfig(cfg, "link_record_map"),
	}
	wbOptsBase := WritebackFieldOptions{
		ReverseUserIdentityMap: extractStringMapFromConfig(cfg, "reverse_user_identity_map"),
		ReverseLinkRecordMap:   extractStringMapFromConfig(cfg, "reverse_link_record_map"),
	}

	// Compute deterministic per-record idempotency keys so a retry after a partial batch failure
	// skips already-committed records and never creates duplicate rows in Feishu.
	itemIdemKeys := make([]string, len(items))
	committedByIndex := make(map[int]committedWriteRecord)
	for idx, it := range items {
		k := writebackItemIdemKey(reqID, idx, it.RecordID, it.Fields)
		itemIdemKeys[idx] = k
		if prev, ok := c.lookupCommittedWrite(k); ok {
			committedByIndex[idx] = prev
		}
	}

	// 1. Pre-write source_checksum conflict detection for pending updates only.
	checksumChecks := make(map[string]string)
	checkIDs := make([]string, 0)
	for idx, it := range items {
		if _, alreadyCommitted := committedByIndex[idx]; alreadyCommitted {
			continue
		}
		rid := strings.TrimSpace(it.RecordID)
		exp := it.checksum()
		if rid != "" && exp != "" {
			checksumChecks[rid] = exp
			checkIDs = append(checkIDs, rid)
		}
	}
	if len(checkIDs) > 0 {
		liveRecs, bgErr := c.BatchGetRecords(ctx, baseURL, token, appToken, tableID, checkIDs, secretVals...)
		if bgErr != nil {
			return &extsdk.WritebackResponse{
				RequestID:   reqID,
				Status:      extsdk.WritebackStatusFailed,
				Retryable:   true,
				Message:     "failed to verify remote record checksums: " + scrubSecrets(bgErr.Error(), secretVals...),
				CompletedAt: now,
			}, nil
		}
		liveByID := make(map[string]feishuBitableRecord, len(liveRecs))
		for _, lr := range liveRecs {
			liveByID[lr.RecordID] = lr
		}
		var conflicts []writebackConflict
		for _, rid := range checkIDs {
			exp := checksumChecks[rid]
			lr, ok := liveByID[rid]
			if !ok {
				conflicts = append(conflicts, writebackConflict{
					RecordID:         rid,
					ExpectedChecksum: exp,
					ActualChecksum:   "<deleted>",
				})
				continue
			}
			liveNorm, _ := NormalizeRecordFields(lr.Fields, schemaByName, normOpts)
			fullSum := ComputeFieldsChecksum(liveNorm)
			writableSum := ComputeFieldsChecksum(filterWritableFields(liveNorm, schemaByName))
			if exp != fullSum && exp != writableSum {
				conflicts = append(conflicts, writebackConflict{
					RecordID:         rid,
					ExpectedChecksum: exp,
					ActualChecksum:   fullSum,
				})
			}
		}
		if len(conflicts) > 0 {
			return &extsdk.WritebackResponse{
				RequestID: reqID,
				Status:    extsdk.WritebackStatusFailed,
				Retryable: false,
				Message:   fmt.Sprintf("conflict detected: %d record(s) modified in Feishu since last sync (source_checksum mismatch)", len(conflicts)),
				Result: map[string]any{
					"conflicts": conflicts,
				},
				CompletedAt: now,
			}, nil
		}
	}

	// 2. Two-stage attachment upload + read-only column stripping + serialization (pending items only).
	type preparedWrite struct {
		idemKey        string
		recordID       string
		feishuFields   map[string]any
		normalizedCopy map[string]any
	}
	var creates []preparedWrite
	var updates []preparedWrite
	strippedSet := make(map[string]struct{})
	maxMediaBytes := c.effectiveMaxMediaBytes(cfg)
	opLower := strings.ToLower(strings.TrimSpace(req.Operation))

	writtenIDs := make([]string, 0, len(items))
	loopHashes := make(map[string]string, len(items))

	for idx, it := range items {
		if prev, alreadyCommitted := committedByIndex[idx]; alreadyCommitted {
			writtenIDs = append(writtenIDs, prev.RecordID)
			if prev.AntiLoopHash != "" {
				loopHashes[prev.RecordID] = prev.AntiLoopHash
			}
			continue
		}

		itemOpts := wbOptsBase
		if len(it.MediaUploads) > 0 {
			uploaded := make(map[string][]string)
			for _, up := range it.MediaUploads {
				rawBytes, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(up.ContentBase64))
				if decErr != nil {
					return &extsdk.WritebackResponse{
						RequestID:   reqID,
						Status:      extsdk.WritebackStatusFailed,
						Retryable:   false,
						Message:     fmt.Sprintf("invalid base64 payload for media upload %q", up.Filename),
						CompletedAt: now,
					}, nil
				}
				ftok, upErr := c.UploadMedia(ctx, baseURL, token, appToken, up.Filename, up.ContentType, rawBytes, maxMediaBytes, secretVals...)
				if upErr != nil {
					return &extsdk.WritebackResponse{
						RequestID:   reqID,
						Status:      extsdk.WritebackStatusFailed,
						Retryable:   true,
						Message:     "stage-1 media upload failed: " + scrubSecrets(upErr.Error(), secretVals...),
						CompletedAt: now,
					}, nil
				}
				uploaded[up.FieldName] = append(uploaded[up.FieldName], ftok)
			}
			itemOpts.UploadedAttachments = uploaded
		}

		serialized, stripped, serErr := SerializeFieldsForWriteback(it.Fields, schemaByName, itemOpts)
		if serErr != nil {
			return &extsdk.WritebackResponse{
				RequestID:   reqID,
				Status:      extsdk.WritebackStatusFailed,
				Retryable:   false,
				Message:     scrubSecrets(serErr.Error(), secretVals...),
				CompletedAt: now,
			}, nil
		}
		for _, sf := range stripped {
			strippedSet[sf] = struct{}{}
		}
		if len(serialized) == 0 {
			return &extsdk.WritebackResponse{
				RequestID:   reqID,
				Status:      extsdk.WritebackStatusFailed,
				Retryable:   false,
				Message:     "writeback record has no writable fields left after stripping read-only columns",
				CompletedAt: now,
			}, nil
		}

		normWritten, _ := NormalizeRecordFields(serialized, schemaByName, normOpts)
		pw := preparedWrite{
			idemKey:        itemIdemKeys[idx],
			recordID:       strings.TrimSpace(it.RecordID),
			feishuFields:   serialized,
			normalizedCopy: filterWritableFields(normWritten, schemaByName),
		}

		if pw.recordID != "" && opLower != "create" && opLower != "batch_create" {
			updates = append(updates, pw)
		} else {
			creates = append(creates, pw)
		}
	}

	// 3. Execute batch_create & batch_update in 500-row batches (`maxBatchWriteSize = 500`),
	// persisting per-record idempotency checkpoints immediately after each committed batch.
	createBatches := 0
	updateBatches := 0

	if len(creates) > 0 {
		for _, chunk := range chunkSlice(creates, maxBatchWriteSize) {
			createBatches++
			recs := make([]map[string]any, len(chunk))
			for i, item := range chunk {
				recs[i] = map[string]any{"fields": item.feishuFields}
			}
			createdRecs, bErr := c.batchCreateRecords(ctx, baseURL, token, appToken, tableID, recs, secretVals...)
			if bErr != nil {
				var partialResult map[string]any
				if len(writtenIDs) > 0 {
					partialResult = map[string]any{
						"partial_written_record_ids": writtenIDs,
					}
				}
				return &extsdk.WritebackResponse{
					RequestID:   reqID,
					Status:      extsdk.WritebackStatusFailed,
					Retryable:   true,
					Message:     scrubSecrets(bErr.Error(), secretVals...),
					Result:      partialResult,
					CompletedAt: c.now().UTC(),
				}, nil
			}
			for i, cr := range createdRecs {
				rid := strings.TrimSpace(cr.RecordID)
				if rid == "" {
					continue
				}
				writtenIDs = append(writtenIDs, rid)
				var h string
				if len(cr.Fields) > 0 {
					n, _ := NormalizeRecordFields(cr.Fields, schemaByName, normOpts)
					h = ComputeFieldsChecksum(filterWritableFields(n, schemaByName))
				} else if i < len(chunk) {
					h = ComputeFieldsChecksum(chunk[i].normalizedCopy)
				}
				c.loopGuard.RecordNoFlush(rid, h)
				if i < len(chunk) {
					c.loopGuard.RecordNoFlush(rid, ComputeFieldsChecksum(chunk[i].normalizedCopy))
					c.recordCommittedWriteNoFlush(chunk[i].idemKey, committedWriteRecord{
						RecordID:     rid,
						AntiLoopHash: h,
					})
				}
				loopHashes[rid] = h
			}
			c.persistState()
		}
	}

	if len(updates) > 0 {
		for _, chunk := range chunkSlice(updates, maxBatchWriteSize) {
			updateBatches++
			recs := make([]map[string]any, len(chunk))
			for i, item := range chunk {
				recs[i] = map[string]any{
					"record_id": item.recordID,
					"fields":    item.feishuFields,
				}
			}
			updatedRecs, bErr := c.batchUpdateRecords(ctx, baseURL, token, appToken, tableID, recs, secretVals...)
			if bErr != nil {
				var partialResult map[string]any
				if len(writtenIDs) > 0 {
					partialResult = map[string]any{
						"partial_written_record_ids": writtenIDs,
					}
				}
				return &extsdk.WritebackResponse{
					RequestID:   reqID,
					Status:      extsdk.WritebackStatusFailed,
					Retryable:   true,
					Message:     scrubSecrets(bErr.Error(), secretVals...),
					Result:      partialResult,
					CompletedAt: c.now().UTC(),
				}, nil
			}
			byID := make(map[string]feishuBitableRecord, len(updatedRecs))
			for _, ur := range updatedRecs {
				byID[ur.RecordID] = ur
			}
			for _, item := range chunk {
				writtenIDs = append(writtenIDs, item.recordID)
				h := ComputeFieldsChecksum(item.normalizedCopy)
				c.loopGuard.RecordNoFlush(item.recordID, h)
				if ur, ok := byID[item.recordID]; ok && len(ur.Fields) > 0 {
					n, _ := NormalizeRecordFields(ur.Fields, schemaByName, normOpts)
					rh := ComputeFieldsChecksum(filterWritableFields(n, schemaByName))
					c.loopGuard.RecordNoFlush(item.recordID, rh)
					h = rh
				}
				c.recordCommittedWriteNoFlush(item.idemKey, committedWriteRecord{
					RecordID:     item.recordID,
					AntiLoopHash: h,
				})
				loopHashes[item.recordID] = h
			}
			c.persistState()
		}
	}

	strippedList := make([]string, 0, len(strippedSet))
	for k := range strippedSet {
		strippedList = append(strippedList, k)
	}
	sort.Strings(strippedList)

	extRef := ""
	if len(writtenIDs) > 0 {
		extRef = fmt.Sprintf("%s:%s:%s", appToken, tableID, writtenIDs[0])
	}

	resp := extsdk.WritebackResponse{
		RequestID:   reqID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: extRef,
		Message:     fmt.Sprintf("wrote %d record(s) to feishu bitable (%d create batch(es), %d update batch(es))", len(writtenIDs), createBatches, updateBatches),
		Result: map[string]any{
			"app_token":                appToken,
			"table_id":                 tableID,
			"approval_id":              approvalID,
			"record_ids":               writtenIDs,
			"create_batches":           createBatches,
			"update_batches":           updateBatches,
			"stripped_readonly_fields": strippedList,
			"anti_loop_hashes":         loopHashes,
		},
		CompletedAt: c.now().UTC(),
	}

	c.storeIdemWriteback(reqID, resp)

	return &resp, nil
}

func (c *Connector) batchCreateRecords(
	ctx context.Context,
	baseURL, bearerToken, appToken, tableID string,
	records []map[string]any,
	secrets ...string,
) ([]feishuBitableRecord, error) {
	targetURL := fmt.Sprintf("%s/open-apis/bitable/v1/apps/%s/tables/%s/records/batch_create?user_id_type=union_id",
		baseURL, url.PathEscape(appToken), url.PathEscape(tableID))
	rawBody, err := json.Marshal(map[string]any{"records": records})
	if err != nil {
		return nil, err
	}
	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(rawBody))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Records []feishuBitableRecord `json:"records"`
		} `json:"data"`
	}
	if _, _, err := c.doFeishuJSON(ctx, bucketData, makeReq, &resp, allSecrets...); err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("feishu records/batch_create error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
	}
	return resp.Data.Records, nil
}

func (c *Connector) batchUpdateRecords(
	ctx context.Context,
	baseURL, bearerToken, appToken, tableID string,
	records []map[string]any,
	secrets ...string,
) ([]feishuBitableRecord, error) {
	targetURL := fmt.Sprintf("%s/open-apis/bitable/v1/apps/%s/tables/%s/records/batch_update?user_id_type=union_id",
		baseURL, url.PathEscape(appToken), url.PathEscape(tableID))
	rawBody, err := json.Marshal(map[string]any{"records": records})
	if err != nil {
		return nil, err
	}
	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(rawBody))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Records []feishuBitableRecord `json:"records"`
		} `json:"data"`
	}
	if _, _, err := c.doFeishuJSON(ctx, bucketData, makeReq, &resp, allSecrets...); err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("feishu records/batch_update error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
	}
	return resp.Data.Records, nil
}
