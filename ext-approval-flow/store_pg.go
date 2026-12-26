package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 10 * time.Second

// PGStore persists templates, requests, and the SHA-256 hash-chained audit ledger
// exclusively inside isolated PostgreSQL 17 schema `app_approval_flow` with PG17 RLS.
type PGStore struct {
	pool            *pgxpool.Pool
	defaultCurrency string
	now             func() time.Time
}

// NewPGStore connects using appstorekit.OpenPool (bounded MaxConns=3, MinConns=0),
// pins `search_path=app_approval_flow`, runs versioned migrations, and seeds built-in templates.
func NewPGStore(ctx context.Context, databaseURL string, cfg StoreConfig) (*PGStore, error) {
	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppApprovalFlowSchemaName)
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

func tenantAuditAdvisoryKey(scope appstorekit.TenantScope) int64 {
	norm := scope.Normalized()
	h := fnv.New64a()
	_, _ = h.Write([]byte("fdbase:approval:audit:" + norm.OrgID + ":" + norm.SpaceID))
	return int64(h.Sum64())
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
	return appstorekit.WithTenantTx(ctx, s.pool, appstorekit.BuiltinTenantScope, func(txCtx context.Context, tx pgx.Tx) error {
		for _, tpl := range BuiltinTemplates(s.now().UTC()) {
			_, err := tx.Exec(txCtx, `
				INSERT INTO approval_templates (
					org_id, space_id, template_id, code, name, category, description, fields, stages,
					allow_self_approve, default_currency, is_builtin, active, version,
					created_by, created_at, updated_at
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
				ON CONFLICT (template_id) DO NOTHING`,
				appstorekit.BuiltinTenantScope.OrgID, appstorekit.BuiltinTenantScope.SpaceID,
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
	})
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
	summary, form_data, attachments, allow_self_approve, idempotency_key, l1_approval_id,
	status, current_stage_index, stages, cc_users, current_due_at, revision,
	created_at, updated_at, completed_at`

func scanRequestRow(row pgx.Row) (*ApprovalRequest, error) {
	var r ApprovalRequest
	var formRaw, attachRaw, stagesRaw, ccRaw []byte
	err := row.Scan(
		&r.RequestID, &r.RequestNo, &r.TemplateID, &r.TemplateCode, &r.TemplateName, &r.Category,
		&r.Title, &r.Applicant, &r.Department, &r.Currency, &r.AmountCents, &r.MarginBps, &r.Urgency,
		&r.Summary, &formRaw, &attachRaw, &r.AllowSelfApprove, &r.IdempotencyKey, &r.L1ApprovalID,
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

func (s *PGStore) ListTemplates(ctx context.Context, activeOnly bool) ([]Template, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out []Template
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		query := `SELECT ` + templateSelectCols + ` FROM approval_templates
			WHERE ((is_builtin = TRUE AND org_id = $1 AND space_id = $2) OR (org_id = $3 AND space_id = $4))`
		if activeOnly {
			query += ` AND active = TRUE`
		}
		query += ` ORDER BY is_builtin DESC, code ASC`
		rows, err := tx.Query(txCtx, query,
			appstorekit.BuiltinTenantScope.OrgID, appstorekit.BuiltinTenantScope.SpaceID,
			scope.OrgID, scope.SpaceID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = make([]Template, 0)
		for rows.Next() {
			t, err := scanTemplateRow(rows)
			if err != nil {
				return err
			}
			out = append(out, *t)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) GetTemplate(ctx context.Context, idOrCode string) (*Template, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out *Template
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		t, err := s.getTemplateTx(txCtx, tx, scope, idOrCode)
		if err != nil {
			return err
		}
		out = t
		return nil
	})
	return out, err
}

type pgQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *PGStore) getTemplateTx(ctx context.Context, q pgQuerier, scope appstorekit.TenantScope, idOrCode string) (*Template, error) {
	key := strings.TrimSpace(idOrCode)
	if key == "" {
		return nil, ErrTemplateNotFound
	}
	t, err := scanTemplateRow(q.QueryRow(ctx,
		`SELECT `+templateSelectCols+` FROM approval_templates
		 WHERE ((org_id = $1 AND space_id = $2) OR (is_builtin = TRUE AND org_id = $3 AND space_id = $4))
		   AND (template_id = $5 OR LOWER(code) = LOWER($5))
		 ORDER BY is_builtin ASC
		 LIMIT 1`,
		scope.OrgID, scope.SpaceID,
		appstorekit.BuiltinTenantScope.OrgID, appstorekit.BuiltinTenantScope.SpaceID,
		key,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTemplateNotFound
	}
	return t, err
}

func (s *PGStore) getTenantTemplateTx(ctx context.Context, q pgQuerier, scope appstorekit.TenantScope, idOrCode string) (*Template, error) {
	key := strings.TrimSpace(idOrCode)
	if key == "" {
		return nil, ErrTemplateNotFound
	}
	t, err := scanTemplateRow(q.QueryRow(ctx,
		`SELECT `+templateSelectCols+` FROM approval_templates
		 WHERE org_id = $1 AND space_id = $2 AND (template_id = $3 OR LOWER(code) = LOWER($3))
		 LIMIT 1`,
		scope.OrgID, scope.SpaceID, key,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTemplateNotFound
	}
	return t, err
}

func (s *PGStore) UpsertTemplate(ctx context.Context, in UpsertTemplateInput, actor string) (*Template, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var result *Template
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var existing *Template
		if id := strings.TrimSpace(in.TemplateID); id != "" {
			if t, err := s.getTemplateTx(txCtx, tx, scope, id); err == nil {
				if t.IsBuiltin {
					return fmt.Errorf("%w: built-in template %s is read-only", ErrForbidden, id)
				}
				existing = t
			} else if !errors.Is(err, ErrTemplateNotFound) {
				return err
			}
		}
		if existing == nil && strings.TrimSpace(in.Code) != "" {
			if t, err := s.getTenantTemplateTx(txCtx, tx, scope, in.Code); err == nil {
				existing = t
			} else if !errors.Is(err, ErrTemplateNotFound) {
				return err
			}
		}

		tpl, err := ValidateAndNormalizeTemplate(in, actor, s.now().UTC(), existing)
		if err != nil {
			return err
		}

		_, err = tx.Exec(txCtx, `
			INSERT INTO approval_templates (
				org_id, space_id, template_id, code, name, category, description, fields, stages,
				allow_self_approve, default_currency, is_builtin, active, version,
				created_by, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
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
				updated_at = EXCLUDED.updated_at
			WHERE approval_templates.org_id = EXCLUDED.org_id
			  AND approval_templates.space_id = EXCLUDED.space_id`,
			scope.OrgID, scope.SpaceID,
			tpl.TemplateID, tpl.Code, tpl.Name, tpl.Category, tpl.Description,
			marshalJSONOrDefault(tpl.Fields, "[]"),
			marshalJSONOrDefault(tpl.Stages, "[]"),
			tpl.AllowSelfApprove, tpl.DefaultCurrency, false, tpl.Active,
			tpl.Version, tpl.CreatedBy, tpl.CreatedAt.UTC(), tpl.UpdatedAt.UTC(),
		)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return fmt.Errorf("%w: duplicate template code %q", ErrInvalidInput, tpl.Code)
			}
			return err
		}
		result = tpl
		return nil
	})
	return result, err
}

func (s *PGStore) Submit(ctx context.Context, in SubmitApprovalInput, actor string) (*ApprovalRequest, bool, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, false, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	now := s.now().UTC()
	idemKey := strings.TrimSpace(in.IdempotencyKey)

	var (
		result *ApprovalRequest
		dedup  bool
	)
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			existing, err := scanRequestRow(tx.QueryRow(txCtx,
				`SELECT `+requestSelectCols+` FROM approval_requests
				 WHERE org_id = $1 AND space_id = $2 AND idempotency_key = $3`,
				scope.OrgID, scope.SpaceID, idemKey,
			))
			if err == nil {
				EnrichRequestComputedFields(existing, now)
				result = existing
				dedup = true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		tplKey := strings.TrimSpace(in.TemplateID)
		if tplKey == "" {
			tplKey = strings.TrimSpace(in.TemplateCode)
		}
		tpl, err := s.getTemplateTx(txCtx, tx, scope, tplKey)
		if err != nil {
			return err
		}
		if !tpl.Active {
			return fmt.Errorf("%w: template %s is inactive", ErrInvalidInput, tpl.Code)
		}

		title := strings.TrimSpace(in.Title)
		if title == "" {
			return fmt.Errorf("%w: title is required", ErrInvalidInput)
		}
		if in.AmountCents < 0 {
			return fmt.Errorf("%w: amount_cents cannot be negative", ErrInvalidInput)
		}
		applicant := strings.TrimSpace(in.Applicant)
		if applicant == "" {
			applicant = strings.TrimSpace(actor)
		}
		if applicant == "" {
			return fmt.Errorf("%w: applicant is required", ErrInvalidInput)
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
			return err
		}

		var seq int64
		if err := tx.QueryRow(txCtx, `SELECT nextval('approval_request_seq')`).Scan(&seq); err != nil {
			return err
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

		_, err = tx.Exec(txCtx, `
			INSERT INTO approval_requests (
				org_id, space_id, request_id, request_no, template_id, template_code, template_name, category,
				title, applicant, department, currency, amount_cents, margin_bps, urgency,
				summary, form_data, attachments, allow_self_approve, idempotency_key, l1_approval_id,
				status, current_stage_index, stages, cc_users, current_due_at, revision,
				created_at, updated_at, completed_at
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,
				$22,$23,$24,$25,$26,$27,$28,$29,$30
			)`,
			scope.OrgID, scope.SpaceID,
			req.RequestID, req.RequestNo, req.TemplateID, req.TemplateCode, req.TemplateName, req.Category,
			req.Title, req.Applicant, req.Department, req.Currency, req.AmountCents, req.MarginBps, req.Urgency,
			req.Summary, marshalJSONOrDefault(req.FormData, "{}"), marshalJSONOrDefault(req.Attachments, "[]"),
			req.AllowSelfApprove, req.IdempotencyKey, req.L1ApprovalID,
			req.Status, req.CurrentStageIndex, marshalJSONOrDefault(req.Stages, "[]"), marshalJSONOrDefault(req.CCUsers, "[]"),
			req.CurrentDueAt, req.Revision, req.CreatedAt, req.UpdatedAt, req.CompletedAt,
		)
		if err != nil {
			return err
		}

		details := map[string]any{
			"template_id":  tpl.TemplateID,
			"amount_cents": req.AmountCents,
			"stage_count":  len(req.Stages),
		}
		if req.MarginBps != nil {
			details["margin_bps"] = *req.MarginBps
		}
		if _, err := s.appendAuditTx(txCtx, tx, scope, req.RequestID, req.RequestNo, applicant, ActionSubmit, 0, "", StatusPending, "", req.Summary, details, now); err != nil {
			return err
		}
		result = &req
		return nil
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && idemKey != "" {
			var existing *ApprovalRequest
			getErr := appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
				r, err := scanRequestRow(tx.QueryRow(txCtx,
					`SELECT `+requestSelectCols+` FROM approval_requests
					 WHERE org_id = $1 AND space_id = $2 AND idempotency_key = $3`,
					scope.OrgID, scope.SpaceID, idemKey,
				))
				if err != nil {
					return err
				}
				existing = r
				return nil
			})
			if getErr == nil && existing != nil {
				EnrichRequestComputedFields(existing, now)
				return existing, true, nil
			}
		}
		return nil, false, err
	}
	return result, dedup, nil
}

func (s *PGStore) Decide(ctx context.Context, in DecideApprovalInput, actor string) (*ApprovalRequest, *AuditEntry, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var (
		outReq   *ApprovalRequest
		outEntry AuditEntry
	)
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		req, err := scanRequestRow(tx.QueryRow(txCtx,
			`SELECT `+requestSelectCols+` FROM approval_requests
			 WHERE org_id = $1 AND space_id = $2 AND request_id = $3 FOR UPDATE`,
			scope.OrgID, scope.SpaceID, strings.TrimSpace(in.RequestID),
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRequestNotFound
		}
		if err != nil {
			return err
		}

		var tplPtr *Template
		if t, err := s.getTemplateTx(txCtx, tx, scope, req.TemplateID); err == nil {
			tplPtr = t
		}

		actUser := strings.TrimSpace(in.Actor)
		if actUser == "" {
			actUser = strings.TrimSpace(actor)
		}
		now := s.now().UTC()
		fromStatus, stageIdx, targetUser, details, err := ApplyDecision(req, tplPtr, in, actUser, now)
		if err != nil {
			return err
		}

		_, err = tx.Exec(txCtx, `
			UPDATE approval_requests SET
				title = $4,
				department = $5,
				amount_cents = $6,
				margin_bps = $7,
				urgency = $8,
				summary = $9,
				form_data = $10,
				attachments = $11,
				status = $12,
				current_stage_index = $13,
				stages = $14,
				cc_users = $15,
				current_due_at = $16,
				revision = $17,
				updated_at = $18,
				completed_at = $19
			WHERE org_id = $1 AND space_id = $2 AND request_id = $3`,
			scope.OrgID, scope.SpaceID, req.RequestID,
			req.Title, req.Department, req.AmountCents, req.MarginBps, req.Urgency,
			req.Summary, marshalJSONOrDefault(req.FormData, "{}"), marshalJSONOrDefault(req.Attachments, "[]"),
			req.Status, req.CurrentStageIndex, marshalJSONOrDefault(req.Stages, "[]"), marshalJSONOrDefault(req.CCUsers, "[]"),
			req.CurrentDueAt, req.Revision, req.UpdatedAt, req.CompletedAt,
		)
		if err != nil {
			return err
		}

		entry, err := s.appendAuditTx(txCtx, tx, scope,
			req.RequestID, req.RequestNo, actUser,
			strings.ToLower(strings.TrimSpace(in.Action)),
			stageIdx, fromStatus, req.Status, targetUser,
			strings.TrimSpace(in.Comment), details, now,
		)
		if err != nil {
			return err
		}
		outReq = req
		outEntry = entry
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return outReq, &outEntry, nil
}

func (s *PGStore) SetL1ApprovalID(ctx context.Context, requestID, l1ApprovalID string) error {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()
	return appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(txCtx, `
			UPDATE approval_requests
			SET l1_approval_id = $4, updated_at = $5
			WHERE org_id = $1 AND space_id = $2 AND request_id = $3`,
			scope.OrgID, scope.SpaceID, strings.TrimSpace(requestID), strings.TrimSpace(l1ApprovalID), s.now().UTC(),
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrRequestNotFound
		}
		return nil
	})
}

func (s *PGStore) GetRequestByL1ApprovalID(ctx context.Context, l1ApprovalID string) (*ApprovalRequest, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out *ApprovalRequest
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		req, err := scanRequestRow(tx.QueryRow(txCtx,
			`SELECT `+requestSelectCols+` FROM approval_requests
			 WHERE org_id = $1 AND space_id = $2 AND l1_approval_id = $3 LIMIT 1`,
			scope.OrgID, scope.SpaceID, strings.TrimSpace(l1ApprovalID),
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRequestNotFound
		}
		if err != nil {
			return err
		}
		EnrichRequestComputedFields(req, s.now().UTC())
		out = req
		return nil
	})
	return out, err
}

func (s *PGStore) GetDetail(ctx context.Context, requestID string) (*ApprovalDetail, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out *ApprovalDetail
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		req, err := scanRequestRow(tx.QueryRow(txCtx,
			`SELECT `+requestSelectCols+` FROM approval_requests
			 WHERE org_id = $1 AND space_id = $2 AND request_id = $3`,
			scope.OrgID, scope.SpaceID, strings.TrimSpace(requestID),
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRequestNotFound
		}
		if err != nil {
			return err
		}
		EnrichRequestComputedFields(req, s.now().UTC())

		// Indexed per-request audit trail query (replaces O(N) full-table scan).
		trail, err := s.loadRequestAuditEntriesTx(txCtx, tx, scope, req.RequestID)
		if err != nil {
			return err
		}
		headVer, err := s.verifyAuditHeadTx(txCtx, tx, scope)
		if err != nil {
			return err
		}
		ver := verifyTrailWithHeadCheckpoint(trail, headVer)
		out = &ApprovalDetail{
			Request:           *req,
			AuditTrail:        trail,
			AuditVerification: ver,
		}
		return nil
	})
	return out, err
}

func (s *PGStore) ListAuditEntries(ctx context.Context, requestID string) ([]AuditEntry, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var out []AuditEntry
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		if rid := strings.TrimSpace(requestID); rid != "" {
			entries, err := s.loadRequestAuditEntriesTx(txCtx, tx, scope, rid)
			if err != nil {
				return err
			}
			out = entries
			return nil
		}
		entries, err := s.loadTenantAuditEntriesTx(txCtx, tx, scope)
		if err != nil {
			return err
		}
		out = entries
		return nil
	})
	return out, err
}

func (s *PGStore) ListInbox(ctx context.Context, filter ListInboxFilter) (*InboxResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	now := s.now().UTC()
	var out *InboxResult
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx,
			`SELECT `+requestSelectCols+` FROM approval_requests
			 WHERE org_id = $1 AND space_id = $2
			 ORDER BY updated_at DESC, request_id DESC`,
			scope.OrgID, scope.SpaceID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		all := make([]ApprovalRequest, 0)
		for rows.Next() {
			r, err := scanRequestRow(rows)
			if err != nil {
				return err
			}
			EnrichRequestComputedFields(r, now)
			all = append(all, *r)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// O(1) head-hash checkpoint instead of full-table audit scan on every inbox read.
		headVer, err := s.verifyAuditHeadTx(txCtx, tx, scope)
		if err != nil {
			return err
		}
		summary := computeInboxSummary(all, strings.TrimSpace(filter.Actor), headVer.Verified)
		filtered := make([]ApprovalRequest, 0, len(all))
		for _, r := range all {
			if matchesRequestFilter(r, filter) {
				filtered = append(filtered, r)
			}
		}
		out = &InboxResult{
			Requests: filtered,
			Summary:  summary,
			Actor:    strings.TrimSpace(filter.Actor),
		}
		return nil
	})
	return out, err
}

func (s *PGStore) CheckSLAAndAudit(ctx context.Context, in CheckSLAAndAuditInput) (*SLAAndAuditReport, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	now := s.now().UTC()
	reqFilter := strings.TrimSpace(in.RequestID)
	actor := strings.TrimSpace(in.Actor)
	if actor == "" {
		actor = "sla_monitor"
	}

	var report *SLAAndAuditReport
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		query := `SELECT ` + requestSelectCols + ` FROM approval_requests WHERE org_id = $1 AND space_id = $2 AND status = 'pending'`
		args := []any{scope.OrgID, scope.SpaceID}
		if reqFilter != "" {
			query += ` AND request_id = $3`
			args = append(args, reqFilter)
		}
		query += ` ORDER BY request_id ASC`
		if in.AutoRemind {
			query += ` FOR UPDATE`
		}

		rows, err := tx.Query(txCtx, query, args...)
		if err != nil {
			return err
		}
		pending := make([]ApprovalRequest, 0)
		for rows.Next() {
			r, err := scanRequestRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			pending = append(pending, *r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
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
				if _, err := tx.Exec(txCtx,
					`UPDATE approval_requests SET stages = $4, updated_at = $5
					 WHERE org_id = $1 AND space_id = $2 AND request_id = $3`,
					scope.OrgID, scope.SpaceID, r.RequestID, marshalJSONOrDefault(r.Stages, "[]"), r.UpdatedAt,
				); err != nil {
					return err
				}
				if _, err := s.appendAuditTx(txCtx, tx, scope,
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
					return err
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

		entries, err := s.loadTenantAuditEntriesTx(txCtx, tx, scope)
		if err != nil {
			return err
		}
		ver := VerifyAuditChain(entries)
		report = &SLAAndAuditReport{
			CheckedAt:         now,
			OverdueCount:      len(overdue),
			RemindedCount:     reminded,
			OverdueItems:      overdue,
			AuditVerification: ver,
		}
		return nil
	})
	return report, err
}

func (s *PGStore) VerifyAuditChain(ctx context.Context) (*AuditVerification, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var ver AuditVerification
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		entries, err := s.loadTenantAuditEntriesTx(txCtx, tx, scope)
		if err != nil {
			return err
		}
		ver = VerifyAuditChain(entries)
		return nil
	})
	return &ver, err
}

func (s *PGStore) PendingCount() int {
	ctx, cancel := pgContext(context.Background())
	defer cancel()
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM approval_requests WHERE status = 'pending'`).Scan(&n); err != nil {
		return 0
	}
	return n
}

// loadRequestAuditEntriesTx fetches audit entries strictly for one request inside a tenant using the composite index.
func (s *PGStore) loadRequestAuditEntriesTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, requestID string) ([]AuditEntry, error) {
	rows, err := tx.Query(ctx,
		`SELECT `+auditSelectCols+` FROM approval_audit_ledger
		 WHERE org_id = $1 AND space_id = $2 AND request_id = $3
		 ORDER BY seq ASC`,
		scope.OrgID, scope.SpaceID, strings.TrimSpace(requestID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]AuditEntry, 0, 8)
	for rows.Next() {
		e, err := scanAuditRow(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// loadTenantAuditEntriesTx loads tenant-scoped audit entries for explicit full-chain verification.
func (s *PGStore) loadTenantAuditEntriesTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) ([]AuditEntry, error) {
	rows, err := tx.Query(ctx,
		`SELECT `+auditSelectCols+` FROM approval_audit_ledger
		 WHERE org_id = $1 AND space_id = $2
		 ORDER BY seq ASC`,
		scope.OrgID, scope.SpaceID,
	)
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

// verifyAuditHeadTx performs an O(1) indexed head-hash checkpoint lookup scoped by (org_id, space_id).
func (s *PGStore) verifyAuditHeadTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) (AuditVerification, error) {
	head, err := scanAuditRow(tx.QueryRow(ctx,
		`SELECT `+auditSelectCols+` FROM approval_audit_ledger
		 WHERE org_id = $1 AND space_id = $2
		 ORDER BY seq DESC LIMIT 1`,
		scope.OrgID, scope.SpaceID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return AuditVerification{
			Verified:       true,
			TotalEntries:   0,
			CheckedEntries: 0,
			HeadHash:       AuditGenesisPrevHash,
			Message:        "审计链为空，状态正常",
		}, nil
	}
	if err != nil {
		return AuditVerification{}, err
	}
	recomputed := ComputeAuditEntryHash(head)
	if recomputed != head.EntryHash {
		return AuditVerification{
			Verified:       false,
			TotalEntries:   1,
			CheckedEntries: 1,
			BrokenAtSeq:    head.Seq,
			ExpectedHash:   recomputed,
			ActualHash:     head.EntryHash,
			HeadHash:       head.EntryHash,
			Message:        fmt.Sprintf("审计链头节点 #%d 检测到内容篡改", head.Seq),
		}, nil
	}
	return AuditVerification{
		Verified:       true,
		TotalEntries:   1,
		CheckedEntries: 1,
		HeadHash:       head.EntryHash,
		Message:        "O(1) 审计链头哈希校验通过",
	}, nil
}

func verifyTrailWithHeadCheckpoint(trail []AuditEntry, headVer AuditVerification) AuditVerification {
	if !headVer.Verified {
		return headVer
	}
	for i, e := range trail {
		recomputed := ComputeAuditEntryHash(e)
		if recomputed != e.EntryHash {
			return AuditVerification{
				Verified:       false,
				TotalEntries:   len(trail),
				CheckedEntries: i,
				BrokenAtSeq:    e.Seq,
				ExpectedHash:   recomputed,
				ActualHash:     e.EntryHash,
				HeadHash:       headVer.HeadHash,
				Message:        fmt.Sprintf("审批单审计记录 #%d 检测到内容篡改", e.Seq),
			}
		}
	}
	out := headVer
	out.CheckedEntries = len(trail)
	if len(trail) > out.TotalEntries {
		out.TotalEntries = len(trail)
	}
	out.Message = fmt.Sprintf("审批单 %d 条审计记录及链头哈希校验通过", len(trail))
	return out
}

func (s *PGStore) appendAuditTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, requestID, requestNo, actor, action string, stageIdx int, fromStatus, toStatus, targetUser, comment string, details map[string]any, ts time.Time) (AuditEntry, error) {
	// Serialize per-tenant hash-chain head updates across concurrent transactions.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tenantAuditAdvisoryKey(scope)); err != nil {
		return AuditEntry{}, err
	}

	// O(1) indexed head-hash checkpoint lookup scoped by (org_id, space_id).
	prevHash := AuditGenesisPrevHash
	err := tx.QueryRow(ctx,
		`SELECT entry_hash FROM approval_audit_ledger
		 WHERE org_id = $1 AND space_id = $2
		 ORDER BY seq DESC LIMIT 1`,
		scope.OrgID, scope.SpaceID,
	).Scan(&prevHash)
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
			org_id, space_id, seq, entry_id, request_id, request_no, actor, action, stage_index,
			from_status, to_status, target_user, comment, details, created_at,
			prev_hash, entry_hash
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		scope.OrgID, scope.SpaceID,
		entry.Seq, entry.EntryID, entry.RequestID, entry.RequestNo, entry.Actor, entry.Action, entry.StageIndex,
		entry.FromStatus, entry.ToStatus, entry.TargetUser, entry.Comment,
		marshalJSONOrDefault(entry.Details, "{}"), entry.CreatedAt, entry.PrevHash, entry.EntryHash,
	)
	if err != nil {
		return AuditEntry{}, err
	}
	return entry, nil
}
