package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const (
	// defaultAntiLoopTTL suppresses echoed bitable_record_changed_v1 webhooks for 30s
	// when (record_id, fields_sha256) matches a recent FDBase writeback.
	defaultAntiLoopTTL  = 30 * time.Second
	maxAntiLoopEntries  = 8192
	MethodProcessCDCEvt = "connector.process_cdc_event"
)

// antiLoopCache tracks recently written (record_id, fields_sha256) tuples with a 30s TTL
// to prevent bidirectional sync infinite loops.
type antiLoopCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	nowFn   func() time.Time
	entries map[string]time.Time
}

func newAntiLoopCache(ttl time.Duration, nowFn func() time.Time) *antiLoopCache {
	if ttl <= 0 {
		ttl = defaultAntiLoopTTL
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &antiLoopCache{
		ttl:     ttl,
		nowFn:   nowFn,
		entries: make(map[string]time.Time),
	}
}

func antiLoopKey(recordID, fieldsHash string) string {
	return strings.TrimSpace(recordID) + "\x00" + strings.TrimSpace(fieldsHash)
}

// Record registers a freshly written (record_id, fields_sha256) pair for TTL suppression.
func (a *antiLoopCache) Record(recordID, fieldsHash string) {
	if strings.TrimSpace(recordID) == "" || strings.TrimSpace(fieldsHash) == "" {
		return
	}
	now := a.nowFn()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.entries) >= maxAntiLoopEntries {
		for k, exp := range a.entries {
			if !now.Before(exp) {
				delete(a.entries, k)
			}
		}
		if len(a.entries) >= maxAntiLoopEntries {
			clear(a.entries)
		}
	}
	a.entries[antiLoopKey(recordID, fieldsHash)] = now.Add(a.ttl)
}

// IsSuppressed returns true when (record_id, fields_sha256) was written by FDBase within TTL.
func (a *antiLoopCache) IsSuppressed(recordID, fieldsHash string) bool {
	if strings.TrimSpace(recordID) == "" || strings.TrimSpace(fieldsHash) == "" {
		return false
	}
	now := a.nowFn()
	key := antiLoopKey(recordID, fieldsHash)
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.entries[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(a.entries, key)
		return false
	}
	return true
}

type feishuBitableRecord struct {
	RecordID         string         `json:"record_id"`
	Fields           map[string]any `json:"fields"`
	CreatedTime      int64          `json:"created_time,omitempty"`
	LastModifiedTime int64          `json:"last_modified_time,omitempty"`
}

// searchRecordsPage invokes Feishu `POST /open-apis/bitable/v1/apps/{app_token}/tables/{table_id}/records/search`
// strictly capped at 500 records/page under the 15 QPS data rate limiter.
func (c *Connector) searchRecordsPage(
	ctx context.Context,
	baseURL, bearerToken, appToken, tableID string,
	pageSize int,
	pageToken string,
	cursorFieldName string,
	watermarkMs int64,
	secrets ...string,
) (records []feishuBitableRecord, nextPageToken string, hasMore bool, err error) {
	if pageSize <= 0 || pageSize > maxSearchPageSize {
		pageSize = maxSearchPageSize
	}
	q := url.Values{}
	q.Set("user_id_type", "union_id")
	q.Set("page_size", strconv.Itoa(pageSize))
	if strings.TrimSpace(pageToken) != "" {
		q.Set("page_token", strings.TrimSpace(pageToken))
	}
	targetURL := fmt.Sprintf("%s/open-apis/bitable/v1/apps/%s/tables/%s/records/search?%s",
		baseURL, url.PathEscape(appToken), url.PathEscape(tableID), q.Encode())

	reqBody := map[string]any{
		"automatic_fields": true,
	}
	if watermarkMs > 0 && strings.TrimSpace(cursorFieldName) != "" {
		reqBody["filter"] = map[string]any{
			"conjunction": "and",
			"conditions": []map[string]any{
				{
					"field_name": strings.TrimSpace(cursorFieldName),
					"operator":   "isGreater",
					"value":      []string{"ExactDate", strconv.FormatInt(watermarkMs, 10)},
				},
			},
		}
	}
	rawReqBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, "", false, err
	}

	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(rawReqBody))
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
			Items     []feishuBitableRecord `json:"items"`
			PageToken string                `json:"page_token"`
			HasMore   bool                  `json:"has_more"`
			Total     int                   `json:"total"`
		} `json:"data"`
	}
	if _, _, err := c.doFeishuJSON(ctx, bucketData, makeReq, &resp, allSecrets...); err != nil {
		return nil, "", false, err
	}
	if resp.Code != 0 {
		return nil, "", false, fmt.Errorf("feishu records/search error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
	}

	next := strings.TrimSpace(resp.Data.PageToken)
	more := resp.Data.HasMore
	if more && (next == "" || next == strings.TrimSpace(pageToken)) {
		more = false
		next = ""
	}
	return resp.Data.Items, next, more, nil
}

// BatchGetRecords fetches records by ID using Feishu `records/batch_get`, strictly chunked
// at 100 record IDs per request (`maxBatchGetSize = 100`) under the 15 QPS data rate limiter.
func (c *Connector) BatchGetRecords(
	ctx context.Context,
	baseURL, bearerToken, appToken, tableID string,
	recordIDs []string,
	secrets ...string,
) ([]feishuBitableRecord, error) {
	deduped := make([]string, 0, len(recordIDs))
	seen := make(map[string]struct{}, len(recordIDs))
	for _, id := range recordIDs {
		clean := strings.TrimSpace(id)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		deduped = append(deduped, clean)
	}
	if len(deduped) == 0 {
		return nil, nil
	}

	targetURL := fmt.Sprintf("%s/open-apis/bitable/v1/apps/%s/tables/%s/records/batch_get?user_id_type=union_id",
		baseURL, url.PathEscape(appToken), url.PathEscape(tableID))
	allSecrets := append([]string{bearerToken}, secrets...)

	out := make([]feishuBitableRecord, 0, len(deduped))
	for _, chunk := range chunkSlice(deduped, maxBatchGetSize) {
		body, err := json.Marshal(map[string]any{
			"record_ids":       chunk,
			"user_id_type":     "union_id",
			"with_shared_url":  false,
			"automatic_fields": true,
		})
		if err != nil {
			return nil, err
		}
		makeReq := func() (*http.Request, error) {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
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
			return nil, fmt.Errorf("feishu records/batch_get error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
		}
		out = append(out, resp.Data.Records...)
	}
	return out, nil
}

// loadTableSchemaMap retrieves field descriptors keyed by Feishu field_name and also returns
// the discovered modified-time (type 1002) field name if present.
func (c *Connector) loadTableSchemaMap(
	ctx context.Context,
	baseURL, bearerToken, appToken, tableID string,
	secrets ...string,
) (map[string]FieldSchemaDescriptor, string, error) {
	rawFields, err := c.fetchBitableFields(ctx, baseURL, bearerToken, appToken, tableID, secrets...)
	if err != nil {
		return nil, "", err
	}
	byName := make(map[string]FieldSchemaDescriptor, len(rawFields))
	modifiedFieldName := ""
	for idx, rf := range rawFields {
		fd := mapFeishuField(rf, idx)
		byName[fd.Name] = fd
		if rf.Type == feishuFieldModifiedTime && modifiedFieldName == "" {
			modifiedFieldName = fd.Name
		}
	}
	return byName, modifiedFieldName, nil
}

// handleSyncBatch implements `connector.sync_batch` (incremental watermark + page_token cursor).
func (c *Connector) handleSyncBatch(ctx context.Context, _ extsdk.Principal, req extsdk.SyncBatchRequest) (*extsdk.SyncBatchResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	secrets := mergeSecretsFromConfig(req.Config, nil)
	secretVals := collectSecretValues(secrets)

	baseURL, err := c.resolveBaseURL(req.Config)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	tokRes, err := c.fetchTenantAccessToken(ctx, baseURL, req.Config, secrets, true)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	token := tokRes.Token
	secretVals = append(secretVals, token)

	appToken, tableID, err := c.resolveBitableTarget(ctx, baseURL, token, "", req.SourceTable, req.Config, secretVals...)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	if tableID == "" {
		return nil, errors.New("connector.sync_batch requires a target table_id")
	}

	schemaByName, modifiedFieldName, err := c.loadTableSchemaMap(ctx, baseURL, token, appToken, tableID, secretVals...)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	cursorCol := modifiedFieldName
	var watermarkMs int64
	pageToken := ""
	if req.Cursor != nil {
		if strings.TrimSpace(req.Cursor.Column) != "" {
			cursorCol = strings.TrimSpace(req.Cursor.Column)
		}
		if req.SyncMode == extsdk.SyncModeIncrementalCursor && strings.TrimSpace(req.Cursor.Value) != "" {
			if ms, ok := iso8601ToMsTimestamp(req.Cursor.Value); ok && ms > 0 {
				watermarkMs = ms
			}
		}
		pageToken = strings.TrimSpace(req.Cursor.OpaqueToken)
	}
	if cursorCol == "" {
		cursorCol = "last_modified_time"
	}

	pageSize := req.BatchSize
	if pageSize <= 0 || pageSize > maxSearchPageSize {
		pageSize = maxSearchPageSize
	}

	rawRecords, nextPageToken, hasMore, err := c.searchRecordsPage(
		ctx, baseURL, token, appToken, tableID, pageSize, pageToken, cursorCol, watermarkMs, secretVals...,
	)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	normOpts := NormalizeFieldOptions{
		UserIdentityMap: extractStringMapFromConfig(req.Config, "user_identity_map"),
		LinkRecordMap:   extractStringMapFromConfig(req.Config, "link_record_map"),
	}
	maxMediaBytes := c.effectiveMaxMediaBytes(req.Config)
	now := c.now().UTC()
	maxModMs := watermarkMs

	projected := make([]extsdk.ProjectedRecord, 0, len(rawRecords))
	for _, rec := range rawRecords {
		if strings.TrimSpace(rec.RecordID) == "" {
			continue
		}
		normFields, attItems := NormalizeRecordFields(rec.Fields, schemaByName, normOpts)
		if len(attItems) > 0 {
			mediaRes, mediaWarns, mErr := c.DownloadMediaBatch(ctx, req.SpaceSlug, baseURL, token, attItems, maxMediaBytes, secretVals...)
			if mErr != nil {
				return nil, errors.New(scrubSecrets(mErr.Error(), secretVals...))
			}
			attachMediaResults(normFields, mediaRes, mediaWarns)
		}

		// Track watermark across explicit type-1002 field and automatic last_modified_time.
		if rec.LastModifiedTime > maxModMs {
			maxModMs = rec.LastModifiedTime
		}
		if modifiedFieldName != "" {
			if rawMod, ok := rec.Fields[modifiedFieldName]; ok {
				if ms, okMs := iso8601ToMsTimestamp(rawMod); okMs && ms > maxModMs {
					maxModMs = ms
				}
			}
		}

		checksum := ComputeFieldsChecksum(normFields)
		pr := extsdk.ProjectedRecord{
			SourcePK: rec.RecordID,
			Data:     normFields,
			Lineage: extsdk.RecordLineage{
				SourceSystem:   sourceSystemFeishuBitable,
				SourceTable:    tableID,
				SourcePK:       rec.RecordID,
				SourceChecksum: checksum,
				SyncedAt:       now,
			},
		}
		projected = append(projected, pr)
	}

	nextCursor := &extsdk.SyncCursor{
		Column:    cursorCol,
		UpdatedAt: now,
	}
	if maxModMs > 0 {
		nextCursor.Value = strconv.FormatInt(maxModMs, 10)
	} else if req.Cursor != nil {
		nextCursor.Value = req.Cursor.Value
	}
	if hasMore {
		nextCursor.OpaqueToken = nextPageToken
	}

	return &extsdk.SyncBatchResponse{
		Records:    projected,
		NextCursor: nextCursor,
		HasMore:    hasMore,
		Stats: &extsdk.SyncBatchStats{
			Fetched: len(projected),
		},
	}, nil
}

// BitableRecordChangedAction represents a single record mutation inside `drive.file.bitable_record_changed_v1`.
type BitableRecordChangedAction struct {
	RecordID    string `json:"record_id"`
	Action      string `json:"action"` // "record_added" | "record_edited" | "record_deleted"
	BeforeValue []any  `json:"before_value,omitempty"`
	AfterValue  []any  `json:"after_value,omitempty"`
}

// BitableRecordChangedEvent is the parsed `drive.file.bitable_record_changed_v1` event payload.
type BitableRecordChangedEvent struct {
	EventID    string                       `json:"event_id"`
	EventType  string                       `json:"event_type"`
	TenantKey  string                       `json:"tenant_key,omitempty"`
	FileToken  string                       `json:"file_token"`
	TableID    string                       `json:"table_id"`
	Revision   int64                        `json:"revision,omitempty"`
	ActionList []BitableRecordChangedAction `json:"action_list"`
}

// ParseBitableRecordChangedEvent parses a Feishu OpenAPI v2.0 `drive.file.bitable_record_changed_v1` JSON payload.
func ParseBitableRecordChangedEvent(raw []byte) (*BitableRecordChangedEvent, error) {
	var env struct {
		Schema string `json:"schema"`
		Header struct {
			EventID   string `json:"event_id"`
			EventType string `json:"event_type"`
			TenantKey string `json:"tenant_key"`
		} `json:"header"`
		Event struct {
			FileType   string                       `json:"file_type"`
			FileToken  string                       `json:"file_token"`
			TableID    string                       `json:"table_id"`
			Revision   int64                        `json:"revision"`
			ActionList []BitableRecordChangedAction `json:"action_list"`
		} `json:"event"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse bitable_record_changed_v1 event: %w", err)
	}
	if env.Header.EventType != "" && env.Header.EventType != "drive.file.bitable_record_changed_v1" {
		return nil, fmt.Errorf("unexpected feishu event_type %q (expected drive.file.bitable_record_changed_v1)", env.Header.EventType)
	}
	if strings.TrimSpace(env.Event.FileToken) == "" || strings.TrimSpace(env.Event.TableID) == "" {
		return nil, errors.New("bitable_record_changed_v1 event requires non-empty file_token and table_id")
	}
	return &BitableRecordChangedEvent{
		EventID:    strings.TrimSpace(env.Header.EventID),
		EventType:  "drive.file.bitable_record_changed_v1",
		TenantKey:  strings.TrimSpace(env.Header.TenantKey),
		FileToken:  strings.TrimSpace(env.Event.FileToken),
		TableID:    strings.TrimSpace(env.Event.TableID),
		Revision:   env.Event.Revision,
		ActionList: env.Event.ActionList,
	}, nil
}

// ProcessCDCEventInput is the request payload for `connector.process_cdc_event`.
type ProcessCDCEventInput struct {
	SpaceSlug string            `json:"space_slug"`
	Config    map[string]any    `json:"config,omitempty"`
	Secrets   map[string]string `json:"secrets,omitempty"`
	Event     json.RawMessage   `json:"event"`
}

// ProcessCDCEventOutput summarizes incremental CDC changes after 30s anti-loop suppression.
type ProcessCDCEventOutput struct {
	EventID             string                   `json:"event_id,omitempty"`
	AppToken            string                   `json:"app_token"`
	TableID             string                   `json:"table_id"`
	UpsertedRecords     []extsdk.ProjectedRecord `json:"upserted_records"`
	DeletedRecordIDs    []string                 `json:"deleted_record_ids,omitempty"`
	SuppressedRecordIDs []string                 `json:"suppressed_record_ids,omitempty"`
	SuppressedCount     int                      `json:"suppressed_count"`
}

// ProcessRecordChangedEvent parses a `drive.file.bitable_record_changed_v1` event,
// fetches affected records via `records/batch_get` (100/batch), suppresses any echoes
// matching the 30s `(record_id, fields_sha256)` anti-loop cache, and returns projected deltas.
func (c *Connector) ProcessRecordChangedEvent(ctx context.Context, in ProcessCDCEventInput) (*ProcessCDCEventOutput, error) {
	evt, err := ParseBitableRecordChangedEvent(in.Event)
	if err != nil {
		return nil, err
	}

	secrets := mergeSecretsFromConfig(in.Config, in.Secrets)
	secretVals := collectSecretValues(secrets)

	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	tokRes, err := c.fetchTenantAccessToken(ctx, baseURL, in.Config, secrets, true)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	token := tokRes.Token
	secretVals = append(secretVals, token)

	var fetchIDs []string
	var deletedIDs []string
	for _, act := range evt.ActionList {
		rid := strings.TrimSpace(act.RecordID)
		if rid == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(act.Action), "record_deleted") {
			deletedIDs = append(deletedIDs, rid)
		} else {
			fetchIDs = append(fetchIDs, rid)
		}
	}

	out := &ProcessCDCEventOutput{
		EventID:          evt.EventID,
		AppToken:         evt.FileToken,
		TableID:          evt.TableID,
		UpsertedRecords:  []extsdk.ProjectedRecord{},
		DeletedRecordIDs: deletedIDs,
	}
	if len(fetchIDs) == 0 {
		return out, nil
	}

	schemaByName, _, err := c.loadTableSchemaMap(ctx, baseURL, token, evt.FileToken, evt.TableID, secretVals...)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	rawRecs, err := c.BatchGetRecords(ctx, baseURL, token, evt.FileToken, evt.TableID, fetchIDs, secretVals...)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	normOpts := NormalizeFieldOptions{
		UserIdentityMap: extractStringMapFromConfig(in.Config, "user_identity_map"),
		LinkRecordMap:   extractStringMapFromConfig(in.Config, "link_record_map"),
	}
	maxMediaBytes := c.effectiveMaxMediaBytes(in.Config)
	now := c.now().UTC()

	for _, rec := range rawRecs {
		normFields, attItems := NormalizeRecordFields(rec.Fields, schemaByName, normOpts)
		// Compute anti-loop hash over writable normalized fields so read-only system timestamps
		// updated by Feishu on writeback never defeat echo suppression.
		writableFields := filterWritableFields(normFields, schemaByName)
		loopHash := ComputeFieldsChecksum(writableFields)
		fullHash := ComputeFieldsChecksum(normFields)

		if c.loopGuard.IsSuppressed(rec.RecordID, loopHash) || c.loopGuard.IsSuppressed(rec.RecordID, fullHash) {
			out.SuppressedRecordIDs = append(out.SuppressedRecordIDs, rec.RecordID)
			out.SuppressedCount++
			continue
		}

		if len(attItems) > 0 {
			mediaRes, mediaWarns, mErr := c.DownloadMediaBatch(ctx, in.SpaceSlug, baseURL, token, attItems, maxMediaBytes, secretVals...)
			if mErr != nil {
				return nil, errors.New(scrubSecrets(mErr.Error(), secretVals...))
			}
			attachMediaResults(normFields, mediaRes, mediaWarns)
			fullHash = ComputeFieldsChecksum(normFields)
		}

		out.UpsertedRecords = append(out.UpsertedRecords, extsdk.ProjectedRecord{
			SourcePK: rec.RecordID,
			Data:     normFields,
			Lineage: extsdk.RecordLineage{
				SourceSystem:   sourceSystemFeishuBitable,
				SourceTable:    evt.TableID,
				SourcePK:       rec.RecordID,
				SourceChecksum: fullHash,
				SyncedAt:       now,
			},
		})
	}
	return out, nil
}

func filterWritableFields(fields map[string]any, schemaByName map[string]FieldSchemaDescriptor) map[string]any {
	out := make(map[string]any, len(fields))
	for k, v := range fields {
		if strings.HasPrefix(k, "_") {
			continue
		}
		if desc, ok := schemaByName[k]; ok {
			if desc.ReadOnly || IsReadOnlyFeishuFieldType(feishuFieldTypeFromDescriptor(desc)) {
				continue
			}
		}
		out[k] = v
	}
	return out
}

func (c *Connector) handleProcessCDCEventRPC(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var in ProcessCDCEventInput
	if err := json.Unmarshal(params, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid connector.process_cdc_event params: " + scrubSecrets(err.Error())}
	}
	out, err := c.ProcessRecordChangedEvent(ctx, in)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: scrubSecrets(err.Error())}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: err.Error()}
	}
	return raw, nil
}

func extractStringMapFromConfig(cfg map[string]any, key string) map[string]string {
	if cfg == nil {
		return nil
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return nil
	}
	switch m := raw.(type) {
	case map[string]string:
		return m
	case map[string]any:
		out := make(map[string]string, len(m))
		for k, v := range m {
			if s, okStr := v.(string); okStr && strings.TrimSpace(s) != "" {
				out[k] = strings.TrimSpace(s)
			}
		}
		return out
	}
	return nil
}
