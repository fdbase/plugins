package main

import (
	"errors"
	"time"
)

const (
	DefaultPluginSlug    = "ext-approval-flow"
	DefaultPluginVersion = "1.0.0"
	DefaultCurrency      = "CNY"
	DefaultSLAHours      = 24
	MaxSLAHours          = 720

	// Standardized ext/wire v2 tool names.
	ToolUpsertTemplate    = "approval.upsert_template"
	ToolSubmit            = "approval.submit"
	ToolDecide            = "approval.decide"
	ToolListInbox         = "approval.list_inbox"
	ToolGetDetail         = "approval.get_detail"
	ToolCheckSLAAndAudit  = "approval.check_sla_and_audit"

	// Approval request states.
	StatusPending   = "pending"
	StatusApproved  = "approved"
	StatusRejected  = "rejected"
	StatusReturned  = "returned"
	StatusCancelled = "cancelled"

	// Stage execution states.
	StageWaiting   = "waiting"
	StageActive    = "active"
	StageApproved  = "approved"
	StageRejected  = "rejected"
	StageReturned  = "returned"
	StageCancelled = "cancelled"

	// Stage routing modes.
	ModeSerial = "serial" // 逐级审批
	ModeAll    = "all"    // 会签：全员通过
	ModeAny    = "any"    // 或签：任一通过

	// Decision actions.
	ActionSubmit   = "submit"
	ActionApprove  = "approve"
	ActionReject   = "reject"
	ActionReturn   = "return"
	ActionDelegate = "delegate"
	ActionCancel   = "cancel"
	ActionRemind   = "remind"
	ActionResubmit = "resubmit"

	// Urgency levels.
	UrgencyNormal = "normal"
	UrgencyHigh   = "high"
	UrgencyUrgent = "urgent"

	// Audit ledger genesis hash (64 hex zeros).
	AuditGenesisPrevHash = "0000000000000000000000000000000000000000000000000000000000000000"
)

var (
	ErrUnauthorized          = errors.New("unauthorized")
	ErrForbidden             = errors.New("forbidden")
	ErrInvalidInput          = errors.New("invalid input")
	ErrTemplateNotFound      = errors.New("approval template not found")
	ErrRequestNotFound       = errors.New("approval request not found")
	ErrNoMatchingStage       = errors.New("no approval stage matched request conditions")
	ErrSelfApprovalForbidden = errors.New("self-approval is forbidden by template policy")
	ErrNotAssignedApprover   = errors.New("actor is not an active approver for the current stage")
	ErrDuplicateVote         = errors.New("approver has already voted on the current stage")
	ErrInvalidTransition     = errors.New("invalid approval state transition")
)

// FieldDef describes one structured form field on an approval template.
type FieldDef struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Type     string   `json:"type"` // text | number | money_cents | percent_bps | select | date
	Required bool     `json:"required,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// ConditionRule defines a deterministic routing predicate for a stage.
// Monetary amounts use pure int64 cents (`amount_cents`) and margins use pure int64 basis points (`margin_bps`, 100 bps = 1%).
type ConditionRule struct {
	Field     string   `json:"field"`               // amount_cents | margin_bps | category | department | urgency
	Op        string   `json:"op"`                  // >= | > | <= | < | == | != | in
	ValueInt  *int64   `json:"value_int,omitempty"` // used for amount_cents and margin_bps
	ValueStr  string   `json:"value_str,omitempty"` // used for category, department, urgency
	ValueList []string `json:"value_list,omitempty"`
}

// StageDef defines one stage in an approval template.
type StageDef struct {
	StageID    string          `json:"stage_id"`
	Name       string          `json:"name"`
	Mode       string          `json:"mode"` // serial | all | any
	Approvers  []string        `json:"approvers"`
	CC         []string        `json:"cc,omitempty"`
	SLAHours   int             `json:"sla_hours,omitempty"`
	Conditions []ConditionRule `json:"conditions,omitempty"`
}

// Template defines a reusable company approval workflow template.
type Template struct {
	TemplateID       string     `json:"template_id"`
	Code             string     `json:"code"`
	Name             string     `json:"name"`
	Category         string     `json:"category"` // discount | procurement | contract | expense | leave | high_risk | general
	Description      string     `json:"description,omitempty"`
	Fields           []FieldDef `json:"fields"`
	Stages           []StageDef `json:"stages"`
	AllowSelfApprove bool       `json:"allow_self_approve"`
	DefaultCurrency  string     `json:"default_currency"`
	IsBuiltin        bool       `json:"is_builtin"`
	Active           bool       `json:"active"`
	Version          int        `json:"version"`
	CreatedBy        string     `json:"created_by"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// StageVote records an individual approver's decision on a stage.
type StageVote struct {
	Approver string    `json:"approver"`
	Decision string    `json:"decision"` // approve | reject | return
	Comment  string    `json:"comment,omitempty"`
	ActedAt  time.Time `json:"acted_at"`
}

// DelegationRecord records a stage handoff from one approver to another.
type DelegationRecord struct {
	FromUser    string    `json:"from_user"`
	ToUser      string    `json:"to_user"`
	Comment     string    `json:"comment,omitempty"`
	DelegatedAt time.Time `json:"delegated_at"`
}

// StageInstance is the evaluated runtime state of one stage on an ApprovalRequest.
type StageInstance struct {
	StageIndex     int                `json:"stage_index"`
	StageID        string             `json:"stage_id"`
	Name           string             `json:"name"`
	Mode           string             `json:"mode"`
	Approvers      []string           `json:"approvers"`
	CC             []string           `json:"cc,omitempty"`
	SLAHours       int                `json:"sla_hours"`
	Status         string             `json:"status"`
	StartedAt      *time.Time         `json:"started_at,omitempty"`
	DueAt          *time.Time         `json:"due_at,omitempty"`
	CompletedAt    *time.Time         `json:"completed_at,omitempty"`
	Votes          []StageVote        `json:"votes"`
	Delegations    []DelegationRecord `json:"delegations,omitempty"`
	ReminderCount  int                `json:"reminder_count"`
	LastRemindedAt *time.Time         `json:"last_reminded_at,omitempty"`
}

// ApprovalRequest represents a live or historical company approval instance.
type ApprovalRequest struct {
	RequestID         string          `json:"request_id"`
	RequestNo         string          `json:"request_no"`
	TemplateID        string          `json:"template_id"`
	TemplateCode      string          `json:"template_code"`
	TemplateName      string          `json:"template_name"`
	Category          string          `json:"category"`
	Title             string          `json:"title"`
	Applicant         string          `json:"applicant"`
	Department        string          `json:"department,omitempty"`
	Currency          string          `json:"currency"`
	AmountCents       int64           `json:"amount_cents"`
	MarginBps         *int64          `json:"margin_bps,omitempty"`
	Urgency           string          `json:"urgency"`
	Summary           string          `json:"summary,omitempty"`
	FormData          map[string]any  `json:"form_data,omitempty"`
	Attachments       []string        `json:"attachments,omitempty"`
	AllowSelfApprove  bool            `json:"allow_self_approve"`
	IdempotencyKey    string          `json:"idempotency_key,omitempty"`
	L1ApprovalID      string          `json:"l1_approval_id,omitempty"`
	Status            string          `json:"status"`
	CurrentStageIndex int             `json:"current_stage_index"`
	Stages            []StageInstance `json:"stages"`
	CCUsers           []string        `json:"cc_users,omitempty"`
	CurrentDueAt      *time.Time      `json:"current_due_at,omitempty"`
	SLAOverdue        bool            `json:"sla_overdue"`
	PendingApprovers  []string        `json:"pending_approvers"`
	Revision          int             `json:"revision"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
	CompletedAt       *time.Time      `json:"completed_at,omitempty"`
}

// AuditEntry is one immutable link in the tamper-evident SHA-256 hash-chained audit ledger.
type AuditEntry struct {
	Seq        int64          `json:"seq"`
	EntryID    string         `json:"entry_id"`
	RequestID  string         `json:"request_id"`
	RequestNo  string         `json:"request_no"`
	Actor      string         `json:"actor"`
	Action     string         `json:"action"`
	StageIndex int            `json:"stage_index"`
	FromStatus string         `json:"from_status"`
	ToStatus   string         `json:"to_status"`
	TargetUser string         `json:"target_user,omitempty"`
	Comment    string         `json:"comment,omitempty"`
	Details    map[string]any `json:"details,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	PrevHash   string         `json:"prev_hash"`
	EntryHash  string         `json:"entry_hash"`
}

// AuditVerification reports the cryptographic integrity check result of the audit ledger.
type AuditVerification struct {
	Verified       bool   `json:"verified"`
	TotalEntries   int    `json:"total_entries"`
	CheckedEntries int    `json:"checked_entries"`
	BrokenAtSeq    int64  `json:"broken_at_seq,omitempty"`
	ExpectedHash   string `json:"expected_hash,omitempty"`
	ActualHash     string `json:"actual_hash,omitempty"`
	HeadHash       string `json:"head_hash"`
	Message        string `json:"message"`
}

// ApprovalDetail bundles a request with its verified audit entries.
type ApprovalDetail struct {
	Request           ApprovalRequest   `json:"request"`
	AuditTrail        []AuditEntry      `json:"audit_trail"`
	AuditVerification AuditVerification `json:"audit_verification"`
}

// UpsertTemplateInput is the payload for creating or updating an approval template.
type UpsertTemplateInput struct {
	TemplateID       string     `json:"template_id,omitempty"`
	Code             string     `json:"code"`
	Name             string     `json:"name"`
	Category         string     `json:"category"`
	Description      string     `json:"description,omitempty"`
	Fields           []FieldDef `json:"fields,omitempty"`
	Stages           []StageDef `json:"stages"`
	AllowSelfApprove bool       `json:"allow_self_approve,omitempty"`
	DefaultCurrency  string     `json:"default_currency,omitempty"`
	Active           *bool      `json:"active,omitempty"`
}

// SubmitApprovalInput is the payload for submitting a new approval request.
type SubmitApprovalInput struct {
	TemplateID     string         `json:"template_id,omitempty"`
	TemplateCode   string         `json:"template_code,omitempty"`
	Title          string         `json:"title"`
	Applicant      string         `json:"applicant,omitempty"`
	Department     string         `json:"department,omitempty"`
	Currency       string         `json:"currency,omitempty"`
	AmountCents    int64          `json:"amount_cents"`
	MarginBps      *int64         `json:"margin_bps,omitempty"`
	Urgency        string         `json:"urgency,omitempty"`
	Summary        string         `json:"summary,omitempty"`
	FormData       map[string]any `json:"form_data,omitempty"`
	Attachments    []string       `json:"attachments,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
}

// DecideApprovalInput is the payload for approve/reject/return/delegate/cancel/remind/resubmit.
type DecideApprovalInput struct {
	RequestID      string         `json:"request_id"`
	Action         string         `json:"action"` // approve | reject | return | delegate | cancel | remind | resubmit
	Actor          string         `json:"actor,omitempty"`
	Comment        string         `json:"comment,omitempty"`
	DelegateTo     string         `json:"delegate_to,omitempty"`
	// Optional update fields used only when Action == "resubmit".
	Title       string         `json:"title,omitempty"`
	Department  string         `json:"department,omitempty"`
	AmountCents *int64         `json:"amount_cents,omitempty"`
	MarginBps   *int64         `json:"margin_bps,omitempty"`
	Urgency     string         `json:"urgency,omitempty"`
	Summary     string         `json:"summary,omitempty"`
	FormData    map[string]any `json:"form_data,omitempty"`
	Attachments []string       `json:"attachments,omitempty"`
}

// ListInboxFilter configures approval list queries.
type ListInboxFilter struct {
	Actor    string `json:"actor,omitempty"`
	Scope    string `json:"scope,omitempty"` // inbox | submitted | all
	Status   string `json:"status,omitempty"`
	Category string `json:"category,omitempty"`
	Query    string `json:"q,omitempty"`
}

// InboxSummary contains KPI counters for the approval workbench.
type InboxSummary struct {
	PendingMyAction int  `json:"pending_my_action"`
	SubmittedByMe   int  `json:"submitted_by_me"`
	TotalPending    int  `json:"total_pending"`
	TotalApproved   int  `json:"total_approved"`
	TotalRejected   int  `json:"total_rejected"`
	TotalReturned   int  `json:"total_returned"`
	TotalCancelled  int  `json:"total_cancelled"`
	OverdueCount    int  `json:"overdue_count"`
	AuditVerified   bool `json:"audit_verified"`
}

// InboxResult is returned by ListInbox.
type InboxResult struct {
	Requests []ApprovalRequest `json:"requests"`
	Summary  InboxSummary      `json:"summary"`
	Actor    string            `json:"actor"`
}

// CheckSLAAndAuditInput configures the SLA & audit integrity check.
type CheckSLAAndAuditInput struct {
	RequestID  string `json:"request_id,omitempty"`
	AutoRemind bool   `json:"auto_remind,omitempty"`
	Actor      string `json:"actor,omitempty"`
}

// SLAOverdueItem describes a single pending request whose current stage passed its SLA deadline.
type SLAOverdueItem struct {
	RequestID        string    `json:"request_id"`
	RequestNo        string    `json:"request_no"`
	Title            string    `json:"title"`
	Applicant        string    `json:"applicant"`
	Category         string    `json:"category"`
	CurrentStageName string    `json:"current_stage_name"`
	PendingApprovers []string  `json:"pending_approvers"`
	DueAt            time.Time `json:"due_at"`
	OverdueMinutes   int64     `json:"overdue_minutes"`
	ReminderCount    int       `json:"reminder_count"`
}

// SLAAndAuditReport combines overdue SLA alerts with the cryptographic audit chain verification.
type SLAAndAuditReport struct {
	CheckedAt         time.Time         `json:"checked_at"`
	OverdueCount      int               `json:"overdue_count"`
	RemindedCount     int               `json:"reminded_count"`
	OverdueItems      []SLAOverdueItem  `json:"overdue_items"`
	AuditVerification AuditVerification `json:"audit_verification"`
}
