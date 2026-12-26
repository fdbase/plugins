package main

import (
	"errors"
	"time"
)

const (
	defaultPortalSlug     = "ext-external-portal"
	defaultPublicBaseURL  = "http://127.0.0.1:8080/public/ext/ext-external-portal"
	publicPortalPrefix    = "/public/ext/ext-external-portal"
	defaultTTLHours       = 168
	maxTTLHours           = 8760
	minSigningSecretBytes = 16
	stateFileName         = "portal_state.json"

	ToolPortalCreateLink         = "portal.create_link"
	ToolPortalRevokeLink         = "portal.revoke_link"
	ToolPortalGetStatus          = "portal.get_status"
	ToolPortalAddInternalWhisper = "portal.add_internal_whisper"
	ToolPortalListDisputes       = "portal.list_disputes"
	ToolPortalExportProof        = "portal.export_proof"

	StatusActive   = "active"
	StatusDisputed = "disputed"
	StatusSigned   = "signed"
	StatusRevoked  = "revoked"
	StatusExpired  = "expired"

	DocTypeQuotation        = "quotation"
	DocTypePurchaseOrder    = "purchase_order"
	DocTypeDeliveryNote     = "delivery_note"
	DocTypeMonthlyStatement = "monthly_statement"

	PartnerRoleCustomer = "customer"
	PartnerRoleSupplier = "supplier"
)

var (
	ErrPortalNotFound    = errors.New("portal link not found")
	ErrDisputeNotFound   = errors.New("portal dispute not found")
	ErrPortalRevoked     = errors.New("portal link has been revoked")
	ErrPortalLocked      = errors.New("portal document is locked after e-signoff")
	ErrPortalUnsigned    = errors.New("portal document has not been signed yet")
	ErrTokenMissing      = errors.New("portal access token is missing")
	ErrTokenMalformed    = errors.New("portal access token is malformed")
	ErrTokenSignature    = errors.New("portal access token signature is invalid")
	ErrTokenExpired      = errors.New("portal access token has expired")
	ErrWeakSigningSecret = errors.New("signing_secret must be at least 16 bytes")
	ErrInvalidInput      = errors.New("invalid input")
	ErrInvalidDataDir    = errors.New("invalid data_dir path")
	ErrUnauthorized      = errors.New("authentication required for internal portal workbench")
	ErrForbidden         = errors.New("insufficient permissions for internal portal action")
)

// PortalSummary provides aggregate status counters for the internal management workbench.
type PortalSummary struct {
	Total        int `json:"total"`
	Active       int `json:"active"`
	Disputed     int `json:"disputed"`
	Signed       int `json:"signed"`
	Revoked      int `json:"revoked"`
	Expired      int `json:"expired"`
	OpenDisputes int `json:"open_disputes"`
}

// PortalTokenClaims holds signed, non-confidential metadata embedded inside an HMAC-SHA256 portal token.
// OrgID and SpaceID are cryptographically bound into the HMAC payload so guest routes execute
// strictly inside the originating tenant's PG17 RLS transaction without a host user session.
type PortalTokenClaims struct {
	PortalID    string `json:"pid"`
	TokenID     string `json:"tid"`
	OrgID       string `json:"oid"`
	SpaceID     string `json:"sid"`
	DocNo       string `json:"doc_no"`
	PartnerRole string `json:"role"`
	IssuedAt    int64  `json:"iat"`
	ExpiresAt   int64  `json:"exp"`
}

// CanonicalDocumentPayload is the exact sanitized snapshot hashed with SHA-256 for tamper-evident signoff.
type CanonicalDocumentPayload struct {
	DocID       string           `json:"doc_id,omitempty"`
	DocNo       string           `json:"doc_no"`
	DocType     string           `json:"doc_type"`
	Title       string           `json:"title"`
	PartnerName string           `json:"partner_name"`
	PartnerRole string           `json:"partner_role"`
	IssuerName  string           `json:"issuer_name,omitempty"`
	Currency    string           `json:"currency,omitempty"`
	TotalAmount string           `json:"total_amount,omitempty"`
	Document    map[string]any   `json:"document,omitempty"`
	LineItems   []map[string]any `json:"line_items,omitempty"`
}

// LineDispute records a line-item discrepancy raised by an external customer or supplier.
type LineDispute struct {
	ID             string     `json:"id"`
	LineID         string     `json:"line_id"`
	Author         string     `json:"author"`
	Reason         string     `json:"reason"`
	ExpectedValue  string     `json:"expected_value,omitempty"`
	Status         string     `json:"status"` // "open" | "resolved"
	SourceIP       string     `json:"source_ip,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
	ResolvedBy     string     `json:"resolved_by,omitempty"`
	ResolutionNote string     `json:"resolution_note,omitempty"`
}

// ExternalComment records partner-visible collaboration notes and payment/delivery receipt uploads.
type ExternalComment struct {
	ID         string    `json:"id"`
	Side       string    `json:"side"` // "external" | "internal_public"
	Author     string    `json:"author"`
	Kind       string    `json:"kind"` // "comment" | "receipt" | "dispute_note" | "reply"
	Message    string    `json:"message"`
	ReceiptRef string    `json:"receipt_ref,omitempty"`
	SourceIP   string    `json:"source_ip,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// InternalWhisper records strictly internal-only remarks physically isolated from external partners.
type InternalWhisper struct {
	ID         string    `json:"id"`
	Author     string    `json:"author"`
	Message    string    `json:"message"`
	Visibility string    `json:"visibility"` // always "internal_only"
	CreatedAt  time.Time `json:"created_at"`
}

// SignoffRecord captures the immutable electronic signoff certificate and SHA-256 document snapshot.
type SignoffRecord struct {
	SignoffID      string    `json:"signoff_id"`
	SignerName     string    `json:"signer_name"`
	SignerTitle    string    `json:"signer_title,omitempty"`
	SignerContact  string    `json:"signer_contact,omitempty"`
	Statement      string    `json:"statement"`
	SignedAt       time.Time `json:"signed_at"`
	SourceIP       string    `json:"source_ip"`
	UserAgent      string    `json:"user_agent,omitempty"`
	DocumentSHA256 string    `json:"document_sha256"`
	ProofSHA256    string    `json:"proof_sha256"`
	ProofSignature string    `json:"proof_signature"`
}

// PortalRecord is the full internal state for a reconciliation portal link.
type PortalRecord struct {
	PortalID          string            `json:"portal_id"`
	OrgID             string            `json:"org_id,omitempty"`
	SpaceID           string            `json:"space_id,omitempty"`
	TokenID           string            `json:"token_id"`
	DocID             string            `json:"doc_id,omitempty"`
	DocNo             string            `json:"doc_no"`
	DocType           string            `json:"doc_type"`
	Title             string            `json:"title"`
	PartnerName       string            `json:"partner_name"`
	PartnerRole       string            `json:"partner_role"`
	IssuerName        string            `json:"issuer_name,omitempty"`
	Currency          string            `json:"currency,omitempty"`
	TotalAmount       string            `json:"total_amount,omitempty"`
	SanitizedDocument map[string]any    `json:"sanitized_document,omitempty"`
	SanitizedLines    []map[string]any  `json:"sanitized_lines,omitempty"`
	StrippedFields    []string          `json:"stripped_fields,omitempty"`
	StripBlacklist    []string          `json:"strip_blacklist,omitempty"`
	ContentHash       string            `json:"content_hash"`
	Status            string            `json:"status"`
	CreatedBy         string            `json:"created_by,omitempty"`
	CreatedAt         time.Time         `json:"created_at"`
	ExpiresAt         time.Time         `json:"expires_at"`
	RevokedAt         *time.Time        `json:"revoked_at,omitempty"`
	RevokedBy         string            `json:"revoked_by,omitempty"`
	RevokeReason      string            `json:"revoke_reason,omitempty"`
	AccessCount       int               `json:"access_count"`
	LastAccessedAt    *time.Time        `json:"last_accessed_at,omitempty"`
	LastAccessedIP    string            `json:"last_accessed_ip,omitempty"`
	Disputes          []LineDispute     `json:"disputes"`
	ExternalComments  []ExternalComment `json:"external_comments"`
	InternalWhispers  []InternalWhisper `json:"internal_whispers"`
	Signoff           *SignoffRecord    `json:"signoff,omitempty"`
}

// ExternalPortalView is the strictly sanitized projection served to external customers and suppliers.
// By design it omits InternalWhispers, StrippedFields, StripBlacklist, and internal credentials.
type ExternalPortalView struct {
	PortalID         string            `json:"portal_id"`
	DocID            string            `json:"doc_id,omitempty"`
	DocNo            string            `json:"doc_no"`
	DocType          string            `json:"doc_type"`
	Title            string            `json:"title"`
	PartnerName      string            `json:"partner_name"`
	PartnerRole      string            `json:"partner_role"`
	IssuerName       string            `json:"issuer_name,omitempty"`
	Currency         string            `json:"currency,omitempty"`
	TotalAmount      string            `json:"total_amount,omitempty"`
	Document         map[string]any    `json:"document,omitempty"`
	LineItems        []map[string]any  `json:"line_items,omitempty"`
	ContentHash      string            `json:"content_hash"`
	Status           string            `json:"status"`
	Locked           bool              `json:"locked"`
	CreatedAt        time.Time         `json:"created_at"`
	ExpiresAt        time.Time         `json:"expires_at"`
	Disputes         []LineDispute     `json:"disputes"`
	ExternalComments []ExternalComment `json:"external_comments"`
	Signoff          *SignoffRecord    `json:"signoff,omitempty"`
}

// DisputeListItem enriches a LineDispute with parent portal identifiers for cross-portal queries.
type DisputeListItem struct {
	PortalID    string      `json:"portal_id"`
	DocNo       string      `json:"doc_no"`
	DocType     string      `json:"doc_type"`
	PartnerName string      `json:"partner_name"`
	PartnerRole string      `json:"partner_role"`
	PortalState string      `json:"portal_status"`
	Dispute     LineDispute `json:"dispute"`
}

// SignoffProofBundle is an exportable, tamper-evident reconciliation & e-signoff certificate.
// Internal whispers are intentionally excluded so the proof bundle can be shared with external auditors.
type SignoffProofBundle struct {
	SchemaVersion    string            `json:"schema_version"`
	PortalID         string            `json:"portal_id"`
	DocID            string            `json:"doc_id,omitempty"`
	DocNo            string            `json:"doc_no"`
	DocType          string            `json:"doc_type"`
	Title            string            `json:"title"`
	PartnerName      string            `json:"partner_name"`
	PartnerRole      string            `json:"partner_role"`
	IssuerName       string            `json:"issuer_name,omitempty"`
	Currency         string            `json:"currency,omitempty"`
	TotalAmount      string            `json:"total_amount,omitempty"`
	Status           string            `json:"status"`
	CreatedAt        time.Time         `json:"created_at"`
	ExpiresAt        time.Time         `json:"expires_at"`
	ExportedAt       time.Time         `json:"exported_at"`
	ContentHash      string            `json:"content_hash"`
	Verified         bool              `json:"verified"`
	VerificationNote string            `json:"verification_note"`
	Document         map[string]any    `json:"document,omitempty"`
	LineItems        []map[string]any  `json:"line_items,omitempty"`
	Disputes         []LineDispute     `json:"disputes"`
	ExternalComments []ExternalComment `json:"external_comments"`
	Signoff          *SignoffRecord    `json:"signoff,omitempty"`
}

// CreatePortalParams holds validated inputs for issuing a new partner reconciliation portal link.
type CreatePortalParams struct {
	DocID            string           `json:"doc_id,omitempty"`
	DocNo            string           `json:"doc_no"`
	DocType          string           `json:"doc_type,omitempty"`
	Title            string           `json:"title,omitempty"`
	PartnerName      string           `json:"partner_name"`
	PartnerRole      string           `json:"partner_role,omitempty"`
	IssuerName       string           `json:"issuer_name,omitempty"`
	Currency         string           `json:"currency,omitempty"`
	TotalAmount      any              `json:"total_amount,omitempty"`
	Document         map[string]any   `json:"document,omitempty"`
	LineItems        []map[string]any `json:"line_items,omitempty"`
	ExtraStripFields []string         `json:"extra_strip_fields,omitempty"`
	TTLHours         int              `json:"ttl_hours,omitempty"`
	TTLSeconds       int              `json:"ttl_seconds,omitempty"`
	CreatedBy        string           `json:"created_by,omitempty"`
}

// ExternalDisputeInput is the guest payload for POST /api/disputes.
type ExternalDisputeInput struct {
	LineID        string `json:"line_id"`
	Author        string `json:"author"`
	Reason        string `json:"reason"`
	ExpectedValue string `json:"expected_value,omitempty"`
}

// ExternalCommentInput is the guest payload for POST /api/comments.
type ExternalCommentInput struct {
	Author     string `json:"author"`
	Kind       string `json:"kind,omitempty"` // "comment" | "receipt"
	Message    string `json:"message"`
	ReceiptRef string `json:"receipt_ref,omitempty"`
}

// ExternalSignoffInput is the guest payload for POST /api/signoff.
type ExternalSignoffInput struct {
	SignerName    string `json:"signer_name"`
	SignerTitle   string `json:"signer_title,omitempty"`
	SignerContact string `json:"signer_contact,omitempty"`
	Statement     string `json:"statement,omitempty"`
}
