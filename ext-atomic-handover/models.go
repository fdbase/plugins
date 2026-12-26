package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	defaultHandoverSlug            = "ext-atomic-handover"
	defaultHighValueThresholdCents = int64(5_000_000) // 50,000.00 in smallest currency unit
	defaultMaxAssetsPerPlan        = 2000
	defaultMaxPlaybookTodos        = 10

	ToolCreatePlan       = "handover.create_plan"
	ToolExecute          = "handover.execute"
	ToolRollback         = "handover.rollback"
	ToolGeneratePlaybook = "handover.generate_playbook"
	ToolGetAuditReport   = "handover.get_audit_report"
)

// HandoverType distinguishes employee offboarding vs internal role transfer.
type HandoverType string

const (
	HandoverTypeOffboarding HandoverType = "offboarding"
	HandoverTypeTransfer    HandoverType = "transfer"
)

// AssetType enumerates all 6 business asset types supported by employee handover.
type AssetType string

const (
	AssetCustomer           AssetType = "customer"
	AssetOrder              AssetType = "order"
	AssetReceivable         AssetType = "receivable"
	AssetReconciliationPage AssetType = "reconciliation_page"
	AssetApproval           AssetType = "approval"
	AssetAIAssistant        AssetType = "ai_assistant"
)

var validAssetTypes = map[AssetType]string{
	AssetCustomer:           "客户档案",
	AssetOrder:              "在途订单",
	AssetReceivable:         "未结应收账款",
	AssetReconciliationPage: "外部对账页",
	AssetApproval:           "待办审批",
	AssetAIAssistant:        "名下 AI 助手",
}

// PlanStatus represents the lifecycle state of a handover plan.
type PlanStatus string

const (
	PlanStatusDraft      PlanStatus = "draft"
	PlanStatusBlocked    PlanStatus = "blocked"
	PlanStatusExecuted   PlanStatus = "executed"
	PlanStatusRolledBack PlanStatus = "rolled_back"
)

// RiskSeverity classifies risk findings detected during dry-run planning.
type RiskSeverity string

const (
	SeverityBlocker RiskSeverity = "blocker"
	SeverityWarning RiskSeverity = "warning"
	SeverityInfo    RiskSeverity = "info"
)

var (
	ErrPlanNotFound          = errors.New("handover plan not found")
	ErrPlanBlocked           = errors.New("handover plan has blocking risks and cannot be executed")
	ErrPlanAlreadyExecuted   = errors.New("handover plan has already been executed with a different idempotency key")
	ErrPlanNotExecuted       = errors.New("handover plan has not been executed yet")
	ErrPlanAlreadyRolledBack = errors.New("handover plan has already been rolled back")
	ErrInvalidInput          = errors.New("invalid handover input")

	reAuthSecret  = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reQuerySecret = regexp.MustCompile(`(?i)([?&](?:token|access_token|secret|key|sig|signature|ticket)=)[^&\s"'<>]+`)
	reURLUserInfo = regexp.MustCompile(`(?i)((?:https?|postgres(?:ql)?)://)([^/\s@]+)@`)
)

// EmployeeInfo describes a departing/transferring or receiving employee.
type EmployeeInfo struct {
	ID         string `json:"id"`
	Name       string `json:"name,omitempty"`
	Email      string `json:"email,omitempty"`
	Department string `json:"department,omitempty"`
	Title      string `json:"title,omitempty"`
	Status     string `json:"status,omitempty"`
}

func (e EmployeeInfo) displayName() string {
	if n := strings.TrimSpace(e.Name); n != "" {
		if id := strings.TrimSpace(e.ID); id != "" {
			return fmt.Sprintf("%s (%s)", n, id)
		}
		return n
	}
	return strings.TrimSpace(e.ID)
}

// AssetItem represents a single business asset to be inventoried and transferred.
type AssetItem struct {
	ID                   string         `json:"id"`
	Type                 AssetType      `json:"type"`
	Title                string         `json:"title"`
	OwnerID              string         `json:"owner_id,omitempty"`
	AssigneeID           string         `json:"assignee_id,omitempty"`
	CustomerID           string         `json:"customer_id,omitempty"`
	CustomerName         string         `json:"customer_name,omitempty"`
	Status               string         `json:"status,omitempty"`
	AmountCents          int64          `json:"amount_cents,omitempty"`
	Currency             string         `json:"currency,omitempty"`
	OverdueDays          int            `json:"overdue_days,omitempty"`
	DueDate              string         `json:"due_date,omitempty"`
	Priority             string         `json:"priority,omitempty"`
	ExternalURL          string         `json:"external_url,omitempty"`
	ExternalAccessPolicy string         `json:"external_access_policy,omitempty"`
	Metadata             map[string]any `json:"metadata,omitempty"`
}

// CreatePlanRequest is the input for handover.create_plan.
type CreatePlanRequest struct {
	PlanID               string               `json:"plan_id,omitempty"`
	HandoverType         HandoverType         `json:"handover_type,omitempty"`
	Reason               string               `json:"reason,omitempty"`
	EffectiveDate        string               `json:"effective_date,omitempty"`
	CreatedBy            string               `json:"created_by,omitempty"`
	FromEmployee         EmployeeInfo         `json:"from_employee"`
	ToEmployee           EmployeeInfo         `json:"to_employee"`
	FallbackAssignees    map[AssetType]string `json:"fallback_assignees,omitempty"`
	Assets               []AssetItem          `json:"assets"`
	DiscoverFromOntology bool                 `json:"discover_from_ontology,omitempty"`
}

// RiskFinding describes a concrete blocker, warning, or informational finding from dry-run analysis.
type RiskFinding struct {
	Code       string       `json:"code"`
	Severity   RiskSeverity `json:"severity"`
	AssetID    string       `json:"asset_id,omitempty"`
	AssetType  AssetType    `json:"asset_type,omitempty"`
	Message    string       `json:"message"`
	Suggestion string       `json:"suggestion"`
}

// HandoverAction is one planned atomic ownership transition inside a dry-run plan.
type HandoverAction struct {
	AssetID      string         `json:"asset_id"`
	AssetType    AssetType      `json:"asset_type"`
	Title        string         `json:"title"`
	ActionKind   string         `json:"action_kind"`
	FromOwnerID  string         `json:"from_owner_id"`
	ToOwnerID    string         `json:"to_owner_id"`
	CustomerID   string         `json:"customer_id,omitempty"`
	CustomerName string         `json:"customer_name,omitempty"`
	AmountCents  int64          `json:"amount_cents,omitempty"`
	Currency     string         `json:"currency,omitempty"`
	OverdueDays  int            `json:"overdue_days,omitempty"`
	DueDate      string         `json:"due_date,omitempty"`
	StatusBefore string         `json:"status_before"`
	StatusAfter  string         `json:"status_after"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

// PlanSummary aggregates key metrics for a handover plan.
type PlanSummary struct {
	TotalAssets          int              `json:"total_assets"`
	CountsByType         map[string]int   `json:"counts_by_type"`
	AmountCentsByCurrency map[string]int64 `json:"amount_cents_by_currency,omitempty"`
	OverdueCount         int              `json:"overdue_count"`
	HighValueCount       int              `json:"high_value_count"`
	BlockerCount         int              `json:"blocker_count"`
	WarningCount         int              `json:"warning_count"`
	InfoCount            int              `json:"info_count"`
	CanExecute           bool             `json:"can_execute"`
}

// AssetSnapshot is an immutable pre-handover record used for one-click atomic rollback.
type AssetSnapshot struct {
	AssetID      string         `json:"asset_id"`
	AssetType    AssetType      `json:"asset_type"`
	Title        string         `json:"title"`
	OwnerID      string         `json:"owner_id"`
	Status       string         `json:"status"`
	CustomerID   string         `json:"customer_id,omitempty"`
	CustomerName string         `json:"customer_name,omitempty"`
	AmountCents  int64          `json:"amount_cents,omitempty"`
	Currency     string         `json:"currency,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

// AssetChangeRecord captures a single applied mutation (transfer or rollback restore).
type AssetChangeRecord struct {
	AssetID      string    `json:"asset_id"`
	AssetType    AssetType `json:"asset_type"`
	Title        string    `json:"title"`
	ActionKind   string    `json:"action_kind"`
	FromOwnerID  string    `json:"from_owner_id"`
	ToOwnerID    string    `json:"to_owner_id"`
	BeforeStatus string    `json:"before_status"`
	AfterStatus  string    `json:"after_status"`
	AppliedAt    time.Time `json:"applied_at"`
}

// ExecutionRecord stores immutable proof of an executed handover.
type ExecutionRecord struct {
	ExecutionID       string                  `json:"execution_id"`
	PlanID            string                  `json:"plan_id"`
	IdempotencyKey    string                  `json:"idempotency_key,omitempty"`
	Executor          string                  `json:"executor"`
	Note              string                  `json:"note,omitempty"`
	ExecutedAt        time.Time               `json:"executed_at"`
	TransferredCount  int                     `json:"transferred_count"`
	BeforeSnapshots   []AssetSnapshot         `json:"before_snapshots"`
	Changes           []AssetChangeRecord     `json:"changes"`
	OntologyMutations []OntologyMutationAudit `json:"ontology_mutations,omitempty"`
	ReceiptSHA256     string                  `json:"receipt_sha256"`
}

// RollbackRecord stores immutable proof of a one-click atomic rollback.
type RollbackRecord struct {
	RollbackID        string                  `json:"rollback_id"`
	PlanID            string                  `json:"plan_id"`
	ExecutionID       string                  `json:"execution_id"`
	IdempotencyKey    string                  `json:"idempotency_key,omitempty"`
	Operator          string                  `json:"operator"`
	Reason            string                  `json:"reason"`
	RolledBackAt      time.Time               `json:"rolled_back_at"`
	RestoredCount     int                     `json:"restored_count"`
	RestoredChanges   []AssetChangeRecord     `json:"restored_changes"`
	OntologyMutations []OntologyMutationAudit `json:"ontology_mutations,omitempty"`
	ReceiptSHA256     string                  `json:"receipt_sha256"`
}

// AuditEvent is a tamper-evident hash-chained audit entry.
type AuditEvent struct {
	Seq       int            `json:"seq"`
	EventID   string         `json:"event_id"`
	EventType string         `json:"event_type"`
	Actor     string         `json:"actor"`
	Timestamp time.Time      `json:"timestamp"`
	Summary   string         `json:"summary"`
	Details   map[string]any `json:"details,omitempty"`
	PrevHash  string         `json:"prev_hash"`
	EventHash string         `json:"event_hash"`
}

// LiveAssetState tracks the current live owner & status of a managed asset across plans.
type LiveAssetState struct {
	AssetID        string         `json:"asset_id"`
	AssetType      AssetType      `json:"asset_type"`
	Title          string         `json:"title"`
	CurrentOwnerID string         `json:"current_owner_id"`
	Status         string         `json:"status"`
	CustomerID     string         `json:"customer_id,omitempty"`
	CustomerName   string         `json:"customer_name,omitempty"`
	AmountCents    int64          `json:"amount_cents,omitempty"`
	Currency       string         `json:"currency,omitempty"`
	LastPlanID     string         `json:"last_plan_id,omitempty"`
	UpdatedAt      time.Time      `json:"updated_at"`
	Metadata       map[string]any `json:"metadata,omitempty"`
}

// HandoverPlan is the full persisted aggregate for a single handover workflow.
type HandoverPlan struct {
	PlanID        string           `json:"plan_id"`
	HandoverType  HandoverType     `json:"handover_type"`
	Reason        string           `json:"reason,omitempty"`
	EffectiveDate string           `json:"effective_date,omitempty"`
	FromEmployee  EmployeeInfo     `json:"from_employee"`
	ToEmployee    EmployeeInfo     `json:"to_employee"`
	CreatedBy     string           `json:"created_by"`
	CreatedAt     time.Time        `json:"created_at"`
	UpdatedAt     time.Time        `json:"updated_at"`
	Status        PlanStatus       `json:"status"`
	PlanHash      string           `json:"plan_hash"`
	Summary       PlanSummary      `json:"summary"`
	Assets        []AssetItem      `json:"assets"`
	Actions       []HandoverAction `json:"actions"`
	Risks         []RiskFinding    `json:"risks"`
	Execution     *ExecutionRecord `json:"execution,omitempty"`
	Rollback      *RollbackRecord  `json:"rollback,omitempty"`
	Playbook      *PlaybookResult  `json:"playbook,omitempty"`
	AuditTrail    []AuditEvent     `json:"audit_trail"`
}

// ExecutePlanRequest is the input for handover.execute.
type ExecutePlanRequest struct {
	PlanID            string `json:"plan_id"`
	Executor          string `json:"executor,omitempty"`
	IdempotencyKey    string `json:"idempotency_key,omitempty"`
	Note              string `json:"note,omitempty"`
	ExpectedPlanHash  string `json:"expected_plan_hash,omitempty"`
	RequireWarningAck bool   `json:"require_warning_ack,omitempty"`
	AckWarnings       bool   `json:"acknowledge_warnings,omitempty"`
}

// ExecutePlanResult is the output for handover.execute.
type ExecutePlanResult struct {
	PlanID           string           `json:"plan_id"`
	Status           PlanStatus       `json:"status"`
	IdempotentReplay bool             `json:"idempotent_replay"`
	WarningCount     int              `json:"warning_count"`
	Execution        *ExecutionRecord `json:"execution"`
}

// RollbackPlanRequest is the input for handover.rollback.
type RollbackPlanRequest struct {
	PlanID         string `json:"plan_id"`
	Operator       string `json:"operator,omitempty"`
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// RollbackPlanResult is the output for handover.rollback.
type RollbackPlanResult struct {
	PlanID           string          `json:"plan_id"`
	Status           PlanStatus      `json:"status"`
	IdempotentReplay bool            `json:"idempotent_replay"`
	Rollback         *RollbackRecord `json:"rollback"`
}

// AuditReportRequest is the input for handover.get_audit_report.
type AuditReportRequest struct {
	PlanID      string `json:"plan_id,omitempty"`
	VerifyChain *bool  `json:"verify_chain,omitempty"`
}

// PlanListItem is a lightweight summary row when listing all plans.
type PlanListItem struct {
	PlanID       string       `json:"plan_id"`
	HandoverType HandoverType `json:"handover_type"`
	Status       PlanStatus   `json:"status"`
	FromEmployee EmployeeInfo `json:"from_employee"`
	ToEmployee   EmployeeInfo `json:"to_employee"`
	TotalAssets  int          `json:"total_assets"`
	BlockerCount int          `json:"blocker_count"`
	WarningCount int          `json:"warning_count"`
	CreatedAt    time.Time    `json:"created_at"`
	UpdatedAt    time.Time    `json:"updated_at"`
}

// AuditReportResult is returned by handover.get_audit_report.
type AuditReportResult struct {
	PlanID            string           `json:"plan_id,omitempty"`
	Status            PlanStatus       `json:"status,omitempty"`
	HandoverType      HandoverType     `json:"handover_type,omitempty"`
	Reason            string           `json:"reason,omitempty"`
	EffectiveDate     string           `json:"effective_date,omitempty"`
	PlanHash          string           `json:"plan_hash,omitempty"`
	CreatedBy         string           `json:"created_by,omitempty"`
	CreatedAt         *time.Time       `json:"created_at,omitempty"`
	UpdatedAt         *time.Time       `json:"updated_at,omitempty"`
	FromEmployee      *EmployeeInfo    `json:"from_employee,omitempty"`
	ToEmployee        *EmployeeInfo    `json:"to_employee,omitempty"`
	Summary           *PlanSummary     `json:"summary,omitempty"`
	Assets            []AssetItem      `json:"assets,omitempty"`
	Actions           []HandoverAction `json:"actions,omitempty"`
	Risks             []RiskFinding    `json:"risks,omitempty"`
	Execution         *ExecutionRecord `json:"execution,omitempty"`
	Rollback          *RollbackRecord  `json:"rollback,omitempty"`
	LiveAssetStates   []LiveAssetState `json:"live_asset_states,omitempty"`
	AuditTrail        []AuditEvent     `json:"audit_trail,omitempty"`
	ChainValid        bool             `json:"chain_valid"`
	ChainCheckMessage string           `json:"chain_check_message,omitempty"`
	HasPlaybook       bool             `json:"has_playbook,omitempty"`
	PlaybookSHA256    string           `json:"playbook_sha256,omitempty"`
	ReportMarkdown    string           `json:"report_markdown,omitempty"`
	Plans             []PlanListItem   `json:"plans,omitempty"`
}

// --- Playbook Models ---

// CustomerProfile captures core account metadata for playbook compilation.
type CustomerProfile struct {
	CustomerID       string `json:"customer_id"`
	CustomerName     string `json:"customer_name"`
	Tier             string `json:"tier,omitempty"` // S/VIP, A/Key, B, C/Standard
	AnnualValueCents int64  `json:"annual_value_cents,omitempty"`
	Currency         string `json:"currency,omitempty"`
	ContactName      string `json:"contact_name,omitempty"`
	ContactRole      string `json:"contact_role,omitempty"`
	ContactEmail     string `json:"contact_email,omitempty"`
	ContactPhone     string `json:"contact_phone,omitempty"`
	HealthStatus     string `json:"health_status,omitempty"` // at_risk, attention, healthy
	Notes            string `json:"notes,omitempty"`
}

// InteractionRecord represents an email summary, meeting note, order remark, chat, or ticket.
type InteractionRecord struct {
	SourceID     string   `json:"source_id,omitempty"`
	SourceType   string   `json:"source_type"` // email, meeting, order_note, chat, support_ticket
	SourceTitle  string   `json:"source_title,omitempty"`
	SourceRef    string   `json:"source_ref,omitempty"`
	CustomerID   string   `json:"customer_id,omitempty"`
	CustomerName string   `json:"customer_name,omitempty"`
	OccurredAt   string   `json:"occurred_at,omitempty"`
	Summary      string   `json:"summary"`
	KeyPoints    []string `json:"key_points,omitempty"`
	Sentiment    string   `json:"sentiment,omitempty"` // negative, neutral, positive
}

// OpenPromise tracks an unfulfilled commitment made to a customer.
type OpenPromise struct {
	PromiseID    string `json:"promise_id,omitempty"`
	CustomerID   string `json:"customer_id,omitempty"`
	CustomerName string `json:"customer_name,omitempty"`
	Description  string `json:"description"`
	DueDate      string `json:"due_date,omitempty"`
	Severity     string `json:"severity,omitempty"` // critical, high, medium, low
	Status       string `json:"status,omitempty"`   // open, overdue, in_progress, fulfilled
	SourceRef    string `json:"source_ref,omitempty"`
	OwnerNote    string `json:"owner_note,omitempty"`
}

// ReceivableEntry tracks an open or overdue receivable tied to a customer.
type ReceivableEntry struct {
	InvoiceID    string `json:"invoice_id,omitempty"`
	CustomerID   string `json:"customer_id,omitempty"`
	CustomerName string `json:"customer_name,omitempty"`
	AmountCents  int64  `json:"amount_cents"`
	Currency     string `json:"currency,omitempty"`
	DueDate      string `json:"due_date,omitempty"`
	OverdueDays  int    `json:"overdue_days,omitempty"`
	Status       string `json:"status,omitempty"` // open, overdue, disputed, partial
	SourceRef    string `json:"source_ref,omitempty"`
	Notes        string `json:"notes,omitempty"`
}

// PlaybookRequest is the input for handover.generate_playbook.
type PlaybookRequest struct {
	PlanID        string              `json:"plan_id,omitempty"`
	ReferenceDate string              `json:"reference_date,omitempty"`
	FromEmployee  EmployeeInfo        `json:"from_employee,omitempty"`
	ToEmployee    EmployeeInfo        `json:"to_employee,omitempty"`
	Customers     []CustomerProfile   `json:"customers,omitempty"`
	Interactions  []InteractionRecord `json:"interactions,omitempty"`
	Promises      []OpenPromise       `json:"promises,omitempty"`
	Receivables   []ReceivableEntry   `json:"receivables,omitempty"`
	TopTodoLimit  int                 `json:"top_todo_limit,omitempty"`
}

// CitedSnippet is an atomic knowledge point with explicit source citation.
type CitedSnippet struct {
	Date      string   `json:"date,omitempty"`
	Title     string   `json:"title,omitempty"`
	Summary   string   `json:"summary"`
	KeyPoints []string `json:"key_points,omitempty"`
	Sentiment string   `json:"sentiment,omitempty"`
	SourceRef string   `json:"source_ref"`
}

// PlaybookTodo is one prioritized next-week action item for the successor.
type PlaybookTodo struct {
	Rank         int      `json:"rank"`
	UrgencyScore int      `json:"urgency_score"`
	Priority     string   `json:"priority"` // P0, P1, P2
	Category     string   `json:"category"` // overdue_receivable, open_promise, at_risk_order, pending_approval, customer_followup
	CustomerID   string   `json:"customer_id,omitempty"`
	CustomerName string   `json:"customer_name,omitempty"`
	Title        string   `json:"title"`
	Action       string   `json:"action"`
	DueDate      string   `json:"due_date,omitempty"`
	AmountCents  int64    `json:"amount_cents,omitempty"`
	Currency     string   `json:"currency,omitempty"`
	SourceRefs   []string `json:"source_refs"`
}

// CustomerHandoverBrief is the compiled per-customer briefing in the handbook.
type CustomerHandoverBrief struct {
	CustomerID            string            `json:"customer_id"`
	CustomerName          string            `json:"customer_name"`
	Tier                  string            `json:"tier"`
	HealthStatus          string            `json:"health_status"`
	RiskLevel             string            `json:"risk_level"` // 高危, 关注, 稳健
	UrgencyScore          int               `json:"urgency_score"`
	AnnualValueCents      int64             `json:"annual_value_cents,omitempty"`
	OpenReceivableCents   int64             `json:"open_receivable_cents,omitempty"`
	OverdueReceivableCents int64            `json:"overdue_receivable_cents,omitempty"`
	Currency              string            `json:"currency"`
	ActiveOrdersCount     int               `json:"active_orders_count"`
	OpenPromisesCount     int               `json:"open_promises_count"`
	ContactSummary        string            `json:"contact_summary,omitempty"`
	Notes                 string            `json:"notes,omitempty"`
	EmailSummaries        []CitedSnippet    `json:"email_summaries,omitempty"`
	MeetingNotes          []CitedSnippet    `json:"meeting_notes,omitempty"`
	OrderNotes            []CitedSnippet    `json:"order_notes,omitempty"`
	OtherNotes            []CitedSnippet    `json:"other_notes,omitempty"`
	Promises              []OpenPromise     `json:"promises,omitempty"`
	Receivables           []ReceivableEntry `json:"receivables,omitempty"`
	SourceCitations       []string          `json:"source_citations"`
}

// PlaybookResult is the complete compiled 《客户交接手册》 output.
type PlaybookResult struct {
	PlaybookID        string                  `json:"playbook_id"`
	PlanID            string                  `json:"plan_id,omitempty"`
	GeneratedAt       time.Time               `json:"generated_at"`
	ReferenceDate     string                  `json:"reference_date"`
	FromEmployee      EmployeeInfo            `json:"from_employee"`
	ToEmployee        EmployeeInfo            `json:"to_employee"`
	CustomerCount     int                     `json:"customer_count"`
	TotalSourcesCited int                     `json:"total_sources_cited"`
	Customers         []CustomerHandoverBrief `json:"customers"`
	TopNextWeekTodos  []PlaybookTodo          `json:"top_next_week_todos"`
	Markdown          string                  `json:"markdown"`
	ContentSHA256     string                  `json:"content_sha256"`
}

// StoreStats reports lightweight store metrics for health endpoints.
type StoreStats struct {
	TotalPlans      int `json:"total_plans"`
	DraftPlans      int `json:"draft_plans"`
	BlockedPlans    int `json:"blocked_plans"`
	ExecutedPlans   int `json:"executed_plans"`
	RolledBackPlans int `json:"rolled_back_plans"`
	TrackedAssets   int `json:"tracked_assets"`
}

// --- Shared Utilities ---

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func canonicalSHA256(v any) string {
	b, _ := json.Marshal(v)
	return sha256Hex(b)
}

func cloneAnyMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	b, err := json.Marshal(src)
	if err != nil {
		cp := make(map[string]any, len(src))
		for k, v := range src {
			cp[k] = v
		}
		return cp
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		cp := make(map[string]any, len(src))
		for k, v := range src {
			cp[k] = v
		}
		return cp
	}
	return out
}

func deepClonePlan(p *HandoverPlan) *HandoverPlan {
	if p == nil {
		return nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		cp := *p
		return &cp
	}
	var out HandoverPlan
	if err := json.Unmarshal(b, &out); err != nil {
		cp := *p
		return &cp
	}
	return &out
}

func deepCloneLiveAsset(a *LiveAssetState) *LiveAssetState {
	if a == nil {
		return nil
	}
	cp := *a
	cp.Metadata = cloneAnyMap(a.Metadata)
	return &cp
}

func normalizeCurrency(cur string) string {
	c := strings.ToUpper(strings.TrimSpace(cur))
	if c == "" {
		return "CNY"
	}
	return c
}

func formatMoneyCents(cents int64, currency string) string {
	cur := normalizeCurrency(currency)
	neg := cents < 0
	if neg {
		cents = -cents
	}
	whole := cents / 100
	frac := cents % 100

	wholeStr := fmt.Sprintf("%d", whole)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(cur)
	b.WriteByte(' ')
	rem := len(wholeStr) % 3
	if rem > 0 {
		b.WriteString(wholeStr[:rem])
		if len(wholeStr) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(wholeStr); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(wholeStr[i : i+3])
	}
	b.WriteString(fmt.Sprintf(".%02d", frac))
	return b.String()
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func scrubSecrets(msg string, secrets ...string) string {
	out := strings.TrimSpace(msg)
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	out = reAuthSecret.ReplaceAllString(out, "[REDACTED]")
	out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
	if len(out) > 512 {
		out = out[:512] + "..."
	}
	return out
}
