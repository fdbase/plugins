package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 10 * time.Second

// PGStore persists all 4 portal tables exclusively inside isolated PostgreSQL 17 schema `app_external_portal`,
// enforcing transaction-local RLS (`fdbase.org_id`, `fdbase.space_id`) and explicit WHERE tenant predicates.
// External guest endpoints and proof exporters NEVER query `portal_internal_whispers`.
type PGStore struct {
	pool             *pgxpool.Pool
	signer           *PortalTokenSigner
	extraStripFields []string
	defaultTTLHours  int
	now              func() time.Time
}

var _ PortalStorage = (*PGStore)(nil)

// NewPGStore connects using appstorekit.OpenPool (search_path=app_external_portal, MaxConns=3, MinConns=0)
// and applies embedded idempotent migrations without touching `public`.
func NewPGStore(ctx context.Context, databaseURL string, cfg PortalStoreConfig) (*PGStore, error) {
	if cfg.Signer == nil {
		return nil, fmt.Errorf("%w: signer is required", ErrInvalidInput)
	}
	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppExternalPortalSchemaName)
	if err != nil {
		return nil, err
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

func (s *PGStore) StorageMode() string { return appstorekit.StorageModePG17 }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func pgContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, pgOpTimeout)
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
	portal_id, org_id, space_id, token_id, doc_id, doc_no, doc_type, title, partner_name, partner_role,
	issuer_name, currency, total_amount, sanitized_document, sanitized_lines,
	stripped_fields, strip_blacklist, content_hash, status, created_by,
	created_at, expires_at, revoked_at, revoked_by, revoke_reason,
	access_count, last_accessed_at, last_accessed_ip, signoff`

func scanPortalLinkRow(row pgx.Row) (*PortalRecord, error) {
	var rec PortalRecord
	var docRaw, linesRaw, signoffRaw []byte
	var strippedFields, stripBlacklist []string
	err := row.Scan(
		&rec.PortalID, &rec.OrgID, &rec.SpaceID, &rec.TokenID, &rec.DocID, &rec.DocNo, &rec.DocType, &rec.Title,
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

func loadDisputesForPortalTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, portalID string) ([]LineDispute, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, line_id, author, reason, expected_value, status, source_ip,
		       created_at, resolved_at, resolved_by, resolution_note
		FROM portal_disputes
		WHERE portal_id = $1 AND org_id = $2 AND space_id = $3
		ORDER BY created_at ASC, id ASC`, portalID, scope.OrgID, scope.SpaceID)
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

func loadExternalCommentsForPortalTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, portalID string) ([]ExternalComment, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, side, author, kind, message, receipt_ref, source_ip, created_at
		FROM portal_external_comments
		WHERE portal_id = $1 AND org_id = $2 AND space_id = $3
		ORDER BY created_at ASC, id ASC`, portalID, scope.OrgID, scope.SpaceID)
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

// loadInternalWhispersForPortalTx queries the physically isolated portal_internal_whispers table.
// MUST ONLY be called from internal-authenticated methods (GetInternalStatus, ListPortals, RevokePortal).
func loadInternalWhispersForPortalTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, portalID string) ([]InternalWhisper, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, author, message, visibility, created_at
		FROM portal_internal_whispers
		WHERE portal_id = $1 AND org_id = $2 AND space_id = $3
		ORDER BY created_at ASC, id ASC`, portalID, scope.OrgID, scope.SpaceID)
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

// CreatePortal strips confidential fields BEFORE inserting into PostgreSQL 17 under tenant RLS.
func (s *PGStore) CreatePortal(parent context.Context, scope appstorekit.TenantScope, in CreatePortalParams) (*PortalRecord, string, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, "", err
	}
	now := s.now().UTC()
	rec, tokenStr, err := preparePortalCreate(s.signer, s.extraStripFields, s.defaultTTLHours, now, scope, in)
	if err != nil {
		return nil, "", err
	}

	ctx, cancel := pgContext(parent)
	defer cancel()

	err = appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO portal_links (
				portal_id, org_id, space_id, token_id, doc_id, doc_no, doc_type, title, partner_name, partner_role,
				issuer_name, currency, total_amount, sanitized_document, sanitized_lines,
				stripped_fields, strip_blacklist, content_hash, status, created_by,
				created_at, expires_at, revoked_at, revoked_by, revoke_reason,
				access_count, last_accessed_at, last_accessed_ip, signoff
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,
				$11,$12,$13,$14,$15,
				$16,$17,$18,$19,$20,
				$21,$22,$23,$24,$25,
				$26,$27,$28,$29
			)`,
			rec.PortalID, scope.OrgID, scope.SpaceID, rec.TokenID, rec.DocID, rec.DocNo, rec.DocType, rec.Title,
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
			return fmt.Errorf("insert portal link: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return cloneRecord(rec, now), tokenStr, nil
}

func (s *PGStore) RevokePortal(parent context.Context, scope appstorekit.TenantScope, portalID, revokedBy, reason string) (*PortalRecord, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	var rec *PortalRecord
	now := s.now().UTC()
	err := appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE portal_links
			SET status = $4,
			    revoked_at = COALESCE(revoked_at, $5),
			    revoked_by = CASE WHEN status = $4 THEN revoked_by ELSE $6 END,
			    revoke_reason = CASE WHEN status = $4 THEN revoke_reason ELSE $7 END
			WHERE portal_id = $1 AND org_id = $2 AND space_id = $3`,
			portalID, scope.OrgID, scope.SpaceID, StatusRevoked, now, strings.TrimSpace(revokedBy), strings.TrimSpace(reason),
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrPortalNotFound
		}
		rec, err = scanPortalLinkRow(tx.QueryRow(txCtx,
			"SELECT "+portalLinkSelectCols+" FROM portal_links WHERE portal_id = $1 AND org_id = $2 AND space_id = $3",
			portalID, scope.OrgID, scope.SpaceID))
		if err != nil {
			return err
		}
		if rec.Disputes, err = loadDisputesForPortalTx(txCtx, tx, scope, portalID); err != nil {
			return err
		}
		if rec.ExternalComments, err = loadExternalCommentsForPortalTx(txCtx, tx, scope, portalID); err != nil {
			return err
		}
		if rec.InternalWhispers, err = loadInternalWhispersForPortalTx(txCtx, tx, scope, portalID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return cloneRecord(rec, now), nil
}

func (s *PGStore) GetInternalStatus(parent context.Context, scope appstorekit.TenantScope, portalID string) (*PortalRecord, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	var rec *PortalRecord
	err := appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var err error
		rec, err = scanPortalLinkRow(tx.QueryRow(txCtx,
			"SELECT "+portalLinkSelectCols+" FROM portal_links WHERE portal_id = $1 AND org_id = $2 AND space_id = $3",
			portalID, scope.OrgID, scope.SpaceID))
		if err != nil {
			return err
		}
		if rec.Disputes, err = loadDisputesForPortalTx(txCtx, tx, scope, portalID); err != nil {
			return err
		}
		if rec.ExternalComments, err = loadExternalCommentsForPortalTx(txCtx, tx, scope, portalID); err != nil {
			return err
		}
		if rec.InternalWhispers, err = loadInternalWhispersForPortalTx(txCtx, tx, scope, portalID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return cloneRecord(rec, s.now().UTC()), nil
}

func (s *PGStore) ListPortals(parent context.Context, scope appstorekit.TenantScope, statusFilter, roleFilter, query string) ([]PortalRecord, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	now := s.now().UTC()
	var out []PortalRecord
	err := appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx,
			"SELECT "+portalLinkSelectCols+" FROM portal_links WHERE org_id = $1 AND space_id = $2 ORDER BY created_at DESC, portal_id ASC",
			scope.OrgID, scope.SpaceID)
		if err != nil {
			return err
		}
		rawList := make([]*PortalRecord, 0)
		for rows.Next() {
			rec, err := scanPortalLinkRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			rawList = append(rawList, rec)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		out = make([]PortalRecord, 0, len(rawList))
		for _, rec := range rawList {
			if rec.Disputes, err = loadDisputesForPortalTx(txCtx, tx, scope, rec.PortalID); err != nil {
				return err
			}
			if rec.ExternalComments, err = loadExternalCommentsForPortalTx(txCtx, tx, scope, rec.PortalID); err != nil {
				return err
			}
			if rec.InternalWhispers, err = loadInternalWhispersForPortalTx(txCtx, tx, scope, rec.PortalID); err != nil {
				return err
			}
			cp := *cloneRecord(rec, now)
			if matchesPortalFilter(cp, statusFilter, roleFilter, query) {
				out = append(out, cp)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PGStore) AddInternalWhisper(parent context.Context, scope appstorekit.TenantScope, portalID, author, message string) (*InternalWhisper, error) {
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

	ctx, cancel := pgContext(parent)
	defer cancel()

	w := InternalWhisper{
		ID:         wid,
		Author:     safeTruncate(author, 128),
		Message:    safeTruncate(message, 4000),
		Visibility: "internal_only",
		CreatedAt:  s.now().UTC(),
	}
	err = appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(txCtx,
			"SELECT EXISTS(SELECT 1 FROM portal_links WHERE portal_id = $1 AND org_id = $2 AND space_id = $3)",
			portalID, scope.OrgID, scope.SpaceID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrPortalNotFound
		}
		_, err := tx.Exec(txCtx, `
			INSERT INTO portal_internal_whispers (id, org_id, space_id, portal_id, author, message, visibility, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			w.ID, scope.OrgID, scope.SpaceID, portalID, w.Author, w.Message, w.Visibility, w.CreatedAt,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &w, nil
}

func (s *PGStore) ListDisputes(parent context.Context, scope appstorekit.TenantScope, portalID, statusFilter string) ([]DisputeListItem, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	portalID = strings.TrimSpace(portalID)
	statusFilter = strings.ToLower(strings.TrimSpace(statusFilter))
	if statusFilter != "" && statusFilter != "all" && statusFilter != "open" && statusFilter != "resolved" {
		return nil, fmt.Errorf("%w: status filter must be open, resolved, or all", ErrInvalidInput)
	}

	ctx, cancel := pgContext(parent)
	defer cancel()

	now := s.now().UTC()
	items := make([]DisputeListItem, 0)
	err := appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		if portalID != "" {
			var exists bool
			if err := tx.QueryRow(txCtx,
				"SELECT EXISTS(SELECT 1 FROM portal_links WHERE portal_id = $1 AND org_id = $2 AND space_id = $3)",
				portalID, scope.OrgID, scope.SpaceID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return ErrPortalNotFound
			}
		}

		args := []any{scope.OrgID, scope.SpaceID}
		where := []string{
			"d.org_id = $1 AND d.space_id = $2",
			"p.org_id = $1 AND p.space_id = $2",
		}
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
			JOIN portal_links p ON p.portal_id = d.portal_id AND p.org_id = d.org_id AND p.space_id = d.space_id
			WHERE ` + strings.Join(where, " AND ") + `
			ORDER BY d.created_at DESC, d.id ASC`

		rows, err := tx.Query(txCtx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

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
				return err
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
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (s *PGStore) ResolveDispute(parent context.Context, scope appstorekit.TenantScope, portalID, disputeID, resolvedBy, note string) (*LineDispute, error) {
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

	ctx, cancel := pgContext(parent)
	defer cancel()

	var d LineDispute
	err := appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var portalStatus string
		if err := tx.QueryRow(txCtx,
			"SELECT status FROM portal_links WHERE portal_id = $1 AND org_id = $2 AND space_id = $3 FOR UPDATE",
			portalID, scope.OrgID, scope.SpaceID).Scan(&portalStatus); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrPortalNotFound
			}
			return err
		}

		now := s.now().UTC()
		resolver := safeTruncate(strings.TrimSpace(resolvedBy), 128)
		if resolver == "" {
			resolver = "internal"
		}
		resNote := safeTruncate(strings.TrimSpace(note), 2000)

		err := tx.QueryRow(txCtx, `
			UPDATE portal_disputes
			SET status = 'resolved', resolved_at = $5, resolved_by = $6, resolution_note = $7
			WHERE portal_id = $1 AND id = $2 AND org_id = $3 AND space_id = $4
			RETURNING id, line_id, author, reason, expected_value, status, source_ip,
			          created_at, resolved_at, resolved_by, resolution_note`,
			portalID, disputeID, scope.OrgID, scope.SpaceID, now, resolver, resNote,
		).Scan(
			&d.ID, &d.LineID, &d.Author, &d.Reason, &d.ExpectedValue,
			&d.Status, &d.SourceIP, &d.CreatedAt, &d.ResolvedAt, &d.ResolvedBy, &d.ResolutionNote,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrDisputeNotFound
			}
			return err
		}

		if portalStatus == StatusDisputed {
			var openCount int
			if err := tx.QueryRow(txCtx, `
				SELECT COUNT(*) FROM portal_disputes
				WHERE portal_id = $1 AND org_id = $2 AND space_id = $3 AND status = 'open'`,
				portalID, scope.OrgID, scope.SpaceID).Scan(&openCount); err != nil {
				return err
			}
			if openCount == 0 {
				if _, err := tx.Exec(txCtx,
					`UPDATE portal_links SET status = $4 WHERE portal_id = $1 AND org_id = $2 AND space_id = $3`,
					portalID, scope.OrgID, scope.SpaceID, StatusActive); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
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
func (s *PGStore) ExportProof(parent context.Context, scope appstorekit.TenantScope, portalID string, allowUnsigned bool) (*SignoffProofBundle, error) {
	scope = scope.Normalized()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	portalID = strings.TrimSpace(portalID)
	if !isValidPortalID(portalID) {
		return nil, fmt.Errorf("%w: invalid portal_id", ErrInvalidInput)
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	var rec *PortalRecord
	err := appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var err error
		rec, err = scanPortalLinkRow(tx.QueryRow(txCtx,
			"SELECT "+portalLinkSelectCols+" FROM portal_links WHERE portal_id = $1 AND org_id = $2 AND space_id = $3",
			portalID, scope.OrgID, scope.SpaceID))
		if err != nil {
			return err
		}
		if rec.Signoff == nil && !allowUnsigned {
			return ErrPortalUnsigned
		}
		if rec.Disputes, err = loadDisputesForPortalTx(txCtx, tx, scope, portalID); err != nil {
			return err
		}
		if rec.ExternalComments, err = loadExternalCommentsForPortalTx(txCtx, tx, scope, portalID); err != nil {
			return err
		}
		// Intentionally NEVER query portal_internal_whispers here.
		return nil
	})
	if err != nil {
		return nil, err
	}
	return buildProofBundle(s.signer, rec, s.now().UTC()), nil
}

func (s *PGStore) VerifyProofBundle(bundle *SignoffProofBundle) (bool, string) {
	return verifyProofBundleWithSigner(s.signer, bundle)
}

func (s *PGStore) verifyGuestToken(tokenStr string) (PortalTokenClaims, appstorekit.TenantScope, error) {
	claims, err := s.signer.Verify(tokenStr)
	if err != nil {
		return PortalTokenClaims{}, appstorekit.TenantScope{}, err
	}
	scope := appstorekit.TenantScope{
		OrgID:   claims.OrgID,
		SpaceID: claims.SpaceID,
	}.Normalized()
	if err := scope.Validate(); err != nil {
		return PortalTokenClaims{}, appstorekit.TenantScope{}, ErrTokenMalformed
	}
	return claims, scope, nil
}

func (s *PGStore) loadAuthenticatedGuestRowTx(ctx context.Context, tx pgx.Tx, claims PortalTokenClaims, scope appstorekit.TenantScope, forUpdate bool) (*PortalRecord, error) {
	sqlStr := "SELECT " + portalLinkSelectCols + " FROM portal_links WHERE portal_id = $1 AND org_id = $2 AND space_id = $3"
	if forUpdate {
		sqlStr += " FOR UPDATE"
	}
	rec, err := scanPortalLinkRow(tx.QueryRow(ctx, sqlStr, claims.PortalID, scope.OrgID, scope.SpaceID))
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

// GetExternalView verifies the tenant-bound HMAC guest token, enters WithTenantTx for RLS isolation,
// updates access telemetry, and NEVER queries portal_internal_whispers.
func (s *PGStore) GetExternalView(parent context.Context, tokenStr, sourceIP string) (*ExternalPortalView, error) {
	claims, scope, err := s.verifyGuestToken(tokenStr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	var view ExternalPortalView
	err = appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rec, err := s.loadAuthenticatedGuestRowTx(txCtx, tx, claims, scope, false)
		if err != nil {
			return err
		}
		now := s.now().UTC()
		ip := safeTruncate(sourceIP, 64)
		if _, err := tx.Exec(txCtx, `
			UPDATE portal_links
			SET access_count = access_count + 1,
			    last_accessed_at = $4,
			    last_accessed_ip = CASE WHEN $5 <> '' THEN $5 ELSE last_accessed_ip END
			WHERE portal_id = $1 AND org_id = $2 AND space_id = $3`,
			rec.PortalID, scope.OrgID, scope.SpaceID, now, ip,
		); err != nil {
			return err
		}
		if rec.Disputes, err = loadDisputesForPortalTx(txCtx, tx, scope, rec.PortalID); err != nil {
			return err
		}
		if rec.ExternalComments, err = loadExternalCommentsForPortalTx(txCtx, tx, scope, rec.PortalID); err != nil {
			return err
		}
		view = buildExternalView(rec, now)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &view, nil
}

func (s *PGStore) SubmitDispute(parent context.Context, tokenStr string, in ExternalDisputeInput, sourceIP string) (*LineDispute, string, error) {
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
	claims, scope, err := s.verifyGuestToken(tokenStr)
	if err != nil {
		return nil, "", err
	}
	did, err := generateRandomID("dsp", 6)
	if err != nil {
		return nil, "", err
	}

	ctx, cancel := pgContext(parent)
	defer cancel()

	var d LineDispute
	err = appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rec, err := s.loadAuthenticatedGuestRowTx(txCtx, tx, claims, scope, true)
		if err != nil {
			return err
		}
		if rec.Signoff != nil || rec.Status == StatusSigned {
			return ErrPortalLocked
		}
		if lineID != "header" && lineID != "document" && !hasLineID(rec.SanitizedLines, lineID) {
			return fmt.Errorf("%w: unknown line_id %q", ErrInvalidInput, lineID)
		}

		now := s.now().UTC()
		d = LineDispute{
			ID:            did,
			LineID:        lineID,
			Author:        safeTruncate(author, 128),
			Reason:        safeTruncate(reason, 2000),
			ExpectedValue: safeTruncate(expectedVal, 256),
			Status:        "open",
			SourceIP:      safeTruncate(sourceIP, 64),
			CreatedAt:     now,
		}
		if _, err := tx.Exec(txCtx, `
			INSERT INTO portal_disputes (id, org_id, space_id, portal_id, line_id, author, reason, expected_value, status, source_ip, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			d.ID, scope.OrgID, scope.SpaceID, rec.PortalID, d.LineID, d.Author, d.Reason, d.ExpectedValue, d.Status, d.SourceIP, d.CreatedAt,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(txCtx,
			`UPDATE portal_links SET status = $4 WHERE portal_id = $1 AND org_id = $2 AND space_id = $3`,
			rec.PortalID, scope.OrgID, scope.SpaceID, StatusDisputed); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return &d, StatusDisputed, nil
}

func (s *PGStore) AddExternalComment(parent context.Context, tokenStr string, in ExternalCommentInput, sourceIP string) (*ExternalComment, error) {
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
	claims, scope, err := s.verifyGuestToken(tokenStr)
	if err != nil {
		return nil, err
	}
	cid, err := generateRandomID("cmt", 6)
	if err != nil {
		return nil, err
	}

	ctx, cancel := pgContext(parent)
	defer cancel()

	var c ExternalComment
	err = appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rec, err := s.loadAuthenticatedGuestRowTx(txCtx, tx, claims, scope, true)
		if err != nil {
			return err
		}
		if rec.Signoff != nil || rec.Status == StatusSigned {
			return ErrPortalLocked
		}

		c = ExternalComment{
			ID:         cid,
			Side:       "external",
			Author:     safeTruncate(author, 128),
			Kind:       kind,
			Message:    safeTruncate(message, 4000),
			ReceiptRef: safeTruncate(receiptRef, 256),
			SourceIP:   safeTruncate(sourceIP, 64),
			CreatedAt:  s.now().UTC(),
		}
		_, err = tx.Exec(txCtx, `
			INSERT INTO portal_external_comments (id, org_id, space_id, portal_id, side, author, kind, message, receipt_ref, source_ip, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			c.ID, scope.OrgID, scope.SpaceID, rec.PortalID, c.Side, c.Author, c.Kind, c.Message, c.ReceiptRef, c.SourceIP, c.CreatedAt,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *PGStore) SignoffPortal(parent context.Context, tokenStr string, in ExternalSignoffInput, sourceIP, userAgent string) (*SignoffRecord, error) {
	claims, scope, err := s.verifyGuestToken(tokenStr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := pgContext(parent)
	defer cancel()

	var signoff *SignoffRecord
	err = appstorekit.WithTenantTx(ctx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rec, err := s.loadAuthenticatedGuestRowTx(txCtx, tx, claims, scope, true)
		if err != nil {
			return err
		}
		if rec.Signoff != nil || rec.Status == StatusSigned {
			return ErrPortalLocked
		}

		now := s.now().UTC()
		signoff, err = buildSignoffRecord(s.signer, rec, in, sourceIP, userAgent, now)
		if err != nil {
			return err
		}
		signoffJSON, err := json.Marshal(signoff)
		if err != nil {
			return err
		}

		_, err = tx.Exec(txCtx, `
			UPDATE portal_links
			SET status = $4, signoff = $5
			WHERE portal_id = $1 AND org_id = $2 AND space_id = $3`,
			rec.PortalID, scope.OrgID, scope.SpaceID, StatusSigned, signoffJSON,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return signoff, nil
}

func (s *PGStore) ActiveCount() int {
	ctx, cancel := pgContext(context.Background())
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
