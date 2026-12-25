package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const (
	// MethodConnectorReconcileStats is the canonical ext/wire v2 RPC method and tool name
	// for Shadow Diff source table statistics collection during zero-downtime takeover.
	MethodConnectorReconcileStats = "connector.reconcile_stats"

	defaultReconcileSampleLimit = 50
)

// ShadowStats matches FDBase TakeoverSourceStats (`source_stats` / `shadow_stats`) wire contract.
type ShadowStats struct {
	RecordCount          int       `json:"record_count"`
	FieldCount           int       `json:"field_count"`
	RelationFieldCount   int       `json:"relation_field_count"`
	FormulaFieldCount    int       `json:"formula_field_count"`
	AttachmentCount      int       `json:"attachment_count"`
	SampledRows          int       `json:"sampled_rows"`
	SampleChecksumSHA256 string    `json:"sample_checksum_sha256,omitempty"`
	SourceAppToken       string    `json:"source_app_token,omitempty"`
	SourceTableID        string    `json:"source_table_id,omitempty"`
	CollectedAt          time.Time `json:"collected_at"`
}

// ReconcileStatsRequest is the request payload for `connector.reconcile_stats`.
type ReconcileStatsRequest struct {
	ConnectorID string            `json:"connector_id,omitempty"`
	SpaceSlug   string            `json:"space_slug,omitempty"`
	SourceURL   string            `json:"source_url,omitempty"`
	SourceTable string            `json:"source_table,omitempty"`
	SampleLimit int               `json:"sample_limit,omitempty"`
	Config      map[string]any    `json:"config,omitempty"`
	Secrets     map[string]string `json:"secrets,omitempty"`
}

// ConnectorReconcileStatsParams is the wire v2 RPC envelope for `connector.reconcile_stats`.
type ConnectorReconcileStatsParams struct {
	Principal extsdk.Principal      `json:"principal,omitempty"`
	Request   ReconcileStatsRequest `json:"request"`
}

// TableShadowStats pairs a table identifier/name with its collected ShadowStats.
type TableShadowStats struct {
	SourceTable string      `json:"source_table"`
	Name        string      `json:"name,omitempty"`
	ShadowStats ShadowStats `json:"shadow_stats"`
}

// ReconcileStatsResponse embeds ShadowStats at top level (isomorphic to TakeoverSourceStats)
// and includes per-table breakdowns when multiple tables are inspected.
type ReconcileStatsResponse struct {
	SourceSystem string `json:"source_system"`
	SourceAppID  string `json:"source_app_id,omitempty"`
	ShadowStats
	Tables []TableShadowStats `json:"tables,omitempty"`
}

func summarizeSchemaFieldCounts(fields []FieldSchemaDescriptor) (fieldCount, relationCount, formulaCount int) {
	fieldCount = len(fields)
	for _, f := range fields {
		t := strings.ToLower(strings.TrimSpace(f.Type))
		if t == "link" || t == "relation" || f.Relation != nil {
			relationCount++
		}
		if t == "formula" || t == "lookup" || t == "rollup" {
			formulaCount++
		}
	}
	return fieldCount, relationCount, formulaCount
}

// searchRecordsSample fetches a single bounded sample page from Feishu records/search
// and returns both the sampled records and Feishu's reported total record count.
func (c *Connector) searchRecordsSample(
	ctx context.Context,
	baseURL, bearerToken, appToken, tableID string,
	sampleLimit int,
	secrets ...string,
) ([]feishuBitableRecord, int, error) {
	if sampleLimit <= 0 {
		sampleLimit = defaultReconcileSampleLimit
	}
	if sampleLimit > maxSearchPageSize {
		sampleLimit = maxSearchPageSize
	}

	q := url.Values{}
	q.Set("user_id_type", "union_id")
	q.Set("page_size", strconv.Itoa(sampleLimit))
	targetURL := fmt.Sprintf("%s/open-apis/bitable/v1/apps/%s/tables/%s/records/search?%s",
		baseURL, url.PathEscape(appToken), url.PathEscape(tableID), q.Encode())

	rawReqBody, err := json.Marshal(map[string]any{
		"automatic_fields": true,
	})
	if err != nil {
		return nil, 0, err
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
			Items []feishuBitableRecord `json:"items"`
			Total int                   `json:"total"`
		} `json:"data"`
	}
	if _, _, err := c.doFeishuJSON(ctx, bucketData, makeReq, &resp, allSecrets...); err != nil {
		return nil, 0, err
	}
	if resp.Code != 0 {
		return nil, 0, fmt.Errorf("feishu records/search sample error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
	}
	total := resp.Data.Total
	if total < len(resp.Data.Items) {
		total = len(resp.Data.Items)
	}
	return resp.Data.Items, total, nil
}

func computeSampleRowsChecksum(rows []feishuBitableRecord, schemaByName map[string]FieldSchemaDescriptor, normOpts NormalizeFieldOptions) (checksumHex string, attachmentCount int) {
	if len(rows) == 0 {
		return "", 0
	}
	type rowDigest struct {
		recordID string
		sum      string
	}
	digests := make([]rowDigest, 0, len(rows))
	for _, rec := range rows {
		normFields, attItems := NormalizeRecordFields(rec.Fields, schemaByName, normOpts)
		attachmentCount += len(attItems)
		digests = append(digests, rowDigest{
			recordID: strings.TrimSpace(rec.RecordID),
			sum:      ComputeFieldsChecksum(normFields),
		})
	}
	sort.Slice(digests, func(i, j int) bool {
		if digests[i].recordID != digests[j].recordID {
			return digests[i].recordID < digests[j].recordID
		}
		return digests[i].sum < digests[j].sum
	})
	h := sha256.New()
	for _, d := range digests {
		h.Write([]byte(d.recordID))
		h.Write([]byte{':'})
		h.Write([]byte(d.sum))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), attachmentCount
}

func (c *Connector) collectTableShadowStats(
	ctx context.Context,
	baseURL, bearerToken, appToken, tableID string,
	fields []FieldSchemaDescriptor,
	sampleLimit int,
	normOpts NormalizeFieldOptions,
	secrets ...string,
) (ShadowStats, error) {
	now := c.now().UTC()
	fieldCount, relCount, formulaCount := summarizeSchemaFieldCounts(fields)
	stats := ShadowStats{
		FieldCount:         fieldCount,
		RelationFieldCount: relCount,
		FormulaFieldCount:  formulaCount,
		SourceAppToken:     appToken,
		SourceTableID:      tableID,
		CollectedAt:        now,
	}

	items, total, err := c.searchRecordsSample(ctx, baseURL, bearerToken, appToken, tableID, sampleLimit, secrets...)
	if err != nil {
		return stats, err
	}

	schemaByName := make(map[string]FieldSchemaDescriptor, len(fields))
	for _, f := range fields {
		schemaByName[f.Name] = f
	}
	checksumHex, attCount := computeSampleRowsChecksum(items, schemaByName, normOpts)
	stats.RecordCount = total
	stats.SampledRows = len(items)
	stats.AttachmentCount = attCount
	stats.SampleChecksumSHA256 = checksumHex
	return stats, nil
}

func aggregateShadowStats(appToken string, list []ShadowStats, now time.Time) *ShadowStats {
	if len(list) == 0 {
		return nil
	}
	if len(list) == 1 {
		cp := list[0]
		return &cp
	}
	agg := ShadowStats{
		SourceAppToken: appToken,
		CollectedAt:    now,
	}
	h := sha256.New()
	hasChecksum := false
	for _, st := range list {
		agg.RecordCount += st.RecordCount
		agg.FieldCount += st.FieldCount
		agg.RelationFieldCount += st.RelationFieldCount
		agg.FormulaFieldCount += st.FormulaFieldCount
		agg.AttachmentCount += st.AttachmentCount
		agg.SampledRows += st.SampledRows
		if st.SampleChecksumSHA256 != "" {
			hasChecksum = true
			h.Write([]byte(st.SourceTableID))
			h.Write([]byte{':'})
			h.Write([]byte(st.SampleChecksumSHA256))
			h.Write([]byte{'\n'})
		}
	}
	if hasChecksum {
		agg.SampleChecksumSHA256 = hex.EncodeToString(h.Sum(nil))
	}
	return &agg
}

// reconcileStats implements `connector.reconcile_stats` for Shadow Diff verification.
func (c *Connector) reconcileStats(ctx context.Context, req ReconcileStatsRequest) (*ReconcileStatsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secrets := mergeSecretsFromConfig(req.Config, req.Secrets)
	defer extsdk.ClearSecrets(secrets)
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
	ctx = c.withTokenRefresher(ctx, baseURL, req.Config, secrets)

	appToken, tableID, err := c.resolveBitableTarget(ctx, baseURL, token, req.SourceURL, req.SourceTable, req.Config, secretVals...)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	var targetTables []feishuBitableTable
	if tableID != "" {
		name := tableID
		if listed, lErr := c.listBitableTables(ctx, baseURL, token, appToken, secretVals...); lErr == nil {
			for _, t := range listed {
				if t.TableID == tableID && strings.TrimSpace(t.Name) != "" {
					name = strings.TrimSpace(t.Name)
					break
				}
			}
		}
		targetTables = []feishuBitableTable{{TableID: tableID, Name: name}}
	} else {
		listed, lErr := c.listBitableTables(ctx, baseURL, token, appToken, secretVals...)
		if lErr != nil {
			return nil, errors.New(scrubSecrets(lErr.Error(), secretVals...))
		}
		if len(listed) == 0 {
			return nil, fmt.Errorf("feishu bitable app %q returned zero tables", appToken)
		}
		targetTables = listed
	}

	normOpts := NormalizeFieldOptions{
		UserIdentityMap: extractStringMapFromConfig(req.Config, "user_identity_map"),
		LinkRecordMap:   extractStringMapFromConfig(req.Config, "link_record_map"),
	}
	sampleLimit := req.SampleLimit
	if sampleLimit <= 0 {
		sampleLimit = defaultReconcileSampleLimit
	}

	perTable := make([]TableShadowStats, 0, len(targetTables))
	statsList := make([]ShadowStats, 0, len(targetTables))
	for _, tbl := range targetTables {
		rawFields, fErr := c.fetchBitableFields(ctx, baseURL, token, appToken, tbl.TableID, secretVals...)
		if fErr != nil {
			return nil, errors.New(scrubSecrets(fErr.Error(), secretVals...))
		}
		fields := make([]FieldSchemaDescriptor, 0, len(rawFields))
		for idx, rf := range rawFields {
			fields = append(fields, mapFeishuField(rf, idx))
		}
		st, sErr := c.collectTableShadowStats(ctx, baseURL, token, appToken, tbl.TableID, fields, sampleLimit, normOpts, secretVals...)
		if sErr != nil {
			return nil, errors.New(scrubSecrets(sErr.Error(), secretVals...))
		}
		tblName := strings.TrimSpace(tbl.Name)
		if tblName == "" {
			tblName = tbl.TableID
		}
		perTable = append(perTable, TableShadowStats{
			SourceTable: tbl.TableID,
			Name:        tblName,
			ShadowStats: st,
		})
		statsList = append(statsList, st)
	}

	now := c.now().UTC()
	agg := aggregateShadowStats(appToken, statsList, now)
	resp := &ReconcileStatsResponse{
		SourceSystem: sourceSystemFeishuBitable,
		SourceAppID:  appToken,
		Tables:       perTable,
	}
	if agg != nil {
		resp.ShadowStats = *agg
	}
	return resp, nil
}

// handleReconcileStatsRPC handles direct wire v2 RPC calls for `connector.reconcile_stats`.
// It accepts both the canonical `{principal, request}` envelope and a flat ReconcileStatsRequest.
func (c *Connector) handleReconcileStatsRPC(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var env ConnectorReconcileStatsParams
	if err := json.Unmarshal(params, &env); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid connector.reconcile_stats params: " + scrubSecrets(err.Error())}
	}
	req := env.Request
	if strings.TrimSpace(req.SourceURL) == "" && strings.TrimSpace(req.SourceTable) == "" && len(req.Config) == 0 && strings.TrimSpace(req.ConnectorID) == "" {
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid connector.reconcile_stats request: " + scrubSecrets(err.Error())}
		}
	}
	secretVals := collectSecretValues(mergeSecretsFromConfig(req.Config, req.Secrets))
	out, err := c.reconcileStats(ctx, req)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: scrubSecrets(err.Error(), secretVals...)}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: scrubSecrets(err.Error(), secretVals...)}
	}
	return raw, nil
}
