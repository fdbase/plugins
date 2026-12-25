package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type persistedState struct {
	Version int                      `json:"version"`
	SavedAt time.Time                `json:"saved_at"`
	Records map[string]*PortalRecord `json:"records"`
}

// PortalStore manages reconciliation portals with RWMutex concurrency safety
// and optional atomic JSON file persistence.
type PortalStore struct {
	mu               sync.RWMutex
	records          map[string]*PortalRecord
	signer           *PortalTokenSigner
	dataDir          string
	extraStripFields []string
	defaultTTLHours  int
	now              func() time.Time
}

// PortalStoreConfig configures PortalStore.
type PortalStoreConfig struct {
	Signer           *PortalTokenSigner
	DataDir          string
	ExtraStripFields []string
	DefaultTTLHours  int
	Now              func() time.Time
}

// NewPortalStore creates a concurrency-safe store and reloads existing persisted records if DataDir is set.
func NewPortalStore(cfg PortalStoreConfig) (*PortalStore, error) {
	if cfg.Signer == nil {
		return nil, fmt.Errorf("%w: signer is required", ErrInvalidInput)
	}
	cleanDir, err := validateDataDir(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ttlHours := cfg.DefaultTTLHours
	if ttlHours <= 0 {
		ttlHours = defaultTTLHours
	}
	if ttlHours > maxTTLHours {
		ttlHours = maxTTLHours
	}

	s := &PortalStore{
		records:          make(map[string]*PortalRecord),
		signer:           cfg.Signer,
		dataDir:          cleanDir,
		extraStripFields: append([]string(nil), cfg.ExtraStripFields...),
		defaultTTLHours:  ttlHours,
		now:              nowFn,
	}
	if cleanDir != "" {
		if err := s.loadFromDiskLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *PortalStore) stateFilePath() string {
	return filepath.Join(s.dataDir, stateFileName)
}

func (s *PortalStore) loadFromDiskLocked() error {
	raw, err := os.ReadFile(s.stateFilePath())
	if err != nil {
		if isNotExist(err) {
			return nil
		}
		return fmt.Errorf("read persisted portal state: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("parse persisted portal state: %w", err)
	}
	if st.Records != nil {
		s.records = st.Records
	}
	return nil
}

func (s *PortalStore) persistLocked() error {
	if s.dataDir == "" {
		return nil
	}
	st := persistedState{
		Version: 1,
		SavedAt: s.now().UTC(),
		Records: s.records,
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal portal state: %w", err)
	}
	return writeFileAtomic(s.stateFilePath(), raw)
}

// CreatePortal sanitizes confidential fields, computes canonical SHA-256 snapshot,
// signs an expiring HMAC-SHA256 token, and stores the portal record.
func (s *PortalStore) CreatePortal(in CreatePortalParams) (*PortalRecord, string, error) {
	docNo := strings.TrimSpace(in.DocNo)
	title := strings.TrimSpace(in.Title)
	partnerName := strings.TrimSpace(in.PartnerName)

	if docNo == "" && title == "" {
		return nil, "", fmt.Errorf("%w: doc_no or title is required", ErrInvalidInput)
	}
	if docNo == "" {
		docNo = title
	}
	if title == "" {
		title = docNo
	}
	if partnerName == "" {
		return nil, "", fmt.Errorf("%w: partner_name is required", ErrInvalidInput)
	}

	var ttl time.Duration
	switch {
	case in.TTLSeconds > 0:
		ttl = time.Duration(in.TTLSeconds) * time.Second
	case in.TTLHours > 0:
		ttl = time.Duration(in.TTLHours) * time.Hour
	default:
		ttl = time.Duration(s.defaultTTLHours) * time.Hour
	}
	maxTTL := time.Duration(maxTTLHours) * time.Hour
	if ttl > maxTTL {
		ttl = maxTTL
	}

	docType := normalizeDocType(in.DocType)
	partnerRole := normalizePartnerRole(in.PartnerRole)

	// Physically strip confidential fields (recursively across document & line items).
	cleanDoc, cleanLines, strippedFields, blacklist := StripConfidentialDocument(
		in.Document,
		in.LineItems,
		s.extraStripFields,
		in.ExtraStripFields,
	)

	// Guarantee each line item has a stable line_id for line-level dispute anchoring.
	usedLineIDs := make(map[string]struct{}, len(cleanLines))
	for i := range cleanLines {
		lid := strings.TrimSpace(anyToString(cleanLines[i]["line_id"]))
		if lid == "" {
			lid = strings.TrimSpace(anyToString(cleanLines[i]["id"]))
		}
		if lid == "" {
			lid = fmt.Sprintf("L%d", i+1)
		}
		if _, dup := usedLineIDs[lid]; dup {
			lid = fmt.Sprintf("%s-%d", lid, i+1)
		}
		usedLineIDs[lid] = struct{}{}
		cleanLines[i]["line_id"] = lid
	}

	canonical := CanonicalDocumentPayload{
		DocID:       strings.TrimSpace(in.DocID),
		DocNo:       docNo,
		DocType:     docType,
		Title:       title,
		PartnerName: partnerName,
		PartnerRole: partnerRole,
		IssuerName:  strings.TrimSpace(in.IssuerName),
		Currency:    strings.TrimSpace(in.Currency),
		TotalAmount: anyToString(in.TotalAmount),
		Document:    cleanDoc,
		LineItems:   cleanLines,
	}
	contentHash, err := CanonicalDocumentHash(canonical)
	if err != nil {
		return nil, "", err
	}

	portalID, err := generateRandomID("ptl", 8)
	if err != nil {
		return nil, "", err
	}
	tokenID, err := generateRandomID("tok", 8)
	if err != nil {
		return nil, "", err
	}

	tokenStr, claims, err := s.signer.Sign(PortalTokenClaims{
		PortalID:    portalID,
		TokenID:     tokenID,
		DocNo:       docNo,
		PartnerRole: partnerRole,
	}, ttl)
	if err != nil {
		return nil, "", err
	}

	now := s.now().UTC()
	rec := &PortalRecord{
		PortalID:          portalID,
		TokenID:           tokenID,
		DocID:             canonical.DocID,
		DocNo:             canonical.DocNo,
		DocType:           canonical.DocType,
		Title:             canonical.Title,
		PartnerName:       canonical.PartnerName,
		PartnerRole:       canonical.PartnerRole,
		IssuerName:        canonical.IssuerName,
		Currency:          canonical.Currency,
		TotalAmount:       canonical.TotalAmount,
		SanitizedDocument: cleanDoc,
		SanitizedLines:    cleanLines,
		StrippedFields:    strippedFields,
		StripBlacklist:    blacklist,
		ContentHash:       contentHash,
		Status:            StatusActive,
		CreatedBy:         strings.TrimSpace(in.CreatedBy),
		CreatedAt:         now,
		ExpiresAt:         time.Unix(claims.ExpiresAt, 0).UTC(),
		Disputes:          []LineDispute{},
		ExternalComments:  []ExternalComment{},
		InternalWhispers:  []InternalWhisper{},
	}

	s.mu.Lock()
	s.records[portalID] = rec
	if err := s.persistLocked(); err != nil {
		delete(s.records, portalID)
		s.mu.Unlock()
		return nil, "", err
	}
	cloned := cloneRecord(rec, now)
	s.mu.Unlock()

	return cloned, tokenStr, nil
}

// RevokePortal immediately revokes external access while keeping historical disputes and signoff proof intact.
func (s *PortalStore) RevokePortal(portalID, revokedBy, reason string) (*PortalRecord, error) {
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.records[portalID]
	if !ok {
		return nil, ErrPortalNotFound
	}
	now := s.now().UTC()
	if rec.Status != StatusRevoked {
		prevStatus := rec.Status
		prevRevokedAt := rec.RevokedAt
		prevRevokedBy := rec.RevokedBy
		prevReason := rec.RevokeReason
		rec.Status = StatusRevoked
		rec.RevokedAt = &now
		rec.RevokedBy = strings.TrimSpace(revokedBy)
		rec.RevokeReason = strings.TrimSpace(reason)
		if err := s.persistLocked(); err != nil {
			rec.Status = prevStatus
			rec.RevokedAt = prevRevokedAt
			rec.RevokedBy = prevRevokedBy
			rec.RevokeReason = prevReason
			return nil, err
		}
	}
	return cloneRecord(rec, now), nil
}

// GetInternalStatus returns the complete internal portal record including internal whispers and stripped field audit paths.
func (s *PortalStore) GetInternalStatus(portalID string) (*PortalRecord, error) {
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[portalID]
	if !ok {
		return nil, ErrPortalNotFound
	}
	return cloneRecord(rec, s.now().UTC()), nil
}

// AddInternalWhisper appends an internal-only note physically isolated from external partners.
func (s *PortalStore) AddInternalWhisper(portalID, author, message string) (*InternalWhisper, error) {
	portalID = strings.TrimSpace(portalID)
	author = strings.TrimSpace(author)
	message = strings.TrimSpace(message)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	if author == "" {
		author = "internal"
	}
	if message == "" {
		return nil, fmt.Errorf("%w: message is required", ErrInvalidInput)
	}
	wid, err := generateRandomID("wsp", 6)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.records[portalID]
	if !ok {
		return nil, ErrPortalNotFound
	}
	w := InternalWhisper{
		ID:         wid,
		Author:     author,
		Message:    message,
		Visibility: "internal_only",
		CreatedAt:  s.now().UTC(),
	}
	rec.InternalWhispers = append(rec.InternalWhispers, w)
	if err := s.persistLocked(); err != nil {
		rec.InternalWhispers = rec.InternalWhispers[:len(rec.InternalWhispers)-1]
		return nil, err
	}
	wCopy := w
	return &wCopy, nil
}

// ListDisputes returns line-item disputes for a specific portal or across all portals.
func (s *PortalStore) ListDisputes(portalID, statusFilter string) ([]DisputeListItem, error) {
	portalID = strings.TrimSpace(portalID)
	statusFilter = strings.ToLower(strings.TrimSpace(statusFilter))
	if statusFilter != "" && statusFilter != "all" && statusFilter != "open" && statusFilter != "resolved" {
		return nil, fmt.Errorf("%w: status filter must be open, resolved, or all", ErrInvalidInput)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now().UTC()
	var targets []*PortalRecord
	if portalID != "" {
		rec, ok := s.records[portalID]
		if !ok {
			return nil, ErrPortalNotFound
		}
		targets = []*PortalRecord{rec}
	} else {
		targets = make([]*PortalRecord, 0, len(s.records))
		for _, rec := range s.records {
			targets = append(targets, rec)
		}
	}

	items := make([]DisputeListItem, 0)
	for _, rec := range targets {
		effStatus := effectiveStatus(rec, now)
		for _, d := range rec.Disputes {
			if statusFilter != "" && statusFilter != "all" && d.Status != statusFilter {
				continue
			}
			items = append(items, DisputeListItem{
				PortalID:    rec.PortalID,
				DocNo:       rec.DocNo,
				DocType:     rec.DocType,
				PartnerName: rec.PartnerName,
				PartnerRole: rec.PartnerRole,
				PortalState: effStatus,
				Dispute:     cloneDispute(d),
			})
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Dispute.CreatedAt.Equal(items[j].Dispute.CreatedAt) {
			return items[i].Dispute.ID < items[j].Dispute.ID
		}
		return items[i].Dispute.CreatedAt.After(items[j].Dispute.CreatedAt)
	})
	return items, nil
}

// ExportProof builds and cryptographically verifies an exportable signoff proof bundle.
// Internal whispers are strictly omitted from the exported proof.
func (s *PortalStore) ExportProof(portalID string, allowUnsigned bool) (*SignoffProofBundle, error) {
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[portalID]
	if !ok {
		return nil, ErrPortalNotFound
	}
	if rec.Signoff == nil && !allowUnsigned {
		return nil, ErrPortalUnsigned
	}

	now := s.now().UTC()
	cloned := cloneRecord(rec, now)
	bundle := &SignoffProofBundle{
		SchemaVersion:    "fdbase.portal.proof/v1",
		PortalID:         cloned.PortalID,
		DocID:            cloned.DocID,
		DocNo:            cloned.DocNo,
		DocType:          cloned.DocType,
		Title:            cloned.Title,
		PartnerName:      cloned.PartnerName,
		PartnerRole:      cloned.PartnerRole,
		IssuerName:       cloned.IssuerName,
		Currency:         cloned.Currency,
		TotalAmount:      cloned.TotalAmount,
		Status:           cloned.Status,
		CreatedAt:        cloned.CreatedAt,
		ExpiresAt:        cloned.ExpiresAt,
		ExportedAt:       now,
		ContentHash:      cloned.ContentHash,
		Document:         cloned.SanitizedDocument,
		LineItems:        cloned.SanitizedLines,
		Disputes:         cloned.Disputes,
		ExternalComments: cloned.ExternalComments,
		Signoff:          cloned.Signoff,
	}

	verified, note := s.VerifyProofBundle(bundle)
	bundle.Verified = verified
	bundle.VerificationNote = note
	return bundle, nil
}

// VerifyProofBundle recomputes document SHA-256, signoff proof SHA-256, and HMAC signature.
func (s *PortalStore) VerifyProofBundle(bundle *SignoffProofBundle) (bool, string) {
	if bundle == nil {
		return false, "proof bundle is nil"
	}
	recomputedDocHash, err := CanonicalDocumentHash(CanonicalDocumentPayload{
		DocID:       bundle.DocID,
		DocNo:       bundle.DocNo,
		DocType:     bundle.DocType,
		Title:       bundle.Title,
		PartnerName: bundle.PartnerName,
		PartnerRole: bundle.PartnerRole,
		IssuerName:  bundle.IssuerName,
		Currency:    bundle.Currency,
		TotalAmount: bundle.TotalAmount,
		Document:    bundle.Document,
		LineItems:   bundle.LineItems,
	})
	if err != nil {
		return false, fmt.Sprintf("recompute canonical hash failed: %v", err)
	}
	if recomputedDocHash != bundle.ContentHash {
		return false, "document content hash mismatch"
	}
	if bundle.Signoff == nil {
		return false, "document has not been signed yet"
	}
	if bundle.Signoff.DocumentSHA256 != recomputedDocHash {
		return false, "signoff document_sha256 does not match canonical document snapshot"
	}
	wantProofHash := ComputeProofSHA256(
		bundle.PortalID,
		bundle.DocNo,
		bundle.Signoff.DocumentSHA256,
		bundle.Signoff.SignerName,
		bundle.Signoff.SourceIP,
		bundle.Signoff.Statement,
		bundle.Signoff.SignedAt,
	)
	if bundle.Signoff.ProofSHA256 != wantProofHash {
		return false, "signoff proof_sha256 mismatch"
	}
	if !s.signer.VerifyProof(bundle.Signoff.ProofSHA256, bundle.Signoff.ProofSignature) {
		return false, "signoff proof HMAC-SHA256 signature verification failed"
	}
	return true, "verified: canonical document SHA-256 and HMAC-SHA256 proof signature match"
}

// authenticateGuestLocked verifies HMAC token, record existence, token_id match, revocation, and expiry.
func (s *PortalStore) authenticateGuestLocked(tokenStr string) (*PortalRecord, error) {
	claims, err := s.signer.Verify(tokenStr)
	if err != nil {
		return nil, err
	}
	rec, ok := s.records[claims.PortalID]
	if !ok {
		return nil, ErrPortalNotFound
	}
	if rec.TokenID != claims.TokenID {
		return nil, ErrTokenSignature
	}
	if rec.Status == StatusRevoked {
		return nil, ErrPortalRevoked
	}
	if !rec.ExpiresAt.After(s.now().UTC()) {
		return nil, ErrTokenExpired
	}
	return rec, nil
}

// GetExternalView authenticates a guest token, records access telemetry, and returns the strictly sanitized view.
func (s *PortalStore) GetExternalView(tokenStr, sourceIP string) (*ExternalPortalView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, err := s.authenticateGuestLocked(tokenStr)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	rec.AccessCount++
	rec.LastAccessedAt = &now
	if ip := safeTruncate(sourceIP, 64); ip != "" {
		rec.LastAccessedIP = ip
	}
	if err := s.persistLocked(); err != nil {
		return nil, err
	}
	view := buildExternalView(rec, now)
	return &view, nil
}

// SubmitDispute allows an external partner to flag a line-item discrepancy before signoff.
func (s *PortalStore) SubmitDispute(tokenStr string, in ExternalDisputeInput, sourceIP string) (*LineDispute, string, error) {
	lineID := strings.TrimSpace(in.LineID)
	author := strings.TrimSpace(in.Author)
	reason := strings.TrimSpace(in.Reason)
	expectedVal := strings.TrimSpace(in.ExpectedValue)

	if lineID == "" {
		lineID = "header"
	}
	if author == "" {
		return nil, "", fmt.Errorf("%w: author is required", ErrInvalidInput)
	}
	if reason == "" {
		return nil, "", fmt.Errorf("%w: reason is required", ErrInvalidInput)
	}

	did, err := generateRandomID("dsp", 6)
	if err != nil {
		return nil, "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, err := s.authenticateGuestLocked(tokenStr)
	if err != nil {
		return nil, "", err
	}
	if rec.Signoff != nil || rec.Status == StatusSigned {
		return nil, "", ErrPortalLocked
	}
	if lineID != "header" && lineID != "document" && !hasLineID(rec.SanitizedLines, lineID) {
		return nil, "", fmt.Errorf("%w: unknown line_id %q", ErrInvalidInput, lineID)
	}

	now := s.now().UTC()
	d := LineDispute{
		ID:            did,
		LineID:        lineID,
		Author:        safeTruncate(author, 128),
		Reason:        safeTruncate(reason, 2000),
		ExpectedValue: safeTruncate(expectedVal, 256),
		Status:        "open",
		SourceIP:      safeTruncate(sourceIP, 64),
		CreatedAt:     now,
	}
	prevStatus := rec.Status
	rec.Disputes = append(rec.Disputes, d)
	rec.Status = StatusDisputed
	if err := s.persistLocked(); err != nil {
		rec.Disputes = rec.Disputes[:len(rec.Disputes)-1]
		rec.Status = prevStatus
		return nil, "", err
	}
	dCopy := cloneDispute(d)
	return &dCopy, rec.Status, nil
}

// AddExternalComment allows an external partner to post a collaboration note or payment/delivery receipt reference.
func (s *PortalStore) AddExternalComment(tokenStr string, in ExternalCommentInput, sourceIP string) (*ExternalComment, error) {
	author := strings.TrimSpace(in.Author)
	message := strings.TrimSpace(in.Message)
	receiptRef := strings.TrimSpace(in.ReceiptRef)
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		if receiptRef != "" {
			kind = "receipt"
		} else {
			kind = "comment"
		}
	}
	if kind != "comment" && kind != "receipt" {
		return nil, fmt.Errorf("%w: kind must be \"comment\" or \"receipt\"", ErrInvalidInput)
	}
	if author == "" {
		return nil, fmt.Errorf("%w: author is required", ErrInvalidInput)
	}
	if message == "" && receiptRef == "" {
		return nil, fmt.Errorf("%w: message or receipt_ref is required", ErrInvalidInput)
	}
	if message == "" {
		message = "Submitted receipt: " + receiptRef
	}

	cid, err := generateRandomID("cmt", 6)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, err := s.authenticateGuestLocked(tokenStr)
	if err != nil {
		return nil, err
	}
	if rec.Signoff != nil || rec.Status == StatusSigned {
		return nil, ErrPortalLocked
	}

	c := ExternalComment{
		ID:         cid,
		Side:       "external",
		Author:     safeTruncate(author, 128),
		Kind:       kind,
		Message:    safeTruncate(message, 4000),
		ReceiptRef: safeTruncate(receiptRef, 256),
		SourceIP:   safeTruncate(sourceIP, 64),
		CreatedAt:  s.now().UTC(),
	}
	rec.ExternalComments = append(rec.ExternalComments, c)
	if err := s.persistLocked(); err != nil {
		rec.ExternalComments = rec.ExternalComments[:len(rec.ExternalComments)-1]
		return nil, err
	}
	cCopy := c
	return &cCopy, nil
}

// SignoffPortal captures an immutable electronic signoff certificate and locks the portal against further edits.
func (s *PortalStore) SignoffPortal(tokenStr string, in ExternalSignoffInput, sourceIP, userAgent string) (*SignoffRecord, error) {
	signerName := strings.TrimSpace(in.SignerName)
	if signerName == "" {
		return nil, fmt.Errorf("%w: signer_name is required", ErrInvalidInput)
	}
	statement := strings.TrimSpace(in.Statement)
	if statement == "" {
		statement = "Confirmed document details and agreed to reconciliation figures."
	}
	ip := safeTruncate(sourceIP, 64)
	if ip == "" {
		ip = "unknown"
	}

	sid, err := generateRandomID("sgn", 8)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, err := s.authenticateGuestLocked(tokenStr)
	if err != nil {
		return nil, err
	}
	if rec.Signoff != nil || rec.Status == StatusSigned {
		return nil, ErrPortalLocked
	}

	// Recompute canonical SHA-256 snapshot right at signoff time to guarantee integrity.
	docHash, err := CanonicalDocumentHash(CanonicalDocumentPayload{
		DocID:       rec.DocID,
		DocNo:       rec.DocNo,
		DocType:     rec.DocType,
		Title:       rec.Title,
		PartnerName: rec.PartnerName,
		PartnerRole: rec.PartnerRole,
		IssuerName:  rec.IssuerName,
		Currency:    rec.Currency,
		TotalAmount: rec.TotalAmount,
		Document:    rec.SanitizedDocument,
		LineItems:   rec.SanitizedLines,
	})
	if err != nil {
		return nil, err
	}

	now := s.now().UTC()
	truncSignerName := safeTruncate(signerName, 128)
	truncStatement := safeTruncate(statement, 1000)
	proofHash := ComputeProofSHA256(rec.PortalID, rec.DocNo, docHash, truncSignerName, ip, truncStatement, now)
	proofSig := s.signer.SignProof(proofHash)

	signoff := &SignoffRecord{
		SignoffID:      sid,
		SignerName:     truncSignerName,
		SignerTitle:    safeTruncate(in.SignerTitle, 128),
		SignerContact:  safeTruncate(in.SignerContact, 128),
		Statement:      truncStatement,
		SignedAt:       now,
		SourceIP:       ip,
		UserAgent:      safeTruncate(userAgent, 256),
		DocumentSHA256: docHash,
		ProofSHA256:    proofHash,
		ProofSignature: proofSig,
	}

	prevStatus := rec.Status
	rec.Signoff = signoff
	rec.Status = StatusSigned
	if err := s.persistLocked(); err != nil {
		rec.Signoff = nil
		rec.Status = prevStatus
		return nil, err
	}
	sCopy := *signoff
	return &sCopy, nil
}

// ActiveCount returns the total number of non-revoked, non-expired portals.
func (s *PortalStore) ActiveCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now().UTC()
	n := 0
	for _, rec := range s.records {
		st := effectiveStatus(rec, now)
		if st == StatusActive || st == StatusDisputed {
			n++
		}
	}
	return n
}

func effectiveStatus(rec *PortalRecord, now time.Time) string {
	if rec.Status == StatusRevoked {
		return StatusRevoked
	}
	if rec.Signoff != nil || rec.Status == StatusSigned {
		return StatusSigned
	}
	if !rec.ExpiresAt.After(now) {
		return StatusExpired
	}
	if len(rec.Disputes) > 0 {
		for _, d := range rec.Disputes {
			if d.Status == "open" {
				return StatusDisputed
			}
		}
	}
	return rec.Status
}

func hasLineID(lines []map[string]any, target string) bool {
	for _, line := range lines {
		if strings.TrimSpace(anyToString(line["line_id"])) == target {
			return true
		}
	}
	return false
}

// buildExternalView produces a strictly sanitized partner-facing projection.
// It physically cannot include InternalWhispers or StrippedFields.
func buildExternalView(rec *PortalRecord, now time.Time) ExternalPortalView {
	st := effectiveStatus(rec, now)
	var signoffCopy *SignoffRecord
	if rec.Signoff != nil {
		sc := *rec.Signoff
		signoffCopy = &sc
	}
	disputes := make([]LineDispute, len(rec.Disputes))
	for i, d := range rec.Disputes {
		disputes[i] = cloneDispute(d)
	}
	comments := make([]ExternalComment, len(rec.ExternalComments))
	copy(comments, rec.ExternalComments)

	return ExternalPortalView{
		PortalID:         rec.PortalID,
		DocID:            rec.DocID,
		DocNo:            rec.DocNo,
		DocType:          rec.DocType,
		Title:            rec.Title,
		PartnerName:      rec.PartnerName,
		PartnerRole:      rec.PartnerRole,
		IssuerName:       rec.IssuerName,
		Currency:         rec.Currency,
		TotalAmount:      rec.TotalAmount,
		Document:         cloneMap(rec.SanitizedDocument),
		LineItems:        cloneLines(rec.SanitizedLines),
		ContentHash:      rec.ContentHash,
		Status:           st,
		Locked:           rec.Signoff != nil || st == StatusSigned,
		CreatedAt:        rec.CreatedAt,
		ExpiresAt:        rec.ExpiresAt,
		Disputes:         disputes,
		ExternalComments: comments,
		Signoff:          signoffCopy,
	}
}

func cloneRecord(rec *PortalRecord, now time.Time) *PortalRecord {
	cp := *rec
	cp.Status = effectiveStatus(rec, now)
	cp.SanitizedDocument = cloneMap(rec.SanitizedDocument)
	cp.SanitizedLines = cloneLines(rec.SanitizedLines)
	cp.StrippedFields = append([]string(nil), rec.StrippedFields...)
	cp.StripBlacklist = append([]string(nil), rec.StripBlacklist...)
	if rec.RevokedAt != nil {
		t := *rec.RevokedAt
		cp.RevokedAt = &t
	}
	if rec.LastAccessedAt != nil {
		t := *rec.LastAccessedAt
		cp.LastAccessedAt = &t
	}
	cp.Disputes = make([]LineDispute, len(rec.Disputes))
	for i, d := range rec.Disputes {
		cp.Disputes[i] = cloneDispute(d)
	}
	cp.ExternalComments = make([]ExternalComment, len(rec.ExternalComments))
	copy(cp.ExternalComments, rec.ExternalComments)
	cp.InternalWhispers = make([]InternalWhisper, len(rec.InternalWhispers))
	copy(cp.InternalWhispers, rec.InternalWhispers)
	if rec.Signoff != nil {
		sc := *rec.Signoff
		cp.Signoff = &sc
	}
	return &cp
}

func cloneDispute(d LineDispute) LineDispute {
	cp := d
	if d.ResolvedAt != nil {
		t := *d.ResolvedAt
		cp.ResolvedAt = &t
	}
	return cp
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneLines(lines []map[string]any) []map[string]any {
	if lines == nil {
		return nil
	}
	out := make([]map[string]any, len(lines))
	for i, l := range lines {
		out[i] = cloneMap(l)
	}
	return out
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneAny(e)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, e := range x {
			out[i] = cloneMap(e)
		}
		return out
	default:
		return v
	}
}
