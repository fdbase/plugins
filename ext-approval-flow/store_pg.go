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

const (
	pgOpTimeout             = 10 * time.Second
	pgAuditChainAdvisoryKey = 77100191 // transaction-scoped advisory lock key for linear SHA-256 audit chain
)

// PGStore persists templates, requests, and the SHA-256 hash-chained audit ledger
// exclusively inside isolated PostgreSQL 17 schema `app_approval_flow`.
type PGStore struct {
	pool            *pgxpool.Pool
	defaultCurrency string
	now             func() time.Time
}

// NewPGStore connects using FDBASE_PLUGIN_DATABASE_URL (or FDBASE_APP_DSN), pins
// `search_path=app_approval_flow`, runs embedded idempotent migrations, and seeds built-in templates.
func NewPGStore(ctx context.Context, databaseURL string, cfg StoreConfig) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-approval-flow: database URL is empty")
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-approval-flow: parse database url: %w", err)
	}
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	// Pin search_path strictly to app_approval_flow (never public).
	poolCfg.ConnConfig.RuntimeParams["search_path"] = AppApprovalFlowSchemaName
	poolCfg.MaxConns = 16
	poolCfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("ext-approval-flow: open pgxpool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-approval-flow: ping pg17 %s: %w", AppApprovalFlowSchemaName, err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	curr := strings.ToUpper(strings.TrimSpace(cfg.DefaultCurrency))
	if curr == "" {
		curr = DefaultCurrency
	}

	s := &PGStore{
		pool:            pool,
		defaultCurrency: curr,
		now:             nowFn,
	}
	if err := s.seedBuiltinTemplates(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-approval-flow: seed built-in templates: %w", err)
	}
	return s, nil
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

func (s *PGStore) seedBuiltinTemplates(ctx context.Context) error {
	for _, tpl := range BuiltinTemplates(s.now().UTC()) {
		_, err := s.pool.Exec(ctx, `
			INSERT INTO approval_templates (
				template_id, code, name, category, description, fields, stages,
				allow_self_approve, default_currency, is_builtin, active, version,
				created_by, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
			ON CONFLICT (template_id) DO NOTHING`,
			tpl.TemplateID, tpl.Code, tpl.Name, tpl.Category, tpl.Description,
			marshalJSONOrDefault(tpl.Fields, "[]"),
			marshalJSONOrDefault(tpl.Stages, "[]"),
			tpl.AllowSelfApprove, tpl.DefaultCurrency, tpl.IsBuiltin, tpl.Active,
			tpl.Version, tpl.CreatedBy, tpl.CreatedAt.UTC(), tpl.UpdatedAt.UTC(),
		)
		if err != nil {
			return err
		}
	}
	return nil
}

const templateSelectCols = `
	template_id, code, name, category, description, fields, stages,
	allow_self_approve, default_currency, is_builtin, active, version,
	created_by, created_at, updated_at`

func scanTemplateRow(row pgx.Row) (*Template, error) {
	var t Template
	var fieldsRaw, stagesRaw []byte
	err := row.Scan(
		&t.TemplateID, &t.Code, &t.Name, &t.Category, &t.Description,
		&fieldsRaw, &stagesRaw, &t.AllowSelfApprove, &t.DefaultCurrency,
		&t.IsBuiltin, &t.Active, &t.Version, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	t.CreatedAt = t.CreatedAt.UTC()
	t.UpdatedAt = t.UpdatedAt.UTC()
	if len(fieldsRaw) > 0 {
		_ = json.Unmarshal(fieldsRaw, &t.Fields)
	}
	if t.Fields == nil {
		t.Fields = []FieldDef{}
	}
	if len(stagesRaw) > 0 {
		_ = json.Unmarshal(stagesRaw, &t.Stages)
	}
	if t.Stages == nil {
		t.Stages = []StageDef{}
	}
	return &t, nil
}

const requestSelectCols = `
	request_id, request_no, template_id, template_code, template_name, category,
	title, applicant, department, currency, amount_cents, margin_bps, urgency,
	summary, form_data, attachments, allow_self_approve, idempotency_key,
	status, current_stage_index, stages, cc_users, current_due_at, revision,
	created_at, updated_at, completed_at`

func scanRequestRow(row pgx.Row) (*ApprovalRequest, error) {
	var r ApprovalRequest
	var formRaw, attachRaw, stagesRaw, ccRaw []byte
	err := row.Scan(
		&r.RequestID, &r.RequestNo, &r.TemplateID, &r.TemplateCode, &r.TemplateName, &r.Category,
		&r.Title, &r.Applicant, &r.Department, &r.Currency, &r.AmountCents, &r.MarginBps, &r.Urgency,
		&r.Summary, &formRaw, &attachRaw, &r.AllowSelfApprove, &r.IdempotencyKey,
		&r.Status, &r.CurrentStageIndex, &stagesRaw, &ccRaw, &r.CurrentDueAt, &r.Revision,
		&r.CreatedAt, &r.UpdatedAt, &r.CompletedAt,
	)
	if err != nil {
		return nil, err
	}
	r.CreatedAt = r.CreatedAt.UTC()
	r.UpdatedAt = r.UpdatedAt.UTC()
	if r.CurrentDueAt != nil {
		d := r.CurrentDueAt.UTC()
		r.CurrentDueAt = &d
	}
	if r.CompletedAt != nil {
		c := r.CompletedAt.UTC()
		r.CompletedAt = &c
	}
	if len(formRaw) > 0 {
		_ = json.Unmarshal(formRaw, &r.FormData)
	}
	if r.FormData == nil {
		r.FormData = map[string]any{}
	}
	if len(attachRaw) > 0 {
		_ = json.Unmarshal(attachRaw, &r.Attachments)
	}
	if r.Attachments == nil {
		r.Attachments = []string{}
	}
	if len(stagesRaw) > 0 {
		_ = json.Unmarshal(stagesRaw, &r.Stages)
	}
	if r.Stages == nil {
		r.Stages = []StageInstance{}
	}
	if len(ccRaw) > 0 {
		_ = json.Unmarshal(ccRaw, &r.CCUsers)
	}
	if r.CCUsers == nil {
		r.CCUsers = []string{}
	}
	return &r, nil
}

const auditSelectCols = `
	seq, entry_id, request_id, request_no, actor, action, stage_index,
	from_status, to_status, target_user, comment, details, created_at, prev_hash, entry_hash`

func scanAuditRow(row pgx.Row) (AuditEntry, error) {
	var e AuditEntry
	var detailsRaw []byte
	err := row.Scan(
		&e.Seq, &e.EntryID, &e.RequestID, &e.RequestNo, &e.Actor, &e.Action, &e.StageIndex,
		&e.FromStatus, &e.ToStatus, &e.TargetUser, &e.Comment, &detailsRaw,
		&e.CreatedAt, &e.PrevHash, &e.EntryHash,
	)
	if err != nil {
		return AuditEntry{}, err
	}
	e.CreatedAt = e.CreatedAt.UTC().Truncate(time.Microsecond)
	if len(detailsRaw) > 0 {
		_ = json.Unmarshal(detailsRaw, &e.Details)
	}
	e.Details = canonicalizeJSONMap(e.Details)
	return e, nil
}

func (s *PGStore) ListTemplates(activeOnly bool) ([]Template, error) {
	ctx, cancel := pgContext()
	defer cancel()
	query := `SELECT ` + templateSelectCols + ` FROM approval_templates`
	if activeOnly {
		query += ` WHERE active = TRUE`
	}
	query += ` ORDER BY is_builtin DESC, code ASC`
	rows, err := s.pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Template, 0)
	for rows.Next() {
		t, err := scanTemplateRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *PGStore) GetTemplate(idOrCode string) (*Template, error) {
	ctx, cancel := pgContext()
	defer cancel()
	return s.getTemplateTx(ctx, s.pool, idOrCode)
}

type pgQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *PGStore) getTemplateTx(ctx context.Context, q pgQuerier, idOrCode string) (*Template, error) {
	key := strings.TrimSpace(idOrCode)
	if key == "" {
		return nil, ErrTemplateNotFound
	}
	t, err := scanTemplateRow(q.QueryRow(ctx,
		`SELECT `+templateSelectCols+` FROM approval_templates WHERE template_id = $1 OR LOWER(code) = LOWER($1) LIMIT 1`,
		key,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTemplateNotFound
	}
	return t, err
}

func (s *PGStore) UpsertTemplate(in UpsertTemplateInput, actor string) (*Template, error) {
	ctx, cancel := pgContext()
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existing *Template
	if id := strings.TrimSpace(in.TemplateID); id != "" {
		if t, err := s.getTemplateTx(ctx, tx, id); err == nil {
			existing = t
		} else if !errors.Is(err, ErrTemplateNotFound) {
			return nil, err
		}
	}
	if existing == nil && strings.TrimSpace(in.Code) != "" {
		if t, err := s.getTemplateTx(ctx, tx, in.Code); err == nil {
			existing = t
		} else if !errors.Is(err, ErrTemplateNotFound) {
			return nil, err
		}
	}

	tpl, err := ValidateAndNormalizeTemplate(in, actor, s.now().UTC(), existing)
	if err != nil {
		return nil, err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO approval_templates (
			template_id, code, name, category, description, fields, stages,
			allow_self_approve, default_currency, is_builtin, active, version,
			created_by, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		ON CONFLICT (template_id) DO UPDATE SET
			code = EXCLUDED.code,
			name = EXCLUDED.name,
			category = EXCLUDED.category,
			description = EXCLUDED.description,
			fields = EXCLUDED.fields,
			stages = EXCLUDED.stages,
			allow_self_approve = EXCLUDED.allow_self_approve,
			default_currency = EXCLUDED.default_currency,
			active = EXCLUDED.active,
			version = EXCLUDED.version,
			updated_at = EXCLUDED.updated_at`,
		tpl.TemplateID, tpl.Code, tpl.Name, tpl.Category, tpl.Description,
		marshalJSONOrDefault(tpl.Fields, "[]"),
		marshalJSONOrDefault(tpl.Stages, "[]"),
		tpl.AllowSelfApprove, tpl.DefaultCurrency, tpl.IsBuiltin, tpl.Active,
		tpl.Version, tpl.CreatedBy, tpl.CreatedAt.UTC(), tpl.UpdatedAt.UTC(),
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, fmt.Errorf("%w: duplicate template code %q", ErrInvalidInput, tpl.Code)
		}
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return tpl, nil
}

func (s *PGStore) Submit(in SubmitApprovalInput, actor string) (*ApprovalRequest, bool, error) {
	ctx, cancel := pgContext()
	defer cancel()

	now := s.now().UTC()
	idemKey := strings.TrimSpace(in.IdempotencyKey)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if idemKey != "" {
		existing, err := scanRequestRow(tx.QueryRow(ctx,
			`SELECT `+requestSelectCols+` FROM approval_requests WHERE idempotency_key = $1`,
			idemKey,
		))
		if err == nil {
			EnrichRequestComputedFields(existing, now)
			return existing, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, err
		}
	}

	tplKey := strings.TrimSpace(in.TemplateID)
	if tplKey == "" {
		tplKey = strings.TrimSpace(in.TemplateCode)
	}
	tpl, err := s.getTemplateTx(ctx, tx, tplKey)
	if err != nil {
		return nil, false, err
	}
	if !tpl.Active {
		return nil, false, fmt.Errorf("%w: template %s is inactive", ErrInvalidInput, tpl.Code)
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, false, fmt.Errorf("%w: title is required", ErrInvalidInput)
	}
	if in.AmountCents < 0 {
		return nil, false, fmt.Errorf("%w: amount_cents cannot be negative", ErrInvalidInput)
	}
	applicant := strings.TrimSpace(in.Applicant)
	if applicant == "" {
		applicant = strings.TrimSpace(actor)
	}
	if applicant == "" {
		return nil, false, fmt.Errorf("%w: applicant is required", ErrInvalidInput)
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = tpl.DefaultCurrency
	}
	if currency == "" {
		currency = s.defaultCurrency
	}
	urgency := normalizeUrgency(in.Urgency)

	var marginPtr *int64
	if in.MarginBps != nil {
		v := *in.MarginBps
		marginPtr = &v
	}

	stages, ccUsers, err := BuildStageInstances(*tpl, EvalContext{
		AmountCents: in.AmountCents,
		MarginBps:   marginPtr,
		Category:    tpl.Category,
		Department:  strings.TrimSpace(in.Department),
		Urgency:     urgency,
	}, now)
	if err != nil {
		return nil, false, err
	}

	var seq int64
	if err := tx.QueryRow(ctx, `SELECT nextval('approval_request_seq')`).Scan(&seq); err != nil {
		return nil, false, err
	}
	req := ApprovalRequest{
		RequestID:         formatRequestID(seq),
		RequestNo:         formatRequestNo(now, seq),
		TemplateID:        tpl.TemplateID,
		TemplateCode:      tpl.Code,
		TemplateName:      tpl.Name,
		Category:          tpl.Category,
		Title:             title,
		Applicant:         applicant,
		Department:        strings.TrimSpace(in.Department),
		Currency:          currency,
		AmountCents:       in.AmountCents,
		MarginBps:         marginPtr,
		Urgency:           urgency,
		Summary:           strings.TrimSpace(in.Summary),
		FormData:          cloneMap(in.FormData),
		Attachments:       dedupNonEmpty(in.Attachments),
		AllowSelfApprove:  tpl.AllowSelfApprove,
		IdempotencyKey:    idemKey,
		Status:            StatusPending,
		CurrentStageIndex: 0,
		Stages:            stages,
		CCUsers:           ccUsers,
		Revision:          1,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	EnrichRequestComputedFields(&req, now)

	_, err = tx.Exec(ctx, `
		INSERT INTO approval_requests (
			request_id, request_no, template_id, template_code, template_name, category,
			title, applicant, department, currency, amount_cents, margin_bps, urgency,
			summary, form_data, attachments, allow_self_approve, idempotency_key,
			status, current_stage_index, stages, cc_users, current_due_at, revision,
			created_at, updated_at, completed_at
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,
			$19,$20,$21,$22,$23,$24,$25,$26,$27
		)`,
		req.RequestID, req.RequestNo, req.TemplateID, req.TemplateCode, req.TemplateName, req.Category,
		req.Title, req.Applicant, req.Department, req.Currency, req.AmountCents, req.MarginBps, req.Urgency,
		req.Summary, marshalJSONOrDefault(req.FormData, "{}"), marshalJSONOrDefault(req.Attachments, "[]"),
		req.AllowSelfApprove, req.IdempotencyKey,
		req.Status, req.CurrentStageIndex, marshalJSONOrDefault(req.Stages, "[]"), marshalJSONOrDefault(req.CCUsers, "[]"),
		req.CurrentDueAt, req.Revision, req.CreatedAt, req.UpdatedAt, req.CompletedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && idemKey != "" {
			_ = tx.Rollback(ctx)
			existing, getErr := scanRequestRow(s.pool.QueryRow(ctx,
				`SELECT `+requestSelectCols+` FROM approval_requests WHERE idempotency_key = $1`,
				idemKey,
			))
			if getErr == nil {
				EnrichRequestComputedFields(existing, now)
				return existing, true, nil
			}
		}
		return nil, false, err
	}

	details := map[string]any{
		"template_id":  tpl.TemplateID,
		"amount_cents": req.AmountCents,
		"stage_count":  len(req.Stages),
	}
	if req.MarginBps != nil {
		details["margin_bps"] = *req.MarginBps
	}
	if _, err := s.appendAuditTx(ctx, tx, req.RequestID, req.RequestNo, applicant, ActionSubmit, 0, "", StatusPending, "", req.Summary, details, now); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return &req, false, nil
}

func (s *PGStore) Decide(in DecideApprovalInput, actor string) (*ApprovalRequest, *AuditEntry, error) {
	ctx, cancel := pgContext()
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	req, err := scanRequestRow(tx.QueryRow(ctx,
		`SELECT `+requestSelectCols+` FROM approval_requests WHERE request_id = $1 FOR UPDATE`,
		strings.TrimSpace(in.RequestID),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrRequestNotFound
	}
	if err != nil {
		return nil, nil, err
	}

	var tplPtr *Template
	if t, err := s.getTemplateTx(ctx, tx, req.TemplateID); err == nil {
		tplPtr = t
	}

	actUser := strings.TrimSpace(in.Actor)
	if actUser == "" {
		actUser = strings.TrimSpace(actor)
	}
	now := s.now().UTC()
	fromStatus, stageIdx, targetUser, details, err := ApplyDecision(req, tplPtr, in, actUser, now)
	if err != nil {
		return nil, nil, err
	}

	_, err = tx.Exec(ctx, `
		UPDATE approval_requests SET
			title = $2,
			department = $3,
			amount_cents = $4,
			margin_bps = $5,
			urgency = $6,
			summary = $7,
			form_data = $8,
			attachments = $9,
			status = $10,
			current_stage_index = $11,
			stages = $12,
			cc_users = $13,
			current_due_at = $14,
			revision = $15,
			updated_at = $16,
			completed_at = $17
		WHERE request_id = $1`,
		req.RequestID, req.Title, req.Department, req.AmountCents, req.MarginBps, req.Urgency,
		req.Summary, marshalJSONOrDefault(req.FormData, "{}"), marshalJSONOrDefault(req.Attachments, "[]"),
		req.Status, req.CurrentStageIndex, marshalJSONOrDefault(req.Stages, "[]"), marshalJSONOrDefault(req.CCUsers, "[]"),
		req.CurrentDueAt, req.Revision, req.UpdatedAt, req.CompletedAt,
	)
	if err != nil {
		return nil, nil, err
	}

	entry, err := s.appendAuditTx(ctx, tx,
		req.RequestID, req.RequestNo, actUser,
		strings.ToLower(strings.TrimSpace(in.Action)),
		stageIdx, fromStatus, req.Status, targetUser,
		strings.TrimSpace(in.Comment), details, now,
	)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return req, &entry, nil
}

func (s *PGStore) GetDetail(requestID string) (*ApprovalDetail, error) {
	ctx, cancel := pgContext()
	defer cancel()

	req, err := scanRequestRow(s.pool.QueryRow(ctx,
		`SELECT `+requestSelectCols+` FROM approval_requests WHERE request_id = $1`,
		strings.TrimSpace(requestID),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRequestNotFound
	}
	if err != nil {
		return nil, err
	}
	EnrichRequestComputedFields(req, s.now().UTC())

	allAudit, err := s.loadAllAuditEntries(ctx)
	if err != nil {
		return nil, err
	}
	trail := make([]AuditEntry, 0, 8)
	for _, e := range allAudit {
		if e.RequestID == req.RequestID {
			trail = append(trail, e)
		}
	}
	ver := VerifyAuditChain(allAudit)
	return &ApprovalDetail{
		Request:           *req,
		AuditTrail:        trail,
		AuditVerification: ver,
	}, nil
}

func (s *PGStore) ListInbox(filter ListInboxFilter) (*InboxResult, error) {
	ctx, cancel := pgContext()
	defer cancel()

	now := s.now().UTC()
	rows, err := s.pool.Query(ctx,
		`SELECT `+requestSelectCols+` FROM approval_requests ORDER BY updated_at DESC, request_id DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := make([]ApprovalRequest, 0)
	for rows.Next() {
		r, err := scanRequestRow(rows)
		if err != nil {
			return nil, err
		}
		EnrichRequestComputedFields(r, now)
		all = append(all, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	ver, err := s.VerifyAuditChain()
	if err != nil {
		return nil, err
	}
	summary := computeInboxSummary(all, strings.TrimSpace(filter.Actor), ver.Verified)
	filtered := make([]ApprovalRequest, 0, len(all))
	for _, r := range all {
		if matchesRequestFilter(r, filter) {
			filtered = append(filtered, r)
		}
	}
	return &InboxResult{
		Requests: filtered,
		Summary:  summary,
		Actor:    strings.TrimSpace(filter.Actor),
	}, nil
}

func (s *PGStore) CheckSLAAndAudit(in CheckSLAAndAuditInput) (*SLAAndAuditReport, error) {
	ctx, cancel := pgContext()
	defer cancel()

	now := s.now().UTC()
	reqFilter := strings.TrimSpace(in.RequestID)
	actor := strings.TrimSpace(in.Actor)
	if actor == "" {
		actor = "sla_monitor"
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	query := `SELECT ` + requestSelectCols + ` FROM approval_requests WHERE status = 'pending'`
	var args []any
	if reqFilter != "" {
		query += ` AND request_id = $1`
		args = append(args, reqFilter)
	}
	query += ` ORDER BY request_id ASC`
	if in.AutoRemind {
		query += ` FOR UPDATE`
	}

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	pending := make([]ApprovalRequest, 0)
	for rows.Next() {
		r, err := scanRequestRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		pending = append(pending, *r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	overdue := make([]SLAOverdueItem, 0)
	reminded := 0
	for i := range pending {
		r := &pending[i]
		EnrichRequestComputedFields(r, now)
		if !r.SLAOverdue || r.CurrentDueAt == nil {
			continue
		}
		st := &r.Stages[r.CurrentStageIndex]
		if in.AutoRemind {
			remAt := now
			st.ReminderCount++
			st.LastRemindedAt = &remAt
			r.UpdatedAt = now
			if _, err := tx.Exec(ctx,
				`UPDATE approval_requests SET stages = $2, updated_at = $3 WHERE request_id = $1`,
				r.RequestID, marshalJSONOrDefault(r.Stages, "[]"), r.UpdatedAt,
			); err != nil {
				return nil, err
			}
			if _, err := s.appendAuditTx(ctx, tx,
				r.RequestID, r.RequestNo, actor, ActionRemind,
				r.CurrentStageIndex, StatusPending, StatusPending,
				strings.Join(r.PendingApprovers, ","),
				"系统自动超时催办",
				map[string]any{
					"stage_id":       st.StageID,
					"reminder_count": st.ReminderCount,
					"auto_remind":    true,
				},
				now,
			); err != nil {
				return nil, err
			}
			reminded++
		}
		overdueMins := int64(now.Sub(*r.CurrentDueAt).Minutes())
		if overdueMins < 1 {
			overdueMins = 1
		}
		overdue = append(overdue, SLAOverdueItem{
			RequestID:        r.RequestID,
			RequestNo:        r.RequestNo,
			Title:            r.Title,
			Applicant:        r.Applicant,
			Category:         r.Category,
			CurrentStageName: st.Name,
			PendingApprovers: append([]string(nil), r.PendingApprovers...),
			DueAt:            *r.CurrentDueAt,
			OverdueMinutes:   overdueMins,
			ReminderCount:    st.ReminderCount,
		})
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	ver, err := s.VerifyAuditChain()
	if err != nil {
		return nil, err
	}
	return &SLAAndAuditReport{
		CheckedAt:         now,
		OverdueCount:      len(overdue),
		RemindedCount:     reminded,
		OverdueItems:      overdue,
		AuditVerification: *ver,
	}, nil
}

func (s *PGStore) VerifyAuditChain() (*AuditVerification, error) {
	ctx, cancel := pgContext()
	defer cancel()
	entries, err := s.loadAllAuditEntries(ctx)
	if err != nil {
		return nil, err
	}
	ver := VerifyAuditChain(entries)
	return &ver, nil
}

func (s *PGStore) PendingCount() int {
	ctx, cancel := pgContext()
	defer cancel()
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM approval_requests WHERE status = 'pending'`).Scan(&n); err != nil {
		return 0
	}
	return n
}

func (s *PGStore) loadAllAuditEntries(ctx context.Context) ([]AuditEntry, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+auditSelectCols+` FROM approval_audit_ledger ORDER BY seq ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]AuditEntry, 0)
	for rows.Next() {
		e, err := scanAuditRow(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (s *PGStore) appendAuditTx(ctx context.Context, tx pgx.Tx, requestID, requestNo, actor, action string, stageIdx int, fromStatus, toStatus, targetUser, comment string, details map[string]any, ts time.Time) (AuditEntry, error) {
	// Serialize hash-chain head updates across concurrent transactions.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, pgAuditChainAdvisoryKey); err != nil {
		return AuditEntry{}, err
	}

	prevHash := AuditGenesisPrevHash
	err := tx.QueryRow(ctx, `SELECT entry_hash FROM approval_audit_ledger ORDER BY seq DESC LIMIT 1`).Scan(&prevHash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return AuditEntry{}, err
	}

	var seq int64
	if err := tx.QueryRow(ctx, `SELECT nextval('approval_audit_seq')`).Scan(&seq); err != nil {
		return AuditEntry{}, err
	}
	entry := AuditEntry{
		Seq:        seq,
		EntryID:    formatAuditEntryID(seq),
		RequestID:  requestID,
		RequestNo:  requestNo,
		Actor:      actor,
		Action:     action,
		StageIndex: stageIdx,
		FromStatus: fromStatus,
		ToStatus:   toStatus,
		TargetUser: targetUser,
		Comment:    comment,
		Details:    canonicalizeJSONMap(details),
		CreatedAt:  ts.UTC().Truncate(time.Microsecond),
		PrevHash:   prevHash,
	}
	entry.EntryHash = ComputeAuditEntryHash(entry)

	_, err = tx.Exec(ctx, `
		INSERT INTO approval_audit_ledger (
			seq, entry_id, request_id, request_no, actor, action, stage_index,
			from_status, to_status, target_user, comment, details, created_at,
			prev_hash, entry_hash
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		entry.Seq, entry.EntryID, entry.RequestID, entry.RequestNo, entry.Actor, entry.Action, entry.StageIndex,
		entry.FromStatus, entry.ToStatus, entry.TargetUser, entry.Comment,
		marshalJSONOrDefault(entry.Details, "{}"), entry.CreatedAt, entry.PrevHash, entry.EntryHash,
	)
	if err != nil {
		return AuditEntry{}, err
	}
	return entry, nil
}
