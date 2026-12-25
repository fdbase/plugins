package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 15 * time.Second

// PGStore persists all capture drafts exclusively inside isolated PostgreSQL 17 schema `app_ambient_capture`.
type PGStore struct {
	pool *pgxpool.Pool
	cfg  StoreConfig
}

var _ DraftStorage = (*PGStore)(nil)

// NewPGStore connects using FDBASE_PLUGIN_DATABASE_URL / FDBASE_APP_DSN, pins `search_path=app_ambient_capture`,
// and applies idempotent embedded migrations.
func NewPGStore(ctx context.Context, databaseURL string, cfg StoreConfig) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-ambient-capture: database URL is empty")
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-ambient-capture: parse database url: %w", err)
	}
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = AppCaptureSchemaName
	poolCfg.MaxConns = 16
	poolCfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("ext-ambient-capture: open pgxpool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-ambient-capture: ping pg17 %s: %w", AppCaptureSchemaName, err)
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
	id, quote_no, idempotency_key, status, source_type, source_ref, owner, raw_text,
	customer_name, contact_name, contact_phone, contact_email, currency, delivery_date,
	items, stated_total_cents, total_cents, total_display, total_cost_cents, gross_profit_cents,
	margin_pct, notes, field_evidence, overall_confidence, alerts, blocking_alerts, needs_review,
	created_at, updated_at, confirmed_at, confirmed_by, rejected_at, rejected_by, reject_reason, artifacts`

func scanDraftRow(row pgx.Row) (*OrderDraft, error) {
	var d OrderDraft
	var itemsRaw, evRaw, alertsRaw, artRaw []byte
	err := row.Scan(
		&d.ID, &d.QuoteNo, &d.IdempotencyKey, &d.Status, &d.SourceType, &d.SourceRef, &d.Owner, &d.RawText,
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

func (s *PGStore) getByIdempotencyKey(ctx context.Context, key string) (*OrderDraft, error) {
	row := s.pool.QueryRow(ctx, "SELECT "+draftSelectCols+" FROM capture_drafts WHERE idempotency_key = $1", key)
	return scanDraftRow(row)
}

func (s *PGStore) Ingest(in IngestInput) (*IngestOutput, error) {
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
		existing, err := s.getByIdempotencyKey(ctx, idemKey)
		if err == nil {
			return &IngestOutput{Draft: existing, Idempotent: true}, nil
		}
		if !errors.Is(err, ErrDraftNotFound) {
			return nil, err
		}
	}

	parsed, err := ParseUnstructuredOrder(in.SourceType, in.RawText, defCurr, now)
	if err != nil {
		return nil, err
	}

	var seq int64
	if err := s.pool.QueryRow(ctx, "SELECT nextval('capture_draft_seq')").Scan(&seq); err != nil {
		return nil, fmt.Errorf("allocate capture_draft_seq: %w", err)
	}

	id := fmt.Sprintf("drf_%06d", seq)
	quoteNo := fmt.Sprintf("QT-%s-%03d", now.Format("20060102"), seq)
	owner := strings.TrimSpace(in.Owner)
	if owner == "" {
		owner = "default"
	}

	draft := &OrderDraft{
		ID:                id,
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

	_, err = s.pool.Exec(ctx, `
		INSERT INTO capture_drafts (
			id, quote_no, idempotency_key, status, source_type, source_ref, owner, raw_text,
			customer_name, contact_name, contact_phone, contact_email, currency, delivery_date,
			items, stated_total_cents, total_cents, total_display, total_cost_cents, gross_profit_cents,
			margin_pct, notes, field_evidence, overall_confidence, alerts, blocking_alerts, needs_review,
			created_at, updated_at, confirmed_at, confirmed_by, rejected_at, rejected_by, reject_reason, artifacts
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,
			$9,$10,$11,$12,$13,$14,
			$15,$16,$17,$18,$19,$20,
			$21,$22,$23,$24,$25,$26,$27,
			$28,$29,$30,$31,$32,$33,$34,$35
		)`,
		draft.ID, draft.QuoteNo, draft.IdempotencyKey, draft.Status, draft.SourceType, draft.SourceRef, draft.Owner, draft.RawText,
		draft.CustomerName, draft.ContactName, draft.ContactPhone, draft.ContactEmail, draft.Currency, draft.DeliveryDate,
		marshalJSONOrDefault(draft.Items, "[]"), draft.StatedTotalCents, draft.TotalCents, draft.TotalDisplay, draft.TotalCostCents, draft.GrossProfitCents,
		draft.MarginPct, draft.Notes, marshalJSONOrDefault(draft.FieldEvidence, "{}"), draft.OverallConfidence, marshalJSONOrDefault(draft.Alerts, "[]"), draft.BlockingAlerts, draft.NeedsReview,
		draft.CreatedAt, draft.UpdatedAt, draft.ConfirmedAt, draft.ConfirmedBy, draft.RejectedAt, draft.RejectedBy, draft.RejectReason, marshalNullableJSON(draft.Artifacts),
	)
	if isPGUniqueViolation(err) && idemKey != "" {
		existing, gErr := s.getByIdempotencyKey(ctx, idemKey)
		if gErr == nil {
			return &IngestOutput{Draft: existing, Idempotent: true}, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("insert capture draft: %w", err)
	}
	return &IngestOutput{Draft: draft.Clone()}, nil
}

func (s *PGStore) Get(id string) (*OrderDraft, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrDraftNotFound
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	row := s.pool.QueryRow(ctx, "SELECT "+draftSelectCols+" FROM capture_drafts WHERE id = $1", id)
	return scanDraftRow(row)
}

func (s *PGStore) Update(id string, patch *DraftPatch) (*OrderDraft, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrDraftNotFound
	}
	if patch == nil {
		return nil, errors.New("patch payload is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	orig, err := scanDraftRow(tx.QueryRow(ctx, "SELECT "+draftSelectCols+" FROM capture_drafts WHERE id = $1 FOR UPDATE", id))
	if err != nil {
		return nil, err
	}
	if orig.Status != DraftStatusPending {
		return nil, fmt.Errorf("%w: draft %q has status %q and cannot be edited", ErrInvalidTransition, id, orig.Status)
	}

	cand := orig.Clone()
	applyDraftPatch(cand, patch)
	EvaluateRedlines(cand, s.cfg.MinMarginPct, patch.CostCatalog)
	cand.UpdatedAt = s.cfg.Now().UTC()

	_, err = tx.Exec(ctx, `
		UPDATE capture_drafts SET
			owner=$2, customer_name=$3, contact_name=$4, contact_phone=$5, contact_email=$6,
			currency=$7, delivery_date=$8, items=$9, stated_total_cents=$10, total_cents=$11,
			total_display=$12, total_cost_cents=$13, gross_profit_cents=$14, margin_pct=$15,
			notes=$16, alerts=$17, blocking_alerts=$18, needs_review=$19, updated_at=$20
		WHERE id = $1`,
		cand.ID, cand.Owner, cand.CustomerName, cand.ContactName, cand.ContactPhone, cand.ContactEmail,
		cand.Currency, cand.DeliveryDate, marshalJSONOrDefault(cand.Items, "[]"), cand.StatedTotalCents, cand.TotalCents,
		cand.TotalDisplay, cand.TotalCostCents, cand.GrossProfitCents, cand.MarginPct,
		cand.Notes, marshalJSONOrDefault(cand.Alerts, "[]"), cand.BlockingAlerts, cand.NeedsReview, cand.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return cand.Clone(), nil
}

func (s *PGStore) List(in ListDraftsInput) *ListDraftsOutput {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	_, pending, confirmed, rejected := s.statsWithContext(ctx)

	statusFilter := strings.ToLower(strings.TrimSpace(in.Status))
	if statusFilter == "" {
		statusFilter = "all"
	}
	ownerFilter := strings.TrimSpace(in.Owner)
	sourceFilter := strings.ToLower(strings.TrimSpace(in.SourceType))
	customerFilter := strings.TrimSpace(in.Customer)

	var conds []string
	var args []any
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

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " WHERE " + strings.Join(conds, " AND ")
	}

	var totalMatched int
	_ = s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM capture_drafts"+whereClause, args...).Scan(&totalMatched)

	limit, offset := normalizeListPagination(in.Limit, in.Offset)
	queryArgs := append(append([]any(nil), args...), limit, offset)
	query := fmt.Sprintf(
		"SELECT %s FROM capture_drafts%s ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d",
		draftSelectCols, whereClause, len(args)+1, len(args)+2,
	)

	rows, err := s.pool.Query(ctx, query, queryArgs...)
	if err != nil {
		return &ListDraftsOutput{
			Total:     totalMatched,
			Pending:   pending,
			Confirmed: confirmed,
			Rejected:  rejected,
			Returned:  0,
			Drafts:    []*OrderDraft{},
		}
	}
	defer rows.Close()

	matched := make([]*OrderDraft, 0)
	for rows.Next() {
		d, err := scanDraftRow(rows)
		if err != nil {
			continue
		}
		matched = append(matched, d)
	}

	return &ListDraftsOutput{
		Total:     totalMatched,
		Pending:   pending,
		Confirmed: confirmed,
		Rejected:  rejected,
		Returned:  len(matched),
		Drafts:    matched,
	}
}

func (s *PGStore) Confirm(in ConfirmDraftInput) (*ConfirmDraftOutput, error) {
	id := strings.TrimSpace(in.DraftID)
	if id == "" {
		return nil, errors.New("draft_id is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	orig, err := scanDraftRow(tx.QueryRow(ctx, "SELECT "+draftSelectCols+" FROM capture_drafts WHERE id = $1 FOR UPDATE", id))
	if err != nil {
		return nil, err
	}

	if orig.Status == DraftStatusConfirmed {
		var art ConfirmedArtifacts
		if orig.Artifacts != nil {
			art = *orig.Artifacts
		}
		return &ConfirmDraftOutput{
			Draft:      orig.Clone(),
			Artifacts:  art,
			Idempotent: true,
		}, nil
	}
	if orig.Status == DraftStatusRejected {
		return nil, fmt.Errorf("%w: draft %q was already rejected (%s)", ErrInvalidTransition, id, orig.RejectReason)
	}

	cand := orig.Clone()
	var costCatalog map[string]int64
	if in.Patch != nil {
		applyDraftPatch(cand, in.Patch)
		costCatalog = in.Patch.CostCatalog
	}
	EvaluateRedlines(cand, s.cfg.MinMarginPct, costCatalog)

	if err := validateConfirmInvariants(cand, in.Force); err != nil {
		return nil, err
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

	rows, err := tx.Query(ctx, "SELECT "+draftSelectCols+" FROM capture_drafts WHERE LOWER(owner) = LOWER($1) ORDER BY created_at ASC, id ASC", cand.Owner)
	if err != nil {
		return nil, err
	}
	allDrafts := make([]*OrderDraft, 0)
	sawSelf := false
	for rows.Next() {
		d, sErr := scanDraftRow(rows)
		if sErr != nil {
			rows.Close()
			return nil, sErr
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
		return nil, fmt.Errorf("build weekly report: %w", err)
	}

	artifacts := ConfirmedArtifacts{
		Quote:          quote,
		Reconciliation: rec,
		WeeklyReport:   weekly,
	}
	cand.Artifacts = &artifacts

	_, err = tx.Exec(ctx, `
		UPDATE capture_drafts SET
			status=$2, owner=$3, customer_name=$4, contact_name=$5, contact_phone=$6, contact_email=$7,
			currency=$8, delivery_date=$9, items=$10, stated_total_cents=$11, total_cents=$12,
			total_display=$13, total_cost_cents=$14, gross_profit_cents=$15, margin_pct=$16,
			notes=$17, alerts=$18, blocking_alerts=$19, needs_review=$20, updated_at=$21,
			confirmed_at=$22, confirmed_by=$23, artifacts=$24
		WHERE id = $1`,
		cand.ID, cand.Status, cand.Owner, cand.CustomerName, cand.ContactName, cand.ContactPhone, cand.ContactEmail,
		cand.Currency, cand.DeliveryDate, marshalJSONOrDefault(cand.Items, "[]"), cand.StatedTotalCents, cand.TotalCents,
		cand.TotalDisplay, cand.TotalCostCents, cand.GrossProfitCents, cand.MarginPct,
		cand.Notes, marshalJSONOrDefault(cand.Alerts, "[]"), cand.BlockingAlerts, cand.NeedsReview, cand.UpdatedAt,
		cand.ConfirmedAt, cand.ConfirmedBy, marshalNullableJSON(cand.Artifacts),
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	outDraft := cand.Clone()
	return &ConfirmDraftOutput{
		Draft:     outDraft,
		Artifacts: *outDraft.Artifacts,
	}, nil
}

func (s *PGStore) Reject(in RejectDraftInput) (*RejectDraftOutput, error) {
	id := strings.TrimSpace(in.DraftID)
	if id == "" {
		return nil, errors.New("draft_id is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	orig, err := scanDraftRow(tx.QueryRow(ctx, "SELECT "+draftSelectCols+" FROM capture_drafts WHERE id = $1 FOR UPDATE", id))
	if err != nil {
		return nil, err
	}

	if orig.Status == DraftStatusRejected {
		return &RejectDraftOutput{
			Draft:      orig.Clone(),
			Idempotent: true,
		}, nil
	}
	if orig.Status == DraftStatusConfirmed {
		return nil, fmt.Errorf("%w: draft %q is already confirmed and cannot be rejected", ErrInvalidTransition, id)
	}

	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return nil, errors.New("reason is required when rejecting a draft")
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

	_, err = tx.Exec(ctx, `
		UPDATE capture_drafts SET
			status=$2, reject_reason=$3, rejected_at=$4, rejected_by=$5, updated_at=$6
		WHERE id = $1`,
		cand.ID, cand.Status, cand.RejectReason, cand.RejectedAt, cand.RejectedBy, cand.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &RejectDraftOutput{Draft: cand.Clone()}, nil
}

func (s *PGStore) RenderQuote(in RenderQuoteInput) (*QuoteArtifacts, error) {
	d, err := s.Get(in.DraftID)
	if err != nil {
		return nil, err
	}
	now := s.cfg.Now().UTC()
	compEN := fallbackStr(in.CompanyName, s.cfg.CompanyName)
	compZH := fallbackStr(in.CompanyNameZH, s.cfg.CompanyNameZH)
	q := RenderQuotation(d, compEN, compZH, in.Language, in.ValidDays, now)
	return &q, nil
}

func (s *PGStore) WeeklyReport(in WeeklyReportInput) (*WeeklyReport, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	var (
		rows pgx.Rows
		err  error
	)
	if owner := strings.TrimSpace(in.Owner); owner != "" {
		rows, err = s.pool.Query(ctx, "SELECT "+draftSelectCols+" FROM capture_drafts WHERE LOWER(owner) = LOWER($1) ORDER BY created_at ASC, id ASC", owner)
	} else {
		rows, err = s.pool.Query(ctx, "SELECT "+draftSelectCols+" FROM capture_drafts ORDER BY created_at ASC, id ASC")
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	all := make([]*OrderDraft, 0)
	for rows.Next() {
		d, sErr := scanDraftRow(rows)
		if sErr != nil {
			return nil, sErr
		}
		all = append(all, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rep, err := BuildWeeklyReport(all, in.Week, in.Date, in.Owner, s.cfg.Now().UTC())
	if err != nil {
		return nil, err
	}
	return &rep, nil
}

func (s *PGStore) Stats() (total, pending, confirmed, rejected int) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	return s.statsWithContext(ctx)
}

func (s *PGStore) statsWithContext(ctx context.Context) (total, pending, confirmed, rejected int) {
	rows, err := s.pool.Query(ctx, "SELECT status, COUNT(*) FROM capture_drafts GROUP BY status")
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
