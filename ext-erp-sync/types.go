package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultPluginSlug    = "ext-erp-sync"
	DefaultPluginVersion = "1.0.0"

	DefaultBatchLimit     = 200
	MaxBatchLimit         = 2000
	DefaultTimeoutSeconds = 30
	MaxTimeoutSeconds     = 120
	DefaultRateLimitRPM   = 60
	MaxSampleDiffs        = 25
)

// Supported ERP / database adapter kinds.
const (
	AdapterKingdeeK3Cloud    = "kingdee_k3cloud"
	AdapterYonyouYonSuite    = "yonyou_yonsuite"
	AdapterPostgresReadOnly  = "postgres_readonly"
	AdapterMySQLCSVBridge    = "mysql_csv_bridge"
	AdapterStructuredPayload = "structured_payload"
)

// Supported canonical business entities.
const (
	EntityCustomers   = "customers"
	EntityProducts    = "products"
	EntityInventory   = "inventory"
	EntityOrders      = "orders"
	EntityReceivables = "receivables"
	EntityInvoices    = "invoices"
)

// Conflict states and resolutions.
const (
	ConflictNone         = "none"
	ConflictPending      = "conflict"
	ResolutionKeepSource = "keep_source"
	ResolutionKeepLocal  = "keep_local"
	ResolutionSkip       = "skip"
)

// Sync status constants.
const (
	SyncStatusCompleted = "completed"
	SyncStatusDryRun    = "dry_run"
	SyncStatusPartial   = "partial_error"
	SyncStatusFailed    = "failed"
)

// Error sentinels.
var (
	ErrInvalidInput    = errors.New("invalid input")
	ErrNotFound        = errors.New("not found")
	ErrSecurityBlocked = errors.New("security policy blocked request")
	ErrSQLUnsafe       = errors.New("read-only SQL safety check failed")
	ErrConflict        = errors.New("sync record conflict")
	ErrUnauthorized    = errors.New("unauthorized")
	ErrForbidden       = errors.New("forbidden")
)

var validAdapterKinds = map[string]bool{
	AdapterKingdeeK3Cloud:    true,
	AdapterYonyouYonSuite:    true,
	AdapterPostgresReadOnly:  true,
	AdapterMySQLCSVBridge:    true,
	AdapterStructuredPayload: true,
}

var validEntityTypes = map[string]bool{
	EntityCustomers:   true,
	EntityProducts:    true,
	EntityInventory:   true,
	EntityOrders:      true,
	EntityReceivables: true,
	EntityInvoices:    true,
}

var validResolutions = map[string]bool{
	ResolutionKeepSource: true,
	ResolutionKeepLocal:  true,
	ResolutionSkip:       true,
}

func IsValidAdapterKind(kind string) bool {
	return validAdapterKinds[strings.TrimSpace(strings.ToLower(kind))]
}

func IsValidEntityType(entity string) bool {
	return validEntityTypes[strings.TrimSpace(strings.ToLower(entity))]
}

func IsValidResolution(res string) bool {
	return validResolutions[strings.TrimSpace(strings.ToLower(res))]
}

// ConnectionCredentials holds write-only secret material.
// It is NEVER serialized into connection list/detail API responses or logged.
type ConnectionCredentials struct {
	AppKey    string `json:"-"`
	AppSecret string `json:"-"`
	Password  string `json:"-"`
	Token     string `json:"-"`
	DSN       string `json:"-"`
}

// RawSecretValues returns all non-empty secret strings for scrubbing.
func (c ConnectionCredentials) RawSecretValues() []string {
	var out []string
	for _, s := range []string{c.AppSecret, c.Password, c.Token, c.DSN} {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// PrimarySecret returns the primary secret string used only to compute a non-reversible mask.
func (c ConnectionCredentials) PrimarySecret() string {
	for _, s := range []string{c.DSN, c.AppSecret, c.Token, c.Password} {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// ERPConnection is the safe, displayable connection model (zero plaintext secrets).
type ERPConnection struct {
	ConnectionID     string            `json:"connection_id"`
	Name             string            `json:"name"`
	AdapterKind      string            `json:"adapter_kind"`
	EndpointURL      string            `json:"endpoint_url,omitempty"`
	DatabaseLabel    string            `json:"database_label,omitempty"`
	AccountID        string            `json:"account_id,omitempty"`
	Username         string            `json:"username,omitempty"`
	SecretRef        string            `json:"secret_ref,omitempty"`
	SecretMask       string            `json:"secret_mask,omitempty"`
	HasSecret        bool              `json:"has_secret"`
	DefaultEntity    string            `json:"default_entity"`
	SourceViewOrForm string            `json:"source_view_or_form,omitempty"`
	CursorField      string            `json:"cursor_field"`
	FieldMapping     map[string]string `json:"field_mapping,omitempty"`
	RateLimitRPM     int               `json:"rate_limit_rpm"`
	TimeoutSeconds   int               `json:"timeout_seconds"`
	Enabled          bool              `json:"enabled"`
	LastTestStatus   string            `json:"last_test_status"`
	LastTestMessage  string            `json:"last_test_message,omitempty"`
	LastTestedAt     *time.Time        `json:"last_tested_at,omitempty"`
	Cursors          []SyncCursor      `json:"cursors,omitempty"`
	CreatedBy        string            `json:"created_by,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

// UpsertConnectionInput creates or updates an ERP or read-only database connection.
type UpsertConnectionInput struct {
	ConnectionID     string            `json:"connection_id,omitempty"`
	Name             string            `json:"name"`
	AdapterKind      string            `json:"adapter_kind"`
	EndpointURL      string            `json:"endpoint_url,omitempty"`
	DatabaseLabel    string            `json:"database_label,omitempty"`
	AccountID        string            `json:"account_id,omitempty"`
	Username         string            `json:"username,omitempty"`
	AppKey           string            `json:"app_key,omitempty"`
	AppSecret        string            `json:"app_secret,omitempty"`
	Password         string            `json:"password,omitempty"`
	Token            string            `json:"token,omitempty"`
	DSN              string            `json:"dsn,omitempty"`
	SecretRef        string            `json:"secret_ref,omitempty"`
	DefaultEntity    string            `json:"default_entity,omitempty"`
	SourceViewOrForm string            `json:"source_view_or_form,omitempty"`
	CursorField      string            `json:"cursor_field,omitempty"`
	FieldMapping     map[string]string `json:"field_mapping,omitempty"`
	RateLimitRPM     int               `json:"rate_limit_rpm,omitempty"`
	TimeoutSeconds   int               `json:"timeout_seconds,omitempty"`
	Enabled          *bool             `json:"enabled,omitempty"`
	CreatedBy        string            `json:"-"`
}

// SyncCursor tracks incremental watermark progress per (connection_id, entity_type).
type SyncCursor struct {
	ConnectionID string     `json:"connection_id"`
	EntityType   string     `json:"entity_type"`
	LastCursor   string     `json:"last_cursor"`
	LastSyncedAt *time.Time `json:"last_synced_at,omitempty"`
	LastRunID    string     `json:"last_run_id,omitempty"`
	RecordsTotal int64      `json:"records_total"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// TestConnectionResult summarizes read-only validation and connectivity checks.
type TestConnectionResult struct {
	ConnectionID string    `json:"connection_id"`
	AdapterKind  string    `json:"adapter_kind"`
	OK           bool      `json:"ok"`
	LatencyMS    int64     `json:"latency_ms"`
	Message      string    `json:"message"`
	Checks       []string  `json:"checks"`
	TestedAt     time.Time `json:"tested_at"`
}

// SyncRunInput triggers an incremental sync or dry-run reconciliation preview.
type SyncRunInput struct {
	ConnectionID   string           `json:"connection_id"`
	EntityType     string           `json:"entity_type,omitempty"`
	DryRun         bool             `json:"dry_run"`
	CursorOverride string           `json:"cursor_override,omitempty"`
	ResetCursor    bool             `json:"reset_cursor,omitempty"`
	BatchLimit     int              `json:"batch_limit,omitempty"`
	ConflictPolicy string           `json:"conflict_policy,omitempty"` // "auto" (default) | "flag_all_updates"
	Rows           []map[string]any `json:"rows,omitempty"`
	CSVData        string           `json:"csv_data,omitempty"`
	TriggeredBy    string           `json:"-"`
}

// DiffSample shows a concrete field-level diff entry in a dry-run or sync report.
type DiffSample struct {
	ExternalID      string                 `json:"external_id"`
	Code            string                 `json:"code,omitempty"`
	Name            string                 `json:"name,omitempty"`
	Action          string                 `json:"action"` // created | updated | conflict | error
	Reason          string                 `json:"reason,omitempty"`
	AmountBefore    int64                  `json:"amount_before_cents,omitempty"`
	AmountAfter     int64                  `json:"amount_after_cents,omitempty"`
	FieldChanges    map[string]FieldChange `json:"field_changes,omitempty"`
	SourceUpdatedAt string                 `json:"source_updated_at,omitempty"`
}

// FieldChange captures before/after values for one changed field.
type FieldChange struct {
	Before any `json:"before"`
	After  any `json:"after"`
}

// RowError captures a row-level normalization or validation failure.
type RowError struct {
	RowIndex   int    `json:"row_index"`
	ExternalID string `json:"external_id,omitempty"`
	Message    string `json:"message"`
}

// ReconciliationSummary reconciles exact integer-cent totals between source batch and local ledger.
type ReconciliationSummary struct {
	SourceRowCount     int              `json:"source_row_count"`
	ValidRowCount      int              `json:"valid_row_count"`
	SourceAmountCents  int64            `json:"source_amount_cents"`
	SyncedAmountCents  int64            `json:"synced_amount_cents"`
	DeltaAmountCents   int64            `json:"delta_amount_cents"`
	CurrencyTotals     map[string]int64 `json:"currency_totals_cents,omitempty"`
	DryRunZeroMutation bool             `json:"dry_run_zero_mutation"`
}

// SyncRunReport is the full audit record and reconciliation output of one sync invocation.
type SyncRunReport struct {
	RunID          string                `json:"run_id"`
	ConnectionID   string                `json:"connection_id"`
	ConnectionName string                `json:"connection_name"`
	AdapterKind    string                `json:"adapter_kind"`
	EntityType     string                `json:"entity_type"`
	DryRun         bool                  `json:"dry_run"`
	Status         string                `json:"status"`
	CursorBefore   string                `json:"cursor_before"`
	CursorAfter    string                `json:"cursor_after"`
	CreatedCount   int                   `json:"created_count"`
	UpdatedCount   int                   `json:"updated_count"`
	UnchangedCount int                   `json:"unchanged_count"`
	ConflictCount  int                   `json:"conflict_count"`
	ErrorCount     int                   `json:"error_count"`
	SampleDiffs    []DiffSample          `json:"sample_diffs"`
	RowErrors      []RowError            `json:"row_errors,omitempty"`
	Reconciliation ReconciliationSummary `json:"reconciliation"`
	TriggeredBy    string                `json:"triggered_by,omitempty"`
	StartedAt      time.Time             `json:"started_at"`
	FinishedAt     time.Time             `json:"finished_at"`
}

// SyncedRecord is one normalized, checksum-tracked business entity synced from an ERP or database.
type SyncedRecord struct {
	RecordID            string         `json:"record_id"`
	ConnectionID        string         `json:"connection_id"`
	EntityType          string         `json:"entity_type"`
	ExternalID          string         `json:"external_id"`
	Code                string         `json:"code"`
	Name                string         `json:"name"`
	Status              string         `json:"status"`
	Currency            string         `json:"currency"`
	AmountCents         int64          `json:"amount_cents"`
	AmountDisplay       string         `json:"amount_display"`
	Quantity            int64          `json:"quantity"`
	RecordDate          string         `json:"record_date,omitempty"`
	SourceUpdatedAt     string         `json:"source_updated_at,omitempty"`
	ContentSHA256       string         `json:"content_sha256"`
	Version             int            `json:"version"`
	LocalModified       bool           `json:"local_modified"`
	Payload             map[string]any `json:"payload"`
	ConflictState       string         `json:"conflict_state"`
	ConflictReason      string         `json:"conflict_reason,omitempty"`
	ConflictPayload     map[string]any `json:"conflict_payload,omitempty"`
	ConflictAmountCents int64          `json:"conflict_amount_cents,omitempty"`
	ConflictSHA256      string         `json:"conflict_sha256,omitempty"`
	ConflictDetectedAt  *time.Time     `json:"conflict_detected_at,omitempty"`
	ResolvedAt          *time.Time     `json:"resolved_at,omitempty"`
	ResolvedBy          string         `json:"resolved_by,omitempty"`
	Resolution          string         `json:"resolution,omitempty"`
	LastRunID           string         `json:"last_run_id,omitempty"`
	CreatedAt           time.Time      `json:"created_at"`
	UpdatedAt           time.Time      `json:"updated_at"`
}

// ListRecordsFilter filters synced records.
type ListRecordsFilter struct {
	ConnectionID  string `json:"connection_id,omitempty"`
	EntityType    string `json:"entity_type,omitempty"`
	ConflictState string `json:"conflict_state,omitempty"`
	Query         string `json:"q,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

// ResolveConflictInput resolves a detected conflict on a synced record.
type ResolveConflictInput struct {
	RecordID   string `json:"record_id"`
	Resolution string `json:"resolution"` // keep_source | keep_local | skip
	Note       string `json:"note,omitempty"`
	ResolvedBy string `json:"-"`
}

// ERPSummary summarizes overall sync plugin telemetry for the workbench header cards.
type ERPSummary struct {
	ConnectionsTotal int   `json:"connections_total"`
	ActiveRunsTotal  int   `json:"runs_total"`
	RecordsTotal     int   `json:"records_total"`
	ConflictsOpen    int   `json:"conflicts_open"`
	TotalAmountCents int64 `json:"total_amount_cents"`
}

// FieldMappingPreset describes a built-in ERP object/form mapping template.
type FieldMappingPreset struct {
	AdapterKind   string            `json:"adapter_kind"`
	EntityType    string            `json:"entity_type"`
	SourceObject  string            `json:"source_object"`
	CursorField   string            `json:"cursor_field"`
	DescriptionZH string            `json:"description_zh"`
	Fields        map[string]string `json:"fields"` // canonical_field -> source_field
}

// BuiltinMappingPresets returns built-in field mapping templates for Kingdee, Yonyou, and SQL/Bridge.
func BuiltinMappingPresets() []FieldMappingPreset {
	return []FieldMappingPreset{
		// Kingdee K3Cloud presets
		{
			AdapterKind: AdapterKingdeeK3Cloud, EntityType: EntityCustomers, SourceObject: "BD_CUSTOMER", CursorField: "FModifyDate",
			DescriptionZH: "金蝶云星空客户档案 (BD_CUSTOMER)",
			Fields: map[string]string{
				"external_id": "FCUSTID", "code": "FNumber", "name": "FName", "status": "FDocumentStatus",
				"currency": "FTRADINGCURRID", "amount": "FCreditAmount", "record_date": "FCreateDate", "updated_at": "FModifyDate",
			},
		},
		{
			AdapterKind: AdapterKingdeeK3Cloud, EntityType: EntityProducts, SourceObject: "BD_MATERIAL", CursorField: "FModifyDate",
			DescriptionZH: "金蝶云星空物料/商品 (BD_MATERIAL)",
			Fields: map[string]string{
				"external_id": "FMATERIALID", "code": "FNumber", "name": "FName", "status": "FDocumentStatus",
				"currency": "FCurrencyId", "amount": "FRefCost", "quantity": "FMinPOQty", "updated_at": "FModifyDate",
			},
		},
		{
			AdapterKind: AdapterKingdeeK3Cloud, EntityType: EntityInventory, SourceObject: "STK_Inventory", CursorField: "FUpdateTime",
			DescriptionZH: "金蝶云星空即时库存 (STK_Inventory)",
			Fields: map[string]string{
				"external_id": "FID", "code": "FMaterialId.FNumber", "name": "FMaterialId.FName", "status": "FStockStatusId",
				"quantity": "FBaseQty", "amount": "FStockAmount", "updated_at": "FUpdateTime",
			},
		},
		{
			AdapterKind: AdapterKingdeeK3Cloud, EntityType: EntityOrders, SourceObject: "SAL_SaleOrder", CursorField: "FModifyDate",
			DescriptionZH: "金蝶云星空销售订单 (SAL_SaleOrder)",
			Fields: map[string]string{
				"external_id": "FID", "code": "FBillNo", "name": "FCustId.FName", "status": "FDocumentStatus",
				"currency": "FSettleCurrId", "amount": "FBillAllAmount", "quantity": "FQty", "record_date": "FDate", "updated_at": "FModifyDate",
			},
		},
		{
			AdapterKind: AdapterKingdeeK3Cloud, EntityType: EntityReceivables, SourceObject: "AR_receivable", CursorField: "FModifyDate",
			DescriptionZH: "金蝶云星空应收单 (AR_receivable)",
			Fields: map[string]string{
				"external_id": "FID", "code": "FBillNo", "name": "FCUSTOMERID.FName", "status": "FDocumentStatus",
				"currency": "FCURRENCYID", "amount": "FALLAMOUNTFOR", "record_date": "FDATE", "updated_at": "FModifyDate",
			},
		},
		{
			AdapterKind: AdapterKingdeeK3Cloud, EntityType: EntityInvoices, SourceObject: "IV_SalesInvoice", CursorField: "FModifyDate",
			DescriptionZH: "金蝶云星空销售发票 (IV_SalesInvoice)",
			Fields: map[string]string{
				"external_id": "FID", "code": "FBillNo", "name": "FCustId.FName", "status": "FDocumentStatus",
				"currency": "FCurrencyID", "amount": "FAllAmountFor", "record_date": "FDate", "updated_at": "FModifyDate",
			},
		},
		// Yonyou YonSuite/U8 presets
		{
			AdapterKind: AdapterYonyouYonSuite, EntityType: EntityCustomers, SourceObject: "customer", CursorField: "pubts",
			DescriptionZH: "用友 YonSuite 客户档案 (customer)",
			Fields: map[string]string{
				"external_id": "id", "code": "code", "name": "name", "status": "stopstatus",
				"currency": "currency", "amount": "creditLimit", "updated_at": "pubts",
			},
		},
		{
			AdapterKind: AdapterYonyouYonSuite, EntityType: EntityProducts, SourceObject: "product", CursorField: "pubts",
			DescriptionZH: "用友 YonSuite 商品/SKU (product)",
			Fields: map[string]string{
				"external_id": "id", "code": "code", "name": "name", "status": "status",
				"currency": "currency", "amount": "salePrice", "quantity": "minOrderQty", "updated_at": "pubts",
			},
		},
		{
			AdapterKind: AdapterYonyouYonSuite, EntityType: EntityInventory, SourceObject: "stock", CursorField: "pubts",
			DescriptionZH: "用友 YonSuite 现存量/库存 (stock)",
			Fields: map[string]string{
				"external_id": "id", "code": "productCode", "name": "productName", "status": "stockStatus",
				"quantity": "currentqty", "amount": "stockMoney", "updated_at": "pubts",
			},
		},
		{
			AdapterKind: AdapterYonyouYonSuite, EntityType: EntityOrders, SourceObject: "salesorder", CursorField: "pubts",
			DescriptionZH: "用友 YonSuite 销售订单 (salesorder)",
			Fields: map[string]string{
				"external_id": "id", "code": "code", "name": "agentName", "status": "nextStatusName",
				"currency": "currency", "amount": "payMoney", "quantity": "totalQty", "record_date": "vouchdate", "updated_at": "pubts",
			},
		},
		{
			AdapterKind: AdapterYonyouYonSuite, EntityType: EntityReceivables, SourceObject: "receivable", CursorField: "pubts",
			DescriptionZH: "用友 YonSuite 应收账款 (receivable)",
			Fields: map[string]string{
				"external_id": "id", "code": "code", "name": "customerName", "status": "verifyState",
				"currency": "oriCurrency", "amount": "oriSum", "record_date": "vouchdate", "updated_at": "pubts",
			},
		},
		{
			AdapterKind: AdapterYonyouYonSuite, EntityType: EntityInvoices, SourceObject: "invoice", CursorField: "pubts",
			DescriptionZH: "用友 YonSuite 发票与回款 (invoice)",
			Fields: map[string]string{
				"external_id": "id", "code": "invoiceNo", "name": "buyerName", "status": "invoiceStatus",
				"currency": "currency", "amount": "totalTaxAmount", "record_date": "invoiceDate", "updated_at": "pubts",
			},
		},
		// Generic SQL / Bridge defaults
		{
			AdapterKind: AdapterPostgresReadOnly, EntityType: EntityOrders, SourceObject: "v_erp_orders", CursorField: "updated_at",
			DescriptionZH: "PostgreSQL 只读视图默认映射 (v_erp_*)",
			Fields: map[string]string{
				"external_id": "external_id", "code": "code", "name": "name", "status": "status",
				"currency": "currency", "amount": "amount", "amount_cents": "amount_cents", "quantity": "quantity",
				"record_date": "record_date", "updated_at": "updated_at",
			},
		},
		{
			AdapterKind: AdapterMySQLCSVBridge, EntityType: EntityOrders, SourceObject: "csv_snapshot", CursorField: "updated_at",
			DescriptionZH: "MySQL/CSV 快照桥接默认映射",
			Fields: map[string]string{
				"external_id": "external_id", "code": "code", "name": "name", "status": "status",
				"currency": "currency", "amount": "amount", "amount_cents": "amount_cents", "quantity": "quantity",
				"record_date": "record_date", "updated_at": "updated_at",
			},
		},
	}
}

// FindMappingPreset returns the best matching preset for (adapterKind, entityType).
func FindMappingPreset(adapterKind, entityType string) FieldMappingPreset {
	kind := strings.TrimSpace(strings.ToLower(adapterKind))
	entity := strings.TrimSpace(strings.ToLower(entityType))
	for _, p := range BuiltinMappingPresets() {
		if p.AdapterKind == kind && p.EntityType == entity {
			return clonePreset(p)
		}
	}
	return FieldMappingPreset{
		AdapterKind:   kind,
		EntityType:    entity,
		SourceObject:  "v_erp_" + entity,
		CursorField:   "updated_at",
		DescriptionZH: "通用实体字段映射",
		Fields: map[string]string{
			"external_id":  "external_id",
			"code":         "code",
			"name":         "name",
			"status":       "status",
			"currency":     "currency",
			"amount":       "amount",
			"amount_cents": "amount_cents",
			"quantity":     "quantity",
			"record_date":  "record_date",
			"updated_at":   "updated_at",
		},
	}
}

func clonePreset(p FieldMappingPreset) FieldMappingPreset {
	out := p
	out.Fields = make(map[string]string, len(p.Fields))
	for k, v := range p.Fields {
		out.Fields[k] = v
	}
	return out
}

// ParseAmountCents converts decimal monetary input (string, json.Number, int, int64, float64)
// into exact integer cents (BIGINT) with zero floating-point drift.
func ParseAmountCents(v any) (int64, error) {
	if v == nil {
		return 0, nil
	}
	switch val := v.(type) {
	case int:
		return int64(val) * 100, nil
	case int32:
		return int64(val) * 100, nil
	case int64:
		return val * 100, nil
	case json.Number:
		return parseDecimalStringToCents(val.String())
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, fmt.Errorf("%w: invalid non-finite amount", ErrInvalidInput)
		}
		return parseDecimalStringToCents(strconv.FormatFloat(val, 'f', 6, 64))
	case string:
		return parseDecimalStringToCents(val)
	default:
		return parseDecimalStringToCents(fmt.Sprint(v))
	}
}

// ParseExactInt64 parses an integer value (such as amount_cents or quantity).
func ParseExactInt64(v any) (int64, error) {
	if v == nil {
		return 0, nil
	}
	switch val := v.(type) {
	case int:
		return int64(val), nil
	case int32:
		return int64(val), nil
	case int64:
		return val, nil
	case uint64:
		if val > math.MaxInt64 {
			return 0, fmt.Errorf("%w: integer overflow", ErrInvalidInput)
		}
		return int64(val), nil
	case json.Number:
		return parseIntegerString(val.String())
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, fmt.Errorf("%w: non-finite integer", ErrInvalidInput)
		}
		return parseIntegerString(strconv.FormatFloat(val, 'f', 0, 64))
	case string:
		return parseIntegerString(val)
	default:
		return parseIntegerString(fmt.Sprint(v))
	}
}

func parseIntegerString(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, ",", ""))
	if s == "" {
		return 0, nil
	}
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		frac := strings.TrimRight(s[dot+1:], "0")
		if frac != "" {
			return 0, fmt.Errorf("%w: expected integer, got %q", ErrInvalidInput, raw)
		}
		s = s[:dot]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid integer %q", ErrInvalidInput, raw)
	}
	return n, nil
}

func parseDecimalStringToCents(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	// Strip common currency prefixes and thousand separators.
	for _, prefix := range []string{"CNY", "RMB", "USD", "EUR", "HKD", "¥", "￥", "$", "€"} {
		s = strings.TrimPrefix(strings.ToUpper(s), prefix)
		s = strings.TrimPrefix(s, prefix)
	}
	s = strings.TrimSpace(strings.ReplaceAll(s, ",", ""))
	if s == "" {
		return 0, nil
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = strings.TrimPrefix(s, "-")
	} else if strings.HasPrefix(s, "+") {
		s = strings.TrimPrefix(s, "+")
	}
	if s == "" {
		return 0, fmt.Errorf("%w: empty amount", ErrInvalidInput)
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("%w: invalid decimal amount %q", ErrInvalidInput, raw)
	}
	wholeStr := parts[0]
	if wholeStr == "" {
		wholeStr = "0"
	}
	for _, ch := range wholeStr {
		if ch < '0' || ch > '9' {
			return 0, fmt.Errorf("%w: invalid decimal amount %q", ErrInvalidInput, raw)
		}
	}
	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: amount overflow %q", ErrInvalidInput, raw)
	}
	var fracCents int64
	if len(parts) == 2 {
		frac := parts[1]
		for _, ch := range frac {
			if ch < '0' || ch > '9' {
				return 0, fmt.Errorf("%w: invalid decimal amount %q", ErrInvalidInput, raw)
			}
		}
		// Trim trailing zeros beyond 2 decimal digits, then round half-up on 3rd digit if present.
		frac = strings.TrimRight(frac, "0")
		switch len(frac) {
		case 0:
			fracCents = 0
		case 1:
			fracCents = int64(frac[0]-'0') * 10
		case 2:
			fracCents = int64(frac[0]-'0')*10 + int64(frac[1]-'0')
		default:
			fracCents = int64(frac[0]-'0')*10 + int64(frac[1]-'0')
			if frac[2] >= '5' {
				fracCents++
			}
		}
	}
	if whole > (math.MaxInt64-fracCents)/100 {
		return 0, fmt.Errorf("%w: amount overflow %q", ErrInvalidInput, raw)
	}
	total := whole*100 + fracCents
	if neg {
		total = -total
	}
	return total, nil
}

// FormatCents formats exact integer cents into a 2-decimal string without float math.
func FormatCents(cents int64) string {
	neg := cents < 0
	abs := cents
	if neg {
		abs = -abs
	}
	whole := abs / 100
	frac := abs % 100
	if neg {
		return fmt.Sprintf("-%d.%02d", whole, frac)
	}
	return fmt.Sprintf("%d.%02d", whole, frac)
}

// ComputeRecordSHA256 computes a deterministic SHA-256 content checksum over canonical record fields.
func ComputeRecordSHA256(rec *SyncedRecord) string {
	canon := struct {
		EntityType  string         `json:"entity_type"`
		ExternalID  string         `json:"external_id"`
		Code        string         `json:"code"`
		Name        string         `json:"name"`
		Status      string         `json:"status"`
		Currency    string         `json:"currency"`
		AmountCents int64          `json:"amount_cents"`
		Quantity    int64          `json:"quantity"`
		RecordDate  string         `json:"record_date"`
		Payload     map[string]any `json:"payload"`
	}{
		EntityType:  rec.EntityType,
		ExternalID:  rec.ExternalID,
		Code:        rec.Code,
		Name:        rec.Name,
		Status:      rec.Status,
		Currency:    rec.Currency,
		AmountCents: rec.AmountCents,
		Quantity:    rec.Quantity,
		RecordDate:  rec.RecordDate,
		Payload:     canonicalizeMap(rec.Payload),
	}
	raw, _ := json.Marshal(canon)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func canonicalizeMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{}
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]any, len(in))
	for _, k := range keys {
		out[k] = in[k]
	}
	return out
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		cp := make(map[string]any, len(in))
		for k, v := range in {
			cp[k] = v
		}
		return cp
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
