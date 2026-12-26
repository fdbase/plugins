package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type persistedState struct {
	Version int                      `json:"version"`
	SavedAt time.Time                `json:"saved_at"`
	Records map[string]*PortalRecord `json:"records"`
}

// PortalStore manages reconciliation portals with RWMutex concurrency safety,
// strict (org_id, space_id) tenant partitioning, and optional atomic JSON file persistence
// (explicit --dev-ephemeral fallback when PG17 DSN is empty).
type PortalStore struct {
	mu               sync.RWMutex
	records          map[string]*PortalRecord
	signer           *PortalTokenSigner
	dataDir          string
	extraStripFields []string
	defaultTTLHours  int
	now              func() time.Time
}

var _ PortalStorage = (*PortalStore)(nil)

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

func (s *PortalStore) StorageMode() string { return appstorekit.StorageModeMemory }

func (s *PortalStore) Close() {}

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
	if err := decodeJSONWithNumbers(raw, &st); err != nil {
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

func matchesTenantScope(rec *PortalRecord, scope appstorekit.TenantScope) bool {
	return rec != nil && rec.OrgID == scope.OrgID && rec.SpaceID == scope.SpaceID
}

// CreatePortal sanitizes confidential fields, computes canonical SHA-256 snapshot,
// signs an expiring tenant-bound HMAC-SHA256 token, and stores the portal record.
func (s *PortalStore) CreatePortal(_ context.Context, scope appstorekit.TenantScope, in CreatePortalParams) (*PortalRecord, string, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, "", err
	}
	now := s.now().UTC()
	rec, tokenStr, err := preparePortalCreate(s.signer, s.extraStripFields, s.defaultTTLHours, now, scope, in)
	if err != nil {
		return nil, "", err
	}

	s.mu.Lock()
	s.records[rec.PortalID] = rec
	if err := s.persistLocked(); err != nil {
		delete(s.records, rec.PortalID)
		s.mu.Unlock()
		return nil, "", err
	}
	cloned := cloneRecord(rec, now)
	s.mu.Unlock()

	return cloned, tokenStr, nil
}

// RevokePortal immediately revokes external access while keeping historical disputes and signoff proof intact.
func (s *PortalStore) RevokePortal(_ context.Context, scope appstorekit.TenantScope, portalID, revokedBy, reason string) (*PortalRecord, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.records[portalID]
	if !ok || !matchesTenantScope(rec, scope) {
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
func (s *PortalStore) GetInternalStatus(_ context.Context, scope appstorekit.TenantScope, portalID string) (*PortalRecord, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[portalID]
	if !ok || !matchesTenantScope(rec, scope) {
		return nil, ErrPortalNotFound
	}
	return cloneRecord(rec, s.now().UTC()), nil
}

// ListPortals returns internal portal records scoped strictly to (org_id, space_id).
func (s *PortalStore) ListPortals(_ context.Context, scope appstorekit.TenantScope, statusFilter, roleFilter, query string) ([]PortalRecord, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now().UTC()
	out := make([]PortalRecord, 0, len(s.records))
	for _, rec := range s.records {
		if !matchesTenantScope(rec, scope) {
			continue
		}
		cp := *cloneRecord(rec, now)
		if matchesPortalFilter(cp, statusFilter, roleFilter, query) {
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].PortalID < out[j].PortalID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// AddInternalWhisper appends an internal-only note physically isolated from external partners.
func (s *PortalStore) AddInternalWhisper(_ context.Context, scope appstorekit.TenantScope, portalID, author, message string) (*InternalWhisper, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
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
	if !ok || !matchesTenantScope(rec, scope) {
		return nil, ErrPortalNotFound
	}
	w := InternalWhisper{
		ID:         wid,
		Author:     safeTruncate(author, 128),
		Message:    safeTruncate(message, 4000),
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

// ListDisputes returns line-item disputes scoped strictly to (org_id, space_id).
func (s *PortalStore) ListDisputes(_ context.Context, scope appstorekit.TenantScope, portalID, statusFilter string) ([]DisputeListItem, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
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
		if !ok || !matchesTenantScope(rec, scope) {
			return nil, ErrPortalNotFound
		}
		targets = []*PortalRecord{rec}
	} else {
		targets = make([]*PortalRecord, 0, len(s.records))
		for _, rec := range s.records {
			if matchesTenantScope(rec, scope) {
				targets = append(targets, rec)
			}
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

// ResolveDispute marks a line-item dispute resolved with an optional resolution note.
func (s *PortalStore) ResolveDispute(_ context.Context, scope appstorekit.TenantScope, portalID, disputeID, resolvedBy, note string) (*LineDispute, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	portalID = strings.TrimSpace(portalID)
	disputeID = strings.TrimSpace(disputeID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	if disputeID == "" {
		return nil, fmt.Errorf("%w: dispute_id is required", ErrInvalidInput)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.records[portalID]
	if !ok || !matchesTenantScope(rec, scope) {
		return nil, ErrPortalNotFound
	}
	idx := -1
	for i := range rec.Disputes {
		if rec.Disputes[i].ID == disputeID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, ErrDisputeNotFound
	}

	now := s.now().UTC()
	prevDispute := cloneDispute(rec.Disputes[idx])
	prevStatus := rec.Status

	rec.Disputes[idx].Status = "resolved"
	rec.Disputes[idx].ResolvedAt = &now
	rec.Disputes[idx].ResolvedBy = safeTruncate(strings.TrimSpace(resolvedBy), 128)
	if rec.Disputes[idx].ResolvedBy == "" {
		rec.Disputes[idx].ResolvedBy = "internal"
	}
	rec.Disputes[idx].ResolutionNote = safeTruncate(strings.TrimSpace(note), 2000)

	if rec.Status == StatusDisputed {
		hasOpen := false
		for _, d := range rec.Disputes {
			if d.Status == "open" {
				hasOpen = true
				break
			}
		}
		if !hasOpen {
			rec.Status = StatusActive
		}
	}

	if err := s.persistLocked(); err != nil {
		rec.Disputes[idx] = prevDispute
		rec.Status = prevStatus
		return nil, err
	}
	cp := cloneDispute(rec.Disputes[idx])
	return &cp, nil
}

// ExportProof builds and cryptographically verifies an exportable signoff proof bundle.
// Internal whispers are strictly omitted from the exported proof.
func (s *PortalStore) ExportProof(_ context.Context, scope appstorekit.TenantScope, portalID string, allowUnsigned bool) (*SignoffProofBundle, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[portalID]
	if !ok || !matchesTenantScope(rec, scope) {
		return nil, ErrPortalNotFound
	}
	if rec.Signoff == nil && !allowUnsigned {
		return nil, ErrPortalUnsigned
	}
	return buildProofBundle(s.signer, rec, s.now().UTC()), nil
}

// VerifyProofBundle recomputes document SHA-256, signoff proof SHA-256, and HMAC signature.
func (s *PortalStore) VerifyProofBundle(bundle *SignoffProofBundle) (bool, string) {
	return verifyProofBundleWithSigner(s.signer, bundle)
}

// authenticateGuestLocked verifies HMAC token, tenant binding, record existence, token_id match, revocation, and expiry.
func (s *PortalStore) authenticateGuestLocked(tokenStr string) (*PortalRecord, error) {
	claims, err := s.signer.Verify(tokenStr)
	if err != nil {
		return nil, err
	}
	tokenScope := appstorekit.TenantScope{
		OrgID:   claims.OrgID,
		SpaceID: claims.SpaceID,
	}.Normalized()
	if err := tokenScope.Validate(); err != nil {
		return nil, ErrTokenMalformed
	}
	rec, ok := s.records[claims.PortalID]
	if !ok || !matchesTenantScope(rec, tokenScope) {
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

// GetExternalView authenticates a tenant-bound guest token, records access telemetry, and returns the strictly sanitized view.
func (s *PortalStore) GetExternalView(_ context.Context, tokenStr, sourceIP string) (*ExternalPortalView, error) {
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
func (s *PortalStore) SubmitDispute(_ context.Context, tokenStr string, in ExternalDisputeInput, sourceIP string) (*LineDispute, string, error) {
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
func (s *PortalStore) AddExternalComment(_ context.Context, tokenStr string, in ExternalCommentInput, sourceIP string) (*ExternalComment, error) {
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
func (s *PortalStore) SignoffPortal(_ context.Context, tokenStr string, in ExternalSignoffInput, sourceIP, userAgent string) (*SignoffRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, err := s.authenticateGuestLocked(tokenStr)
	if err != nil {
		return nil, err
	}
	if rec.Signoff != nil || rec.Status == StatusSigned {
		return nil, ErrPortalLocked
	}

	now := s.now().UTC()
	signoff, err := buildSignoffRecord(s.signer, rec, in, sourceIP, userAgent, now)
	if err != nil {
		return nil, err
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
