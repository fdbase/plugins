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

const (
	pgOpTimeout            = 15 * time.Second
	pgHandoverAdvisoryLock = int64(0x68616e646f766572) // deterministic tx-scoped lock key for atomic handover mutations
)

// PGStore persists handover plans, live assets, immutable pre-execution snapshots,
// tamper-evident hash-chained audit logs, and compiled playbooks inside isolated
// PostgreSQL 17 schema `app_atomic_handover` with FORCE RLS tenant isolation.
type PGStore struct {
	pool *pgxpool.Pool
}

var _ HandoverStorage = (*PGStore)(nil)

// NewPGStore connects via appstorekit.OpenPool (bounded pool, pinned search_path=app_atomic_handover)
// and applies idempotent embedded SQL migrations.
func NewPGStore(ctx context.Context, databaseURL string) (*PGStore, error) {
	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppHandoverSchemaName)
	if err != nil {
		return nil, fmt.Errorf("ext-atomic-handover: %w", err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PGStore{pool: pool}, nil
}

func (s *PGStore) Mode() string { return StorageModePG17 }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func withPGTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, pgOpTimeout)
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

func sumPlanAmountCents(plan *HandoverPlan) int64 {
	var total int64
	if plan == nil {
		return 0
	}
	for _, a := range plan.Assets {
		if a.AmountCents > 0 {
			total += a.AmountCents
		}
	}
	return total
}

const planSelectCols = `
	plan_id, handover_type, status, reason, effective_date,
	from_employee_json, to_employee_json, created_by, plan_hash,
	summary_json, assets_json, actions_json, risks_json,
	execution_json, rollback_json, created_at, updated_at`

func scanPlanRow(row pgx.Row) (*HandoverPlan, error) {
	var p HandoverPlan
	var fromRaw, toRaw, summaryRaw, assetsRaw, actionsRaw, risksRaw, execRaw, rbRaw []byte
	var htype, status string
	err := row.Scan(
		&p.PlanID, &htype, &status, &p.Reason, &p.EffectiveDate,
		&fromRaw, &toRaw, &p.CreatedBy, &p.PlanHash,
		&summaryRaw, &assetsRaw, &actionsRaw, &risksRaw,
		&execRaw, &rbRaw, &p.CreatedAt, &p.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.HandoverType = HandoverType(htype)
	p.Status = PlanStatus(status)
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	if len(fromRaw) > 0 {
		_ = json.Unmarshal(fromRaw, &p.FromEmployee)
	}
	if len(toRaw) > 0 {
		_ = json.Unmarshal(toRaw, &p.ToEmployee)
	}
	if len(summaryRaw) > 0 {
		_ = json.Unmarshal(summaryRaw, &p.Summary)
	}
	if len(assetsRaw) > 0 {
		_ = json.Unmarshal(assetsRaw, &p.Assets)
	}
	if len(actionsRaw) > 0 {
		_ = json.Unmarshal(actionsRaw, &p.Actions)
	}
	if len(risksRaw) > 0 {
		_ = json.Unmarshal(risksRaw, &p.Risks)
	}
	if len(execRaw) > 0 && string(execRaw) != "null" {
		var er ExecutionRecord
		if uErr := json.Unmarshal(execRaw, &er); uErr == nil {
			p.Execution = &er
		}
	}
	if len(rbRaw) > 0 && string(rbRaw) != "null" {
		var rr RollbackRecord
		if uErr := json.Unmarshal(rbRaw, &rr); uErr == nil {
			p.Rollback = &rr
		}
	}
	return &p, nil
}

type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func loadAuditTrail(ctx context.Context, q pgQuerier, scope appstorekit.TenantScope, planID string) ([]AuditEvent, error) {
	rows, err := q.Query(ctx, `
		SELECT seq, event_id, event_type, actor, event_ts, event_ts_rfc3339, summary, details_json, prev_hash, event_hash
		FROM handover_audit_logs
		WHERE org_id = $1 AND space_id = $2 AND plan_id = $3
		ORDER BY seq ASC`, scope.OrgID, scope.SpaceID, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AuditEvent, 0)
	for rows.Next() {
		var evt AuditEvent
		var tsRaw string
		var detailsRaw []byte
		if err := rows.Scan(
			&evt.Seq, &evt.EventID, &evt.EventType, &evt.Actor,
			&evt.Timestamp, &tsRaw, &evt.Summary, &detailsRaw, &evt.PrevHash, &evt.EventHash,
		); err != nil {
			return nil, err
		}
		evt.Timestamp = evt.Timestamp.UTC()
		if tsRaw != "" {
			if parsed, pErr := time.Parse(time.RFC3339Nano, tsRaw); pErr == nil {
				evt.Timestamp = parsed.UTC()
			}
		}
		if len(detailsRaw) > 0 && string(detailsRaw) != "{}" && string(detailsRaw) != "null" {
			var det map[string]any
			if uErr := json.Unmarshal(detailsRaw, &det); uErr == nil && len(det) > 0 {
				evt.Details = det
			}
		}
		out = append(out, evt)
	}
	return out, rows.Err()
}

func loadPlaybook(ctx context.Context, q pgQuerier, scope appstorekit.TenantScope, planID string) (*PlaybookResult, error) {
	var pbRaw []byte
	err := q.QueryRow(ctx, `
		SELECT playbook_json
		FROM handover_playbooks
		WHERE org_id = $1 AND space_id = $2 AND plan_id = $3`, scope.OrgID, scope.SpaceID, planID).Scan(&pbRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(pbRaw) == 0 || string(pbRaw) == "null" {
		return nil, nil
	}
	var pb PlaybookResult
	if err := json.Unmarshal(pbRaw, &pb); err != nil {
		return nil, err
	}
	return &pb, nil
}

func scanLiveAssetRow(row pgx.Row) (*LiveAssetState, error) {
	var a LiveAssetState
	var atype string
	var metaRaw []byte
	err := row.Scan(
		&a.AssetID, &atype, &a.Title, &a.CurrentOwnerID, &a.Status,
		&a.CustomerID, &a.CustomerName, &a.AmountCents, &a.Currency,
		&a.LastPlanID, &metaRaw, &a.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.AssetType = AssetType(atype)
	a.UpdatedAt = a.UpdatedAt.UTC()
	if len(metaRaw) > 0 && string(metaRaw) != "{}" && string(metaRaw) != "null" {
		var m map[string]any
		if uErr := json.Unmarshal(metaRaw, &m); uErr == nil && len(m) > 0 {
			a.Metadata = m
		}
	}
	return &a, nil
}

// GetPlan retrieves a complete tenant-scoped plan aggregate (including hash-chained audit logs and playbook).
func (s *PGStore) GetPlan(ctx context.Context, scope appstorekit.TenantScope, planID string) (*HandoverPlan, bool) {
	norm := scope.Normalized()
	id := strings.TrimSpace(planID)
	if err := norm.Validate(); err != nil || id == "" {
		return nil, false
	}
	opCtx, cancel := withPGTimeout(ctx)
	defer cancel()

	var result *HandoverPlan
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		p, err := scanPlanRow(tx.QueryRow(txCtx,
			"SELECT "+planSelectCols+" FROM handover_plans WHERE org_id = $1 AND space_id = $2 AND plan_id = $3",
			norm.OrgID, norm.SpaceID, id))
		if err != nil || p == nil {
			return err
		}
		if trail, tErr := loadAuditTrail(txCtx, tx, norm, id); tErr == nil {
			p.AuditTrail = trail
		}
		if pb, pbErr := loadPlaybook(txCtx, tx, norm, id); pbErr == nil && pb != nil {
			p.Playbook = pb
		}
		result = p
		return nil
	})
	if err != nil || result == nil {
		return nil, false
	}
	return deepClonePlan(result), true
}

// GetAsset retrieves the tenant-scoped current live ownership state of a tracked asset.
func (s *PGStore) GetAsset(ctx context.Context, scope appstorekit.TenantScope, assetID string) (*LiveAssetState, bool) {
	norm := scope.Normalized()
	id := strings.TrimSpace(assetID)
	if err := norm.Validate(); err != nil || id == "" {
		return nil, false
	}
	opCtx, cancel := withPGTimeout(ctx)
	defer cancel()

	var result *LiveAssetState
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		a, err := scanLiveAssetRow(tx.QueryRow(txCtx, `
			SELECT asset_id, asset_type, title, current_owner_id, status,
			       customer_id, customer_name, amount_cents, currency,
			       last_plan_id, metadata_json, updated_at
			FROM handover_live_assets
			WHERE org_id = $1 AND space_id = $2 AND asset_id = $3`, norm.OrgID, norm.SpaceID, id))
		if err != nil || a == nil {
			return err
		}
		result = a
		return nil
	})
	if err != nil || result == nil {
		return nil, false
	}
	return deepCloneLiveAsset(result), true
}

// ListPlans returns summaries of all stored plans within the tenant sorted by CreatedAt desc, PlanID asc.
func (s *PGStore) ListPlans(ctx context.Context, scope appstorekit.TenantScope) []PlanListItem {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return []PlanListItem{}
	}
	opCtx, cancel := withPGTimeout(ctx)
	defer cancel()

	out := make([]PlanListItem, 0)
	_ = appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx, `
			SELECT plan_id, handover_type, status, from_employee_json, to_employee_json,
			       total_assets, blocker_count, warning_count, created_at, updated_at
			FROM handover_plans
			WHERE org_id = $1 AND space_id = $2
			ORDER BY created_at DESC, plan_id ASC`, norm.OrgID, norm.SpaceID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var item PlanListItem
			var htype, status string
			var fromRaw, toRaw []byte
			if err := rows.Scan(
				&item.PlanID, &htype, &status, &fromRaw, &toRaw,
				&item.TotalAssets, &item.BlockerCount, &item.WarningCount,
				&item.CreatedAt, &item.UpdatedAt,
			); err != nil {
				continue
			}
			item.HandoverType = HandoverType(htype)
			item.Status = PlanStatus(status)
			item.CreatedAt = item.CreatedAt.UTC()
			item.UpdatedAt = item.UpdatedAt.UTC()
			_ = json.Unmarshal(fromRaw, &item.FromEmployee)
			_ = json.Unmarshal(toRaw, &item.ToEmployee)
			out = append(out, item)
		}
		return rows.Err()
	})
	return out
}

// ListAssets returns all tracked live assets within the tenant sorted by AssetID asc.
func (s *PGStore) ListAssets(ctx context.Context, scope appstorekit.TenantScope) []LiveAssetState {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return []LiveAssetState{}
	}
	opCtx, cancel := withPGTimeout(ctx)
	defer cancel()

	out := make([]LiveAssetState, 0)
	_ = appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx, `
			SELECT asset_id, asset_type, title, current_owner_id, status,
			       customer_id, customer_name, amount_cents, currency,
			       last_plan_id, metadata_json, updated_at
			FROM handover_live_assets
			WHERE org_id = $1 AND space_id = $2
			ORDER BY asset_id ASC`, norm.OrgID, norm.SpaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanLiveAssetRow(rows)
			if err != nil || a == nil {
				continue
			}
			out = append(out, *a)
		}
		return rows.Err()
	})
	return out
}

// Stats returns tenant-scoped aggregate plan and live-asset counts for health and mobile endpoints.
func (s *PGStore) Stats(ctx context.Context, scope appstorekit.TenantScope) StoreStats {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return StoreStats{}
	}
	opCtx, cancel := withPGTimeout(ctx)
	defer cancel()

	var st StoreStats
	_ = appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx, `
			SELECT status, COUNT(*)
			FROM handover_plans
			WHERE org_id = $1 AND space_id = $2
			GROUP BY status`, norm.OrgID, norm.SpaceID)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var status string
				var cnt int
				if sErr := rows.Scan(&status, &cnt); sErr != nil {
					continue
				}
				st.TotalPlans += cnt
				switch PlanStatus(status) {
				case PlanStatusDraft:
					st.DraftPlans = cnt
				case PlanStatusBlocked:
					st.BlockedPlans = cnt
				case PlanStatusExecuted:
					st.ExecutedPlans = cnt
				case PlanStatusRolledBack:
					st.RolledBackPlans = cnt
				}
			}
		}
		_ = tx.QueryRow(txCtx, `SELECT COUNT(*) FROM handover_live_assets WHERE org_id = $1 AND space_id = $2`, norm.OrgID, norm.SpaceID).Scan(&st.TrackedAssets)
		return nil
	})
	return st
}

// Mutate runs fn atomically inside a tenant-scoped PostgreSQL RLS transaction protected by a
// transaction-scoped advisory lock, persisting modified plans, live assets,
// pre-execution snapshots, tamper-evident audit logs, and playbooks together.
func (s *PGStore) Mutate(ctx context.Context, scope appstorekit.TenantScope, fn func(plans map[string]*HandoverPlan, assets map[string]*LiveAssetState) error) error {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return err
	}
	opCtx, cancel := withPGTimeout(ctx)
	defer cancel()

	return appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(txCtx, "SELECT pg_advisory_xact_lock($1)", pgHandoverAdvisoryLock); err != nil {
			return fmt.Errorf("acquire handover advisory lock: %w", err)
		}

		plans, planFingerprints, err := loadAllPlansTx(txCtx, tx, norm)
		if err != nil {
			return err
		}
		assets, assetFingerprints, err := loadAllAssetsTx(txCtx, tx, norm)
		if err != nil {
			return err
		}

		if err := fn(plans, assets); err != nil {
			return err
		}

		// Upsert added or modified plans + their child snapshots, audit logs, and playbooks.
		for id, p := range plans {
			if p == nil {
				continue
			}
			fp := canonicalSHA256(p)
			if prev, exists := planFingerprints[id]; exists && prev == fp {
				continue
			}
			if err := upsertPlanAggregateTx(txCtx, tx, norm, p); err != nil {
				return err
			}
		}
		for id := range planFingerprints {
			if _, stillPresent := plans[id]; !stillPresent {
				if _, err := tx.Exec(txCtx, `DELETE FROM handover_plans WHERE org_id = $1 AND space_id = $2 AND plan_id = $3`, norm.OrgID, norm.SpaceID, id); err != nil {
					return fmt.Errorf("delete plan %s: %w", id, err)
				}
			}
		}

		// Upsert added or modified live asset states.
		for id, a := range assets {
			if a == nil {
				continue
			}
			fp := canonicalSHA256(a)
			if prev, exists := assetFingerprints[id]; exists && prev == fp {
				continue
			}
			if err := upsertLiveAssetTx(txCtx, tx, norm, a); err != nil {
				return err
			}
		}
		for id := range assetFingerprints {
			if _, stillPresent := assets[id]; !stillPresent {
				if _, err := tx.Exec(txCtx, `DELETE FROM handover_live_assets WHERE org_id = $1 AND space_id = $2 AND asset_id = $3`, norm.OrgID, norm.SpaceID, id); err != nil {
					return fmt.Errorf("delete live asset %s: %w", id, err)
				}
			}
		}
		return nil
	})
}

func loadAllPlansTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) (map[string]*HandoverPlan, map[string]string, error) {
	rows, err := tx.Query(ctx, "SELECT "+planSelectCols+" FROM handover_plans WHERE org_id = $1 AND space_id = $2", scope.OrgID, scope.SpaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("load handover_plans: %w", err)
	}
	plans := make(map[string]*HandoverPlan)
	planIDs := make([]string, 0)
	for rows.Next() {
		p, sErr := scanPlanRow(rows)
		if sErr != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("scan handover_plans: %w", sErr)
		}
		if p != nil {
			plans[p.PlanID] = p
			planIDs = append(planIDs, p.PlanID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()

	for _, pid := range planIDs {
		trail, err := loadAuditTrail(ctx, tx, scope, pid)
		if err != nil {
			return nil, nil, fmt.Errorf("load audit logs for %s: %w", pid, err)
		}
		plans[pid].AuditTrail = trail

		pb, err := loadPlaybook(ctx, tx, scope, pid)
		if err != nil {
			return nil, nil, fmt.Errorf("load playbook for %s: %w", pid, err)
		}
		plans[pid].Playbook = pb
	}

	fingerprints := make(map[string]string, len(plans))
	for id, p := range plans {
		fingerprints[id] = canonicalSHA256(p)
	}
	return plans, fingerprints, nil
}

func loadAllAssetsTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) (map[string]*LiveAssetState, map[string]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT asset_id, asset_type, title, current_owner_id, status,
		       customer_id, customer_name, amount_cents, currency,
		       last_plan_id, metadata_json, updated_at
		FROM handover_live_assets
		WHERE org_id = $1 AND space_id = $2`, scope.OrgID, scope.SpaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("load handover_live_assets: %w", err)
	}
	defer rows.Close()

	assets := make(map[string]*LiveAssetState)
	fingerprints := make(map[string]string)
	for rows.Next() {
		a, sErr := scanLiveAssetRow(rows)
		if sErr != nil {
			return nil, nil, fmt.Errorf("scan handover_live_assets: %w", sErr)
		}
		if a != nil {
			assets[a.AssetID] = a
			fingerprints[a.AssetID] = canonicalSHA256(a)
		}
	}
	return assets, fingerprints, rows.Err()
}

func upsertPlanAggregateTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, p *HandoverPlan) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO handover_plans (
			plan_id, org_id, space_id, handover_type, status, reason, effective_date,
			from_employee_id, from_employee_json, to_employee_id, to_employee_json,
			created_by, plan_hash, total_assets, total_amount_cents,
			blocker_count, warning_count, summary_json, assets_json,
			actions_json, risks_json, execution_json, rollback_json,
			created_at, updated_at
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,
			$8,$9,$10,$11,
			$12,$13,$14,$15,
			$16,$17,$18,$19,
			$20,$21,$22,$23,
			$24,$25
		)
		ON CONFLICT (plan_id) DO UPDATE SET
			handover_type      = EXCLUDED.handover_type,
			status             = EXCLUDED.status,
			reason             = EXCLUDED.reason,
			effective_date     = EXCLUDED.effective_date,
			from_employee_id   = EXCLUDED.from_employee_id,
			from_employee_json = EXCLUDED.from_employee_json,
			to_employee_id     = EXCLUDED.to_employee_id,
			to_employee_json   = EXCLUDED.to_employee_json,
			created_by         = EXCLUDED.created_by,
			plan_hash          = EXCLUDED.plan_hash,
			total_assets       = EXCLUDED.total_assets,
			total_amount_cents = EXCLUDED.total_amount_cents,
			blocker_count      = EXCLUDED.blocker_count,
			warning_count      = EXCLUDED.warning_count,
			summary_json       = EXCLUDED.summary_json,
			assets_json        = EXCLUDED.assets_json,
			actions_json       = EXCLUDED.actions_json,
			risks_json         = EXCLUDED.risks_json,
			execution_json     = EXCLUDED.execution_json,
			rollback_json      = EXCLUDED.rollback_json,
			updated_at         = EXCLUDED.updated_at
		WHERE handover_plans.org_id = EXCLUDED.org_id AND handover_plans.space_id = EXCLUDED.space_id`,
		p.PlanID, scope.OrgID, scope.SpaceID, string(p.HandoverType), string(p.Status), p.Reason, p.EffectiveDate,
		p.FromEmployee.ID, marshalJSONOrDefault(p.FromEmployee, "{}"),
		p.ToEmployee.ID, marshalJSONOrDefault(p.ToEmployee, "{}"),
		p.CreatedBy, p.PlanHash, p.Summary.TotalAssets, sumPlanAmountCents(p),
		p.Summary.BlockerCount, p.Summary.WarningCount,
		marshalJSONOrDefault(p.Summary, "{}"),
		marshalJSONOrDefault(p.Assets, "[]"),
		marshalJSONOrDefault(p.Actions, "[]"),
		marshalJSONOrDefault(p.Risks, "[]"),
		marshalNullableJSON(p.Execution),
		marshalNullableJSON(p.Rollback),
		p.CreatedAt.UTC(), p.UpdatedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("upsert handover_plans %s: %w", p.PlanID, err)
	}

	// Persist immutable pre-execution snapshots in dedicated normalized table.
	if p.Execution != nil {
		for _, snap := range p.Execution.BeforeSnapshots {
			_, err := tx.Exec(ctx, `
				INSERT INTO handover_snapshots (
					org_id, space_id, plan_id, execution_id, asset_id, asset_type, title, owner_id, status,
					customer_id, customer_name, amount_cents, currency, metadata_json, captured_at
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
				ON CONFLICT (plan_id, execution_id, asset_id) DO NOTHING`,
				scope.OrgID, scope.SpaceID,
				p.PlanID, p.Execution.ExecutionID, snap.AssetID, string(snap.AssetType), snap.Title,
				snap.OwnerID, snap.Status, snap.CustomerID, snap.CustomerName,
				snap.AmountCents, normalizeCurrency(snap.Currency),
				marshalJSONOrDefault(snap.Metadata, "{}"), p.Execution.ExecutedAt.UTC(),
			)
			if err != nil {
				return fmt.Errorf("insert handover_snapshot %s/%s: %w", p.PlanID, snap.AssetID, err)
			}
		}
	}

	// Append tamper-evident hash-chained audit events (immutable, append-only).
	for _, evt := range p.AuditTrail {
		_, err := tx.Exec(ctx, `
			INSERT INTO handover_audit_logs (
				org_id, space_id, plan_id, seq, event_id, event_type, actor, event_ts, event_ts_rfc3339,
				summary, details_json, prev_hash, event_hash
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (plan_id, seq) DO NOTHING`,
			scope.OrgID, scope.SpaceID,
			p.PlanID, evt.Seq, evt.EventID, evt.EventType, evt.Actor,
			evt.Timestamp.UTC(), evt.Timestamp.UTC().Format(time.RFC3339Nano),
			evt.Summary, marshalJSONOrDefault(evt.Details, "{}"),
			evt.PrevHash, evt.EventHash,
		)
		if err != nil {
			return fmt.Errorf("insert handover_audit_log %s#%d: %w", p.PlanID, evt.Seq, err)
		}
	}

	// Upsert compiled playbook if attached.
	if p.Playbook != nil {
		pb := p.Playbook
		_, err := tx.Exec(ctx, `
			INSERT INTO handover_playbooks (
				playbook_id, org_id, space_id, plan_id, reference_date, customer_count, total_sources_cited,
				content_sha256, markdown, playbook_json, generated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (plan_id) DO UPDATE SET
				playbook_id         = EXCLUDED.playbook_id,
				reference_date      = EXCLUDED.reference_date,
				customer_count      = EXCLUDED.customer_count,
				total_sources_cited = EXCLUDED.total_sources_cited,
				content_sha256      = EXCLUDED.content_sha256,
				markdown            = EXCLUDED.markdown,
				playbook_json       = EXCLUDED.playbook_json,
				generated_at        = EXCLUDED.generated_at
			WHERE handover_playbooks.org_id = EXCLUDED.org_id AND handover_playbooks.space_id = EXCLUDED.space_id`,
			pb.PlaybookID, scope.OrgID, scope.SpaceID, p.PlanID, pb.ReferenceDate, pb.CustomerCount, pb.TotalSourcesCited,
			pb.ContentSHA256, pb.Markdown, marshalJSONOrDefault(pb, "{}"), pb.GeneratedAt.UTC(),
		)
		if err != nil {
			return fmt.Errorf("upsert handover_playbook %s: %w", p.PlanID, err)
		}
	}
	return nil
}

func upsertLiveAssetTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope, a *LiveAssetState) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO handover_live_assets (
			asset_id, org_id, space_id, asset_type, title, current_owner_id, status,
			customer_id, customer_name, amount_cents, currency,
			last_plan_id, metadata_json, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		ON CONFLICT (asset_id) DO UPDATE SET
			asset_type       = EXCLUDED.asset_type,
			title            = EXCLUDED.title,
			current_owner_id = EXCLUDED.current_owner_id,
			status           = EXCLUDED.status,
			customer_id      = EXCLUDED.customer_id,
			customer_name    = EXCLUDED.customer_name,
			amount_cents     = EXCLUDED.amount_cents,
			currency         = EXCLUDED.currency,
			last_plan_id     = EXCLUDED.last_plan_id,
			metadata_json    = EXCLUDED.metadata_json,
			updated_at       = EXCLUDED.updated_at
		WHERE handover_live_assets.org_id = EXCLUDED.org_id AND handover_live_assets.space_id = EXCLUDED.space_id`,
		a.AssetID, scope.OrgID, scope.SpaceID, string(a.AssetType), a.Title, a.CurrentOwnerID, a.Status,
		a.CustomerID, a.CustomerName, a.AmountCents, normalizeCurrency(a.Currency),
		a.LastPlanID, marshalJSONOrDefault(a.Metadata, "{}"), a.UpdatedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("upsert handover_live_assets %s: %w", a.AssetID, err)
	}
	return nil
}
