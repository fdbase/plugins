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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 15 * time.Second

// PGStore persists all capture drafts exclusively inside isolated PostgreSQL 17 schema `app_ambient_capture`
// with strict PG17 Row-Level Security (`fdbase.org_id`, `fdbase.space_id`) and explicit tenant predicates.
type PGStore struct {
	pool *pgxpool.Pool
	cfg  StoreConfig
}

var _ DraftStorage = (*PGStore)(nil)

// NewPGStore connects using appstorekit.OpenPool (bounded pool + search_path=app_ambient_capture)
// and applies versioned embedded migrations via appstorekit.RunMigrations.
func NewPGStore(ctx context.Context, databaseURL string, cfg StoreConfig) (*PGStore, error) {
	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppCaptureSchemaName)
	if err != nil {
		return nil, fmt.Errorf("ext-ambient-capture: %w", err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PGStore{
		pool: pool,
		cfg:  normalizeStoreConfig(cfg),
	}, nil
}

func (s *PGStore) Mode() string { return StorageModePG17 }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func isPGUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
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

func marshalNullableJSON(v any) []byte {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return nil
	}
	return b
}

const draftSelectCols = `
	id, org_id, space_id, quote_no, idempotency_key, status, source_type, source_ref, owner, raw_text,
	customer_name, contact_name, contact_phone, contact_email, currency, delivery_date,
	items, stated_total_cents, total_cents, total_display, total_cost_cents, gross_profit_cents,
	margin_pct, notes, field_evidence, overall_confidence, alerts, blocking_alerts, needs_review,
	created_at, updated_at, confirmed_at, confirmed_by, rejected_at, rejected_by, reject_reason, artifacts`

func scanDraftRow(row pgx.Row) (*OrderDraft, error) {
	var d OrderDraft
	var itemsRaw, evRaw, alertsRaw, artRaw []byte
	err := row.Scan(
		&d.ID, &d.OrgID, &d.SpaceID, &d.QuoteNo, &d.IdempotencyKey, &d.Status, &d.SourceType, &d.SourceRef, &d.Owner, &d.RawText,
		&d.CustomerName, &d.ContactName, &d.ContactPhone, &d.ContactEmail, &d.Currency, &d.DeliveryDate,
		&itemsRaw, &d.StatedTotalCents, &d.TotalCents, &d.TotalDisplay, &d.TotalCostCents, &d.GrossProfitCents,
		&d.MarginPct, &d.Notes, &evRaw, &d.OverallConfidence, &alertsRaw, &d.BlockingAlerts, &d.NeedsReview,
		&d.CreatedAt, &d.UpdatedAt, &d.ConfirmedAt, &d.ConfirmedBy, &d.RejectedAt, &d.RejectedBy, &d.RejectReason, &artRaw,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDraftNotFound
	}
	if err != nil {
		return nil, err
	}
	d.Items = []LineItem{}
	if len(itemsRaw) > 0 {
		_ = json.Unmarshal(itemsRaw, &d.Items)
	}
	if d.Items == nil {
		d.Items = []LineItem{}
	}
	d.FieldEvidence = map[string]FieldEvidence{}
	if len(evRaw) > 0 {
		_ = json.Unmarshal(evRaw, &d.FieldEvidence)
	}
	d.Alerts = []RedlineAlert{}
	if len(alertsRaw) > 0 {
		_ = json.Unmarshal(alertsRaw, &d.Alerts)
	}
	if len(artRaw) > 0 && string(artRaw) != "null" {
		var art ConfirmedArtifacts
		if err := json.Unmarshal(artRaw, &art); err == nil {
			d.Artifacts = &art
		}
	}
	return &d, nil
}

func getByIdempotencyKeyTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, key string) (*OrderDraft, error) {
	row := tx.QueryRow(ctx,
		"SELECT "+draftSelectCols+" FROM capture_drafts WHERE org_id = $1 AND space_id = $2 AND idempotency_key = $3",
		scope.OrgID, scope.SpaceID, key,
	)
	return scanDraftRow(row)
}

func (s *PGStore) Ingest(scope appstorekit.TenantScope, in IngestInput) (*IngestOutput, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	now := s.cfg.Now().UTC()
	defCurr := normalizeCurrency(in.DefaultCurr, s.cfg.DefaultCurrency)
	minMargin := s.cfg.MinMarginPct
	if in.MinMarginPct != nil {
		minMargin = *in.MinMarginPct
	}
	idemKey := strings.TrimSpace(in.IdempotencyKey)

	if idemKey != "" {
		var existing *OrderDraft
		err := appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
			d, gErr := getByIdempotencyKeyTx(txCtx, tx, norm, idemKey)
			if gErr != nil {
				return gErr
			}
			existing = d
			return nil
		})
		if err == nil && existing != nil {
			return &IngestOutput{Draft: existing, Idempotent: true}, nil
		}
		if err != nil && !errors.Is(err, ErrDraftNotFound) {
			return nil, err
		}
	}

	parsed, err := ParseUnstructuredOrder(in.SourceType, in.RawText, defCurr, now)
	if err != nil {
		return nil, err
	}

	owner := strings.TrimSpace(in.Owner)
	if owner == "" {
		owner = "default"
	}

	var result *IngestOutput
	err = appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			if existing, gErr := getByIdempotencyKeyTx(txCtx, tx, norm, idemKey); gErr == nil {
				result = &IngestOutput{Draft: existing, Idempotent: true}
				return nil
			} else if !errors.Is(gErr, ErrDraftNotFound) {
				return gErr
			}
		}

		var seq int64
		if err := tx.QueryRow(txCtx, "SELECT nextval('capture_draft_seq')").Scan(&seq); err != nil {
			return fmt.Errorf("allocate capture_draft_seq: %w", err)
		}

		id := fmt.Sprintf("drf_%06d", seq)
		quoteNo := fmt.Sprintf("QT-%s-%03d", now.Format("20060102"), seq)

		draft := &OrderDraft{
			ID:                id,
			OrgID:             norm.OrgID,
			SpaceID:           norm.SpaceID,
			QuoteNo:           quoteNo,
			IdempotencyKey:    idemKey,
			Status:            DraftStatusPending,
			SourceType:        strings.ToLower(strings.TrimSpace(in.SourceType)),
			SourceRef:         strings.TrimSpace(in.SourceRef),
			Owner:             owner,
			RawText:           in.RawText,
			CustomerName:      parsed.CustomerName,
			ContactName:       parsed.ContactName,
			ContactPhone:      parsed.ContactPhone,
			ContactEmail:      parsed.ContactEmail,
			Currency:          parsed.Currency,
			DeliveryDate:      parsed.DeliveryDate,
			Items:             parsed.Items,
			StatedTotalCents:  parsed.StatedTotalCents,
			TotalCents:        parsed.TotalCents,
			Notes:             strings.TrimSpace(in.Notes),
			FieldEvidence:     parsed.FieldEvidence,
			OverallConfidence: parsed.OverallConfidence,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		if draft.Items == nil {
			draft.Items = []LineItem{}
		}
		EvaluateRedlines(draft, minMargin, in.CostCatalog)

		_, execErr := tx.Exec(txCtx, `
			INSERT INTO capture_drafts (
				id, org_id, space_id, quote_no, idempotency_key, status, source_type, source_ref, owner, raw_text,
				customer_name, contact_name, contact_phone, contact_email, currency, delivery_date,
				items, stated_total_cents, total_cents, total_display, total_cost_cents, gross_profit_cents,
				margin_pct, notes, field_evidence, overall_confidence, alerts, blocking_alerts, needs_review,
				created_at, updated_at, confirmed_at, confirmed_by, rejected_at, rejected_by, reject_reason, artifacts
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,
				$11,$12,$13,$14,$15,$16,
				$17,$18,$19,$20,$21,$22,
				$23,$24,$25,$26,$27,$28,$29,
				$30,$31,$32,$33,$34,$35,$36,$37
			)`,
			draft.ID, norm.OrgID, norm.SpaceID, draft.QuoteNo, draft.IdempotencyKey, draft.Status, draft.SourceType, draft.SourceRef, draft.Owner, draft.RawText,
			draft.CustomerName, draft.ContactName, draft.ContactPhone, draft.ContactEmail, draft.Currency, draft.DeliveryDate,
			marshalJSONOrDefault(draft.Items, "[]"), draft.StatedTotalCents, draft.TotalCents, draft.TotalDisplay, draft.TotalCostCents, draft.GrossProfitCents,
			draft.MarginPct, draft.Notes, marshalJSONOrDefault(draft.FieldEvidence, "{}"), draft.OverallConfidence, marshalJSONOrDefault(draft.Alerts, "[]"), draft.BlockingAlerts, draft.NeedsReview,
			draft.CreatedAt, draft.UpdatedAt, draft.ConfirmedAt, draft.ConfirmedBy, draft.RejectedAt, draft.RejectedBy, draft.RejectReason, marshalNullableJSON(draft.Artifacts),
		)
		if execErr != nil {
			return execErr
		}
		result = &IngestOutput{Draft: draft.Clone()}
		return nil
	})
	if isPGUniqueViolation(err) && idemKey != "" {
		var existing *OrderDraft
		gErr := appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
			d, err := getByIdempotencyKeyTx(txCtx, tx, norm, idemKey)
			if err != nil {
				return err
			}
			existing = d
			return nil
		})
		if gErr == nil && existing != nil {
			return &IngestOutput{Draft: existing, Idempotent: true}, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("insert capture draft: %w", err)
	}
	return result, nil
}

func (s *PGStore) Get(scope appstorekit.TenantScope, id string) (*OrderDraft, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrDraftNotFound
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	var out *OrderDraft
	err := appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		row := tx.QueryRow(txCtx,
			"SELECT "+draftSelectCols+" FROM capture_drafts WHERE org_id = $1 AND space_id = $2 AND id = $3",
			norm.OrgID, norm.SpaceID, id,
		)
		d, err := scanDraftRow(row)
		if err != nil {
			return err
		}
		out = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PGStore) Update(scope appstorekit.TenantScope, id string, patch *DraftPatch) (*OrderDraft, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrDraftNotFound
	}
	if patch == nil {
		return nil, errors.New("patch payload is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	var out *OrderDraft
	err := appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		orig, err := scanDraftRow(tx.QueryRow(txCtx,
			"SELECT "+draftSelectCols+" FROM capture_drafts WHERE org_id = $1 AND space_id = $2 AND id = $3 FOR UPDATE",
			norm.OrgID, norm.SpaceID, id,
		))
		if err != nil {
			return err
		}
		if orig.Status != DraftStatusPending {
			return fmt.Errorf("%w: draft %q has status %q and cannot be edited", ErrInvalidTransition, id, orig.Status)
		}

		cand := orig.Clone()
		applyDraftPatch(cand, patch)
		EvaluateRedlines(cand, s.cfg.MinMarginPct, patch.CostCatalog)
		cand.UpdatedAt = s.cfg.Now().UTC()

		_, err = tx.Exec(txCtx, `
			UPDATE capture_drafts SET
				owner=$4, customer_name=$5, contact_name=$6, contact_phone=$7, contact_email=$8,
				currency=$9, delivery_date=$10, items=$11, stated_total_cents=$12, total_cents=$13,
				total_display=$14, total_cost_cents=$15, gross_profit_cents=$16, margin_pct=$17,
				notes=$18, alerts=$19, blocking_alerts=$20, needs_review=$21, updated_at=$22
			WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			norm.OrgID, norm.SpaceID, cand.ID,
			cand.Owner, cand.CustomerName, cand.ContactName, cand.ContactPhone, cand.ContactEmail,
			cand.Currency, cand.DeliveryDate, marshalJSONOrDefault(cand.Items, "[]"), cand.StatedTotalCents, cand.TotalCents,
			cand.TotalDisplay, cand.TotalCostCents, cand.GrossProfitCents, cand.MarginPct,
			cand.Notes, marshalJSONOrDefault(cand.Alerts, "[]"), cand.BlockingAlerts, cand.NeedsReview, cand.UpdatedAt,
		)
		if err != nil {
			return err
		}
		out = cand.Clone()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func statsInTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) (total, pending, confirmed, rejected int) {
	rows, err := tx.Query(ctx,
		"SELECT status, COUNT(*) FROM capture_drafts WHERE org_id = $1 AND space_id = $2 GROUP BY status",
		scope.OrgID, scope.SpaceID,
	)
	if err != nil {
		return 0, 0, 0, 0
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var cnt int
		if err := rows.Scan(&st, &cnt); err != nil {
			continue
		}
		total += cnt
		switch st {
		case DraftStatusPending:
			pending = cnt
		case DraftStatusConfirmed:
			confirmed = cnt
		case DraftStatusRejected:
			rejected = cnt
		}
	}
	return total, pending, confirmed, rejected
}

func (s *PGStore) List(scope appstorekit.TenantScope, in ListDraftsInput) (*ListDraftsOutput, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	var out *ListDraftsOutput
	err := appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		_, pending, confirmed, rejected := statsInTx(txCtx, tx, norm)

		statusFilter := strings.ToLower(strings.TrimSpace(in.Status))
		if statusFilter == "" {
			statusFilter = "all"
		}
		ownerFilter := strings.TrimSpace(in.Owner)
		sourceFilter := strings.ToLower(strings.TrimSpace(in.SourceType))
		customerFilter := strings.TrimSpace(in.Customer)

		conds := []string{"org_id = $1", "space_id = $2"}
		args := []any{norm.OrgID, norm.SpaceID}
		addCond := func(expr string, val any) {
			args = append(args, val)
			conds = append(conds, fmt.Sprintf(expr, len(args)))
		}
		if statusFilter != "all" {
			addCond("status = $%d", statusFilter)
		}
		if ownerFilter != "" {
			addCond("LOWER(owner) = LOWER($%d)", ownerFilter)
		}
		if sourceFilter != "" {
			addCond("source_type = $%d", sourceFilter)
		}
		if customerFilter != "" {
			addCond("customer_name ILIKE $%d", "%"+customerFilter+"%")
		}

		whereClause := " WHERE " + strings.Join(conds, " AND ")

		var totalMatched int
		if err := tx.QueryRow(txCtx, "SELECT COUNT(*) FROM capture_drafts"+whereClause, args...).Scan(&totalMatched); err != nil {
			return err
		}

		limit, offset := normalizeListPagination(in.Limit, in.Offset)
		queryArgs := append(append([]any(nil), args...), limit, offset)
		query := fmt.Sprintf(
			"SELECT %s FROM capture_drafts%s ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d",
			draftSelectCols, whereClause, len(args)+1, len(args)+2,
		)

		rows, err := tx.Query(txCtx, query, queryArgs...)
		if err != nil {
			return err
		}
		defer rows.Close()

		matched := make([]*OrderDraft, 0)
		for rows.Next() {
			d, sErr := scanDraftRow(rows)
			if sErr != nil {
				continue
			}
			matched = append(matched, d)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		out = &ListDraftsOutput{
			Total:     totalMatched,
			Pending:   pending,
			Confirmed: confirmed,
			Rejected:  rejected,
			Returned:  len(matched),
			Drafts:    matched,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PGStore) Confirm(scope appstorekit.TenantScope, in ConfirmDraftInput) (*ConfirmDraftOutput, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.DraftID)
	if id == "" {
		return nil, errors.New("draft_id is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	var out *ConfirmDraftOutput
	err := appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		orig, err := scanDraftRow(tx.QueryRow(txCtx,
			"SELECT "+draftSelectCols+" FROM capture_drafts WHERE org_id = $1 AND space_id = $2 AND id = $3 FOR UPDATE",
			norm.OrgID, norm.SpaceID, id,
		))
		if err != nil {
			return err
		}

		if orig.Status == DraftStatusConfirmed {
			var art ConfirmedArtifacts
			if orig.Artifacts != nil {
				art = *orig.Artifacts
			}
			out = &ConfirmDraftOutput{
				Draft:      orig.Clone(),
				Artifacts:  art,
				Idempotent: true,
			}
			return nil
		}
		if orig.Status == DraftStatusRejected {
			return fmt.Errorf("%w: draft %q was already rejected (%s)", ErrInvalidTransition, id, orig.RejectReason)
		}

		cand := orig.Clone()
		var costCatalog map[string]int64
		if in.Patch != nil {
			applyDraftPatch(cand, in.Patch)
			costCatalog = in.Patch.CostCatalog
		}
		EvaluateRedlines(cand, s.cfg.MinMarginPct, costCatalog)

		if err := validateConfirmInvariants(cand, in.Force); err != nil {
			return err
		}

		now := s.cfg.Now().UTC()
		cand.Status = DraftStatusConfirmed
		cand.ConfirmedAt = &now
		cand.UpdatedAt = now
		if cb := strings.TrimSpace(in.ConfirmedBy); cb != "" {
			cand.ConfirmedBy = cb
		} else {
			cand.ConfirmedBy = cand.Owner
		}

		compEN := fallbackStr(in.CompanyName, s.cfg.CompanyName)
		compZH := fallbackStr(in.CompanyNameZH, s.cfg.CompanyNameZH)
		quote := RenderQuotation(cand, compEN, compZH, in.Language, in.ValidDays, now)
		rec := BuildReconciliationRecord(cand, now)

		rows, err := tx.Query(txCtx,
			"SELECT "+draftSelectCols+" FROM capture_drafts WHERE org_id = $1 AND space_id = $2 AND LOWER(owner) = LOWER($3) ORDER BY created_at ASC, id ASC",
			norm.OrgID, norm.SpaceID, cand.Owner,
		)
		if err != nil {
			return err
		}
		allDrafts := make([]*OrderDraft, 0)
		sawSelf := false
		for rows.Next() {
			d, sErr := scanDraftRow(rows)
			if sErr != nil {
				rows.Close()
				return sErr
			}
			if d.ID == id {
				allDrafts = append(allDrafts, cand)
				sawSelf = true
			} else {
				allDrafts = append(allDrafts, d)
			}
		}
		rows.Close()
		if !sawSelf {
			allDrafts = append(allDrafts, cand)
		}

		weekly, err := BuildWeeklyReport(allDrafts, "", now.Format("2006-01-02"), cand.Owner, now)
		if err != nil {
			return fmt.Errorf("build weekly report: %w", err)
		}

		artifacts := ConfirmedArtifacts{
			Quote:          quote,
			Reconciliation: rec,
			WeeklyReport:   weekly,
		}
		cand.Artifacts = &artifacts

		_, err = tx.Exec(txCtx, `
			UPDATE capture_drafts SET
				status=$4, owner=$5, customer_name=$6, contact_name=$7, contact_phone=$8, contact_email=$9,
				currency=$10, delivery_date=$11, items=$12, stated_total_cents=$13, total_cents=$14,
				total_display=$15, total_cost_cents=$16, gross_profit_cents=$17, margin_pct=$18,
				notes=$19, alerts=$20, blocking_alerts=$21, needs_review=$22, updated_at=$23,
				confirmed_at=$24, confirmed_by=$25, artifacts=$26
			WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			norm.OrgID, norm.SpaceID, cand.ID,
			cand.Status, cand.Owner, cand.CustomerName, cand.ContactName, cand.ContactPhone, cand.ContactEmail,
			cand.Currency, cand.DeliveryDate, marshalJSONOrDefault(cand.Items, "[]"), cand.StatedTotalCents, cand.TotalCents,
			cand.TotalDisplay, cand.TotalCostCents, cand.GrossProfitCents, cand.MarginPct,
			cand.Notes, marshalJSONOrDefault(cand.Alerts, "[]"), cand.BlockingAlerts, cand.NeedsReview, cand.UpdatedAt,
			cand.ConfirmedAt, cand.ConfirmedBy, marshalNullableJSON(cand.Artifacts),
		)
		if err != nil {
			return err
		}

		outDraft := cand.Clone()
		out = &ConfirmDraftOutput{
			Draft:     outDraft,
			Artifacts: *outDraft.Artifacts,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PGStore) Reject(scope appstorekit.TenantScope, in RejectDraftInput) (*RejectDraftOutput, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.DraftID)
	if id == "" {
		return nil, errors.New("draft_id is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	var out *RejectDraftOutput
	err := appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		orig, err := scanDraftRow(tx.QueryRow(txCtx,
			"SELECT "+draftSelectCols+" FROM capture_drafts WHERE org_id = $1 AND space_id = $2 AND id = $3 FOR UPDATE",
			norm.OrgID, norm.SpaceID, id,
		))
		if err != nil {
			return err
		}

		if orig.Status == DraftStatusRejected {
			out = &RejectDraftOutput{
				Draft:      orig.Clone(),
				Idempotent: true,
			}
			return nil
		}
		if orig.Status == DraftStatusConfirmed {
			return fmt.Errorf("%w: draft %q is already confirmed and cannot be rejected", ErrInvalidTransition, id)
		}

		reason := strings.TrimSpace(in.Reason)
		if reason == "" {
			return errors.New("reason is required when rejecting a draft")
		}

		now := s.cfg.Now().UTC()
		cand := orig.Clone()
		cand.Status = DraftStatusRejected
		cand.RejectReason = reason
		cand.RejectedAt = &now
		cand.UpdatedAt = now
		if rb := strings.TrimSpace(in.RejectedBy); rb != "" {
			cand.RejectedBy = rb
		} else {
			cand.RejectedBy = cand.Owner
		}

		_, err = tx.Exec(txCtx, `
			UPDATE capture_drafts SET
				status=$4, reject_reason=$5, rejected_at=$6, rejected_by=$7, updated_at=$8
			WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			norm.OrgID, norm.SpaceID, cand.ID,
			cand.Status, cand.RejectReason, cand.RejectedAt, cand.RejectedBy, cand.UpdatedAt,
		)
		if err != nil {
			return err
		}
		out = &RejectDraftOutput{Draft: cand.Clone()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PGStore) RenderQuote(scope appstorekit.TenantScope, in RenderQuoteInput) (*QuoteArtifacts, error) {
	d, err := s.Get(scope, in.DraftID)
	if err != nil {
		return nil, err
	}
	now := s.cfg.Now().UTC()
	compEN := fallbackStr(in.CompanyName, s.cfg.CompanyName)
	compZH := fallbackStr(in.CompanyNameZH, s.cfg.CompanyNameZH)
	q := RenderQuotation(d, compEN, compZH, in.Language, in.ValidDays, now)
	return &q, nil
}

func (s *PGStore) WeeklyReport(scope appstorekit.TenantScope, in WeeklyReportInput) (*WeeklyReport, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	var all []*OrderDraft
	err := appstorekit.WithTenantTx(ctx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		var (
			rows pgx.Rows
			qErr error
		)
		if owner := strings.TrimSpace(in.Owner); owner != "" {
			rows, qErr = tx.Query(txCtx,
				"SELECT "+draftSelectCols+" FROM capture_drafts WHERE org_id = $1 AND space_id = $2 AND LOWER(owner) = LOWER($3) ORDER BY created_at ASC, id ASC",
				norm.OrgID, norm.SpaceID, owner,
			)
		} else {
			rows, qErr = tx.Query(txCtx,
				"SELECT "+draftSelectCols+" FROM capture_drafts WHERE org_id = $1 AND space_id = $2 ORDER BY created_at ASC, id ASC",
				norm.OrgID, norm.SpaceID,
			)
		}
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		all = make([]*OrderDraft, 0)
		for rows.Next() {
			d, sErr := scanDraftRow(rows)
			if sErr != nil {
				return sErr
			}
			all = append(all, d)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	rep, err := BuildWeeklyReport(all, in.Week, in.Date, in.Owner, s.cfg.Now().UTC())
	if err != nil {
		return nil, err
	}
	return &rep, nil
}

// Stats returns zeroed operational counts on PGStore (healthz does not execute unscoped cross-tenant queries under FORCE RLS).
func (s *PGStore) Stats() (total, pending, confirmed, rejected int) {
	return 0, 0, 0, 0
}
