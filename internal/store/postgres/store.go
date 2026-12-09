package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/period"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

type PGStore struct {
	db *sql.DB
}

func New(db *sql.DB) *PGStore {
	return &PGStore{db: db}
}

// Rates

func (s *PGStore) ListRates(ctx context.Context, tenantID string, pg store.Pagination) (*api.Listing[api.RateResource], error) {
	limit, offset := pgDefaults(pg)

	var total int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM rates WHERE tenant_id = $1`, tenantID).Scan(&total); err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, name, items, created_at, updated_at
		 FROM rates WHERE tenant_id = $1 ORDER BY name LIMIT $2 OFFSET $3`,
		tenantID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Initialized non-nil: an empty listing marshals as [], never null.
	items := make([]api.RateResource, 0)
	for rows.Next() {
		r, err := scanRateResource(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &api.Listing[api.RateResource]{
		Limit: int64(limit), Offset: int64(offset), Total: total, Items: items,
	}, nil
}

func (s *PGStore) GetRate(ctx context.Context, tenantID, id string) (*api.RateResource, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, tenant_id, name, items, created_at, updated_at
		 FROM rates WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	return scanRateResource(row)
}

func (s *PGStore) CreateRate(ctx context.Context, tenantID string, rate *api.Rate, actor string) (*api.RateResource, error) {
	items, err := json.Marshal(rate.Items)
	if err != nil {
		return nil, err
	}
	res := &api.RateResource{Spec: *rate}
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO rates (tenant_id, name, items, created_by, updated_by)
		 VALUES ($1, $2, $3, $4, $4)
		 RETURNING id, created_at, updated_at, created_by, updated_by`,
		tenantID, rate.Name, items, actor,
	).Scan(&res.Metadata.ID, &res.Metadata.CreatedAt, &res.Metadata.UpdatedAt, &res.Metadata.CreatedBy, &res.Metadata.UpdatedBy)
	if err != nil {
		return nil, err
	}
	res.Metadata.TenantID = tenantID
	return res, nil
}

func (s *PGStore) UpdateRate(ctx context.Context, tenantID, id string, rate *api.Rate, actor string) (*api.RateResource, error) {
	items, err := json.Marshal(rate.Items)
	if err != nil {
		return nil, err
	}
	res := &api.RateResource{Spec: *rate}
	err = s.db.QueryRowContext(ctx,
		`UPDATE rates SET name = $1, items = $2, updated_by = $3, updated_at = now()
		 WHERE tenant_id = $4 AND id = $5
		 RETURNING id, created_at, updated_at, created_by, updated_by`,
		rate.Name, items, actor, tenantID, id,
	).Scan(&res.Metadata.ID, &res.Metadata.CreatedAt, &res.Metadata.UpdatedAt, &res.Metadata.CreatedBy, &res.Metadata.UpdatedBy)
	if err != nil {
		return nil, err
	}
	res.Metadata.TenantID = tenantID
	return res, nil
}

func (s *PGStore) DeleteRate(ctx context.Context, tenantID, id string) error {
	// A policy referencing this rate would fail policy resolution at ingest
	// (FindPoliciesWithRates errors on an unresolved rate), turning every
	// matching CloudEvent into a 500. Refuse the delete instead.
	//
	// The check and the delete are one statement so no other statement can run
	// between them: the guard reads the same snapshot the DELETE acts on, and
	// a referenced rate is never removed. A policy created concurrently after
	// this snapshot can still land afterwards — closing that window needs a
	// foreign key, not a transaction.
	var referenced bool
	var deleted int64
	if err := s.db.QueryRowContext(ctx,
		`WITH guard AS (
		   SELECT EXISTS (
		     SELECT 1 FROM budget_policies
		     WHERE tenant_id = $1 AND (rate_ref = $2 OR overage->>'rate_ref' = $2)
		   ) AS referenced
		 ), deleted AS (
		   DELETE FROM rates
		   WHERE tenant_id = $1 AND id = $2 AND NOT (SELECT referenced FROM guard)
		   RETURNING id
		 )
		 SELECT (SELECT referenced FROM guard), (SELECT count(*) FROM deleted)`,
		tenantID, id).Scan(&referenced, &deleted); err != nil {
		return err
	}
	if referenced {
		return store.ErrInUse
	}
	return nil
}

// Catalog rates — the global resource_rates_catalog table. Read-only from the service's point
// of view: rows are assumed to exist (seeded by an external process), and
// tenants' rate items copy from them. The resource map is stored as JSONB
// and filters address its well-known dimensions (provider, model) through
// the ->> operator — the map itself is open-ended, mirroring RateItem.

// ApplyCatalogRate inserts one catalog entry, or updates the costs of the
// entry whose resource already exists (the md5 uniqueness index on the
// canonical jsonb text is the conflict target) — a changed pricing file
// must reprice the catalog. The change-only WHERE keeps an unchanged file
// from rewriting every row on restart; when the update is excluded no row
// is returned, and the entry is reported as unchanged (nil, nil).
func (s *PGStore) ApplyCatalogRate(ctx context.Context, rate *api.CatalogRate) (*api.ResourceCatalogRate, error) {
	resource, err := json.Marshal(rate.Resource)
	if err != nil {
		return nil, err
	}
	costs, err := json.Marshal(rate.Costs)
	if err != nil {
		return nil, err
	}
	res := &api.ResourceCatalogRate{Spec: *rate}
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO resource_rates_catalog (resource, costs)
		 VALUES ($1, $2)
		 ON CONFLICT (md5(resource::text))
		 DO UPDATE SET costs = EXCLUDED.costs, updated_at = now()
		 WHERE resource_rates_catalog.costs IS DISTINCT FROM EXCLUDED.costs
		 RETURNING id, created_at, updated_at`,
		resource, costs,
	).Scan(&res.Metadata.ID, &res.Metadata.CreatedAt, &res.Metadata.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // entry exists with these costs: nothing was written
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *PGStore) ListCatalogRates(ctx context.Context, pg store.Pagination, provider, modelPrefix string) (*api.Listing[api.ResourceCatalogRate], error) {
	limit, offset := pgDefaults(pg)

	where := ` WHERE ($1 = '' OR resource->>'provider' = $1) AND ($2 = '' OR resource->>'model' ILIKE $2 || '%')`
	var total int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM resource_rates_catalog`+where, provider, modelPrefix).Scan(&total); err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, resource, costs, created_at, updated_at
		 FROM resource_rates_catalog`+where+` ORDER BY resource->>'model', resource LIMIT $3 OFFSET $4`,
		provider, modelPrefix, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Initialized non-nil: an empty listing marshals as [], never null.
	items := make([]api.ResourceCatalogRate, 0)
	for rows.Next() {
		b, err := scanResourceRate(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &api.Listing[api.ResourceCatalogRate]{
		Limit: int64(limit), Offset: int64(offset), Total: total, Items: items,
	}, nil
}

func (s *PGStore) GetCatalogRate(ctx context.Context, id string) (*api.ResourceCatalogRate, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, resource, costs, created_at, updated_at
		 FROM resource_rates_catalog WHERE id = $1`, id)
	return scanResourceRate(row)
}

func scanResourceRate(row interface{ Scan(dest ...any) error }) (*api.ResourceCatalogRate, error) {
	var b api.ResourceCatalogRate
	var resource, costs []byte
	if err := row.Scan(&b.Metadata.ID, &resource, &costs,
		&b.Metadata.CreatedAt, &b.Metadata.UpdatedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(resource, &b.Spec.Resource); err != nil {
		return nil, fmt.Errorf("unmarshal resource rate resource: %w", err)
	}
	if err := json.Unmarshal(costs, &b.Spec.Costs); err != nil {
		return nil, fmt.Errorf("unmarshal resource rate costs: %w", err)
	}
	return &b, nil
}

// Budgets

func (s *PGStore) ListBudgets(ctx context.Context, tenantID string, pg store.Pagination) (*api.Listing[api.BudgetResource], error) {
	limit, offset := pgDefaults(pg)

	var total int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM budgets WHERE tenant_id = $1`, tenantID).Scan(&total); err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, name, "limit", period_start, period_duration,
		        renewal_type, max_carry, next_renewal_at, created_at, updated_at
		 FROM budgets WHERE tenant_id = $1 ORDER BY name LIMIT $2 OFFSET $3`,
		tenantID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Initialized non-nil: an empty listing marshals as [], never null.
	items := make([]api.BudgetResource, 0)
	for rows.Next() {
		b, err := scanBudgetResource(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &api.Listing[api.BudgetResource]{
		Limit: int64(limit), Offset: int64(offset), Total: total, Items: items,
	}, nil
}

func (s *PGStore) GetBudget(ctx context.Context, tenantID, id string) (*api.BudgetResource, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, tenant_id, name, "limit", period_start, period_duration,
		        renewal_type, max_carry, next_renewal_at, created_at, updated_at
		 FROM budgets WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	return scanBudgetResource(row)
}

// ListAllBudgets lists budgets across all tenants for the service-wide
// loops (renewal, reconcile). Management APIs must use ListBudgets so
// results stay tenant-scoped.
func (s *PGStore) ListAllBudgets(ctx context.Context, pg store.Pagination) (*api.Listing[api.BudgetResource], error) {
	limit, offset := pgDefaults(pg)

	var total int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM budgets`).Scan(&total); err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, name, "limit", period_start, period_duration,
		        renewal_type, max_carry, next_renewal_at, created_at, updated_at
		 FROM budgets ORDER BY next_renewal_at LIMIT $1 OFFSET $2`,
		limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Initialized non-nil: an empty listing marshals as [], never null.
	items := make([]api.BudgetResource, 0)
	for rows.Next() {
		b, err := scanBudgetResource(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &api.Listing[api.BudgetResource]{
		Limit: int64(limit), Offset: int64(offset), Total: total, Items: items,
	}, nil
}

func (s *PGStore) CreateBudget(ctx context.Context,
	tenantID string,
	budget *api.Budget,
	actor string,
	callback func(res *api.BudgetResource) error) (*api.BudgetResource, error) {

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	res := &api.BudgetResource{Spec: *budget}
	nextRenewalAt, err := nextRenewalAt(budget.PeriodStart, budget.PeriodDuration)
	if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx,
		`INSERT INTO budgets (tenant_id, name, "limit", period_start, period_duration, renewal_type, max_carry, next_renewal_at, created_by, updated_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
		 RETURNING id, created_at, updated_at, created_by, updated_by`,
		tenantID, budget.Name, budget.Limit, budget.PeriodStart,
		budget.PeriodDuration, budget.RenewalType, budget.MaxCarry, nextRenewalAt, actor,
	).Scan(&res.Metadata.ID, &res.Metadata.CreatedAt, &res.Metadata.UpdatedAt, &res.Metadata.CreatedBy, &res.Metadata.UpdatedBy)
	if err != nil {
		return nil, err
	}
	res.Metadata.TenantID = tenantID

	if err := callback(res); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return res, nil
}

func (s *PGStore) UpdateBudget(ctx context.Context, tenantID,
	id string,
	budget *api.Budget,
	actor string,
	callback func(previousLimit int64, res *api.BudgetResource) error) (*api.BudgetResource, int64, error) {

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()

	res := &api.BudgetResource{Spec: *budget}
	var previousLimit int64
	nextRenewalAt, err := nextRenewalAt(budget.PeriodStart, budget.PeriodDuration)
	if err != nil {
		return nil, 0, err
	}
	err = tx.QueryRowContext(ctx,
		`WITH old AS (
			SELECT "limit" FROM budgets WHERE tenant_id = $9 AND id = $10
		)
		UPDATE budgets SET name = $1, "limit" = $2, period_start = $3, period_duration = $4,
		        renewal_type = $5, max_carry = $6, next_renewal_at = $7, updated_by = $8, updated_at = now()
		 WHERE tenant_id = $9 AND id = $10
		 RETURNING id, created_at, updated_at, created_by, updated_by, (SELECT "limit" FROM old)`,
		budget.Name, budget.Limit, budget.PeriodStart, budget.PeriodDuration,
		budget.RenewalType, budget.MaxCarry, nextRenewalAt, actor, tenantID, id,
	).Scan(&res.Metadata.ID, &res.Metadata.CreatedAt, &res.Metadata.UpdatedAt, &res.Metadata.CreatedBy, &res.Metadata.UpdatedBy, &previousLimit)
	if err != nil {
		return nil, 0, err
	}
	res.Metadata.TenantID = tenantID

	if err := callback(previousLimit, res); err != nil {
		return nil, 0, err
	}

	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return res, previousLimit, nil
}

func (s *PGStore) DeleteBudget(ctx context.Context, tenantID, id string, callback func() error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// A dangling policy would keep matching at ingest and recreate the
	// balance key this delete removes, on a budget that renewal never sees
	// again (it lists the budgets table) — a balance that can only go
	// negative and a flag that never lifts. Refuse while referenced.
	//
	// Guard and delete are one statement inside the transaction, so the
	// delete cannot land on a snapshot the guard did not see. As with rates,
	// a policy created concurrently after this snapshot needs a foreign key
	// to be excluded entirely.
	var referenced bool
	var deleted int64
	if err := tx.QueryRowContext(ctx,
		`WITH guard AS (
		   SELECT EXISTS (
		     SELECT 1 FROM budget_policies WHERE tenant_id = $1 AND budget_ref = $2
		   ) AS referenced
		 ), deleted AS (
		   DELETE FROM budgets
		   WHERE tenant_id = $1 AND id = $2 AND NOT (SELECT referenced FROM guard)
		   RETURNING id
		 )
		 SELECT (SELECT referenced FROM guard), (SELECT count(*) FROM deleted)`,
		tenantID, id).Scan(&referenced, &deleted); err != nil {
		return err
	}
	if referenced {
		return store.ErrInUse
	}

	if err := callback(); err != nil {
		return err
	}

	return tx.Commit()
}

// Budget Policies

func (s *PGStore) ListBudgetPolicies(ctx context.Context, tenantID string, pg store.Pagination) (*api.Listing[api.BudgetPolicyResource], error) {
	limit, offset := pgDefaults(pg)

	var total int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM budget_policies WHERE tenant_id = $1`, tenantID).Scan(&total); err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, budget_ref, rate_ref, subjects, overage,
		        deduct_overage, created_at, updated_at
		 FROM budget_policies WHERE tenant_id = $1 LIMIT $2 OFFSET $3`,
		tenantID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Initialized non-nil: an empty listing marshals as [], never null.
	items := make([]api.BudgetPolicyResource, 0)
	for rows.Next() {
		p, err := scanBudgetPolicyResource(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &api.Listing[api.BudgetPolicyResource]{
		Limit: int64(limit), Offset: int64(offset), Total: total, Items: items,
	}, nil
}

func (s *PGStore) GetBudgetPolicy(ctx context.Context, tenantID, id string) (*api.BudgetPolicyResource, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, tenant_id, budget_ref, rate_ref, subjects, overage,
		        deduct_overage, created_at, updated_at
		 FROM budget_policies WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	return scanBudgetPolicyResource(row)
}

func (s *PGStore) CreateBudgetPolicy(ctx context.Context, tenantID string, policy *api.BudgetPolicy, actor string) (*api.BudgetPolicyResource, error) {
	subjects, err := json.Marshal(policy.Subjects)
	if err != nil {
		return nil, err
	}
	var overage []byte
	if policy.Overage != nil {
		overage, err = json.Marshal(policy.Overage)
		if err != nil {
			return nil, err
		}
	}
	res := &api.BudgetPolicyResource{Spec: *policy}
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO budget_policies (tenant_id, budget_ref, rate_ref, subjects, overage, deduct_overage, created_by, updated_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
		 RETURNING id, created_at, updated_at, created_by, updated_by`,
		tenantID, policy.BudgetRef, policy.RateRef, subjects, overage, policy.DeductOverage, actor,
	).Scan(&res.Metadata.ID, &res.Metadata.CreatedAt, &res.Metadata.UpdatedAt, &res.Metadata.CreatedBy, &res.Metadata.UpdatedBy)
	if err != nil {
		return nil, err
	}
	res.Metadata.TenantID = tenantID
	return res, nil
}

func (s *PGStore) UpdateBudgetPolicy(ctx context.Context, tenantID, id string, policy *api.BudgetPolicy, actor string) (*api.BudgetPolicyResource, error) {
	subjects, err := json.Marshal(policy.Subjects)
	if err != nil {
		return nil, err
	}
	var overage []byte
	if policy.Overage != nil {
		overage, err = json.Marshal(policy.Overage)
		if err != nil {
			return nil, err
		}
	}
	res := &api.BudgetPolicyResource{Spec: *policy}
	err = s.db.QueryRowContext(ctx,
		`UPDATE budget_policies SET budget_ref = $1, rate_ref = $2, subjects = $3,
		        overage = $4, deduct_overage = $5, updated_by = $6, updated_at = now()
		 WHERE tenant_id = $7 AND id = $8
		 RETURNING id, created_at, updated_at, created_by, updated_by`,
		policy.BudgetRef, policy.RateRef, subjects, overage,
		policy.DeductOverage, actor, tenantID, id,
	).Scan(&res.Metadata.ID, &res.Metadata.CreatedAt, &res.Metadata.UpdatedAt, &res.Metadata.CreatedBy, &res.Metadata.UpdatedBy)
	if err != nil {
		return nil, err
	}
	res.Metadata.TenantID = tenantID
	return res, nil
}

func (s *PGStore) DeleteBudgetPolicy(ctx context.Context, tenantID, id string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM budget_policies WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	return err
}

// Policy resolution

// FindPoliciesWithRates resolves every policy matching the identity in one
// round trip, joining each policy's rate items so per-event accounting pays
// no per-policy GetRate query. The LEFT JOIN keeps a policy whose rate was
// deleted visible (NULL items) — surfaced as an error below, mirroring the
// old per-policy GetRate failure instead of silently dropping the policy.
func (s *PGStore) FindPoliciesWithRates(ctx context.Context, tenantID string, identity api.Identity) ([]store.PolicyWithRates, error) {
	// Build JSONB containment conditions for each identity dimension.
	// subjects @> '[{"kind":"user","name":"alice"}]'::jsonb
	conditions := []string{}
	args := []any{tenantID}
	argN := 2

	if identity.User != "" {
		subj, _ := json.Marshal([]api.Subject{{Kind: "user", Name: identity.User}})
		conditions = append(conditions, fmt.Sprintf("p.subjects @> $%d::jsonb", argN))
		args = append(args, string(subj))
		argN++
	}
	for _, g := range identity.Groups {
		subj, _ := json.Marshal([]api.Subject{{Kind: "group", Name: g}})
		conditions = append(conditions, fmt.Sprintf("p.subjects @> $%d::jsonb", argN))
		args = append(args, string(subj))
		argN++
	}
	if identity.Organization != "" {
		subj, _ := json.Marshal([]api.Subject{{Kind: "organization", Name: identity.Organization}})
		conditions = append(conditions, fmt.Sprintf("p.subjects @> $%d::jsonb", argN))
		args = append(args, string(subj))
		argN++
	}
	if identity.Tenant != "" {
		subj, _ := json.Marshal([]api.Subject{{Kind: "tenant", Name: identity.Tenant}})
		conditions = append(conditions, fmt.Sprintf("p.subjects @> $%d::jsonb", argN))
		args = append(args, string(subj))
		argN++
	}

	if len(conditions) == 0 {
		return nil, nil
	}

	// The order is a pricing decision: when several policies matching an
	// identity share a budget, the first charge to insert its
	// (usage_id, budget_ref) row prices the event, so an unspecified order
	// would let planner artifacts (plan flips, vacuum, parallel scans)
	// change which rate applies. created_at, id makes the winner a
	// function of the configuration alone: the oldest policy for a budget
	// prices its events, and only a configuration change can change that.
	//
	// rate_ref holds the rate's UUID (GetRate resolves WHERE id = $2, and
	// policy validation only lets resolvable refs be stored), so the join
	// matches on r.id — compared as text so a malformed ref degrades to a
	// NULL join ("rate does not resolve") rather than a cast error that
	// would break every policy in the tenant.
	q := `SELECT p.id, p.tenant_id, p.budget_ref, p.rate_ref, p.subjects, p.overage,
	             p.deduct_overage, p.created_at, p.updated_at, r.items,
	             ovr.items AS overage_items
	      FROM budget_policies p
	      LEFT JOIN rates r ON r.tenant_id = p.tenant_id AND r.id::text = p.rate_ref
	      LEFT JOIN rates ovr ON ovr.tenant_id = p.tenant_id AND ovr.id::text = (p.overage->>'rate_ref')
	      WHERE p.tenant_id = $1 AND (` + strings.Join(conditions, " OR ") + `)
	      ORDER BY p.created_at, p.id`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var resolved []store.PolicyWithRates
	for rows.Next() {
		var p api.BudgetPolicyResource
		var subjectsJSON, overageJSON, itemsJSON, overageItemsJSON []byte
		if err := rows.Scan(&p.Metadata.ID, &p.Metadata.TenantID,
			&p.Spec.BudgetRef, &p.Spec.RateRef,
			&subjectsJSON, &overageJSON, &p.Spec.DeductOverage,
			&p.Metadata.CreatedAt, &p.Metadata.UpdatedAt, &itemsJSON,
			&overageItemsJSON); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(subjectsJSON, &p.Spec.Subjects); err != nil {
			return nil, err
		}
		if len(overageJSON) > 0 {
			p.Spec.Overage = &api.OverageSpec{}
			if err := json.Unmarshal(overageJSON, p.Spec.Overage); err != nil {
				return nil, err
			}
		}
		if itemsJSON == nil {
			return nil, fmt.Errorf("get rate %s: rate does not resolve", p.Spec.RateRef)
		}
		var items []api.RateItem
		if err := json.Unmarshal(itemsJSON, &items); err != nil {
			return nil, fmt.Errorf("unmarshal rate %s items: %w", p.Spec.RateRef, err)
		}
		entry := store.PolicyWithRates{Policy: p, Items: items}
		if overageItemsJSON != nil {
			if err := json.Unmarshal(overageItemsJSON, &entry.OverageItems); err != nil {
				return nil, fmt.Errorf("unmarshal overage rate items: %w", err)
			}
		}
		resolved = append(resolved, entry)
	}
	return resolved, rows.Err()
}

func (s *PGStore) FindPoliciesForBudget(ctx context.Context, tenantID, budgetID string) ([]api.BudgetPolicyResource, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, budget_ref, rate_ref, subjects, overage,
		        deduct_overage, created_at, updated_at
		 FROM budget_policies WHERE tenant_id = $1 AND budget_ref = $2`,
		tenantID, budgetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var policies []api.BudgetPolicyResource
	for rows.Next() {
		p, err := scanBudgetPolicyResource(rows)
		if err != nil {
			return nil, err
		}
		policies = append(policies, *p)
	}
	return policies, rows.Err()
}

// Renewal

// nextRenewalAt computes the first period boundary for a budget: one
// duration past the anchor. When the anchor is in the past the boundary may
// already be behind `now`; that is fine — the renewal loop treats a due
// budget as catch-up and advances it to the current period in one step.
func nextRenewalAt(periodStart time.Time, periodDuration string) (time.Time, error) {
	d, err := period.Parse(periodDuration)
	if err != nil {
		return time.Time{}, err
	}
	return d.AddTo(periodStart), nil
}

// RenewDueBudgets renews up to `limit` budgets whose next_renewal_at has
// passed, each in its own transaction. The candidate list is unlocked; the
// per-budget claim is the row lock taken by SELECT ... FOR UPDATE SKIP
// LOCKED, so pods running the sweep concurrently pick disjoint budgets and a
// budget locked by a slow pod is skipped (and picked up by a later sweep)
// rather than blocking. The renewal callback's writes precede the claim's
// commit — see store.RenewalFunc for the crash semantics.
func (s *PGStore) RenewDueBudgets(ctx context.Context, now time.Time, limit int, fn store.RenewalFunc) (int, error) {
	if limit <= 0 {
		limit = 100
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM budgets WHERE next_renewal_at <= $1 ORDER BY next_renewal_at LIMIT $2`,
		now, limit)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	renewed := 0
	for _, id := range ids {
		n, err := s.renewBudget(ctx, now, id, fn)
		if err != nil {
			return renewed, err
		}
		renewed += n
	}
	return renewed, nil
}

// renewBudget claims and renews one due budget. It returns 0 (not an
// error) when another pod holds the row or renewed it in the meantime.
func (s *PGStore) renewBudget(ctx context.Context, now time.Time, id string, fn store.RenewalFunc) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(ctx,
		`SELECT id, tenant_id, name, "limit", period_start, period_duration,
		        renewal_type, max_carry, next_renewal_at, created_at, updated_at
		 FROM budgets WHERE id = $1 FOR UPDATE SKIP LOCKED`, id)
	budget, err := scanBudgetResource(row)
	if errors.Is(err, sql.ErrNoRows) {
		// Locked by another pod mid-renewal: leave it to that pod.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if budget.Spec.NextRenewalAt.After(now) {
		// Renewed (or re-anchored by an update) between the candidate list
		// and the lock.
		return 0, nil
	}

	d, err := period.Parse(budget.Spec.PeriodDuration)
	if err != nil {
		return 0, fmt.Errorf("budget %s: %w", budget.Metadata.ID, err)
	}
	window, err := period.WindowAt(budget.Spec.PeriodStart, d, now)
	if err != nil {
		return 0, fmt.Errorf("budget %s: %w", budget.Metadata.ID, err)
	}

	// The completed period's spend, from the ledger. Computed inside the
	// claim's transaction but from data a concurrent ingest may still be
	// adding to: a charge racing the renewal can be lost from this sum (or
	// lost from the balance by the refill SET). The ledger stays
	// authoritative and reconcile rebuilds the balance from it — the same
	// class of accepted drift as out-of-order flag writes.
	prevSpent, err := sumBudgetCharges(ctx, tx, budget.Metadata.TenantID, budget.Metadata.ID,
		window.PrevStart, window.CurrentStart)
	if err != nil {
		return 0, err
	}

	// Charges already accrued in the new period before this renewal
	// processed the boundary — ingest does not wait for the renewal loop.
	// The refill must subtract them, or the SET erases them from the
	// counter. A charge committed here whose DECRBY lands after the refill
	// is subtracted twice — the mirror of the accepted drift above, in the
	// fail-closed direction, corrected by the next reconcile.
	currentSpent, err := sumBudgetCharges(ctx, tx, budget.Metadata.TenantID, budget.Metadata.ID,
		window.CurrentStart, now)
	if err != nil {
		return 0, err
	}

	if err := fn(ctx, &store.BudgetRenewal{
		Budget:          *budget,
		PrevPeriodStart: window.PrevStart,
		PrevPeriodEnd:   window.CurrentStart,
		PrevSpent:       prevSpent,
		CurrentSpent:    currentSpent,
	}); err != nil {
		return 0, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE budgets SET next_renewal_at = $2, updated_at = now() WHERE id = $1`,
		budget.Metadata.ID, window.NextEnd); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return 1, nil
}

// ListChargeTargets returns the distinct (identity, resource) pairs ever
// charged against a budget. The set is deliberately unbounded in time: a
// user whose last event left the flag at deny can never produce another
// event (admission rejects the request), so only a renewal — not the next
// ingest — can lift that flag; bounding the query would strand those
// identities. At single-cluster scale the distinct pairs per budget are
// bounded by the tenant's active users times resources.
func (s *PGStore) ListChargeTargets(ctx context.Context, tenantID, budgetID string) ([]store.ChargeTarget, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT u.identity, u.resource
		 FROM usage u JOIN usage_charges c ON c.usage_id = u.id
		 WHERE u.tenant_id = $1 AND c.budget_ref = $2`,
		tenantID, budgetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var targets []store.ChargeTarget
	for rows.Next() {
		var identityJSON, resourceJSON []byte
		if err := rows.Scan(&identityJSON, &resourceJSON); err != nil {
			return nil, err
		}
		var target store.ChargeTarget
		if err := json.Unmarshal(identityJSON, &target.Identity); err != nil {
			return nil, fmt.Errorf("parse identity for budget %s: %w", budgetID, err)
		}
		if err := json.Unmarshal(resourceJSON, &target.Resource); err != nil {
			return nil, fmt.Errorf("parse resource for budget %s: %w", budgetID, err)
		}
		// The ledger's identity carries user, groups, and organization; the
		// tenant is the record's scope, not part of the stored JSON, but
		// policy matching needs it (tenant-subject policies).
		target.Identity.Tenant = tenantID
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

// Usage

// SettleUsage persists the usage event and its per-budget charges in one
// round trip. The DO UPDATE on the usage conflict is the idiom that keeps
// RETURNING yielding the id on redelivery (DO NOTHING returns no row); the
// update writes the same value, so nothing changes but the id flows. The
// charge insert settles in argument order — the first charge for a budget
// wins, same as the per-charge loop it replaces — and conflicts within the
// same statement (two policies sharing a budget) are handled by ON CONFLICT
// DO NOTHING exactly like conflicts against previously settled rows.
// RETURNING budget_ref reports exactly the newly-settled charges: the
// caller decrements balances and recomputes flags for those alone.
func (s *PGStore) SettleUsage(ctx context.Context, record *store.UsageRecord, charges []store.UsageCharge) ([]string, error) {
	identity, err := json.Marshal(record.Identity)
	if err != nil {
		return nil, err
	}
	resource, err := json.Marshal(record.Resource)
	if err != nil {
		return nil, err
	}
	usage, err := json.Marshal(record.Usage)
	if err != nil {
		return nil, err
	}
	// A nil attribute map marshals to JSON null, which the NOT NULL column
	// rejects — normalize to the empty object, the same value events
	// without attributes carry.
	attributes := []byte("{}")
	if record.Attributes != nil {
		if attributes, err = json.Marshal(record.Attributes); err != nil {
			return nil, err
		}
	}

	refs := make([]string, len(charges))
	rateRefs := make([]string, len(charges))
	costs := make([]int64, len(charges))
	breakdowns := make([]string, len(charges))
	for i, charge := range charges {
		refs[i] = charge.BudgetRef
		rateRefs[i] = charge.RateRef
		costs[i] = charge.BUCost
		breakdowns[i] = "{}"
		if charge.BUCostBreakdown != nil {
			b, err := json.Marshal(charge.BUCostBreakdown)
			if err != nil {
				return nil, err
			}
			breakdowns[i] = string(b)
		}
	}

	rows, err := s.db.QueryContext(ctx,
		`WITH u AS (
		    INSERT INTO usage (tenant_id, event_id, request_id, "timestamp", identity, resource, usage, attributes)
		    VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		    ON CONFLICT (tenant_id, event_id)
		    DO UPDATE SET event_id = EXCLUDED.event_id
		    RETURNING id
		)
		INSERT INTO usage_charges (usage_id, budget_ref, rate_ref, bu_cost, bu_cost_breakdown)
		SELECT u.id, b.ref, b.rate_ref, b.cost, b.breakdown::jsonb
		FROM u, unnest($9::text[], $10::text[], $11::bigint[], $12::text[]) AS b(ref, rate_ref, cost, breakdown)
		ON CONFLICT (usage_id, budget_ref) DO NOTHING
		RETURNING budget_ref`,
		record.TenantID, record.EventID, record.RequestID, record.Timestamp,
		identity, resource, usage, attributes, pq.Array(refs), pq.Array(rateRefs), pq.Array(costs), pq.Array(breakdowns))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var settled []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		settled = append(settled, ref)
	}
	return settled, rows.Err()
}

// percentileCol is one requested percentile of the per-request bu_cost
// distribution: its response name and its quantile.
type percentileCol struct {
	name string
	q    float64
}

// usageQueryPlan is the derived form of a usage query: the resolved time
// window, the bucketing, the join shape, and the requested percentiles.
// The SQL builder and the row scanner both consume the plan, so the select
// list and the scan order can never disagree.
type usageQueryPlan struct {
	from           time.Time
	to             time.Time
	granularity    string
	bucketExpr     string // empty for total granularity
	byCharge       bool
	percentileCols []percentileCol
	groupBy        []string
	orderBy        string
	direction      string
	limit          int
	offset         int
}

// buildUsageQueryPlan resolves the query's time range, granularity, join
// shape, and percentiles. The percentile names are handler-validated
// against api.PercentileQuantiles and re-checked here (they become quoted
// identifiers in the SQL).
func buildUsageQueryPlan(query *api.UsageQuery) (*usageQueryPlan, error) {
	from, to, err := resolveTimeRange(query)
	if err != nil {
		return nil, err
	}

	granularity := query.Granularity
	if granularity == "" {
		granularity = api.GranularityTotal
	}
	var bucketExpr string
	if granularity != api.GranularityTotal {
		bucketExpr = fmt.Sprintf(`date_trunc('%s', "timestamp")`, granularity)
	}

	// The budget dimension changes the join shape. Without it, the inner
	// query is one row per event with the event's total cost across budgets
	// (charges pre-aggregated per event), so requests count events and
	// usage maps are summed once per event. With it — group_by containing
	// budget, or a budget filter — rows become (event x charge): each
	// budget group sees the events charged to it, bu_cost is that budget's
	// charge, and requests counts events per budget (an event charging two
	// budgets counts once in each, so budget groups overlap — unlike the
	// per-event dimensions, which partition). The LEFT JOIN keeps events
	// with no charges visible as an empty-budget group: the
	// unmetered-traffic view.
	chargeDim := false
	for _, dim := range query.GroupBy {
		if dim == "budget" || dim == "rate" {
			chargeDim = true
		}
	}

	var percentileCols []percentileCol
	if query.Percentiles != "" {
		for _, name := range strings.Split(query.Percentiles, ",") {
			q, ok := api.PercentileQuantiles[name]
			if !ok {
				return nil, fmt.Errorf("invalid percentile %q", name)
			}
			percentileCols = append(percentileCols, percentileCol{name: name, q: q})
		}
	}

	limit := query.Limit
	if limit <= 0 {
		limit = 100
	}

	return &usageQueryPlan{
		from:           from,
		to:             to,
		granularity:    granularity,
		bucketExpr:     bucketExpr,
		byCharge:       chargeDim || query.Budget != "",
		percentileCols: percentileCols,
		groupBy:        query.GroupBy,
		orderBy:        query.OrderBy,
		direction:      query.Direction,
		limit:          limit,
		offset:         query.Offset,
	}, nil
}

// innerSelect builds the per-event (or per-charge) projection: the bucket,
// the group dimensions, the usage map, and the per-row cost the outer
// aggregation consumes.
func (p *usageQueryPlan) innerSelect() []string {
	inner := make([]string, 0, len(p.groupBy)+3)
	if p.bucketExpr != "" {
		inner = append(inner, p.bucketExpr+" AS bucket")
	}
	for _, dim := range p.groupBy {
		inner = append(inner, dimensionExpr(dim)+` AS "`+dim+`"`)
	}
	inner = append(inner, "u.usage")
	if p.byCharge {
		inner = append(inner, "COALESCE(c.bu_cost, 0) AS bu_cost", "c.bu_cost_breakdown")
	} else {
		inner = append(inner, "COALESCE(c.cost, 0) AS bu_cost", "c.breakdown AS bu_cost_breakdown")
	}
	return inner
}

// outerGroup is the aggregation key: the bucket when a granularity is
// active, then the group dimensions.
func (p *usageQueryPlan) outerGroup() []string {
	group := make([]string, 0, len(p.groupBy)+1)
	if p.bucketExpr != "" {
		group = append(group, "bucket")
	}
	for _, dim := range p.groupBy {
		group = append(group, `"`+dim+`"`)
	}
	return group
}

// outerSelect builds the aggregate projection: the group keys, the
// metrics, the untruncated group count, and the requested percentiles —
// ordered-set aggregates composing with the GROUP BY, so each bucket or
// group gets its own distribution and the flat query gets one over the
// whole window.
func (p *usageQueryPlan) outerSelect() []string {
	selects := append([]string{}, p.outerGroup()...)
	selects = append(selects,
		"count(*) AS requests",
		"jsonb_sum_agg(usage) AS usage_agg",
		"sum(bu_cost) AS bu_cost",
		// The spend decomposed per cost dimension: the per-event (or
		// per-charge, under the budget dimension) breakdowns frozen at
		// charge time, summed over the group. NULL rows (unmetered
		// events) leave the aggregate at its '{}' init.
		"jsonb_sum_agg(bu_cost_breakdown) AS bu_cost_breakdown",
		// The group count before the limit truncates rows — a window
		// function, so it rides the same scan (a separate COUNT would run
		// the whole aggregation twice). Window functions evaluate before
		// LIMIT, so each row carries the untruncated total and the client
		// can detect truncation: len(data) < total.
		"COUNT(*) OVER () AS total_groups",
	)
	for _, pc := range p.percentileCols {
		selects = append(selects,
			fmt.Sprintf("percentile_cont(%v) WITHIN GROUP (ORDER BY bu_cost) AS %q", pc.q, pc.name))
	}
	return selects
}

// fromClause picks the join shape: charges pre-aggregated per event (one
// row per event) unless the budget dimension or filter is active, in which
// case rows become (event x charge).
func (p *usageQueryPlan) fromClause() string {
	if p.byCharge {
		return " FROM usage u LEFT JOIN usage_charges c ON c.usage_id = u.id"
	}
	return " FROM usage u" +
		" LEFT JOIN (SELECT usage_id, sum(bu_cost) AS cost, jsonb_sum_agg(bu_cost_breakdown) AS breakdown" +
		" FROM usage_charges GROUP BY usage_id) c" +
		" ON c.usage_id = u.id"
}

// usageFilters builds the WHERE clauses and their bind arguments: the
// tenant and time window first, then the optional identity, resource, and
// budget filters in a fixed order.
func usageFilters(tenantID string, query *api.UsageQuery, p *usageQueryPlan) ([]string, []any) {
	where := []string{"tenant_id = $1", `"timestamp" >= $2`, `"timestamp" <= $3`}
	args := []any{tenantID, p.from, p.to}
	argN := 4

	add := func(predicate string, value string) {
		where = append(where, fmt.Sprintf(predicate, argN))
		args = append(args, value)
		argN++
	}
	if query.User != "" {
		add("identity->>'user' = $%d", query.User)
	}
	if query.Group != "" {
		add("identity->'groups' ? $%d", query.Group)
	}
	if query.Org != "" {
		add("identity->>'organization' = $%d", query.Org)
	}
	if query.Model != "" {
		add("resource->>'model' = $%d", query.Model)
	}
	if query.Provider != "" {
		add("resource->>'provider' = $%d", query.Provider)
	}
	if query.Budget != "" {
		add("c.budget_ref = $%d", query.Budget)
	}
	// Attribute filters: one predicate per key — same-key repeats are a
	// disjunction (an event carries a single value per attribute key, so
	// a conjunction could never match), different keys conjoin. Keys are
	// handler-validated (word characters only) before being embedded;
	// values are always bind parameters.
	for _, key := range slices.Sorted(maps.Keys(query.Attributes)) {
		where = append(where, fmt.Sprintf("attributes->>'%s' = ANY($%d)", key, argN))
		args = append(args, pq.Array(query.Attributes[key]))
		argN++
	}
	return where, args
}

// orderClause builds the ORDER BY. Default ordering is the group keys
// (deterministic pagination). order_by sorts by an aggregate metric — the
// top-N leaderboard — with the group keys as the tiebreaker so pages stay
// stable. With a time granularity the bucket leads: the series stays
// chronological (oldest to newest) and the metric ranks the groups within
// each bucket, so charting code can consume rows in arrival order. The
// value is handler-validated against an allowlist (bu_cost, requests)
// before it reaches SQL.
func (p *usageQueryPlan) orderClause() string {
	outerGroup := p.outerGroup()
	orderBy := strings.Join(outerGroup, ", ")
	if p.orderBy != "" {
		direction := "DESC"
		if p.direction == "asc" {
			direction = "ASC"
		}
		metric := p.orderBy + " " + direction
		if p.bucketExpr != "" {
			// outerGroup[0] is the bucket; keep it first.
			dims := strings.Join(outerGroup[1:], ", ")
			if dims != "" {
				orderBy = "bucket, " + metric + ", " + dims
			} else {
				orderBy = "bucket, " + metric
			}
		} else {
			orderBy = metric + ", " + orderBy
		}
	}
	return orderBy
}

// scanUsageBuckets decodes result rows into buckets: the bucket timestamp,
// the dimension values, the metrics, the untruncated total, and the
// percentile columns — in the exact order outerSelect emits them.
func scanUsageBuckets(rows *sql.Rows, p *usageQueryPlan) ([]api.UsageBucket, int64, error) {
	// Initialized non-nil: an empty result marshals as [], never null —
	// the ADR's "data array is always returned".
	data := make([]api.UsageBucket, 0)
	var total int64
	for rows.Next() {
		var b api.UsageBucket
		var usageJSON []byte
		var breakdownJSON []byte
		pctValues := make([]float64, len(p.percentileCols))

		scanArgs := make([]any, 0)
		if p.granularity != api.GranularityTotal {
			var bucket time.Time
			scanArgs = append(scanArgs, &bucket)
		}
		for range p.groupBy {
			var dim string
			scanArgs = append(scanArgs, &dim)
		}
		scanArgs = append(scanArgs, &b.Requests, &usageJSON, &b.BUCost, &breakdownJSON, &total)
		for i := range pctValues {
			scanArgs = append(scanArgs, &pctValues[i])
		}

		if err := rows.Scan(scanArgs...); err != nil {
			return nil, 0, err
		}
		if len(p.percentileCols) > 0 {
			b.Percentiles = make(map[string]float64, len(p.percentileCols))
			for i, pc := range p.percentileCols {
				b.Percentiles[pc.name] = pctValues[i]
			}
		}

		if p.granularity != api.GranularityTotal {
			b.Bucket = scanArgs[0].(*time.Time).Format(time.RFC3339)
		}
		b.Dimensions = make(map[string]string)
		dimOffset := 0
		if p.granularity != api.GranularityTotal {
			dimOffset = 1
		}
		for i, dim := range p.groupBy {
			b.Dimensions[dim] = *scanArgs[dimOffset+i].(*string)
		}
		if err := json.Unmarshal(usageJSON, &b.Usage); err != nil {
			return nil, 0, err
		}
		// The breakdown is absent (not {}) when the group aggregated only
		// unmetered events — omitempty keeps the field out of the response.
		if len(breakdownJSON) > 0 {
			var breakdown map[string]int64
			if err := json.Unmarshal(breakdownJSON, &breakdown); err != nil {
				return nil, 0, err
			}
			if len(breakdown) > 0 {
				b.BUCostBreakdown = breakdown
			}
		}
		data = append(data, b)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return data, total, nil
}

func (s *PGStore) QueryUsage(ctx context.Context, tenantID string, query *api.UsageQuery) (*api.UsageResult, error) {
	plan, err := buildUsageQueryPlan(query)
	if err != nil {
		return nil, err
	}

	where, args := usageFilters(tenantID, query, plan)
	q := "SELECT " + strings.Join(plan.outerSelect(), ", ") +
		" FROM (SELECT " + strings.Join(plan.innerSelect(), ", ") +
		plan.fromClause() +
		" WHERE " + strings.Join(where, " AND ") +
		") per_event"
	if outerGroup := plan.outerGroup(); len(outerGroup) > 0 {
		q += " GROUP BY " + strings.Join(outerGroup, ", ")
		q += " ORDER BY " + plan.orderClause()
	} else {
		// Ungrouped aggregates return one row even over an empty window —
		// SQL's artifact, with NULL sums and NULL percentiles the scanner
		// cannot decode. HAVING filters that row, so an empty flat query
		// returns zero rows like the grouped shapes do (data: null,
		// total: 0). Window functions evaluate after HAVING, so
		// COUNT(*) OVER () never runs on the filtered row.
		q += " HAVING count(*) > 0"
	}
	q += fmt.Sprintf(" LIMIT %d", plan.limit)
	if plan.offset > 0 {
		q += fmt.Sprintf(" OFFSET %d", plan.offset)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	data, total, err := scanUsageBuckets(rows, plan)
	if err != nil {
		return nil, err
	}

	// groupBy nil (flat query) would marshal as null — [] instead.
	groupBy := query.GroupBy
	if groupBy == nil {
		groupBy = []string{}
	}
	return &api.UsageResult{
		Range:       api.UsageRange{From: plan.from.Format("2006-01-02"), To: plan.to.Format("2006-01-02")},
		Granularity: plan.granularity,
		GroupBy:     groupBy,
		Total:       total,
		Data:        data,
	}, nil
}

func (s *PGStore) DeleteAllUsage(ctx context.Context, tenantID string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage WHERE tenant_id = $1`, tenantID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// helpers

type scanner interface {
	Scan(dest ...any) error
}

// querier is the common subset of *sql.DB and *sql.Tx the ledger-sum
// helper needs, so the renewal claim can run it inside its transaction
// while reconcile runs it on the pool.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// sumBudgetCharges sums a budget's ledger charges for usage events whose
// timestamp falls in the half-open window [from, to).
func sumBudgetCharges(ctx context.Context, q querier, tenantID, budgetID string, from, to time.Time) (int64, error) {
	var sum int64
	err := q.QueryRowContext(ctx,
		`SELECT COALESCE(sum(c.bu_cost), 0)
		 FROM usage_charges c JOIN usage u ON u.id = c.usage_id
		 WHERE u.tenant_id = $1 AND c.budget_ref = $2
		   AND u."timestamp" >= $3 AND u."timestamp" < $4`,
		tenantID, budgetID, from, to).Scan(&sum)
	return sum, err
}

// SumBudgetCharges implements store.Store.
func (s *PGStore) SumBudgetCharges(ctx context.Context, tenantID, budgetID string, from, to time.Time) (int64, error) {
	return sumBudgetCharges(ctx, s.db, tenantID, budgetID, from, to)
}

// SumBudgetChargesForUser implements store.Store: the same window as
// SumBudgetCharges, narrowed to one user's events.
func (s *PGStore) SumBudgetChargesForUser(ctx context.Context, tenantID, budgetID, user string, from, to time.Time) (int64, error) {
	var sum int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(sum(c.bu_cost), 0)
		 FROM usage_charges c JOIN usage u ON u.id = c.usage_id
		 WHERE u.tenant_id = $1 AND c.budget_ref = $2
		   AND u."timestamp" >= $3 AND u."timestamp" < $4
		   AND u.identity->>'user' = $5`,
		tenantID, budgetID, from, to, user).Scan(&sum)
	return sum, err
}

func scanRateResource(s scanner) (*api.RateResource, error) {
	var r api.RateResource
	var itemsJSON []byte
	if err := s.Scan(&r.Metadata.ID, &r.Metadata.TenantID, &r.Spec.Name,
		&itemsJSON, &r.Metadata.CreatedAt, &r.Metadata.UpdatedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(itemsJSON, &r.Spec.Items); err != nil {
		return nil, err
	}
	return &r, nil
}

func scanBudgetResource(s scanner) (*api.BudgetResource, error) {
	var b api.BudgetResource
	if err := s.Scan(&b.Metadata.ID, &b.Metadata.TenantID, &b.Spec.Name,
		&b.Spec.Limit, &b.Spec.PeriodStart, &b.Spec.PeriodDuration,
		&b.Spec.RenewalType, &b.Spec.MaxCarry, &b.Spec.NextRenewalAt,
		&b.Metadata.CreatedAt, &b.Metadata.UpdatedAt); err != nil {
		return nil, err
	}
	return &b, nil
}

func scanBudgetPolicyResource(s scanner) (*api.BudgetPolicyResource, error) {
	var p api.BudgetPolicyResource
	var subjectsJSON, overageJSON []byte
	if err := s.Scan(&p.Metadata.ID, &p.Metadata.TenantID,
		&p.Spec.BudgetRef, &p.Spec.RateRef,
		&subjectsJSON, &overageJSON, &p.Spec.DeductOverage,
		&p.Metadata.CreatedAt, &p.Metadata.UpdatedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(subjectsJSON, &p.Spec.Subjects); err != nil {
		return nil, err
	}
	if len(overageJSON) > 0 {
		p.Spec.Overage = &api.OverageSpec{}
		if err := json.Unmarshal(overageJSON, p.Spec.Overage); err != nil {
			return nil, err
		}
	}
	return &p, nil
}

// dimensionExpr maps a group_by dimension to its SQL expression. Every
// expression COALESCEs to the empty string: events that do not carry the
// dimension group together under "" instead of failing the row scan on
// SQL NULL — the same convention the budget dimension uses for unmetered
// events. The dim is embedded in SQL, so callers must validate it (the
// handler allows word characters, dashes and underscores only, with the
// attr: prefix namespacing event attributes).
func dimensionExpr(dim string) string {
	if name, ok := strings.CutPrefix(dim, "attr:"); ok {
		return "COALESCE(attributes->>'" + name + "', '')"
	}
	switch dim {
	case "user":
		return "COALESCE(identity->>'user', '')"
	case "group":
		return "COALESCE(identity->>'groups', '')"
	case "org":
		return "COALESCE(identity->>'organization', '')"
	case "model":
		return "COALESCE(resource->>'model', '')"
	case "provider":
		return "COALESCE(resource->>'provider', '')"
	case "region":
		return "COALESCE(resource->>'region', '')"
	case "budget":
		return "COALESCE(c.budget_ref, '')"
	case "rate":
		return "COALESCE(c.rate_ref, '')"
	default:
		return "COALESCE(resource->>'" + dim + "', '')"
	}
}

func pgDefaults(pg store.Pagination) (int, int) {
	limit := pg.Limit
	if limit <= 0 {
		limit = 100
	}
	offset := pg.Offset
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func resolveTimeRange(query *api.UsageQuery) (time.Time, time.Time, error) {
	now := time.Now().UTC()
	to := now

	switch query.Range {
	case api.RangeCustom:
		from, err := time.Parse("2006-01-02", query.From)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid from date: %w", err)
		}
		if query.To != "" {
			t, err := time.Parse("2006-01-02", query.To)
			if err != nil {
				return time.Time{}, time.Time{}, fmt.Errorf("invalid to date: %w", err)
			}
			to = t.Add(24*time.Hour - time.Nanosecond)
		}
		return from, to, nil
	case api.Range24h:
		return now.Add(-24 * time.Hour), to, nil
	case api.Range7d, "":
		return now.AddDate(0, 0, -7), to, nil
	case api.Range30d:
		return now.AddDate(0, 0, -30), to, nil
	case api.Range90d:
		return now.AddDate(0, 0, -90), to, nil
	case api.Range180d:
		return now.AddDate(0, 0, -180), to, nil
	case api.Range365d:
		return now.AddDate(0, 0, -365), to, nil
	case api.RangeMTD:
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC), to, nil
	case api.RangeQTD:
		qMonth := ((now.Month()-1)/3)*3 + 1
		return time.Date(now.Year(), qMonth, 1, 0, 0, 0, 0, time.UTC), to, nil
	case api.RangeYTD:
		return time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC), to, nil
	default:
		return time.Time{}, time.Time{}, fmt.Errorf("unknown range: %s", query.Range)
	}
}
