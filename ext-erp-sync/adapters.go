package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const maxAdapterResponseBytes = 8 << 20 // 8 MiB

// AdapterBatch holds raw rows fetched from an ERP or database adapter along with the observed high watermark.
type AdapterBatch struct {
	Rows       []map[string]any
	NextCursor string
}

// ERPAdapter abstracts source system connectivity testing and incremental batch extraction.
type ERPAdapter interface {
	Kind() string
	TestConnection(ctx context.Context, conn *ERPConnection, creds ConnectionCredentials) (TestConnectionResult, error)
	FetchBatch(ctx context.Context, conn *ERPConnection, creds ConnectionCredentials, entityType, cursor string, limit int, req SyncRunInput) (AdapterBatch, error)
}

// AdapterRegistry resolves adapters by adapter_kind.
type AdapterRegistry struct {
	adapters map[string]ERPAdapter
	secOpts  URLSecurityOptions
}

func NewAdapterRegistry(secOpts URLSecurityOptions) *AdapterRegistry {
	reg := &AdapterRegistry{
		adapters: make(map[string]ERPAdapter, 5),
		secOpts:  secOpts,
	}
	reg.Register(&KingdeeK3CloudAdapter{secOpts: secOpts})
	reg.Register(&YonyouYonSuiteAdapter{secOpts: secOpts})
	reg.Register(&PostgresReadOnlyAdapter{secOpts: secOpts})
	reg.Register(&MySQLCSVBridgeAdapter{})
	reg.Register(&StructuredPayloadAdapter{})
	return reg
}

func (r *AdapterRegistry) Register(a ERPAdapter) {
	r.adapters[a.Kind()] = a
}

func (r *AdapterRegistry) Get(kind string) (ERPAdapter, error) {
	a, ok := r.adapters[strings.TrimSpace(strings.ToLower(kind))]
	if !ok {
		return nil, fmt.Errorf("%w: unsupported adapter_kind %q", ErrInvalidInput, kind)
	}
	return a, nil
}

// --- 1. Kingdee K3Cloud WebAPI Adapter ---

type KingdeeK3CloudAdapter struct {
	secOpts URLSecurityOptions
}

func (a *KingdeeK3CloudAdapter) Kind() string { return AdapterKingdeeK3Cloud }

func (a *KingdeeK3CloudAdapter) TestConnection(ctx context.Context, conn *ERPConnection, creds ConnectionCredentials) (TestConnectionResult, error) {
	started := time.Now()
	res := TestConnectionResult{
		ConnectionID: conn.ConnectionID,
		AdapterKind:  a.Kind(),
		TestedAt:     started.UTC(),
		Checks:       []string{},
	}
	if err := ValidateEndpointURL(a.Kind(), conn.EndpointURL, a.secOpts); err != nil {
		res.Message = ScrubSecrets(err.Error(), creds.RawSecretValues()...)
		res.LatencyMS = time.Since(started).Milliseconds()
		return res, err
	}
	res.Checks = append(res.Checks, "https_and_ssrf_guard:ok")

	client := NewSafeHTTPClient(a.Kind(), time.Duration(conn.TimeoutSeconds)*time.Second, a.secOpts)
	_, err := a.login(ctx, client, conn, creds)
	res.LatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		res.Message = ScrubSecrets(err.Error(), creds.RawSecretValues()...)
		return res, fmt.Errorf("kingdee auth failed: %s", res.Message)
	}
	res.Checks = append(res.Checks, "kingdee_webapi_auth:ok")
	res.OK = true
	res.Message = "金蝶云星空 WebAPI 认证连通正常"
	return res, nil
}

func (a *KingdeeK3CloudAdapter) login(ctx context.Context, client *http.Client, conn *ERPConnection, creds ConnectionCredentials) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(conn.EndpointURL), "/")
	var endpoint string
	var payload map[string]any
	if strings.TrimSpace(creds.AppSecret) != "" {
		endpoint = base + "/Kingdee.BOS.WebApi.ServicesStub.AuthService.LoginByAppSecret.common.kdsvc"
		payload = map[string]any{
			"acctID":    conn.AccountID,
			"username":  conn.Username,
			"appID":     creds.AppKey,
			"appSecret": creds.AppSecret,
			"lcid":      2052,
		}
	} else {
		endpoint = base + "/Kingdee.BOS.WebApi.ServicesStub.AuthService.ValidateUser.common.kdsvc"
		payload = map[string]any{
			"acctID":   conn.AccountID,
			"username": conn.Username,
			"password": creds.Password,
			"lcid":     2052,
		}
	}
	bodyBytes, _ := json.Marshal(payload)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(creds.Token) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+creds.Token)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("request kingdee login: %s", ScrubSecrets(err.Error(), creds.RawSecretValues()...))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxAdapterResponseBytes))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("kingdee login HTTP %d", resp.StatusCode)
	}
	var loginResp struct {
		LoginResultType int    `json:"LoginResultType"`
		Message         string `json:"Message"`
		KDSVCSessionId  string `json:"KDSVCSessionId"`
	}
	if err := json.Unmarshal(raw, &loginResp); err != nil {
		return "", fmt.Errorf("decode kingdee login response: %w", err)
	}
	if loginResp.LoginResultType != 1 {
		msg := strings.TrimSpace(loginResp.Message)
		if msg == "" {
			msg = fmt.Sprintf("LoginResultType=%d", loginResp.LoginResultType)
		}
		return "", fmt.Errorf("kingdee login rejected: %s", ScrubSecrets(msg, creds.RawSecretValues()...))
	}
	session := loginResp.KDSVCSessionId
	for _, c := range resp.Cookies() {
		if c.Name == "kdservice-sessionid" && c.Value != "" {
			session = c.Value
		}
	}
	return session, nil
}

func (a *KingdeeK3CloudAdapter) FetchBatch(ctx context.Context, conn *ERPConnection, creds ConnectionCredentials, entityType, cursor string, limit int, req SyncRunInput) (AdapterBatch, error) {
	if len(req.Rows) > 0 {
		return filterIncrementalRows(req.Rows, resolveCursorField(conn, entityType), cursor, limit), nil
	}
	if err := ValidateEndpointURL(a.Kind(), conn.EndpointURL, a.secOpts); err != nil {
		return AdapterBatch{}, err
	}
	client := NewSafeHTTPClient(a.Kind(), time.Duration(conn.TimeoutSeconds)*time.Second, a.secOpts)
	sessionID, err := a.login(ctx, client, conn, creds)
	if err != nil {
		return AdapterBatch{}, err
	}

	preset := FindMappingPreset(a.Kind(), entityType)
	formID := strings.TrimSpace(conn.SourceViewOrForm)
	if formID == "" {
		formID = preset.SourceObject
	}
	fieldMap := mergeFieldMappings(preset.Fields, conn.FieldMapping)
	cursorCol := resolveCursorField(conn, entityType)
	fieldKeys := orderedSourceFields(fieldMap, cursorCol)

	filterStr := ""
	if strings.TrimSpace(cursor) != "" {
		filterStr = fmt.Sprintf("%s > '%s'", SanitizeFilterLiteral(cursorCol), SanitizeFilterLiteral(cursor))
	}

	queryPayload := map[string]any{
		"data": map[string]any{
			"FormId":       formID,
			"FieldKeys":    strings.Join(fieldKeys, ","),
			"FilterString": filterStr,
			"OrderString":  cursorCol + " ASC",
			"StartRow":     0,
			"Limit":        limit,
		},
	}
	bodyBytes, _ := json.Marshal(queryPayload)
	base := strings.TrimRight(strings.TrimSpace(conn.EndpointURL), "/")
	endpoint := base + "/Kingdee.BOS.WebApi.ServicesStub.DynamicFormService.ExecuteBillQuery.common.kdsvc"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return AdapterBatch{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if sessionID != "" {
		httpReq.Header.Set("kdservice-sessionid", sessionID)
		httpReq.AddCookie(&http.Cookie{Name: "kdservice-sessionid", Value: sessionID})
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		secrets := append(creds.RawSecretValues(), sessionID)
		return AdapterBatch{}, fmt.Errorf("kingdee query failed: %s", ScrubSecrets(err.Error(), secrets...))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxAdapterResponseBytes))
	if resp.StatusCode >= 400 {
		return AdapterBatch{}, fmt.Errorf("kingdee ExecuteBillQuery HTTP %d", resp.StatusCode)
	}

	rows, err := parseKingdeeRows(raw, fieldKeys)
	if err != nil {
		return AdapterBatch{}, err
	}
	return filterIncrementalRows(rows, cursorCol, cursor, limit), nil
}

func parseKingdeeRows(raw []byte, fieldKeys []string) ([]map[string]any, error) {
	// Standard Kingdee ExecuteBillQuery returns [][]any aligned with FieldKeys.
	var matrix [][]any
	if err := json.Unmarshal(raw, &matrix); err == nil {
		out := make([]map[string]any, 0, len(matrix))
		for _, arr := range matrix {
			row := make(map[string]any, len(fieldKeys))
			for i, k := range fieldKeys {
				if i < len(arr) {
					row[k] = arr[i]
				}
			}
			out = append(out, row)
		}
		return out, nil
	}
	// Fallback: structured object list {"rows": [...]} or [...].
	var objList []map[string]any
	if err := json.Unmarshal(raw, &objList); err == nil {
		return objList, nil
	}
	var wrapped struct {
		Rows []map[string]any `json:"rows"`
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil {
		if len(wrapped.Rows) > 0 {
			return wrapped.Rows, nil
		}
		return wrapped.Data, nil
	}
	return nil, fmt.Errorf("unrecognized kingdee ExecuteBillQuery response format")
}

// --- 2. Yonyou YonSuite / U8 OpenAPI Adapter ---

type YonyouYonSuiteAdapter struct {
	secOpts URLSecurityOptions
}

func (a *YonyouYonSuiteAdapter) Kind() string { return AdapterYonyouYonSuite }

func (a *YonyouYonSuiteAdapter) TestConnection(ctx context.Context, conn *ERPConnection, creds ConnectionCredentials) (TestConnectionResult, error) {
	started := time.Now()
	res := TestConnectionResult{
		ConnectionID: conn.ConnectionID,
		AdapterKind:  a.Kind(),
		TestedAt:     started.UTC(),
		Checks:       []string{},
	}
	if err := ValidateEndpointURL(a.Kind(), conn.EndpointURL, a.secOpts); err != nil {
		res.Message = ScrubSecrets(err.Error(), creds.RawSecretValues()...)
		res.LatencyMS = time.Since(started).Milliseconds()
		return res, err
	}
	res.Checks = append(res.Checks, "https_and_ssrf_guard:ok")

	client := NewSafeHTTPClient(a.Kind(), time.Duration(conn.TimeoutSeconds)*time.Second, a.secOpts)
	_, err := a.getAccessToken(ctx, client, conn, creds)
	res.LatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		res.Message = ScrubSecrets(err.Error(), creds.RawSecretValues()...)
		return res, fmt.Errorf("yonyou auth failed: %s", res.Message)
	}
	res.Checks = append(res.Checks, "yonyou_openapi_token:ok")
	res.OK = true
	res.Message = "用友 YonSuite/OpenAPI 鉴权连通正常"
	return res, nil
}

func (a *YonyouYonSuiteAdapter) getAccessToken(ctx context.Context, client *http.Client, conn *ERPConnection, creds ConnectionCredentials) (string, error) {
	if strings.TrimSpace(creds.Token) != "" && strings.TrimSpace(creds.AppSecret) == "" {
		return strings.TrimSpace(creds.Token), nil
	}
	base := strings.TrimRight(strings.TrimSpace(conn.EndpointURL), "/")
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	appKey := strings.TrimSpace(creds.AppKey)
	if appKey == "" {
		appKey = strings.TrimSpace(conn.Username)
	}
	signPayload := fmt.Sprintf("appKey%stimestamp%s", appKey, ts)
	mac := hmac.New(sha256.New, []byte(creds.AppSecret))
	mac.Write([]byte(signPayload))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	qs := url.Values{}
	qs.Set("appKey", appKey)
	qs.Set("timestamp", ts)
	qs.Set("signature", signature)
	endpoint := base + "/iuap-api-auth/open-auth/selfAppAuth/getAccessToken?" + qs.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		secrets := append(creds.RawSecretValues(), signature, url.QueryEscape(signature))
		return "", fmt.Errorf("request yonyou token: %s", ScrubSecrets(err.Error(), secrets...))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxAdapterResponseBytes))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("yonyou token HTTP %d", resp.StatusCode)
	}
	var tokResp struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Data    struct {
			AccessToken string `json:"access_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &tokResp); err != nil {
		return "", fmt.Errorf("decode yonyou token response: %w", err)
	}
	if tokResp.Code != "" && tokResp.Code != "00000" && tokResp.Code != "200" {
		return "", fmt.Errorf("yonyou token rejected (%s): %s", tokResp.Code, ScrubSecrets(tokResp.Message, creds.RawSecretValues()...))
	}
	if strings.TrimSpace(tokResp.Data.AccessToken) == "" {
		return "", fmt.Errorf("yonyou returned empty access_token")
	}
	return tokResp.Data.AccessToken, nil
}

func (a *YonyouYonSuiteAdapter) FetchBatch(ctx context.Context, conn *ERPConnection, creds ConnectionCredentials, entityType, cursor string, limit int, req SyncRunInput) (AdapterBatch, error) {
	if len(req.Rows) > 0 {
		return filterIncrementalRows(req.Rows, resolveCursorField(conn, entityType), cursor, limit), nil
	}
	if err := ValidateEndpointURL(a.Kind(), conn.EndpointURL, a.secOpts); err != nil {
		return AdapterBatch{}, err
	}
	client := NewSafeHTTPClient(a.Kind(), time.Duration(conn.TimeoutSeconds)*time.Second, a.secOpts)
	token, err := a.getAccessToken(ctx, client, conn, creds)
	if err != nil {
		return AdapterBatch{}, err
	}
	preset := FindMappingPreset(a.Kind(), entityType)
	sourceObj := strings.TrimSpace(conn.SourceViewOrForm)
	if sourceObj == "" {
		sourceObj = preset.SourceObject
	}
	cursorCol := resolveCursorField(conn, entityType)

	bodyObj := map[string]any{
		"pageIndex": 1,
		"pageSize":  limit,
	}
	if strings.TrimSpace(cursor) != "" {
		bodyObj["simpleVOs"] = []map[string]any{
			{"field": cursorCol, "op": "gt", "value1": cursor},
		}
	}
	bodyBytes, _ := json.Marshal(bodyObj)
	base := strings.TrimRight(strings.TrimSpace(conn.EndpointURL), "/")
	endpoint := fmt.Sprintf("%s/iuap-api-gateway/yonbip/digitalModel/%s/list?access_token=%s", base, url.PathEscape(sourceObj), url.QueryEscape(token))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return AdapterBatch{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		secrets := append(creds.RawSecretValues(), token, url.QueryEscape(token))
		return AdapterBatch{}, fmt.Errorf("yonyou query failed: %s", ScrubSecrets(err.Error(), secrets...))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxAdapterResponseBytes))
	if resp.StatusCode >= 400 {
		return AdapterBatch{}, fmt.Errorf("yonyou query HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Data    struct {
			RecordList []map[string]any `json:"recordList"`
			List       []map[string]any `json:"list"`
		} `json:"data"`
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return AdapterBatch{}, fmt.Errorf("decode yonyou response: %w", err)
	}
	if payload.Code != "" && payload.Code != "200" && payload.Code != "00000" {
		secrets := append(creds.RawSecretValues(), token, url.QueryEscape(token))
		return AdapterBatch{}, fmt.Errorf("yonyou query rejected (%s): %s", payload.Code, ScrubSecrets(payload.Message, secrets...))
	}
	rows := payload.Data.RecordList
	if len(rows) == 0 {
		rows = payload.Data.List
	}
	if len(rows) == 0 {
		rows = payload.Records
	}
	return filterIncrementalRows(rows, cursorCol, cursor, limit), nil
}

// --- 3. PostgreSQL Read-Only View Adapter (real pgx/v5) ---

type PostgresReadOnlyAdapter struct {
	secOpts URLSecurityOptions
}

func (a *PostgresReadOnlyAdapter) Kind() string { return AdapterPostgresReadOnly }

func (a *PostgresReadOnlyAdapter) TestConnection(ctx context.Context, conn *ERPConnection, creds ConnectionCredentials) (TestConnectionResult, error) {
	started := time.Now()
	res := TestConnectionResult{
		ConnectionID: conn.ConnectionID,
		AdapterKind:  a.Kind(),
		TestedAt:     started.UTC(),
		Checks:       []string{},
	}
	if err := ValidatePostgresDSN(creds.DSN, a.secOpts); err != nil {
		res.Message = ScrubSecrets(err.Error(), creds.RawSecretValues()...)
		res.LatencyMS = time.Since(started).Milliseconds()
		return res, err
	}
	res.Checks = append(res.Checks, "dsn_ssrf_guard:ok")

	sourceView := strings.TrimSpace(conn.SourceViewOrForm)
	if sourceView == "" {
		sourceView = FindMappingPreset(a.Kind(), conn.DefaultEntity).SourceObject
	}
	cursorCol := resolveCursorField(conn, conn.DefaultEntity)
	if err := ValidateReadOnlySQLConfig(sourceView, cursorCol, conn.FieldMapping); err != nil {
		res.Message = err.Error()
		res.LatencyMS = time.Since(started).Milliseconds()
		return res, err
	}
	res.Checks = append(res.Checks, "readonly_sql_identifier_guard:ok")

	pgConn, err := openReadOnlyPGConn(ctx, creds.DSN, conn.TimeoutSeconds)
	res.LatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		res.Message = ScrubSecrets(err.Error(), creds.RawSecretValues()...)
		return res, fmt.Errorf("postgres readonly connect failed: %s", res.Message)
	}
	defer pgConn.Close(ctx)
	res.Checks = append(res.Checks, "pgx_readonly_ping:ok")
	res.OK = true
	res.Message = "PostgreSQL 只读视图连接校验通过"
	return res, nil
}

func (a *PostgresReadOnlyAdapter) FetchBatch(ctx context.Context, conn *ERPConnection, creds ConnectionCredentials, entityType, cursor string, limit int, req SyncRunInput) (AdapterBatch, error) {
	sourceView := strings.TrimSpace(conn.SourceViewOrForm)
	if sourceView == "" {
		sourceView = FindMappingPreset(a.Kind(), entityType).SourceObject
	}
	cursorCol := resolveCursorField(conn, entityType)
	if err := ValidateReadOnlySQLConfig(sourceView, cursorCol, conn.FieldMapping); err != nil {
		return AdapterBatch{}, err
	}
	// Support inline rows when explicitly supplied (e.g., offline replay), still enforcing SQL identifier guards above.
	if len(req.Rows) > 0 {
		return filterIncrementalRows(req.Rows, cursorCol, cursor, limit), nil
	}
	if err := ValidatePostgresDSN(creds.DSN, a.secOpts); err != nil {
		return AdapterBatch{}, err
	}
	pgConn, err := openReadOnlyPGConn(ctx, creds.DSN, conn.TimeoutSeconds)
	if err != nil {
		return AdapterBatch{}, fmt.Errorf("postgres readonly connect: %s", ScrubSecrets(err.Error(), creds.RawSecretValues()...))
	}
	defer pgConn.Close(ctx)

	tx, err := pgConn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return AdapterBatch{}, fmt.Errorf("begin read-only transaction: %s", ScrubSecrets(err.Error(), creds.RawSecretValues()...))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Every identifier is strictly validated against ^[a-zA-Z_][a-zA-Z0-9_.]*$ with zero DDL/DML tokens;
	// all runtime filter values ($1, $2) are strictly parameterized.
	qView := quoteValidatedIdent(sourceView)
	qCursor := quoteValidatedIdent(cursorCol)
	querySQL := fmt.Sprintf("SELECT * FROM %s WHERE ($1 = '' OR %s::text > $1) ORDER BY %s ASC LIMIT $2", qView, qCursor, qCursor)

	pgRows, err := tx.Query(ctx, querySQL, cursor, limit)
	if err != nil {
		return AdapterBatch{}, fmt.Errorf("query read-only view %s: %s", sourceView, ScrubSecrets(err.Error(), creds.RawSecretValues()...))
	}
	defer pgRows.Close()

	descs := pgRows.FieldDescriptions()
	rows := make([]map[string]any, 0, 32)
	for pgRows.Next() {
		vals, err := pgRows.Values()
		if err != nil {
			return AdapterBatch{}, fmt.Errorf("scan row: %w", err)
		}
		row := make(map[string]any, len(descs))
		for i, d := range descs {
			v := vals[i]
			if t, ok := v.(time.Time); ok {
				row[string(d.Name)] = t.UTC().Format(time.RFC3339)
			} else {
				row[string(d.Name)] = v
			}
		}
		rows = append(rows, row)
	}
	if err := pgRows.Err(); err != nil {
		return AdapterBatch{}, fmt.Errorf("iterate rows: %w", err)
	}
	return filterIncrementalRows(rows, cursorCol, cursor, limit), nil
}

func openReadOnlyPGConn(ctx context.Context, dsn string, timeoutSeconds int) (*pgx.Conn, error) {
	if timeoutSeconds <= 0 {
		timeoutSeconds = DefaultTimeoutSeconds
	}
	dialCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres DSN: %s", ScrubSecrets(err.Error(), dsn))
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	conn, err := pgx.ConnectConfig(dialCtx, cfg)
	if err != nil {
		return nil, err
	}
	if err := conn.Ping(dialCtx); err != nil {
		_ = conn.Close(dialCtx)
		return nil, err
	}
	return conn, nil
}

func quoteValidatedIdent(ident string) string {
	parts := strings.Split(ident, ".")
	for i, p := range parts {
		parts[i] = `"` + p + `"`
	}
	return strings.Join(parts, ".")
}

// --- 4. MySQL / CSV Bridge Adapter ---

type MySQLCSVBridgeAdapter struct{}

func (a *MySQLCSVBridgeAdapter) Kind() string { return AdapterMySQLCSVBridge }

func (a *MySQLCSVBridgeAdapter) TestConnection(_ context.Context, conn *ERPConnection, _ ConnectionCredentials) (TestConnectionResult, error) {
	now := time.Now().UTC()
	checks := []string{"csv_bridge_ready:ok"}
	if strings.TrimSpace(conn.SourceViewOrForm) != "" {
		if err := ValidateSQLIdentifier(conn.SourceViewOrForm); err != nil {
			return TestConnectionResult{
				ConnectionID: conn.ConnectionID,
				AdapterKind:  a.Kind(),
				OK:           false,
				Message:      err.Error(),
				Checks:       checks,
				TestedAt:     now,
			}, err
		}
		checks = append(checks, "source_view_identifier:ok")
	}
	return TestConnectionResult{
		ConnectionID: conn.ConnectionID,
		AdapterKind:  a.Kind(),
		OK:           true,
		LatencyMS:    1,
		Message:      "MySQL/CSV 增量快照桥接就绪",
		Checks:       checks,
		TestedAt:     now,
	}, nil
}

func (a *MySQLCSVBridgeAdapter) FetchBatch(_ context.Context, conn *ERPConnection, _ ConnectionCredentials, entityType, cursor string, limit int, req SyncRunInput) (AdapterBatch, error) {
	cursorCol := resolveCursorField(conn, entityType)
	if strings.TrimSpace(req.CSVData) != "" {
		rows, err := parseCSVRows(req.CSVData)
		if err != nil {
			return AdapterBatch{}, err
		}
		return filterIncrementalRows(rows, cursorCol, cursor, limit), nil
	}
	return filterIncrementalRows(req.Rows, cursorCol, cursor, limit), nil
}

func parseCSVRows(raw string) ([]map[string]any, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(raw), "\uFEFF")
	if cleaned == "" {
		return nil, nil
	}
	r := csv.NewReader(strings.NewReader(cleaned))
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%w: parse csv_data: %v", ErrInvalidInput, err)
	}
	if len(records) < 2 {
		return nil, nil
	}
	headers := make([]string, len(records[0]))
	for i, h := range records[0] {
		headers[i] = strings.TrimSpace(h)
	}
	out := make([]map[string]any, 0, len(records)-1)
	for _, rec := range records[1:] {
		row := make(map[string]any, len(headers))
		nonEmpty := false
		for i, h := range headers {
			if h == "" {
				continue
			}
			val := ""
			if i < len(rec) {
				val = strings.TrimSpace(rec[i])
			}
			if val != "" {
				nonEmpty = true
			}
			row[h] = val
		}
		if nonEmpty {
			out = append(out, row)
		}
	}
	return out, nil
}

// --- 5. Structured Payload Adapter ---

type StructuredPayloadAdapter struct{}

func (a *StructuredPayloadAdapter) Kind() string { return AdapterStructuredPayload }

func (a *StructuredPayloadAdapter) TestConnection(_ context.Context, conn *ERPConnection, _ ConnectionCredentials) (TestConnectionResult, error) {
	return TestConnectionResult{
		ConnectionID: conn.ConnectionID,
		AdapterKind:  a.Kind(),
		OK:           true,
		LatencyMS:    1,
		Message:      "结构化增量直灌与演练通道就绪",
		Checks:       []string{"structured_payload_ready:ok"},
		TestedAt:     time.Now().UTC(),
	}, nil
}

func (a *StructuredPayloadAdapter) FetchBatch(_ context.Context, conn *ERPConnection, _ ConnectionCredentials, entityType, cursor string, limit int, req SyncRunInput) (AdapterBatch, error) {
	cursorCol := resolveCursorField(conn, entityType)
	if strings.TrimSpace(req.CSVData) != "" && len(req.Rows) == 0 {
		rows, err := parseCSVRows(req.CSVData)
		if err != nil {
			return AdapterBatch{}, err
		}
		return filterIncrementalRows(rows, cursorCol, cursor, limit), nil
	}
	return filterIncrementalRows(req.Rows, cursorCol, cursor, limit), nil
}

// --- Shared Adapter Helpers ---

func resolveCursorField(conn *ERPConnection, entityType string) string {
	if conn != nil && strings.TrimSpace(conn.CursorField) != "" {
		return strings.TrimSpace(conn.CursorField)
	}
	return FindMappingPreset(conn.AdapterKind, entityType).CursorField
}

func mergeFieldMappings(base, override map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		if strings.TrimSpace(v) != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

func orderedSourceFields(fieldMap map[string]string, cursorCol string) []string {
	seen := map[string]bool{}
	keys := make([]string, 0, len(fieldMap)+1)
	for _, v := range fieldMap {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		keys = append(keys, v)
	}
	if cursorCol != "" && !seen[cursorCol] {
		keys = append(keys, cursorCol)
	}
	sort.Strings(keys)
	return keys
}

func filterIncrementalRows(rows []map[string]any, cursorCol, lastCursor string, limit int) AdapterBatch {
	if limit <= 0 || limit > MaxBatchLimit {
		limit = DefaultBatchLimit
	}
	filtered := make([]map[string]any, 0, len(rows))
	highWatermark := lastCursor
	for _, row := range rows {
		curVal := extractStringValue(row, cursorCol)
		if curVal == "" {
			curVal = extractStringValue(row, "updated_at")
		}
		// Incremental watermark filtering: skip rows with cursor <= lastCursor when both are present.
		if lastCursor != "" && curVal != "" && curVal <= lastCursor {
			continue
		}
		filtered = append(filtered, row)
		if curVal != "" && curVal > highWatermark {
			highWatermark = curVal
		}
		if len(filtered) >= limit {
			break
		}
	}
	return AdapterBatch{
		Rows:       filtered,
		NextCursor: highWatermark,
	}
}

func extractStringValue(row map[string]any, key string) string {
	if row == nil || key == "" {
		return ""
	}
	if v, ok := row[key]; ok && v != nil {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	// Support dot-separated nested maps (e.g. FCustId.FName).
	if strings.Contains(key, ".") {
		parts := strings.Split(key, ".")
		var cur any = row
		for _, p := range parts {
			m, ok := cur.(map[string]any)
			if !ok {
				return ""
			}
			cur = m[p]
		}
		if cur != nil {
			return strings.TrimSpace(fmt.Sprint(cur))
		}
	}
	return ""
}
