package api

import "time"

type Metadata struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// CreatedBy / UpdatedBy record the authenticated caller behind each
	// mutation — the forwarded proxy identity, empty when none was
	// present. The audit trail for a financial system: who changed the
	// limit, not just when.
	CreatedBy string `json:"created_by,omitempty"`
	UpdatedBy string `json:"updated_by,omitempty"`
}

type Rate struct {
	Name  string     `json:"name"`
	Items []RateItem `json:"items"`
}

type RateItem struct {
	Resource map[string]string `json:"resource"`
	Costs    map[string]int64  `json:"costs"`
	// CatalogRateRef is provenance: the resource_rates_catalog row this item was
	// copied from. Empty on hand-written items. Kept alongside the copied
	// values so a later refresh can re-copy from the current catalog entry.
	// Ignored by matching — it never affects pricing.
	CatalogRateRef string `json:"catalog_rate_ref,omitempty"`
}

type RateResource struct {
	Metadata Metadata `json:"metadata"`
	Spec     Rate     `json:"spec"`
}

// BudgetUtilization reports one budget's current-period spend against its
// opening balance — the ledger-derived mirror of the enforcement balance,
// with the previous period's overage accounting and a burn-rate projection.
type BudgetUtilization struct {
	BudgetID   string            `json:"budget_id"`
	BudgetName string            `json:"budget_name"`
	Limit      int64             `json:"limit"`
	Period     UtilizationPeriod `json:"period"`
	// Opening is what the current period started with: the limit, plus
	// rollover carry, minus carried debt.
	Opening   int64 `json:"opening"`
	Spent     int64 `json:"spent"`
	Remaining int64 `json:"remaining"` // opening - spent; the enforcement balance
	Overage   int64 `json:"overage"`   // spend past the opening balance
	// Utilization is spent/opening; null when the opening is not positive.
	Utilization *float64 `json:"utilization"`
	PrevSpent   int64    `json:"prev_spent"`
	PrevOverage int64    `json:"prev_overage"`
	Carry       int64    `json:"carry"`        // rollover carry granted into this period
	CarriedDebt int64    `json:"carried_debt"` // previous overage deducted (deduct_overage)
	// BurnRate is the average BU/day since the period start; null before
	// 24 hours have elapsed (an extrapolation from less would be noise).
	BurnRate *float64 `json:"burn_rate"`

	// MySpent is the caller's own charges within this budget's current
	// period — set only by the self-scoped view (/my/utilization), where
	// Spent is everyone's spend on a shared budget and the caller needs
	// both to tell "the team is burning it" from "I am". Absent elsewhere.
	MySpent *int64 `json:"my_spent,omitempty"`
	// ProjectedExhaustion is when the remaining balance hits zero at the
	// current burn rate; null when already in overage or no rate yet. May
	// lie beyond the period end — the budget renews first; compare with
	// period.end.
	ProjectedExhaustion *time.Time `json:"projected_exhaustion"`
}

type UtilizationPeriod struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// PolicyWithRates is one budget policy joined with its rate's items — the
// single-round-trip result of policy resolution (budget_policies JOIN
// rates), so per-event accounting does not pay a query per policy.
type PolicyWithRates struct {
	Policy       BudgetPolicyResource
	Items        []RateItem
	OverageItems []RateItem
}

// CatalogRate is one catalog entry: pricing in integer BU per usage unit
// for one resource identity. Its shape is deliberately a RateItem — a rate
// item copied from the catalog is a verbatim copy of resource and costs.
// The resource map carries any dimensions (model, provider, modality,
// region, ...), but every dimension present becomes a required match key
// in the copied item (subset matching): an entry must only carry the
// dimensions the events actually carry, or its copies never match. Catalog
// entries are templates rates are copied from — never referenced by the
// accounting path.
type CatalogRate struct {
	Resource map[string]string `json:"resource"`
	Costs    map[string]int64  `json:"costs"`
}

type ResourceCatalogRate struct {
	Metadata Metadata    `json:"metadata"`
	Spec     CatalogRate `json:"spec"`
}

type Budget struct {
	Name           string    `json:"name"`
	Limit          int64     `json:"limit"`
	PeriodStart    time.Time `json:"period_start"`
	PeriodDuration string    `json:"period_duration"`
	RenewalType    string    `json:"renewal_type"`
	MaxCarry       *int64    `json:"max_carry,omitempty"`

	// NextRenewalAt is the next period boundary at which the Metering
	// Service refills the balance. It is derived from PeriodStart and
	// PeriodDuration by the store on create and update, and advanced by the
	// renewal loop — never set by API clients, and not part of the API
	// contract, hence json:"-".
	NextRenewalAt time.Time `json:"-"`
}

// Budget renewal types (Budget.RenewalType): how the balance resets at a
// period boundary.
const (
	// RenewalDrain resets the balance to the limit each period — use it or
	// lose it.
	RenewalDrain = "drain"
	// RenewalRollover carries unused budget units forward, optionally
	// capped by Budget.MaxCarry.
	RenewalRollover = "rollover"
)

type BudgetResource struct {
	Metadata Metadata `json:"metadata"`
	Spec     Budget   `json:"spec"`
}

type BudgetPolicy struct {
	BudgetRef     string         `json:"budget_ref"`
	RateRef       string         `json:"rate_ref"`
	Subjects      []Subject      `json:"subjects"`
	Overage       *OverageSpec `json:"overage,omitempty"`
	DeductOverage bool           `json:"deduct_overage"`
}

type BudgetPolicyResource struct {
	Metadata Metadata     `json:"metadata"`
	Spec     BudgetPolicy `json:"spec"`
}

// SubjectKind is the closed set of identity kinds a policy subject can have.
// The values are also the admission key segments (admit:{kind}:{name}), which
// the Rust admission crate must mirror exactly.
type SubjectKind string

const (
	SubjectKindUser         SubjectKind = "user"
	SubjectKindGroup        SubjectKind = "group"
	SubjectKindOrganization SubjectKind = "organization"
	SubjectKindTenant       SubjectKind = "tenant"
)

// Valid reports whether the kind is one of the supported subject kinds.
func (k SubjectKind) Valid() bool {
	switch k {
	case SubjectKindUser, SubjectKindGroup, SubjectKindOrganization, SubjectKindTenant:
		return true
	}
	return false
}

type Subject struct {
	Kind SubjectKind `json:"kind"`
	Name string      `json:"name"`
}

type OverageSpec struct {
	RateRef string `json:"rate_ref,omitempty"`
}

// UsageRecord is one row of the usage table: event-level facts, 1:1 with the
// CloudEvent. Per-charge facts live in UsageCharge. Attributes are
// query-only dimensions (filters, group_by): they never influence admission
// or charging.
type UsageRecord struct {
	ID         int64             `json:"id"`
	TenantID   string            `json:"tenant_id"`
	EventID    string            `json:"event_id"`
	RequestID  string            `json:"request_id"`
	Timestamp  time.Time         `json:"timestamp"`
	Identity   map[string]any    `json:"identity"`
	Resource   map[string]string `json:"resource"`
	Usage      map[string]int64  `json:"usage"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// UsageCharge is one row of the usage_charges table: the budget a usage
// event was charged to and what it cost there. The (usage_id, budget_ref)
// unique constraint is the per-charge idempotency marker. BUCostBreakdown holds
// the per-dimension partials that sum to BUCost, frozen at charge time.
// RateRef records which rate table priced the charge — the normal rate or
// the overage rate, so the switch is visible per charge row.
type UsageCharge struct {
	UsageID         int64            `json:"usage_id"`
	BudgetRef       string           `json:"budget_ref"`
	RateRef         string           `json:"rate_ref"`
	BUCost          int64            `json:"bu_cost"`
	BUCostBreakdown map[string]int64 `json:"bu_cost_breakdown,omitempty"`
}

type Identity struct {
	User         string   `json:"user"`
	Groups       []string `json:"groups,omitempty"`
	Organization string   `json:"organization,omitempty"`
	Tenant       string   `json:"tenant,omitempty"`
}

// ChargeTarget is one (identity, resource) pair that has been charged
// against a budget — the unit of admission-flag recompute after a budget's
// balance changes other than through a usage event (renewal, reconciliation).
type ChargeTarget struct {
	Identity Identity
	Resource map[string]string
}

type Listing[T any] struct {
	Limit  int64 `json:"limit"`
	Offset int64 `json:"offset"`
	Total  int64 `json:"total"`
	Items  []T   `json:"items"`
}
