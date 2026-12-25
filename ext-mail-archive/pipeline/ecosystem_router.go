package pipeline

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"
)

// AttachmentRoute defines the deterministic downstream destination for an email attachment.
type AttachmentRoute string

const (
	RouteInlineIgnored        AttachmentRoute = "inline_ignored"
	RouteAmbientCapture       AttachmentRoute = "ambient_capture"
	RouteLivingKB             AttachmentRoute = "living_kb"
	RouteArchiveOnly          AttachmentRoute = "archive_only"
	RouteSecurityBlocked      AttachmentRoute = "security_blocked"
	RouteInjectionQuarantined AttachmentRoute = "injection_quarantined"

	// MaxAmbientCaptureInputBytes matches ext-ambient-capture default max_input_bytes (512 KiB).
	MaxAmbientCaptureInputBytes = 512 * 1024
	// LivingKBExcelSampleRows enforces ADR-0007 rule: feed only first 20 rows to LLM for schema inference.
	LivingKBExcelSampleRows = 20
	// InlineDecoratorMaxBytes filters tiny inline signature logos (< 15 KiB).
	InlineDecoratorMaxBytes = 15 * 1024
)

var (
	ErrAttachmentInjectionQuarantined = errors.New("pipeline: attachment extracted text tripped prompt injection guard")
	ErrHandoverAccessDenied           = errors.New("pipeline: handover export requires admin role and bound handover_plan_id")
	ErrHandoverAuditUnavailable       = errors.New("pipeline: audit_logs write failed; failing closed (503 MAIL_AUDIT_UNAVAILABLE)")

	blockedExecExts = map[string]struct{}{
		".exe": {}, ".bat": {}, ".cmd": {}, ".sh": {}, ".ps1": {}, ".js": {}, ".vbs": {},
		".scr": {}, ".msi": {}, ".hta": {}, ".lnk": {}, ".com": {}, ".pif": {}, ".docm": {}, ".xlsm": {},
	}
	commercialDocExts = map[string]struct{}{
		".pdf": {}, ".xlsx": {}, ".xls": {}, ".csv": {}, ".png": {}, ".jpg": {}, ".jpeg": {},
	}
	livingKBExts = map[string]struct{}{
		".pdf": {}, ".docx": {}, ".doc": {}, ".pptx": {}, ".ppt": {}, ".xlsx": {}, ".md": {},
	}
	reLivingKBFilename = regexp.MustCompile(`(?i)(manual|spec|specification|datasheet|catalog|catalogue|contract|agreement|sop|policy|price[\s_\-]?list|handbook|产品手册|规格书|目录|合同|协议|制度|价目表|手册)`)
)

// AttachmentMeta describes an archived attachment for deterministic triage.
type AttachmentMeta struct {
	AttachmentID string
	Filename     string
	MimeType     string
	SizeBytes    int64
	SHA256       string
	IsInline     bool
	ContentID    string
	HasMacro     bool
}

// AttachmentTriageDecision holds the deterministic routing decision for one attachment.
type AttachmentTriageDecision struct {
	Route           AttachmentRoute `json:"route"`
	Reason          string          `json:"reason"`
	KBExcelSampleN  int             `json:"kb_excel_sample_rows,omitempty"`
	RequiresRefiner bool            `json:"requires_refiner,omitempty"`
}

// ClassifyAttachment deterministically triages attachments with zero LLM calls (ADR-0014 §5.2).
func ClassifyAttachment(att AttachmentMeta) AttachmentTriageDecision {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(att.Filename)))
	mimeLower := strings.ToLower(strings.TrimSpace(att.MimeType))

	// 1. Dangerous executables / macro files -> hard block.
	if att.HasMacro {
		return AttachmentTriageDecision{Route: RouteSecurityBlocked, Reason: "macro_detected"}
	}
	if _, bad := blockedExecExts[ext]; bad {
		return AttachmentTriageDecision{Route: RouteSecurityBlocked, Reason: "blocked_executable_extension"}
	}

	// 2. Tiny inline signature logos / social icons (< 15 KiB) -> ignore downstream.
	if att.IsInline && strings.TrimSpace(att.ContentID) != "" &&
		strings.HasPrefix(mimeLower, "image/") && att.SizeBytes < InlineDecoratorMaxBytes {
		return AttachmentTriageDecision{Route: RouteInlineIgnored, Reason: "inline_signature_decorator"}
	}

	// 3. Commercial documents (PO/PI/CI/Quotation/Packing List/B/L/Payment Advice) -> ext-ambient-capture.
	if _, ok := commercialDocExts[ext]; ok && reCommercialAttachment.MatchString(att.Filename) {
		return AttachmentTriageDecision{
			Route:           RouteAmbientCapture,
			Reason:          "commercial_document_detected",
			RequiresRefiner: ext == ".pdf" || ext == ".png" || ext == ".jpg" || ext == ".jpeg",
		}
	}

	// 4. Knowledge documents (Manual/Spec/Contract/Policy/Price List) -> ADR-0007 Living KB Wash-on-Ingest.
	if _, ok := livingKBExts[ext]; ok && reLivingKBFilename.MatchString(att.Filename) {
		sampleN := 0
		if ext == ".xlsx" {
			sampleN = LivingKBExcelSampleRows
		}
		return AttachmentTriageDecision{
			Route:           RouteLivingKB,
			Reason:          "living_kb_document_detected",
			KBExcelSampleN:  sampleN,
			RequiresRefiner: true,
		}
	}

	return AttachmentTriageDecision{Route: RouteArchiveOnly, Reason: "general_attachment"}
}

// --- Path A: Exact Payload Adapter for `ext-ambient-capture` (`capture.ingest`) ---

// AmbientCaptureIngestPayload mirrors `ext-ambient-capture/types.go` `IngestInput` 1:1.
type AmbientCaptureIngestPayload struct {
	SourceType     string `json:"source_type"`
	RawText        string `json:"raw_text"`
	Owner          string `json:"owner,omitempty"`
	SourceRef      string `json:"source_ref,omitempty"`
	DefaultCurr    string `json:"default_currency,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Notes          string `json:"notes,omitempty"`
}

// BuildAmbientCaptureIngestPayload scans extracted attachment text for prompt injection BEFORE
// building a bounded (<= 512 KiB) `capture.ingest` draft payload (never auto-confirming).
func BuildAmbientCaptureIngestPayload(
	orgID, spaceSlug, threadID, ownerEmail, defaultCurrency, subject, fromEmail string,
	att AttachmentMeta,
	extractedAttachmentText string,
) (*AmbientCaptureIngestPayload, error) {
	if hit, reason := ScanPromptInjection(subject, "", []string{att.Filename}, "", extractedAttachmentText); hit {
		return nil, fmt.Errorf("%w (%s)", ErrAttachmentInjectionQuarantined, reason)
	}
	sourceRef := fmt.Sprintf("fdb://%s/ext:ext-mail-archive/attachment/%s", firstNonEmptyStr(spaceSlug, "default"), att.AttachmentID)
	threadRef := fmt.Sprintf("fdb://%s/ext:ext-mail-archive/thread/%s", firstNonEmptyStr(spaceSlug, "default"), threadID)

	rawText := fmt.Sprintf("[邮件主题] %s\n[发件人] %s\n[附件 %s 提取内容]\n%s",
		strings.TrimSpace(subject), strings.TrimSpace(fromEmail), att.Filename, strings.TrimSpace(extractedAttachmentText))
	rawText = truncateUTF8Bytes(rawText, MaxAmbientCaptureInputBytes)

	return &AmbientCaptureIngestPayload{
		SourceType:     "email",
		RawText:        rawText,
		Owner:          strings.TrimSpace(ownerEmail),
		SourceRef:      sourceRef,
		DefaultCurr:    strings.ToUpper(strings.TrimSpace(defaultCurrency)),
		IdempotencyKey: fmt.Sprintf("mail:%s:%s", firstNonEmptyStr(orgID, "default"), att.SHA256),
		Notes:          "自动来自归档邮件线程 " + threadRef + "（仅创建待确认草稿，严禁自动确认）",
	}, nil
}

// --- Path B: Exact Payload Adapter for `ext-atomic-handover` (`handover.generate_playbook`) ---

// HandoverInteraction mirrors `ext-atomic-handover/models.go` `InteractionRecord` 1:1.
type HandoverInteraction struct {
	SourceID     string   `json:"source_id,omitempty"`
	SourceType   string   `json:"source_type"`
	SourceTitle  string   `json:"source_title,omitempty"`
	SourceRef    string   `json:"source_ref,omitempty"`
	CustomerID   string   `json:"customer_id,omitempty"`
	CustomerName string   `json:"customer_name,omitempty"`
	OccurredAt   string   `json:"occurred_at,omitempty"`
	Summary      string   `json:"summary"`
	KeyPoints    []string `json:"key_points,omitempty"`
	Sentiment    string   `json:"sentiment,omitempty"`
}

// HandoverOpenPromise mirrors `ext-atomic-handover/models.go` `OpenPromise` 1:1.
type HandoverOpenPromise struct {
	PromiseID    string `json:"promise_id,omitempty"`
	CustomerID   string `json:"customer_id,omitempty"`
	CustomerName string `json:"customer_name,omitempty"`
	Description  string `json:"description"`
	DueDate      string `json:"due_date,omitempty"`
	Severity     string `json:"severity,omitempty"`
	Status       string `json:"status,omitempty"`
	SourceRef    string `json:"source_ref,omitempty"`
}

// HandoverThreadSource is a read-only projection from app_ext_mail_archive for handover export.
type HandoverThreadSource struct {
	ThreadID           string
	SpaceSlug          string
	CustomerID         string
	CustomerName       string
	Subject            string
	SummaryZH          string
	KeyPoints          []string
	Sentiment          string
	OccurredAtISO      string
	IsPersonalExcluded bool
	IsVaultIsolated    bool
	ContainsOnlyBCC    bool // never export BCC-only threads to successor
}

// HandoverCommitmentSource is a read-only commitment projection for handover export.
type HandoverCommitmentSource struct {
	CommitmentID       string
	ThreadID           string
	CustomerID         string
	CustomerName       string
	Description        string
	DueDate            string
	Severity           string
	Status             string // open | in_progress | overdue | fulfilled | cancelled
	SourceAnchor       string
	IsPersonalExcluded bool
	IsVaultIsolated    bool
	ContainsOnlyBCC    bool
}

// HandoverBundle is the output of `mail.export_handover_bundle`, directly feeding `handover.generate_playbook`.
type HandoverBundle struct {
	HandoverPlanID string                `json:"handover_plan_id"`
	Interactions   []HandoverInteraction `json:"interactions"`
	Promises       []HandoverOpenPromise `json:"promises"`
	ExcludedCount  int                   `json:"excluded_count"`
}

// HandoverAuditLogger persists mandatory L1 audit entries BEFORE returning exported data.
type HandoverAuditLogger interface {
	RecordHandoverExport(ctx context.Context, actorUserID, planID, fromEmployeeEmail string, customerIDs []string) error
}

// BuildHandoverPlaybookBundle enforces PermAdmin + bound handover_plan_id + Audit-Before-Read
// (fail-closed) and physically filters out unbound private emails, vault_isolated threads, and BCC.
func BuildHandoverPlaybookBundle(
	ctx context.Context,
	audit HandoverAuditLogger,
	actorUserID string,
	isAdmin bool,
	handoverPlanID string,
	fromEmployeeEmail string,
	allowedCustomerIDs []string,
	threads []HandoverThreadSource,
	commitments []HandoverCommitmentSource,
) (*HandoverBundle, error) {
	if !isAdmin || strings.TrimSpace(handoverPlanID) == "" || strings.TrimSpace(fromEmployeeEmail) == "" {
		return nil, ErrHandoverAccessDenied
	}
	custAllow := make(map[string]struct{}, len(allowedCustomerIDs))
	for _, cid := range allowedCustomerIDs {
		if s := strings.TrimSpace(cid); s != "" {
			custAllow[s] = struct{}{}
		}
	}
	// Fail-Closed: handover export MUST specify an explicit non-empty customer scope (Major-P2).
	if len(custAllow) == 0 {
		return nil, ErrHandoverAccessDenied
	}

	if audit == nil {
		return nil, ErrHandoverAuditUnavailable
	}
	// Audit-Before-Read: abort immediately if L1 audit write fails (503 MAIL_AUDIT_UNAVAILABLE).
	if err := audit.RecordHandoverExport(ctx, actorUserID, handoverPlanID, fromEmployeeEmail, allowedCustomerIDs); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHandoverAuditUnavailable, err)
	}

	bundle := &HandoverBundle{HandoverPlanID: strings.TrimSpace(handoverPlanID)}
	allowedThreadIDs := make(map[string]struct{}, len(threads))
	excludedThreadIDs := make(map[string]struct{})
	for _, t := range threads {
		// Physically exclude unbound private mail, vault_isolated threads, and BCC-only exposure.
		if t.IsPersonalExcluded || t.IsVaultIsolated || t.ContainsOnlyBCC || strings.TrimSpace(t.CustomerID) == "" {
			bundle.ExcludedCount++
			if tid := strings.TrimSpace(t.ThreadID); tid != "" {
				excludedThreadIDs[tid] = struct{}{}
			}
			continue
		}
		if _, ok := custAllow[t.CustomerID]; !ok {
			bundle.ExcludedCount++
			if tid := strings.TrimSpace(t.ThreadID); tid != "" {
				excludedThreadIDs[tid] = struct{}{}
			}
			continue
		}
		if tid := strings.TrimSpace(t.ThreadID); tid != "" {
			allowedThreadIDs[tid] = struct{}{}
		}
		bundle.Interactions = append(bundle.Interactions, HandoverInteraction{
			SourceID:     t.ThreadID,
			SourceType:   "email",
			SourceTitle:  t.Subject,
			SourceRef:    fmt.Sprintf("fdb://%s/ext:ext-mail-archive/thread/%s", firstNonEmptyStr(t.SpaceSlug, "default"), t.ThreadID),
			CustomerID:   t.CustomerID,
			CustomerName: t.CustomerName,
			OccurredAt:   t.OccurredAtISO,
			Summary:      t.SummaryZH,
			KeyPoints:    t.KeyPoints,
			Sentiment:    t.Sentiment,
		})
	}

	for _, c := range commitments {
		st := strings.ToLower(strings.TrimSpace(c.Status))
		if st != "open" && st != "in_progress" && st != "overdue" {
			continue
		}
		// Physically exclude commitments flagged private/vault/BCC or belonging to an excluded/unverified thread (Blocker-P1c).
		tid := strings.TrimSpace(c.ThreadID)
		if c.IsPersonalExcluded || c.IsVaultIsolated || c.ContainsOnlyBCC || strings.TrimSpace(c.CustomerID) == "" || tid == "" {
			bundle.ExcludedCount++
			continue
		}
		if _, isExcluded := excludedThreadIDs[tid]; isExcluded {
			bundle.ExcludedCount++
			continue
		}
		if _, ok := allowedThreadIDs[tid]; !ok {
			bundle.ExcludedCount++
			continue
		}
		if _, ok := custAllow[c.CustomerID]; !ok {
			bundle.ExcludedCount++
			continue
		}
		bundle.Promises = append(bundle.Promises, HandoverOpenPromise{
			PromiseID:    c.CommitmentID,
			CustomerID:   c.CustomerID,
			CustomerName: c.CustomerName,
			Description:  c.Description,
			DueDate:      c.DueDate,
			Severity:     c.Severity,
			Status:       st,
			SourceRef:    c.SourceAnchor,
		})
	}
	return bundle, nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
