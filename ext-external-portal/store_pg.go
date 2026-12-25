package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 10 * time.Second

// PGStore persists all 4 portal tables exclusively inside isolated PostgreSQL 17 schema `app_external_portal`.
// External guest endpoints and proof exporters NEVER query `portal_internal_whispers`.
type PGStore struct {
	pool             *pgxpool.Pool
	signer           *PortalTokenSigner
	extraStripFields []string
	defaultTTLHours  int
	now              func() time.Time
}

// NewPGStore connects using the host-injected FDBASE_PLUGIN_DATABASE_URL (or FDBASE_APP_DSN),
// pins `search_path=app_external_portal`, and applies embedded idempotent migrations without touching `public`.
func NewPGStore(ctx context.Context, databaseURL string, cfg PortalStoreConfig) (*PGStore, error) {
	if cfg.Signer == nil {
		return nil, fmt.Errorf("%w: signer is required", ErrInvalidInput)
	}
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-external-portal: database URL is empty")
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-external-portal: parse database url: %w", err)
	}
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	// Pin search_path strictly to app_external_portal on every pooled connection (zero public access).
	poolCfg.ConnConfig.RuntimeParams["search_path"] = AppExternalPortalSchemaName
	poolCfg.MaxConns = 16
	poolCfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("ext-external-portal: open pgxpool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-external-portal: ping pg17 %s: %w", AppExternalPortalSchemaName, err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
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
	return &PGStore{
		pool:             pool,
		signer:           cfg.Signer,
		extraStripFields: append([]string(nil), cfg.ExtraStripFields...),
		defaultTTLHours:  ttlHours,
		now:              nowFn,
	}, nil
}

func (s *PGStore) StorageMode() string { return "pg17" }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func pgContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), pgOpTimeout)
}

func marshalJSONOrDefault(v any, fallback string) []byte {
	if v == nil {
		return []byte(fallback)
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return []byte(fallback)
	}
	return b
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

const portalLinkSelectCols = `
	portal_id, token_id, doc_id, doc_no, doc_type, title, partner_name, partner_role,
	issuer_name, currency, total_amount, sanitized_document, sanitized_lines,
	stripped_fields, strip_blacklist, content_hash, status, created_by,
	created_at, expires_at, revoked_at, revoked_by, revoke_reason,
	access_count, last_accessed_at, last_accessed_ip, signoff`

func scanPortalLinkRow(row pgx.Row) (*PortalRecord, error) {
	var rec PortalRecord
	var docRaw, linesRaw, signoffRaw []byte
	var strippedFields, stripBlacklist []string
	err := row.Scan(
		&rec.PortalID, &rec.TokenID, &rec.DocID, &rec.DocNo, &rec.DocType, &rec.Title,
		&rec.PartnerName, &rec.PartnerRole, &rec.IssuerName, &rec.Currency, &rec.TotalAmount,
		&docRaw, &linesRaw, &strippedFields, &stripBlacklist,
		&rec.ContentHash, &rec.Status, &rec.CreatedBy,
		&rec.CreatedAt, &rec.ExpiresAt, &rec.RevokedAt, &rec.RevokedBy, &rec.RevokeReason,
		&rec.AccessCount, &rec.LastAccessedAt, &rec.LastAccessedIP, &signoffRaw,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPortalNotFound
		}
		return nil, err
	}
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.ExpiresAt = rec.ExpiresAt.UTC()
	if rec.RevokedAt != nil {
		t := rec.RevokedAt.UTC()
		rec.RevokedAt = &t
	}
	if rec.LastAccessedAt != nil {
		t := rec.LastAccessedAt.UTC()
		rec.LastAccessedAt = &t
	}
	if len(docRaw) > 0 && string(docRaw) != "{}" && string(docRaw) != "null" {
		var m map[string]any
		if err := decodeJSONWithNumbers(docRaw, &m); err != nil {
			return nil, fmt.Errorf("decode sanitized_document: %w", err)
		}
		rec.SanitizedDocument = m
	}
	if len(linesRaw) > 0 && string(linesRaw) != "[]" && string(linesRaw) != "null" {
		var lines []map[string]any
		if err := decodeJSONWithNumbers(linesRaw, &lines); err != nil {
			return nil, fmt.Errorf("decode sanitized_lines: %w", err)
		}
		rec.SanitizedLines = lines
	}
	if len(signoffRaw) > 0 && string(signoffRaw) != "null" {
		var sig SignoffRecord
		if err := json.Unmarshal(signoffRaw, &sig); err != nil {
			return nil, fmt.Errorf("decode signoff: %w", err)
		}
		sig.SignedAt = sig.SignedAt.UTC()
		rec.Signoff = &sig
	}
	rec.StrippedFields = strippedFields
	rec.StripBlacklist = stripBlacklist
	rec.Disputes = []LineDispute{}
	rec.ExternalComments = []ExternalComment{}
	rec.InternalWhispers = []InternalWhisper{}
	return &rec, nil
}

func (s *PGStore) loadDisputesForPortal(ctx context.Context, portalID string) ([]LineDispute, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, line_id, author, reason, expected_value, status, source_ip,
		       created_at, resolved_at, resolved_by, resolution_note
		FROM portal_disputes
		WHERE portal_id = $1
		ORDER BY created_at ASC, id ASC`, portalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]LineDispute, 0)
	for rows.Next() {
		var d LineDispute
		if err := rows.Scan(
			&d.ID, &d.LineID, &d.Author, &d.Reason, &d.ExpectedValue,
			&d.Status, &d.SourceIP, &d.CreatedAt, &d.ResolvedAt, &d.ResolvedBy, &d.ResolutionNote,
		); err != nil {
			return nil, err
		}
		d.CreatedAt = d.CreatedAt.UTC()
		if d.ResolvedAt != nil {
			t := d.ResolvedAt.UTC()
			d.ResolvedAt = &t
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *PGStore) loadExternalCommentsForPortal(ctx context.Context, portalID string) ([]ExternalComment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, side, author, kind, message, receipt_ref, source_ip, created_at
		FROM portal_external_comments
		WHERE portal_id = $1
		ORDER BY created_at ASC, id ASC`, portalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ExternalComment, 0)
	for rows.Next() {
		var c ExternalComment
		if err := rows.Scan(
			&c.ID, &c.Side, &c.Author, &c.Kind, &c.Message, &c.ReceiptRef, &c.SourceIP, &c.CreatedAt,
		); err != nil {
			return nil, err
		}
		c.CreatedAt = c.CreatedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

// loadInternalWhispersForPortal queries the physically isolated portal_internal_whispers table.
// MUST ONLY be called from internal-authenticated methods (GetInternalStatus, ListPortals).
func (s *PGStore) loadInternalWhispersForPortal(ctx context.Context, portalID string) ([]InternalWhisper, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, author, message, visibility, created_at
		FROM portal_internal_whispers
		WHERE portal_id = $1
		ORDER BY created_at ASC, id ASC`, portalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]InternalWhisper, 0)
	for rows.Next() {
		var w InternalWhisper
		if err := rows.Scan(&w.ID, &w.Author, &w.Message, &w.Visibility, &w.CreatedAt); err != nil {
			return nil, err
		}
		w.CreatedAt = w.CreatedAt.UTC()
		out = append(out, w)
	}
	return out, rows.Err()
}

// CreatePortal strips confidential fields BEFORE inserting into PostgreSQL 17.
func (s *PGStore) CreatePortal(in CreatePortalParams) (*PortalRecord, string, error) {
	now := s.now().UTC()
	rec, tokenStr, err := preparePortalCreate(s.signer, s.extraStripFields, s.defaultTTLHours, now, in)
	if err != nil {
		return nil, "", err
	}

	ctx, cancel := pgContext()
	defer cancel()

	_, err = s.pool.Exec(ctx, `
		INSERT INTO portal_links (
			portal_id, token_id, doc_id, doc_no, doc_type, title, partner_name, partner_role,
			issuer_name, currency, total_amount, sanitized_document, sanitized_lines,
			stripped_fields, strip_blacklist, content_hash, status, created_by,
			created_at, expires_at, revoked_at, revoked_by, revoke_reason,
			access_count, last_accessed_at, last_accessed_ip, signoff
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,
			$9,$10,$11,$12,$13,
			$14,$15,$16,$17,$18,
			$19,$20,$21,$22,$23,
			$24,$25,$26,$27
		)`,
		rec.PortalID, rec.TokenID, rec.DocID, rec.DocNo, rec.DocType, rec.Title,
		rec.PartnerName, rec.PartnerRole, rec.IssuerName, rec.Currency, rec.TotalAmount,
		marshalJSONOrDefault(rec.SanitizedDocument, "{}"),
		marshalJSONOrDefault(rec.SanitizedLines, "[]"),
		nonNilStrings(rec.StrippedFields),
		nonNilStrings(rec.StripBlacklist),
		rec.ContentHash, rec.Status, rec.CreatedBy,
		rec.CreatedAt, rec.ExpiresAt, rec.RevokedAt, rec.RevokedBy, rec.RevokeReason,
		rec.AccessCount, rec.LastAccessedAt, rec.LastAccessedIP, nil,
	)
	if err != nil {
		return nil, "", fmt.Errorf("insert portal link: %w", err)
	}
	return cloneRecord(rec, now), tokenStr, nil
}

func (s *PGStore) RevokePortal(portalID, revokedBy, reason string) (*PortalRecord, error) {
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	ctx, cancel := pgContext()
	defer cancel()

	now := s.now().UTC()
	tag, err := s.pool.Exec(ctx, `
		UPDATE portal_links
		SET status = $2,
		    revoked_at = COALESCE(revoked_at, $3),
		    revoked_by = CASE WHEN status = $2 THEN revoked_by ELSE $4 END,
		    revoke_reason = CASE WHEN status = $2 THEN revoke_reason ELSE $5 END
		WHERE portal_id = $1`,
		portalID, StatusRevoked, now, strings.TrimSpace(revokedBy), strings.TrimSpace(reason),
	)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrPortalNotFound
	}
	return s.GetInternalStatus(portalID)
}

func (s *PGStore) GetInternalStatus(portalID string) (*PortalRecord, error) {
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	ctx, cancel := pgContext()
	defer cancel()

	rec, err := scanPortalLinkRow(s.pool.QueryRow(ctx,
		"SELECT "+portalLinkSelectCols+" FROM portal_links WHERE portal_id = $1", portalID))
	if err != nil {
		return nil, err
	}
	if rec.Disputes, err = s.loadDisputesForPortal(ctx, portalID); err != nil {
		return nil, err
	}
	if rec.ExternalComments, err = s.loadExternalCommentsForPortal(ctx, portalID); err != nil {
		return nil, err
	}
	if rec.InternalWhispers, err = s.loadInternalWhispersForPortal(ctx, portalID); err != nil {
		return nil, err
	}
	return cloneRecord(rec, s.now().UTC()), nil
}

func (s *PGStore) ListPortals(statusFilter, roleFilter, query string) ([]PortalRecord, error) {
	ctx, cancel := pgContext()
	defer cancel()

	rows, err := s.pool.Query(ctx,
		"SELECT "+portalLinkSelectCols+" FROM portal_links ORDER BY created_at DESC, portal_id ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := s.now().UTC()
	rawList := make([]*PortalRecord, 0)
	for rows.Next() {
		rec, err := scanPortalLinkRow(rows)
		if err != nil {
			return nil, err
		}
		rawList = append(rawList, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]PortalRecord, 0, len(rawList))
	for _, rec := range rawList {
		if rec.Disputes, err = s.loadDisputesForPortal(ctx, rec.PortalID); err != nil {
			return nil, err
		}
		if rec.ExternalComments, err = s.loadExternalCommentsForPortal(ctx, rec.PortalID); err != nil {
			return nil, err
		}
		if rec.InternalWhispers, err = s.loadInternalWhispersForPortal(ctx, rec.PortalID); err != nil {
			return nil, err
		}
		cp := *cloneRecord(rec, now)
		if matchesPortalFilter(cp, statusFilter, roleFilter, query) {
			out = append(out, cp)
		}
	}
	return out, nil
}

func (s *PGStore) AddInternalWhisper(portalID, author, message string) (*InternalWhisper, error) {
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

	ctx, cancel := pgContext()
	defer cancel()

	var exists bool
	if err := s.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM portal_links WHERE portal_id = $1)", portalID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrPortalNotFound
	}

	w := InternalWhisper{
		ID:         wid,
		Author:     safeTruncate(author, 128),
		Message:    safeTruncate(message, 4000),
		Visibility: "internal_only",
		CreatedAt:  s.now().UTC(),
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO portal_internal_whispers (id, portal_id, author, message, visibility, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		w.ID, portalID, w.Author, w.Message, w.Visibility, w.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &w, nil
}

func (s *PGStore) ListDisputes(portalID, statusFilter string) ([]DisputeListItem, error) {
	portalID = strings.TrimSpace(portalID)
	statusFilter = strings.ToLower(strings.TrimSpace(statusFilter))
	if statusFilter != "" && statusFilter != "all" && statusFilter != "open" && statusFilter != "resolved" {
		return nil, fmt.Errorf("%w: status filter must be open, resolved, or all", ErrInvalidInput)
	}

	ctx, cancel := pgContext()
	defer cancel()

	if portalID != "" {
		var exists bool
		if err := s.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM portal_links WHERE portal_id = $1)", portalID).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, ErrPortalNotFound
		}
	}

	var args []any
	var where []string
	if portalID != "" {
		args = append(args, portalID)
		where = append(where, fmt.Sprintf("d.portal_id = $%d", len(args)))
	}
	if statusFilter != "" && statusFilter != "all" {
		args = append(args, statusFilter)
		where = append(where, fmt.Sprintf("d.status = $%d", len(args)))
	}
	q := `
		SELECT p.portal_id, p.doc_no, p.doc_type, p.partner_name, p.partner_role,
		       p.status, p.expires_at, (p.signoff IS NOT NULL) AS has_signoff,
		       d.id, d.line_id, d.author, d.reason, d.expected_value,
		       d.status, d.source_ip, d.created_at, d.resolved_at, d.resolved_by, d.resolution_note
		FROM portal_disputes d
		JOIN portal_links p ON p.portal_id = d.portal_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY d.created_at DESC, d.id ASC"

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := s.now().UTC()
	items := make([]DisputeListItem, 0)
	for rows.Next() {
		var item DisputeListItem
		var rawStatus string
		var expiresAt time.Time
		var hasSignoff bool
		var d LineDispute
		if err := rows.Scan(
			&item.PortalID, &item.DocNo, &item.DocType, &item.PartnerName, &item.PartnerRole,
			&rawStatus, &expiresAt, &hasSignoff,
			&d.ID, &d.LineID, &d.Author, &d.Reason, &d.ExpectedValue,
			&d.Status, &d.SourceIP, &d.CreatedAt, &d.ResolvedAt, &d.ResolvedBy, &d.ResolutionNote,
		); err != nil {
			return nil, err
		}
		d.CreatedAt = d.CreatedAt.UTC()
		if d.ResolvedAt != nil {
			t := d.ResolvedAt.UTC()
			d.ResolvedAt = &t
		}
		fakeRec := &PortalRecord{Status: rawStatus, ExpiresAt: expiresAt.UTC()}
		if hasSignoff {
			fakeRec.Signoff = &SignoffRecord{}
		}
		if d.Status == "open" {
			fakeRec.Disputes = []LineDispute{d}
		}
		item.PortalState = effectiveStatus(fakeRec, now)
		item.Dispute = d
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *PGStore) ResolveDispute(portalID, disputeID, resolvedBy, note string) (*LineDispute, error) {
	portalID = strings.TrimSpace(portalID)
	disputeID = strings.TrimSpace(disputeID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	if disputeID == "" {
		return nil, fmt.Errorf("%w: dispute_id is required", ErrInvalidInput)
	}

	ctx, cancel := pgContext()
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var portalStatus string
	if err := tx.QueryRow(ctx, "SELECT status FROM portal_links WHERE portal_id = $1 FOR UPDATE", portalID).Scan(&portalStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPortalNotFound
		}
		return nil, err
	}

	now := s.now().UTC()
	resolver := safeTruncate(strings.TrimSpace(resolvedBy), 128)
	if resolver == "" {
		resolver = "internal"
	}
	resNote := safeTruncate(strings.TrimSpace(note), 2000)

	var d LineDispute
	err = tx.QueryRow(ctx, `
		UPDATE portal_disputes
		SET status = 'resolved', resolved_at = $3, resolved_by = $4, resolution_note = $5
		WHERE portal_id = $1 AND id = $2
		RETURNING id, line_id, author, reason, expected_value, status, source_ip,
		          created_at, resolved_at, resolved_by, resolution_note`,
		portalID, disputeID, now, resolver, resNote,
	).Scan(
		&d.ID, &d.LineID, &d.Author, &d.Reason, &d.ExpectedValue,
		&d.Status, &d.SourceIP, &d.CreatedAt, &d.ResolvedAt, &d.ResolvedBy, &d.ResolutionNote,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrDisputeNotFound
		}
		return nil, err
	}

	if portalStatus == StatusDisputed {
		var openCount int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM portal_disputes WHERE portal_id = $1 AND status = 'open'`,
			portalID).Scan(&openCount); err != nil {
			return nil, err
		}
		if openCount == 0 {
			if _, err := tx.Exec(ctx, `UPDATE portal_links SET status = $2 WHERE portal_id = $1`, portalID, StatusActive); err != nil {
				return nil, err
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	d.CreatedAt = d.CreatedAt.UTC()
	if d.ResolvedAt != nil {
		t := d.ResolvedAt.UTC()
		d.ResolvedAt = &t
	}
	return &d, nil
}

// ExportProof NEVER queries portal_internal_whispers.
func (s *PGStore) ExportProof(portalID string, allowUnsigned bool) (*SignoffProofBundle, error) {
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	ctx, cancel := pgContext()
	defer cancel()

	rec, err := scanPortalLinkRow(s.pool.QueryRow(ctx,
		"SELECT "+portalLinkSelectCols+" FROM portal_links WHERE portal_id = $1", portalID))
	if err != nil {
		return nil, err
	}
	if rec.Signoff == nil && !allowUnsigned {
		return nil, ErrPortalUnsigned
	}
	if rec.Disputes, err = s.loadDisputesForPortal(ctx, portalID); err != nil {
		return nil, err
	}
	if rec.ExternalComments, err = s.loadExternalCommentsForPortal(ctx, portalID); err != nil {
		return nil, err
	}
	// Intentionally NEVER query portal_internal_whispers here.
	return buildProofBundle(s.signer, rec, s.now().UTC()), nil
}

func (s *PGStore) VerifyProofBundle(bundle *SignoffProofBundle) (bool, string) {
	return verifyProofBundleWithSigner(s.signer, bundle)
}

func (s *PGStore) authenticateGuestRow(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, tokenStr string, forUpdate bool) (*PortalRecord, error) {
	claims, err := s.signer.Verify(tokenStr)
	if err != nil {
		return nil, err
	}
	sqlStr := "SELECT " + portalLinkSelectCols + " FROM portal_links WHERE portal_id = $1"
	if forUpdate {
		sqlStr += " FOR UPDATE"
	}
	rec, err := scanPortalLinkRow(q.QueryRow(ctx, sqlStr, claims.PortalID))
	if err != nil {
		return nil, err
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

// GetExternalView NEVER queries portal_internal_whispers.
func (s *PGStore) GetExternalView(tokenStr, sourceIP string) (*ExternalPortalView, error) {
	ctx, cancel := pgContext()
	defer cancel()

	rec, err := s.authenticateGuestRow(ctx, s.pool, tokenStr, false)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	ip := safeTruncate(sourceIP, 64)
	if _, err := s.pool.Exec(ctx, `
		UPDATE portal_links
		SET access_count = access_count + 1,
		    last_accessed_at = $2,
		    last_accessed_ip = CASE WHEN $3 <> '' THEN $3 ELSE last_accessed_ip END
		WHERE portal_id = $1`,
		rec.PortalID, now, ip,
	); err != nil {
		return nil, err
	}
	if rec.Disputes, err = s.loadDisputesForPortal(ctx, rec.PortalID); err != nil {
		return nil, err
	}
	if rec.ExternalComments, err = s.loadExternalCommentsForPortal(ctx, rec.PortalID); err != nil {
		return nil, err
	}
	view := buildExternalView(rec, now)
	return &view, nil
}

func (s *PGStore) SubmitDispute(tokenStr string, in ExternalDisputeInput, sourceIP string) (*LineDispute, string, error) {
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

	ctx, cancel := pgContext()
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rec, err := s.authenticateGuestRow(ctx, tx, tokenStr, true)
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
	if _, err := tx.Exec(ctx, `
		INSERT INTO portal_disputes (id, portal_id, line_id, author, reason, expected_value, status, source_ip, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		d.ID, rec.PortalID, d.LineID, d.Author, d.Reason, d.ExpectedValue, d.Status, d.SourceIP, d.CreatedAt,
	); err != nil {
		return nil, "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE portal_links SET status = $2 WHERE portal_id = $1`, rec.PortalID, StatusDisputed); err != nil {
		return nil, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, "", err
	}
	return &d, StatusDisputed, nil
}

func (s *PGStore) AddExternalComment(tokenStr string, in ExternalCommentInput, sourceIP string) (*ExternalComment, error) {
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

	ctx, cancel := pgContext()
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rec, err := s.authenticateGuestRow(ctx, tx, tokenStr, true)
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
	if _, err := tx.Exec(ctx, `
		INSERT INTO portal_external_comments (id, portal_id, side, author, kind, message, receipt_ref, source_ip, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		c.ID, rec.PortalID, c.Side, c.Author, c.Kind, c.Message, c.ReceiptRef, c.SourceIP, c.CreatedAt,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *PGStore) SignoffPortal(tokenStr string, in ExternalSignoffInput, sourceIP, userAgent string) (*SignoffRecord, error) {
	ctx, cancel := pgContext()
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rec, err := s.authenticateGuestRow(ctx, tx, tokenStr, true)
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
	signoffJSON, err := json.Marshal(signoff)
	if err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE portal_links
		SET status = $2, signoff = $3
		WHERE portal_id = $1`,
		rec.PortalID, StatusSigned, signoffJSON,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return signoff, nil
}

func (s *PGStore) ActiveCount() int {
	ctx, cancel := pgContext()
	defer cancel()
	var n int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM portal_links
		WHERE status IN ('active', 'disputed')
		  AND signoff IS NULL
		  AND expires_at > $1`,
		s.now().UTC(),
	).Scan(&n); err != nil {
		return 0
	}
	return n
}
