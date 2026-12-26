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

// PGStore persists all exam suites, runs, and certification records inside isolated PG17
// schema `app_ai_exam_bench` with Row-Level Security (RLS) + explicit (org_id, space_id) predicates.
type PGStore struct {
	pool *pgxpool.Pool
	cfg  StoreConfig
}

var _ ExamStorage = (*PGStore)(nil)

// NewPGStore connects using appstorekit.OpenPool (MaxConns=3, MinConns=0, search_path=app_ai_exam_bench),
// applies idempotent embedded migrations, and seeds shared read-only built-in starter exam packs.
func NewPGStore(ctx context.Context, databaseURL string, cfg StoreConfig) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, appstorekit.ErrDatabaseURLRequired
	}
	pool, err := appstorekit.OpenPool(ctx, dsn, AppExamBenchSchemaName)
	if err != nil {
		return nil, fmt.Errorf("ext-ai-exam-bench: open pg17 pool: %w", err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	st := &PGStore{
		pool: pool,
		cfg:  normalizeStoreConfig(cfg),
	}
	if err := st.seedBuiltinSuites(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return st, nil
}

func (s *PGStore) Mode() string { return StorageModePG17 }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func (s *PGStore) withTenantTx(ctx context.Context, fn func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error) error {
	tenant, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	return appstorekit.WithTenantTx(opCtx, s.pool, tenant, func(txCtx context.Context, tx pgx.Tx) error {
		return fn(txCtx, tx, tenant)
	})
}

func (s *PGStore) seedBuiltinSuites(ctx context.Context) error {
	tenant := appstorekit.BuiltinTenantScope
	return appstorekit.WithTenantTx(ctx, s.pool, tenant, func(txCtx context.Context, tx pgx.Tx) error {
		for _, suite := range BuiltinStarterSuites(s.cfg.Now()) {
			casesJSON := marshalJSONOrDefault(suite.Cases, "[]")
			_, err := tx.Exec(txCtx, `
				INSERT INTO exam_suites (
					id, org_id, space_id, slug, name, description, target_role, pass_threshold_bps,
					is_builtin, cases, created_by, created_at, updated_at
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
				ON CONFLICT (org_id, space_id, slug) DO NOTHING`,
				suite.ID, tenant.OrgID, tenant.SpaceID, suite.Slug, suite.Name, suite.Description, suite.TargetRole,
				suite.PassThresholdBps, true, casesJSON, suite.CreatedBy, suite.CreatedAt, suite.UpdatedAt,
			)
			if err != nil {
				return fmt.Errorf("seed builtin exam suite %s: %w", suite.Slug, err)
			}
		}
		return nil
	})
}

func (s *PGStore) Stats() (suites, runs, passed, blocked, hold int) {
	// Under FORCE ROW LEVEL SECURITY, unscoped healthz queries intentionally return 0
	// rather than leaking cross-tenant aggregate row counts.
	return 0, 0, 0, 0, 0
}

func (s *PGStore) UpsertSuite(ctx context.Context, in UpsertSuiteInput) (*ExamSuite, error) {
	now := s.cfg.Now().UTC()
	threshold := in.PassThresholdBps
	if threshold <= 0 {
		threshold = s.cfg.DefaultPassThresholdBps
	}
	candidate := &ExamSuite{
		ID:               strings.TrimSpace(in.ID),
		Slug:             strings.TrimSpace(in.Slug),
		Name:             strings.TrimSpace(in.Name),
		Description:      strings.TrimSpace(in.Description),
		TargetRole:       strings.TrimSpace(in.TargetRole),
		PassThresholdBps: threshold,
		Cases:            in.Cases,
		CreatedBy:        fallbackStr(in.CreatedBy, "default"),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := ValidateSuite(candidate); err != nil {
		return nil, err
	}

	var saved *ExamSuite
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		var existing *ExamSuite
		if candidate.ID != "" {
			existing, _ = s.getTenantOwnedSuiteTx(txCtx, tx, tenant, candidate.ID)
		}
		if existing == nil {
			existing, _ = s.getTenantOwnedSuiteTx(txCtx, tx, tenant, candidate.Slug)
		}

		casesJSON := marshalJSONOrDefault(candidate.Cases, "[]")
		if existing != nil {
			candidate.ID = existing.ID
			candidate.IsBuiltin = false
			candidate.CreatedAt = existing.CreatedAt
			candidate.CreatedBy = existing.CreatedBy
			_, err := tx.Exec(txCtx, `
				UPDATE exam_suites
				SET slug=$4, name=$5, description=$6, target_role=$7,
				    pass_threshold_bps=$8, cases=$9, updated_at=$10
				WHERE org_id=$1 AND space_id=$2 AND id=$3`,
				tenant.OrgID, tenant.SpaceID, candidate.ID, candidate.Slug, candidate.Name, candidate.Description,
				candidate.TargetRole, candidate.PassThresholdBps, casesJSON, candidate.UpdatedAt,
			)
			if err != nil {
				if isPGUniqueViolation(err) {
					return fmt.Errorf("%w: suite slug %q already exists", ErrInvalidInput, candidate.Slug)
				}
				return fmt.Errorf("update exam_suite %s: %w", candidate.ID, err)
			}
			saved = cloneSuite(candidate)
			return nil
		}

		if candidate.ID == "" {
			var seq int64
			if err := tx.QueryRow(txCtx, `SELECT nextval('exam_suite_seq')`).Scan(&seq); err != nil {
				return fmt.Errorf("nextval exam_suite_seq: %w", err)
			}
			candidate.ID = fmt.Sprintf("suite_%06d", seq)
		}
		candidate.IsBuiltin = false

		_, err := tx.Exec(txCtx, `
			INSERT INTO exam_suites (
				id, org_id, space_id, slug, name, description, target_role, pass_threshold_bps,
				is_builtin, cases, created_by, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
			candidate.ID, tenant.OrgID, tenant.SpaceID, candidate.Slug, candidate.Name, candidate.Description,
			candidate.TargetRole, candidate.PassThresholdBps, false,
			casesJSON, candidate.CreatedBy, candidate.CreatedAt, candidate.UpdatedAt,
		)
		if err != nil {
			if isPGUniqueViolation(err) {
				return fmt.Errorf("%w: suite slug %q already exists", ErrInvalidInput, candidate.Slug)
			}
			return fmt.Errorf("insert exam_suite: %w", err)
		}
		saved = cloneSuite(candidate)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return saved, nil
}

func (s *PGStore) GetSuite(ctx context.Context, idOrSlug string) (*ExamSuite, error) {
	var out *ExamSuite
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		var err error
		out, err = s.getSuiteTx(txCtx, tx, tenant, idOrSlug)
		return err
	})
	return out, err
}

func (s *PGStore) getTenantOwnedSuiteTx(ctx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope, idOrSlug string) (*ExamSuite, error) {
	key := strings.TrimSpace(idOrSlug)
	if key == "" {
		return nil, ErrSuiteNotFound
	}
	row := tx.QueryRow(ctx, `
		SELECT id, slug, name, description, target_role, pass_threshold_bps,
		       is_builtin, cases, created_by, created_at, updated_at
		FROM exam_suites
		WHERE org_id = $1 AND space_id = $2 AND (id = $3 OR slug = $3)
		LIMIT 1`, tenant.OrgID, tenant.SpaceID, key)
	return scanSuiteRow(row)
}

func (s *PGStore) getSuiteTx(ctx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope, idOrSlug string) (*ExamSuite, error) {
	key := strings.TrimSpace(idOrSlug)
	if key == "" {
		return nil, ErrSuiteNotFound
	}
	row := tx.QueryRow(ctx, `
		SELECT id, slug, name, description, target_role, pass_threshold_bps,
		       is_builtin, cases, created_by, created_at, updated_at
		FROM exam_suites
		WHERE ((org_id = $1 AND space_id = $2) OR (org_id = $3 AND space_id = $4))
		  AND (id = $5 OR slug = $5)
		ORDER BY CASE WHEN org_id = $1 AND space_id = $2 THEN 0 ELSE 1 END ASC
		LIMIT 1`,
		tenant.OrgID, tenant.SpaceID,
		appstorekit.BuiltinTenantScope.OrgID, appstorekit.BuiltinTenantScope.SpaceID,
		key,
	)
	return scanSuiteRow(row)
}

func (s *PGStore) ListSuites(ctx context.Context) ([]*ExamSuite, error) {
	var out []*ExamSuite
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, slug, name, description, target_role, pass_threshold_bps,
			       is_builtin, cases, created_by, created_at, updated_at
			FROM exam_suites
			WHERE (org_id = $1 AND space_id = $2)
			   OR (org_id = $3 AND space_id = $4)
			ORDER BY is_builtin DESC, updated_at DESC, id ASC`,
			tenant.OrgID, tenant.SpaceID,
			appstorekit.BuiltinTenantScope.OrgID, appstorekit.BuiltinTenantScope.SpaceID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = make([]*ExamSuite, 0)
		for rows.Next() {
			suite, err := scanSuiteRow(rows)
			if err != nil {
				return err
			}
			out = append(out, suite)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) RunExam(ctx context.Context, in RunExamInput) (*RunExamOutput, error) {
	in.SuiteID = strings.TrimSpace(in.SuiteID)
	in.CandidateName = strings.TrimSpace(in.CandidateName)
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	if in.SuiteID == "" {
		return nil, fmt.Errorf("%w: suite_id is required", ErrInvalidInput)
	}
	if in.CandidateName == "" {
		return nil, fmt.Errorf("%w: candidate_name is required", ErrInvalidInput)
	}

	var out *RunExamOutput
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		if in.IdempotencyKey != "" {
			if existing, err := s.getRunByIdempotencyKeyTx(txCtx, tx, tenant, in.IdempotencyKey); err == nil && existing != nil {
				out = &RunExamOutput{Run: existing, Idempotent: true}
				return nil
			}
		}

		suite, err := s.getSuiteTx(txCtx, tx, tenant, in.SuiteID)
		if err != nil {
			return err
		}

		if len(in.Responses) == 0 && strings.TrimSpace(in.DemoMode) != "" {
			in.Responses = BuildDemoResponses(suite, in.DemoMode)
		}
		if len(in.Responses) == 0 {
			return fmt.Errorf("%w: responses or demo_mode is required", ErrInvalidInput)
		}

		var seq int64
		if err := tx.QueryRow(txCtx, `SELECT nextval('exam_run_seq')`).Scan(&seq); err != nil {
			return fmt.Errorf("nextval exam_run_seq: %w", err)
		}
		runID := fmt.Sprintf("run_%06d", seq)
		run, err := GradeExam(suite, in, runID, s.cfg.Now())
		if err != nil {
			return err
		}

		_, err = tx.Exec(txCtx, `
			INSERT INTO exam_runs (
				id, org_id, space_id, suite_id, suite_name, candidate_name, candidate_version, model_name, prompt_version, kb_version,
				pass_threshold_bps, total_cases, passed_cases, failed_cases, redline_total, redline_failed,
				weighted_score_bps, avg_latency_ms, max_latency_ms, verdict, verdict_label_zh,
				category_scores, case_results, report_markdown, operator, notes, idempotency_key, created_at
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,
				$11,$12,$13,$14,$15,$16,
				$17,$18,$19,$20,$21,
				$22,$23,$24,$25,$26,$27,$28
			)`,
			run.ID, tenant.OrgID, tenant.SpaceID, run.SuiteID, run.SuiteName, run.CandidateName, run.CandidateVersion, run.ModelName, run.PromptVersion, run.KBVersion,
			run.PassThresholdBps, run.TotalCases, run.PassedCases, run.FailedCases, run.RedlineTotal, run.RedlineFailed,
			run.WeightedScoreBps, run.AvgLatencyMs, run.MaxLatencyMs, run.Verdict, run.VerdictLabelZH,
			marshalJSONOrDefault(run.CategoryScores, "[]"), marshalJSONOrDefault(run.CaseResults, "[]"),
			run.ReportMarkdown, run.Operator, run.Notes, run.IdempotencyKey, run.CreatedAt,
		)
		if err != nil {
			return fmt.Errorf("insert exam_run: %w", err)
		}
		out = &RunExamOutput{Run: cloneRun(run), Idempotent: false}
		return nil
	})
	if err != nil {
		if in.IdempotencyKey != "" && isPGUniqueViolation(err) {
			var existing *ExamRun
			_ = s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
				var err2 error
				existing, err2 = s.getRunByIdempotencyKeyTx(txCtx, tx, tenant, in.IdempotencyKey)
				return err2
			})
			if existing != nil {
				return &RunExamOutput{Run: existing, Idempotent: true}, nil
			}
		}
		return nil, err
	}
	return out, nil
}

func (s *PGStore) GetRun(ctx context.Context, runID string) (*ExamRun, error) {
	var out *ExamRun
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		var err error
		out, err = s.getRunTx(txCtx, tx, tenant, runID)
		return err
	})
	return out, err
}

const runSelectCols = `
	id, suite_id, suite_name, candidate_name, candidate_version, model_name, prompt_version, kb_version,
	pass_threshold_bps, total_cases, passed_cases, failed_cases, redline_total, redline_failed,
	weighted_score_bps, avg_latency_ms, max_latency_ms, verdict, verdict_label_zh,
	category_scores, case_results, report_markdown, operator, notes, idempotency_key, created_at`

func (s *PGStore) getRunTx(ctx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope, runID string) (*ExamRun, error) {
	key := strings.TrimSpace(runID)
	if key == "" {
		return nil, ErrRunNotFound
	}
	row := tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM exam_runs WHERE org_id = $1 AND space_id = $2 AND id = $3`,
		tenant.OrgID, tenant.SpaceID, key)
	return scanRunRow(row)
}

func (s *PGStore) getRunByIdempotencyKeyTx(ctx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope, key string) (*ExamRun, error) {
	row := tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM exam_runs WHERE org_id = $1 AND space_id = $2 AND idempotency_key = $3`,
		tenant.OrgID, tenant.SpaceID, key)
	return scanRunRow(row)
}

func (s *PGStore) ListRuns(ctx context.Context, in ListRunsInput) (*ListRunsOutput, error) {
	out := &ListRunsOutput{Runs: []*ExamRun{}}
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		suiteFilter := strings.TrimSpace(in.SuiteID)
		if suiteFilter != "" {
			if suite, err := s.getSuiteTx(txCtx, tx, tenant, suiteFilter); err == nil && suite != nil {
				suiteFilter = suite.ID
			}
		}
		verdictFilter := strings.ToUpper(strings.TrimSpace(in.Verdict))
		if verdictFilter == "ALL" {
			verdictFilter = ""
		}
		candFilter := strings.TrimSpace(in.CandidateName)

		conds := []string{"org_id = $1", "space_id = $2"}
		args := []any{tenant.OrgID, tenant.SpaceID}
		addCond := func(sqlExpr string, val any) {
			args = append(args, val)
			conds = append(conds, fmt.Sprintf(sqlExpr, len(args)))
		}
		if suiteFilter != "" {
			addCond("suite_id = $%d", suiteFilter)
		}
		if verdictFilter != "" {
			addCond("verdict = $%d", verdictFilter)
		}
		if candFilter != "" {
			addCond("LOWER(candidate_name) LIKE '%%' || LOWER($%d) || '%%'", candFilter)
		}
		whereSQL := " WHERE " + strings.Join(conds, " AND ")

		if err := tx.QueryRow(txCtx, `
			SELECT
				COUNT(*),
				COUNT(*) FILTER (WHERE verdict = 'PASS_CERTIFIED'),
				COUNT(*) FILTER (WHERE verdict = 'BLOCKED_REDLINE'),
				COUNT(*) FILTER (WHERE verdict = 'HOLD_SCORE')
			FROM exam_runs`+whereSQL, args...).Scan(&out.Total, &out.Passed, &out.Blocked, &out.Hold); err != nil {
			return err
		}

		limit := in.Limit
		if limit <= 0 || limit > 200 {
			limit = 50
		}
		offset := in.Offset
		if offset < 0 {
			offset = 0
		}
		queryArgs := append(append([]any(nil), args...), limit, offset)
		rows, err := tx.Query(txCtx,
			fmt.Sprintf(`SELECT %s FROM exam_runs%s ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d`,
				runSelectCols, whereSQL, len(args)+1, len(args)+2), queryArgs...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRunRow(rows)
			if err != nil {
				return err
			}
			out.Runs = append(out.Runs, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PGStore) CompareRuns(ctx context.Context, in CompareRunsInput) (*RunComparison, error) {
	var cmp *RunComparison
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		base, err := s.getRunTx(txCtx, tx, tenant, in.BaselineRunID)
		if err != nil {
			return fmt.Errorf("baseline %w", err)
		}
		cand, err := s.getRunTx(txCtx, tx, tenant, in.CandidateRunID)
		if err != nil {
			return fmt.Errorf("candidate %w", err)
		}
		cmp, err = CompareExamRuns(base, cand)
		return err
	})
	return cmp, err
}

func (s *PGStore) CertifyGate(ctx context.Context, in CertifyGateInput) (*CertificationRecord, error) {
	var saved *CertificationRecord
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		run, err := s.getRunTx(txCtx, tx, tenant, in.RunID)
		if err != nil {
			return err
		}
		var baseline *ExamRun
		if strings.TrimSpace(in.BaselineRunID) != "" {
			baseline, err = s.getRunTx(txCtx, tx, tenant, in.BaselineRunID)
			if err != nil {
				return fmt.Errorf("baseline %w", err)
			}
		}

		var seq int64
		if err := tx.QueryRow(txCtx, `SELECT nextval('exam_cert_seq')`).Scan(&seq); err != nil {
			return fmt.Errorf("nextval exam_cert_seq: %w", err)
		}
		certID := fmt.Sprintf("cert_%06d", seq)
		rec, err := evaluateCertificationDecision(run, baseline, in, certID, s.cfg.Now())
		if err != nil {
			return err
		}

		_, err = tx.Exec(txCtx, `
			INSERT INTO exam_certifications (
				id, org_id, space_id, run_id, suite_id, candidate_name, candidate_version,
				decision, decision_label_zh, weighted_score_bps, pass_threshold_bps,
				redline_failed, reason, certified_by, baseline_run_id, regression_blocked, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
			rec.ID, tenant.OrgID, tenant.SpaceID, rec.RunID, rec.SuiteID, rec.CandidateName, rec.CandidateVersion,
			rec.Decision, rec.DecisionLabelZH, rec.WeightedScoreBps, rec.PassThresholdBps,
			rec.RedlineFailed, rec.Reason, rec.CertifiedBy, rec.BaselineRunID, rec.RegressionBlocked, rec.CreatedAt,
		)
		if err != nil {
			return fmt.Errorf("insert exam_certification: %w", err)
		}
		saved = cloneCert(rec)
		return nil
	})
	return saved, err
}

func (s *PGStore) ListCertifications(ctx context.Context, runID string) ([]*CertificationRecord, error) {
	var out []*CertificationRecord
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, run_id, suite_id, candidate_name, candidate_version,
			       decision, decision_label_zh, weighted_score_bps, pass_threshold_bps,
			       redline_failed, reason, certified_by, baseline_run_id, regression_blocked, created_at
			FROM exam_certifications
			WHERE org_id = $1 AND space_id = $2 AND run_id = $3
			ORDER BY created_at DESC, id DESC`,
			tenant.OrgID, tenant.SpaceID, strings.TrimSpace(runID),
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = make([]*CertificationRecord, 0)
		for rows.Next() {
			var c CertificationRecord
			if err := rows.Scan(
				&c.ID, &c.RunID, &c.SuiteID, &c.CandidateName, &c.CandidateVersion,
				&c.Decision, &c.DecisionLabelZH, &c.WeightedScoreBps, &c.PassThresholdBps,
				&c.RedlineFailed, &c.Reason, &c.CertifiedBy, &c.BaselineRunID, &c.RegressionBlocked, &c.CreatedAt,
			); err != nil {
				return err
			}
			out = append(out, &c)
		}
		return rows.Err()
	})
	return out, err
}

func scanSuiteRow(row pgx.Row) (*ExamSuite, error) {
	var s ExamSuite
	var casesRaw []byte
	err := row.Scan(
		&s.ID, &s.Slug, &s.Name, &s.Description, &s.TargetRole,
		&s.PassThresholdBps, &s.IsBuiltin, &casesRaw, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSuiteNotFound
	}
	if err != nil {
		return nil, err
	}
	s.Cases = []ExamCase{}
	if len(casesRaw) > 0 {
		_ = json.Unmarshal(casesRaw, &s.Cases)
	}
	return &s, nil
}

func scanRunRow(row pgx.Row) (*ExamRun, error) {
	var r ExamRun
	var catRaw, caseRaw []byte
	err := row.Scan(
		&r.ID, &r.SuiteID, &r.SuiteName, &r.CandidateName, &r.CandidateVersion, &r.ModelName, &r.PromptVersion, &r.KBVersion,
		&r.PassThresholdBps, &r.TotalCases, &r.PassedCases, &r.FailedCases, &r.RedlineTotal, &r.RedlineFailed,
		&r.WeightedScoreBps, &r.AvgLatencyMs, &r.MaxLatencyMs, &r.Verdict, &r.VerdictLabelZH,
		&catRaw, &caseRaw, &r.ReportMarkdown, &r.Operator, &r.Notes, &r.IdempotencyKey, &r.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRunNotFound
	}
	if err != nil {
		return nil, err
	}
	r.CategoryScores = []CategoryScore{}
	if len(catRaw) > 0 {
		_ = json.Unmarshal(catRaw, &r.CategoryScores)
	}
	r.CaseResults = []CaseResult{}
	if len(caseRaw) > 0 {
		_ = json.Unmarshal(caseRaw, &r.CaseResults)
	}
	return &r, nil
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
