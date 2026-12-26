package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

// PortalStoreConfig configures either the in-memory/file PortalStore or the PG17 PGStore.
type PortalStoreConfig struct {
	Signer           *PortalTokenSigner
	DataDir          string
	ExtraStripFields []string
	DefaultTTLHours  int
	Now              func() time.Time
}

// PortalStorage is the dual-mode persistence contract shared by PortalStore (memory/file)
// and PGStore (isolated PostgreSQL 17 `app_external_portal` schema).
type PortalStorage interface {
	CreatePortal(ctx context.Context, scope appstorekit.TenantScope, in CreatePortalParams) (*PortalRecord, string, error)
	RevokePortal(ctx context.Context, scope appstorekit.TenantScope, portalID, revokedBy, reason string) (*PortalRecord, error)
	GetInternalStatus(ctx context.Context, scope appstorekit.TenantScope, portalID string) (*PortalRecord, error)
	ListPortals(ctx context.Context, scope appstorekit.TenantScope, statusFilter, roleFilter, query string) ([]PortalRecord, error)
	AddInternalWhisper(ctx context.Context, scope appstorekit.TenantScope, portalID, author, message string) (*InternalWhisper, error)
	ListDisputes(ctx context.Context, scope appstorekit.TenantScope, portalID, statusFilter string) ([]DisputeListItem, error)
	ResolveDispute(ctx context.Context, scope appstorekit.TenantScope, portalID, disputeID, resolvedBy, note string) (*LineDispute, error)
	ExportProof(ctx context.Context, scope appstorekit.TenantScope, portalID string, allowUnsigned bool) (*SignoffProofBundle, error)
	VerifyProofBundle(bundle *SignoffProofBundle) (bool, string)
	GetExternalView(ctx context.Context, tokenStr, sourceIP string) (*ExternalPortalView, error)
	SubmitDispute(ctx context.Context, tokenStr string, in ExternalDisputeInput, sourceIP string) (*LineDispute, string, error)
	AddExternalComment(ctx context.Context, tokenStr string, in ExternalCommentInput, sourceIP string) (*ExternalComment, error)
	SignoffPortal(ctx context.Context, tokenStr string, in ExternalSignoffInput, sourceIP, userAgent string) (*SignoffRecord, error)
	ActiveCount() int
	StorageMode() string
	Close()
}

// preparePortalCreate validates input and tenant scope, physically strips confidential fields,
// assigns stable line_ids, computes the canonical SHA-256 hash, and mints an expiring HMAC token
// cryptographically bound to (org_id, space_id).
// Sanitization ALWAYS completes before any persistence layer (PG17 or memory/file) is touched.
func preparePortalCreate(signer *PortalTokenSigner, defaultExtraStrip []string, defaultTTL int, now time.Time, scope appstorekit.TenantScope, in CreatePortalParams) (*PortalRecord, string, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, "", err
	}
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
		ttl = time.Duration(defaultTTL) * time.Hour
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
		defaultExtraStrip,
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

	tokenStr, claims, err := signer.Sign(PortalTokenClaims{
		PortalID:    portalID,
		TokenID:     tokenID,
		OrgID:       scope.OrgID,
		SpaceID:     scope.SpaceID,
		DocNo:       docNo,
		PartnerRole: partnerRole,
	}, ttl)
	if err != nil {
		return nil, "", err
	}

	rec := &PortalRecord{
		PortalID:          portalID,
		OrgID:             scope.OrgID,
		SpaceID:           scope.SpaceID,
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
	return rec, tokenStr, nil
}

// buildSignoffRecord computes the canonical SHA-256 document snapshot and signed HMAC proof
// with UTF-8 rune-safe truncation so exported proofs always verify identically.
func buildSignoffRecord(signer *PortalTokenSigner, rec *PortalRecord, in ExternalSignoffInput, sourceIP, userAgent string, now time.Time) (*SignoffRecord, error) {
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

	truncSignerName := safeTruncate(signerName, 128)
	truncStatement := safeTruncate(statement, 1000)
	proofHash := ComputeProofSHA256(rec.PortalID, rec.DocNo, docHash, truncSignerName, ip, truncStatement, now)
	proofSig := signer.SignProof(proofHash)

	return &SignoffRecord{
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
	}, nil
}

// buildProofBundle constructs and cryptographically verifies an external-safe proof bundle.
// Internal whispers are structurally excluded.
func buildProofBundle(signer *PortalTokenSigner, rec *PortalRecord, now time.Time) *SignoffProofBundle {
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
	verified, note := verifyProofBundleWithSigner(signer, bundle)
	bundle.Verified = verified
	bundle.VerificationNote = note
	return bundle
}

// verifyProofBundleWithSigner recomputes document SHA-256, signoff proof SHA-256, and HMAC signature.
func verifyProofBundleWithSigner(signer *PortalTokenSigner, bundle *SignoffProofBundle) (bool, string) {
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
	if !signer.VerifyProof(bundle.Signoff.ProofSHA256, bundle.Signoff.ProofSignature) {
		return false, "signoff proof HMAC-SHA256 signature verification failed"
	}
	return true, "verified: canonical document SHA-256 and HMAC-SHA256 proof signature match"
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

func matchesPortalFilter(rec PortalRecord, statusFilter, roleFilter, query string) bool {
	sf := strings.ToLower(strings.TrimSpace(statusFilter))
	if sf != "" && sf != "all" {
		if sf == "inactive" {
			if rec.Status != StatusRevoked && rec.Status != StatusExpired {
				return false
			}
		} else if rec.Status != sf {
			return false
		}
	}
	rf := strings.ToLower(strings.TrimSpace(roleFilter))
	if rf != "" && rf != "all" && rec.PartnerRole != rf {
		return false
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q != "" {
		haystack := strings.ToLower(strings.Join([]string{
			rec.PortalID, rec.DocNo, rec.DocID, rec.Title, rec.PartnerName,
		}, " "))
		if !strings.Contains(haystack, q) {
			return false
		}
	}
	return true
}

func computePortalSummary(portals []PortalRecord) PortalSummary {
	var sum PortalSummary
	sum.Total = len(portals)
	for _, p := range portals {
		switch p.Status {
		case StatusActive:
			sum.Active++
		case StatusDisputed:
			sum.Disputed++
		case StatusSigned:
			sum.Signed++
		case StatusRevoked:
			sum.Revoked++
		case StatusExpired:
			sum.Expired++
		}
		for _, d := range p.Disputes {
			if d.Status == "open" {
				sum.OpenDisputes++
			}
		}
	}
	return sum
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

func decodeJSONWithNumbers(raw []byte, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}
