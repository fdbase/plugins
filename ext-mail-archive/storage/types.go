package storage

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	// EvidenceSentOnly indicates a copy captured from Sent without external DKIM/Received chain.
	EvidenceSentOnly = "sent_only"
	// EvidenceFullDKIM indicates an inbound/journal copy with verified/present DKIM + Received chain.
	EvidenceFullDKIM = "full_dkim"
	// EvidenceJournalWrapped indicates an envelope-unwrapped compliance journal copy.
	EvidenceJournalWrapped = "journal_wrapped"

	SecurityClean       = "clean"
	SecurityAuthWarning = "auth_warning"
	SecurityQuarantined = "quarantined"
	SecurityBlocked     = "blocked"

	GCStateActive   = "active"
	GCStateDeleting = "deleting"

	// DefaultGCCooldown enforces a 24h cooldown after ref_count hits 0 before physical CAS DELETE.
	DefaultGCCooldown = 24 * time.Hour

	PriorityRealtime     int16 = 100
	PriorityHotBackfill  int16 = 80
	PriorityColdBackfill int16 = 20
	PriorityGC           int16 = 10
)

// MailAccount represents a managed enterprise mailbox or archive source.
type MailAccount struct {
	ID              string         `json:"id"`
	OrgID           string         `json:"org_id"`
	OriginSpaceID   string         `json:"origin_space_id,omitempty"`
	OwnerUserID     string         `json:"owner_user_id,omitempty"`
	EmailAddress    string         `json:"email_address"`
	DisplayName     string         `json:"display_name,omitempty"`
	AccountKind     string         `json:"account_kind"` // user|shared|journal|import
	SharedSpaceID   string         `json:"shared_space_id,omitempty"`
	DriverType      string         `json:"driver_type"` // imap|m365_graph|gmail_api|smtp_journal|offline_import
	ProviderPreset  string         `json:"provider_preset"`
	ProviderBucket  string         `json:"provider_bucket"`
	CredentialRef   string         `json:"credential_ref,omitempty"`
	Config          map[string]any `json:"config,omitempty"`
	SyncEnabled     bool           `json:"sync_enabled"`
	HotWindowDays   int            `json:"hot_window_days"`
	BackfillEnabled bool           `json:"backfill_enabled"`
	Status          string         `json:"status"`
	LastError       string         `json:"last_error,omitempty"`
	LastSyncedAt    *time.Time     `json:"last_synced_at,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
	UpdatedAt       time.Time      `json:"updated_at"`
}

// MailFolder tracks remote folder identity, protocol cursors, and hot/cold backfill watermarks.
type MailFolder struct {
	ID                string     `json:"id"`
	OrgID             string     `json:"org_id"`
	AccountID         string     `json:"account_id"`
	RemoteName        string     `json:"remote_name"`
	DisplayName       string     `json:"display_name"`
	SpecialUse        string     `json:"special_use"` // inbox|sent|archive|drafts|trash|junk|journal|custom
	SyncPolicy        string     `json:"sync_policy"` // sync|skip|compliance_only
	UIDValidity       int64      `json:"uidvalidity"`
	LastUID           int64      `json:"last_uid"`
	HighestModSeq     int64      `json:"highest_modseq"`
	HotSynced         bool       `json:"hot_synced"`
	BackfillOldestUID int64      `json:"backfill_oldest_uid"`
	BackfillCursor    string     `json:"backfill_cursor,omitempty"`
	BackfillDone      bool       `json:"backfill_done"`
	DeltaLink         string     `json:"delta_link,omitempty"`
	HistoryID         int64      `json:"history_id"`
	WatchExpiresAt    *time.Time `json:"watch_expires_at,omitempty"`
	Reconciling       bool       `json:"reconciling"`
	TotalMessagesEst  int        `json:"total_messages_est"`
	SyncedMessages    int        `json:"synced_messages"`
	LastSyncedAt      *time.Time `json:"last_synced_at,omitempty"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// MailThread represents an org-wide deduplicated conversation thread (never split by space_id).
type MailThread struct {
	ID                 string    `json:"id"`
	OrgID              string    `json:"org_id"`
	OriginSpaceID      string    `json:"origin_space_id,omitempty"`
	RootMessageIDHash  string    `json:"root_message_id_hash"`
	NormalizedSubject  string    `json:"normalized_subject"`
	VisibilityScope    string    `json:"visibility_scope"` // private_participants|space_shared|vault_isolated
	SharedSpaceID      string    `json:"shared_space_id,omitempty"`
	FirstSentAt        time.Time `json:"first_sent_at"`
	LastSentAt         time.Time `json:"last_sent_at"`
	MessageCount       int       `json:"message_count"`
	OpenCommitmentCnt  int       `json:"open_commitment_cnt"`
	HasAttachments     bool      `json:"has_attachments"`
	ParticipantsPublic []string  `json:"participants_public"`
	ExternalDomains    []string  `json:"external_domains"`
	PrimaryCustomerID  string    `json:"primary_customer_id,omitempty"`
	PrimaryDealID      string    `json:"primary_deal_id,omitempty"`
	PrimaryOrderID     string    `json:"primary_order_id,omitempty"`
	Intent             string    `json:"intent"`
	Sentiment          string    `json:"sentiment"`
	SummaryZH          string    `json:"summary_zh,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// MailMessage represents one deduplicated logical email message in app_ext_mail_archive.
// Strictly contains NO BCC column; BCC is physically isolated in MailBCCSecret.
type MailMessage struct {
	ID                string            `json:"id"`
	OrgID             string            `json:"org_id"`
	OriginSpaceID     string            `json:"origin_space_id,omitempty"`
	ThreadID          string            `json:"thread_id"`
	CanonicalDedupKey string            `json:"canonical_dedup_key"`
	RFCMessageID      string            `json:"rfc_message_id"`
	InReplyTo         string            `json:"in_reply_to,omitempty"`
	ReferencesIDs     []string          `json:"references_ids,omitempty"`
	Origin            string            `json:"origin"`
	StableContentFP   string            `json:"stable_content_fp"`
	EvidenceGrade     string            `json:"evidence_grade"` // sent_only|full_dkim|journal_wrapped
	RawEMLSHA256      string            `json:"raw_eml_sha256,omitempty"`
	RawEMLBlobKey     string            `json:"raw_eml_blob_key,omitempty"`
	RawEMLCompressed  bool              `json:"raw_eml_compressed"`
	RawSizeBytes      int64             `json:"raw_size_bytes"`
	SentAt            time.Time         `json:"sent_at"`
	ReceivedAt        time.Time         `json:"received_at"`
	Direction         string            `json:"direction"`
	SenderUserID      string            `json:"sender_user_id,omitempty"`
	FromAddress       string            `json:"from_address"`
	FromName          string            `json:"from_name,omitempty"`
	ToAddresses       []string          `json:"to_addresses"`
	CcAddresses       []string          `json:"cc_addresses,omitempty"`
	Subject           string            `json:"subject"`
	Snippet           string            `json:"snippet"`
	CleanBodyText     string            `json:"clean_body_text"`
	BodyHTMLBlobKey   string            `json:"body_html_blob_key,omitempty"`
	HeadersSafe       map[string]string `json:"headers_safe,omitempty"`
	DKIMSPFStatus     string            `json:"dkim_spf_status"`
	HasAttachments    bool              `json:"has_attachments"`
	AttachmentCount   int16             `json:"attachment_count"`
	TriageClass       string            `json:"triage_class"`
	SecurityState     string            `json:"security_state"`
	VisibilityScope   string            `json:"visibility_scope"`
	SharedSpaceID     string            `json:"shared_space_id,omitempty"`
	AIIndexable       bool              `json:"ai_indexable"`
	ParseStatus       string            `json:"parse_status"`
	AIStage           int16             `json:"ai_stage"`
	SearchTokens      string            `json:"-"` // Pre-tokenized CJK 2-gram + ASCII tokens (< 512 KiB)
	CreatedAt         time.Time         `json:"created_at"`
}

// MailMessageRef maps an individual mailbox folder UID/ID to a deduplicated MailMessage.
type MailMessageRef struct {
	ID              string    `json:"id"`
	OrgID           string    `json:"org_id"`
	AccountID       string    `json:"account_id"`
	FolderID        string    `json:"folder_id"`
	MessageID       string    `json:"message_id"`
	SentAt          time.Time `json:"sent_at"`
	RemoteUID       int64     `json:"remote_uid"`
	RemoteMsgID     string    `json:"remote_msg_id"`
	Flags           []string  `json:"flags,omitempty"`
	IsDeletedRemote bool      `json:"is_deleted_remote"`
	SyncedAt        time.Time `json:"synced_at"`
}

// MailAttachment represents an extracted attachment or inline CID resource in S3 CAS.
type MailAttachment struct {
	ID            string    `json:"id"`
	OrgID         string    `json:"org_id"`
	MessageID     string    `json:"message_id"`
	SentAt        time.Time `json:"sent_at"`
	PartIndex     int16     `json:"part_index"`
	Filename      string    `json:"filename"`
	MimeType      string    `json:"mime_type"`
	SizeBytes     int64     `json:"size_bytes"`
	BlobSHA256    string    `json:"blob_sha256"`
	BlobKey       string    `json:"blob_key"`
	ContentID     string    `json:"content_id,omitempty"`
	IsInline      bool      `json:"is_inline"`
	HasMacro      bool      `json:"has_macro"`
	SecurityFlag  string    `json:"security_flag"`
	DocRoute      string    `json:"doc_route"`
	DownstreamRef string    `json:"downstream_ref,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// MailACLPrincipal is a single fail-closed access grant for a deduplicated message.
type MailACLPrincipal struct {
	ID              string     `json:"id"`
	OrgID           string     `json:"org_id"`
	MessageID       string     `json:"message_id"`
	SentAt          time.Time  `json:"sent_at"`
	ThreadID        string     `json:"thread_id"`
	PrincipalType   string     `json:"principal_type"` // user|space_shared|compliance_role
	PrincipalID     string     `json:"principal_id"`
	ParticipantRole string     `json:"participant_role"` // from|to|cc|bcc|mailbox_owner|space_shared|delegated_reader|compliance_auditor
	CanViewBCC      bool       `json:"can_view_bcc"`
	GrantID         string     `json:"grant_id,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// MailBCCSecret stores a physically isolated BCC recipient row.
type MailBCCSecret struct {
	OrgID          string    `json:"org_id"`
	MessageID      string    `json:"message_id"`
	SentAt         time.Time `json:"sent_at"`
	BCCAddress     string    `json:"bcc_address"`
	BCCDisplayName string    `json:"bcc_display_name,omitempty"`
	MatchedUserID  string    `json:"matched_user_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// MailBlobLedger tracks CAS object ref_count, 24h GC cooldown, and legal hold protection.
type MailBlobLedger struct {
	OrgID          string     `json:"org_id"`
	BlobSHA256     string     `json:"blob_sha256"`
	BlobKey        string     `json:"blob_key"`
	BlobKind       string     `json:"blob_kind"` // raw_eml|attachment|html_body
	SizeBytes      int64      `json:"size_bytes"`
	RefCount       int        `json:"ref_count"`
	GCState        string     `json:"gc_state"` // active|deleting
	ZeroRefSince   *time.Time `json:"zero_ref_since,omitempty"`
	RetainUntil    *time.Time `json:"retain_until,omitempty"`
	LegalHoldCount int        `json:"legal_hold_count"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// MailEvidenceReceipt records a chained WORM legal integrity proof.
type MailEvidenceReceipt struct {
	Seq          int64     `json:"seq"`
	OrgID        string    `json:"org_id"`
	MessageID    string    `json:"message_id"`
	RawEMLSHA256 string    `json:"raw_eml_sha256"`
	RawEMLBytes  int64     `json:"raw_eml_bytes"`
	DKIMVerified bool      `json:"dkim_verified"`
	ChainHash    string    `json:"chain_hash"`
	IngestedAt   time.Time `json:"ingested_at"`
}

// MailSyncJob represents one unit of work in PG17 mail_sync_jobs (FOR UPDATE SKIP LOCKED).
type MailSyncJob struct {
	ID             int64           `json:"id"`
	OrgID          string          `json:"org_id"`
	AccountID      string          `json:"account_id,omitempty"`
	FolderID       string          `json:"folder_id,omitempty"`
	ProviderBucket string          `json:"provider_bucket"`
	JobType        string          `json:"job_type"`
	Priority       int16           `json:"priority"`
	Payload        json.RawMessage `json:"payload_json"`
	DedupeKey      string          `json:"dedupe_key,omitempty"`
	Status         string          `json:"status"` // queued|running|completed|dead_letter
	RunAfter       time.Time       `json:"run_after"`
	LockedBy       string          `json:"locked_by,omitempty"`
	LockedUntil    *time.Time      `json:"locked_until,omitempty"`
	Attempt        int16           `json:"attempt"`
	MaxAttempts    int16           `json:"max_attempts"`
	LastError      string          `json:"last_error,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// IngestInput carries a fully parsed email envelope ready for atomic dedup/merge/storage.
type IngestInput struct {
	Message            MailMessage
	ThreadRootHash     string
	NormalizedSubject  string
	ExternalDomains    []string
	Ref                MailMessageRef
	Attachments        []MailAttachment
	ACLPrincipals      []MailACLPrincipal
	BCCSecrets         []MailBCCSecret
	OutboundIdempKey   string
	SourceFolderRole   string // inbox|sent|journal|archive|...
	HasCompleteDKIM    bool
	BlobsToTrack       []MailBlobLedger
}

// IngestResult describes what happened during idempotent ingestion & multi-copy merge.
type IngestResult struct {
	MessageID       string `json:"message_id"`
	ThreadID        string `json:"thread_id"`
	PartitionName   string `json:"partition_name"`
	Deduplicated    bool   `json:"deduplicated"`
	SpoofCollision  bool   `json:"spoof_collision"`
	BCCEnriched     int    `json:"bcc_enriched"`
	EvidenceUpgraded bool  `json:"evidence_upgraded"`
	NewACLCount     int    `json:"new_acl_count"`
}

// SearchQuery defines an ACL-scoped hybrid search query over app_ext_mail_archive.
type SearchQuery struct {
	OrgID         string
	PrincipalType string // user | space_shared
	PrincipalID   string
	QueryText     string
	FromAddress   string
	After         *time.Time
	Before        *time.Time
	Limit         int
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}

func evidenceRank(grade string) int {
	switch strings.ToLower(strings.TrimSpace(grade)) {
	case EvidenceFullDKIM:
		return 3
	case EvidenceJournalWrapped:
		return 2
	case EvidenceSentOnly:
		return 1
	default:
		return 0
	}
}
