package balance

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/period"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

// --- NewBalance ---

func int64Ptr(v int64) *int64 { return &v }

func TestNewBalance(t *testing.T) {
	cases := []struct {
		name      string
		budget    api.Budget
		deduct    bool
		prevSpent int64
		want      int64
	}{
		{
			name:      "drain resets to limit",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalDrain},
			prevSpent: 400,
			want:      1000,
		},
		{
			name:      "drain ignores overage without deduct_overage",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalDrain},
			prevSpent: 1500, // 500 over
			want:      1000,
		},
		{
			name:      "drain with deduct_overage subtracts overspend",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalDrain},
			deduct:    true,
			prevSpent: 1500,
			want:      500,
		},
		{
			name:      "deduct_overage with no overspend deducts nothing",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalDrain},
			deduct:    true,
			prevSpent: 400,
			want:      1000,
		},
		{
			name:      "rollover carries unused budget",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalRollover},
			prevSpent: 400,
			want:      1600,
		},
		{
			name:      "rollover carries nothing when fully spent",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalRollover},
			prevSpent: 1000,
			want:      1000,
		},
		{
			name:      "rollover carries nothing in overage",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalRollover},
			prevSpent: 1200,
			want:      1000,
		},
		{
			name:      "rollover capped by max_carry",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalRollover, MaxCarry: int64Ptr(100)},
			prevSpent: 400,
			want:      1100,
		},
		{
			name:      "rollover below the cap carries it all",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalRollover, MaxCarry: int64Ptr(900)},
			prevSpent: 400,
			want:      1600,
		},
		{
			name:      "rollover with deduct_overage: carry minus overspend",
			budget:    api.Budget{Limit: 1000, RenewalType: api.RenewalRollover},
			deduct:    true,
			prevSpent: 1200, // 200 over → no carry, 200 deducted
			want:      800,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			policies := []api.BudgetPolicyResource{}
			if c.deduct {
				policies = append(policies, api.BudgetPolicyResource{
					Spec: api.BudgetPolicy{DeductOverage: true},
				})
			}
			if got := NewBalance(c.budget, policies, c.prevSpent); got != c.want {
				t.Fatalf("expected %d, got %d", c.want, got)
			}
		})
	}
}

func TestNewBalance_DeductOverageFirstPolicyWins(t *testing.T) {
	// deduct_overage is per policy but the balance is per budget: the
	// first policy enabling it applies, once — not once per policy.
	budget := api.Budget{Limit: 1000, RenewalType: api.RenewalDrain}
	policies := []api.BudgetPolicyResource{
		{Spec: api.BudgetPolicy{DeductOverage: true}},
		{Spec: api.BudgetPolicy{DeductOverage: true}},
	}
	if got := NewBalance(budget, policies, 1500); got != 500 {
		t.Fatalf("expected 500, got %d", got)
	}
}

// --- Flag recompute ---

// fakeKeyStore is an in-memory KeyStore that records which keys SetKey
// wrote, so tests can assert the write-only-changed rule.
type fakeKeyStore struct {
	data    map[string]string
	written map[string]bool
	deleted map[string]bool
}

func newFakeKeyStore() *fakeKeyStore {
	return &fakeKeyStore{data: map[string]string{}, written: map[string]bool{}, deleted: map[string]bool{}}
}

func (f *fakeKeyStore) SetKey(_ context.Context, _, key, value string) store.StoreError {
	f.data[key] = value
	f.written[key] = true
	return nil
}

func (f *fakeKeyStore) SetKeyNX(_ context.Context, _, key, value string) (bool, store.StoreError) {
	if _, exists := f.data[key]; exists {
		return false, nil
	}
	f.data[key] = value
	return true, nil
}

func (f *fakeKeyStore) GetKey(_ context.Context, _, key string) (string, store.StoreError) {
	if v, ok := f.data[key]; ok {
		return v, nil
	}
	return "", store.NewErrNotFound("key not found")
}

func (f *fakeKeyStore) DeleteKey(_ context.Context, _, key string) store.StoreError {
	delete(f.data, key)
	f.deleted[key] = true
	return nil
}

func (f *fakeKeyStore) DecrKey(_ context.Context, _, key string, value int64) (int64, store.StoreError) {
	v, _ := strconv.ParseInt(f.data[key], 10, 64)
	v -= value
	f.data[key] = strconv.FormatInt(v, 10)
	return v, nil
}

func (f *fakeKeyStore) setBalance(t *testing.T, tenantID, budgetID string, balance int64) {
	t.Helper()
	key := admission.BuildBalanceKey(tenantID, budgetID)
	f.data[key] = strconv.FormatInt(balance, 10)
}

// fakeRenewalStore implements the recompute and rebuild paths of
// store.Store; any other method panics via the nil embedded interface.
type fakeRenewalStore struct {
	store.Store
	policies                []api.BudgetPolicyResource
	budgetPolicies          []api.BudgetPolicyResource
	rates                   map[string]*api.RateResource
	targets                 []store.ChargeTarget
	budget                  *api.BudgetResource
	sumBudgetCharges        func(from, to time.Time) int64
	sumBudgetChargesForUser func(user string, from, to time.Time) int64
	windowTargets           []store.ChargeTarget
}

func (f *fakeRenewalStore) FindPoliciesWithRates(_ context.Context, _ string, _ api.Identity) ([]store.PolicyWithRates, store.StoreError) {
	var resolved []store.PolicyWithRates
	for _, policy := range f.policies {
		rate, ok := f.rates[policy.Spec.RateRef]
		if !ok {
			return nil, store.NewErrInternal(fmt.Sprintf("rate %s does not resolve", policy.Spec.RateRef))
		}
		resolved = append(resolved, store.PolicyWithRates{Policy: policy, Items: rate.Spec.Items})
	}
	return resolved, nil
}

func (f *fakeRenewalStore) FindPoliciesForBudget(_ context.Context, _, _ string) ([]api.BudgetPolicyResource, store.StoreError) {
	return f.budgetPolicies, nil
}

func (f *fakeRenewalStore) GetBudget(_ context.Context, _, id string) (*api.BudgetResource, store.StoreError) {
	if f.budget != nil && f.budget.Metadata.ID == id {
		return f.budget, nil
	}
	return nil, store.NewErrNotFound("not found")
}

func (f *fakeRenewalStore) SumBudgetCharges(_ context.Context, _, _ string, from, to time.Time) (int64, store.StoreError) {
	return f.sumBudgetCharges(from, to), nil
}

func (f *fakeRenewalStore) SumBudgetChargesForUser(_ context.Context, _, _, user string, from, to time.Time) (int64, store.StoreError) {
	if f.sumBudgetChargesForUser != nil {
		return f.sumBudgetChargesForUser(user, from, to), nil
	}
	return 0, nil
}

func (f *fakeRenewalStore) GetRate(_ context.Context, _, id string) (*api.RateResource, store.StoreError) {
	rate, ok := f.rates[id]
	if !ok {
		return nil, store.NewErrNotFound(fmt.Sprintf("rate %s not found", id))
	}
	return rate, nil
}

func (f *fakeRenewalStore) ListChargeTargets(_ context.Context, _, _ string) ([]store.ChargeTarget, store.StoreError) {
	return f.targets, nil
}

func (f *fakeRenewalStore) ListChargeTargetsInWindow(_ context.Context, _, _ string, _, _ time.Time) ([]store.ChargeTarget, store.StoreError) {
	if f.windowTargets != nil {
		return f.windowTargets, nil
	}
	return f.targets, nil
}

// multiBudgetStore wraps a fakeRenewalStore to support GetBudget for
// multiple budget IDs — needed by tests where resolveFlagStates must look
// up budgets from more than one policy.
type multiBudgetStore struct {
	*fakeRenewalStore
	budgets map[string]*api.BudgetResource
}

func (m *multiBudgetStore) GetBudget(_ context.Context, _, id string) (*api.BudgetResource, store.StoreError) {
	if b, ok := m.budgets[id]; ok {
		return b, nil
	}
	return nil, store.NewErrNotFound("not found")
}

const tenantID = "acme-corp"

func recomputeFixture(t *testing.T, balances map[string]int64, policies []api.BudgetPolicyResource) (*fakeRenewalStore, *fakeKeyStore) {
	t.Helper()
	kv := newFakeKeyStore()
	for budgetID, balance := range balances {
		kv.setBalance(t, tenantID, budgetID, balance)
	}
	s := &fakeRenewalStore{
		policies: policies,
		rates: map[string]*api.RateResource{
			"rate-1": {Spec: api.Rate{Name: "rate-1", Items: []api.RateItem{{
				Resource: map[string]string{},
				Costs:    map[string]int64{"input_tokens": 1},
			}}}},
		},
	}
	return s, kv
}

func TestRecomputeFlags_LiftsDenyAfterRenewal(t *testing.T) {
	// The scenario renewal exists for: alice's budget went negative, her
	// flag was written deny, the period renewed, the balance is back at
	// the limit — the recompute must lift the flag to allow.
	policies := []api.BudgetPolicyResource{{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-1",
			RateRef:   "rate-1",
			Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
		},
	}}
	resource := map[string]string{"model": "claude"}
	s, kv := recomputeFixture(t, map[string]int64{"budget-1": 1000}, policies)

	flagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv.data[flagKey] = string(admission.StateDeny)

	if err := recomputeFlag(context.Background(), s, kv, tenantID, api.Identity{User: "alice", Tenant: tenantID}, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := kv.data[flagKey]; got != string(admission.StateAllow) {
		t.Fatalf("expected the deny flag to lift to allow, got %q", got)
	}
}

func TestRecomputeFlags_KeepsDenyFromOtherBudget(t *testing.T) {
	// Two budgets write alice's flag. Renewing budget-1 must not lift the
	// deny driven by budget-2: the fold is over every matching budget's
	// current balance, not just the renewed one.
	soft := &api.OverageSpec{}
	policies := []api.BudgetPolicyResource{
		{
			Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
			Spec: api.BudgetPolicy{
				BudgetRef: "budget-1",
				RateRef:   "rate-1",
				Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
			},
		},
		{
			Metadata: api.Metadata{ID: "p2", TenantID: tenantID},
			Spec: api.BudgetPolicy{
				BudgetRef: "budget-2",
				RateRef:   "rate-1",
				Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
				Overage:   soft,
			},
		},
	}
	resource := map[string]string{"model": "claude"}
	// budget-1 renewed and healthy; budget-2 still in soft overage.
	s, kv := recomputeFixture(t, map[string]int64{"budget-1": 1000, "budget-2": -50}, policies)

	flagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")

	if err := recomputeFlag(context.Background(), s, kv, tenantID, api.Identity{User: "alice", Tenant: tenantID}, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := kv.data[flagKey]; got != string(admission.StateOver) {
		t.Fatalf("expected over (budget-2 soft overage wins the fold), got %q", got)
	}
}

func TestRecomputeFlags_DeductOverageCanStartNegative(t *testing.T) {
	// deduct_overage can renew a budget below its limit — even negative.
	// The recompute must write deny for a hard-enforced policy, not allow.
	policies := []api.BudgetPolicyResource{{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-1",
			RateRef:   "rate-1",
			Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
		},
	}}
	resource := map[string]string{"model": "claude"}
	s, kv := recomputeFixture(t, map[string]int64{"budget-1": -200}, policies)

	flagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv.data[flagKey] = string(admission.StateAllow)

	if err := recomputeFlag(context.Background(), s, kv, tenantID, api.Identity{User: "alice", Tenant: tenantID}, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := kv.data[flagKey]; got != string(admission.StateDeny) {
		t.Fatalf("expected deny for a renewed-negative balance, got %q", got)
	}
}

func TestRecomputeFlags_WritesOnlyChanged(t *testing.T) {
	policies := []api.BudgetPolicyResource{{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-1",
			RateRef:   "rate-1",
			Subjects:  []api.Subject{{Kind: api.SubjectKindTenant, Name: tenantID}},
		},
	}}
	resource := map[string]string{"model": "claude"}
	s, kv := recomputeFixture(t, map[string]int64{"budget-1": 1000}, policies)

	flagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindTenant, Name: tenantID}, resource, "")
	kv.data[flagKey] = string(admission.StateAllow) // already correct

	if err := recomputeFlag(context.Background(), s, kv, tenantID, api.Identity{User: "alice", Tenant: tenantID}, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The write-only-changed rule: SetKey must not be called for a flag
	// whose value already matches.
	if kv.written[flagKey] {
		t.Fatal("expected no write for a flag whose value already matches")
	}
	if got := kv.data[flagKey]; got != string(admission.StateAllow) {
		t.Fatalf("expected allow, got %q", got)
	}
}

func TestRecomputeFlags_FoldsAllSubjectsOfIdentity(t *testing.T) {
	// Alice is in the engineering group and covered by a group policy:
	// the recompute must write both her user key and the group key.
	policies := []api.BudgetPolicyResource{{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-1",
			RateRef:   "rate-1",
			Subjects:  []api.Subject{{Kind: api.SubjectKindGroup, Name: "engineering"}},
		},
	}}
	resource := map[string]string{"model": "claude"}
	s, kv := recomputeFixture(t, map[string]int64{"budget-1": -10}, policies)

	identity := api.Identity{User: "alice", Groups: []string{"engineering"}, Tenant: tenantID}
	if err := recomputeFlag(context.Background(), s, kv, tenantID, identity, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	groupKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindGroup, Name: "engineering"}, resource, "")
	if got := kv.data[groupKey]; got != string(admission.StateDeny) {
		t.Fatalf("expected the group flag to be deny, got %q", got)
	}
}

func TestRecomputeFlags_SkipsBudgetWithoutBalanceState(t *testing.T) {
	// A budget whose balance key is absent (Redis flushed, republish
	// pending) contributes nothing rather than reading as a zero balance.
	policies := []api.BudgetPolicyResource{{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "missing-budget",
			RateRef:   "rate-1",
			Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
		},
	}}
	resource := map[string]string{"model": "claude"}
	s, kv := recomputeFixture(t, nil, policies)

	if err := recomputeFlag(context.Background(), s, kv, tenantID, api.Identity{User: "alice", Tenant: tenantID}, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	flagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	if _, exists := kv.data[flagKey]; exists {
		t.Fatal("a budget without balance state must not produce a flag")
	}
}

func TestRecomputeFlags_RateMismatchLeavesFlagUntouched(t *testing.T) {
	// The policy's rate does not cover the resource: the policy
	// contributes no state, and an existing flag is left as-is (deleting
	// it would fail open).
	policies := []api.BudgetPolicyResource{{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-1",
			RateRef:   "rate-1",
			Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
		},
	}}
	resource := map[string]string{"model": "granite"} // rate-1 is the catch-all — override below
	s, kv := recomputeFixture(t, map[string]int64{"budget-1": -10}, policies)
	// Replace the wildcard rate with one that only covers another model.
	s.rates["rate-1"] = &api.RateResource{
		Spec: api.Rate{Name: "rate-1", Items: []api.RateItem{{
			Resource: map[string]string{"model": "claude"},
			Costs:    map[string]int64{"input_tokens": 1},
		}}},
	}

	flagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv.data[flagKey] = string(admission.StateOver)

	if err := recomputeFlag(context.Background(), s, kv, tenantID, api.Identity{User: "alice", Tenant: tenantID}, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := kv.data[flagKey]; got != string(admission.StateOver) {
		t.Fatalf("expected the flag to be left untouched at over, got %q", got)
	}
}

// --- Reconcile / rebuild ---

// rebuildFixture builds a Sweeper around a budget anchored 130s in the past
// with a PT120S period, so the completed window is [anchor, anchor+120s)
// and the current period started 10s ago. The fake ledger returns
// prevSpent for the completed window and currentSpent for the current one.
func rebuildFixture(t *testing.T, budget api.Budget, policies []api.BudgetPolicyResource, prevSpent, currentSpent int64) (*fakeRenewalStore, *fakeKeyStore) {
	t.Helper()
	budget.PeriodDuration = "PT120S"
	budget.PeriodStart = time.Now().UTC().Add(-130 * time.Second)
	resource := &api.BudgetResource{
		Metadata: api.Metadata{ID: "budget-1", TenantID: tenantID},
		Spec:     budget,
	}

	kv := newFakeKeyStore()
	s := &fakeRenewalStore{
		policies:       policies,
		budgetPolicies: policies,
		rates:          map[string]*api.RateResource{},
		budget:         resource,
		sumBudgetCharges: func(from, to time.Time) int64 {
			if from.Equal(budget.PeriodStart) {
				return prevSpent
			}
			return currentSpent
		},
	}
	return s, kv
}

func TestRebuildBalance(t *testing.T) {
	// The rebuild identity: opening balance (from the completed period's
	// spend) minus the current period's accrued charges — the same value
	// the renewal state machine holds.
	cases := []struct {
		name         string
		budget       api.Budget
		deduct       bool
		prevSpent    int64
		currentSpent int64
		want         int64
	}{
		{"drain", api.Budget{Limit: 300, RenewalType: api.RenewalDrain}, false, 600, 0, 300},
		{"drain with current-period charges", api.Budget{Limit: 300, RenewalType: api.RenewalDrain}, false, 0, 600, -300},
		{"deduct_overage", api.Budget{Limit: 300, RenewalType: api.RenewalDrain}, true, 900, 0, -300},
		{"deduct_overage with current charges", api.Budget{Limit: 300, RenewalType: api.RenewalDrain}, true, 900, 100, -400},
		{"rollover capped", api.Budget{Limit: 300, RenewalType: api.RenewalRollover, MaxCarry: int64Ptr(100)}, false, 30, 50, 350},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			policies := []api.BudgetPolicyResource{}
			if c.deduct {
				policies = append(policies, api.BudgetPolicyResource{Spec: api.BudgetPolicy{DeductOverage: true}})
			}
			s, kv := rebuildFixture(t, c.budget, policies, c.prevSpent, c.currentSpent)

			balance, err := rebuildBalance(context.Background(), s, kv, *s.budget)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if balance != c.want {
				t.Fatalf("expected balance %d, got %d", c.want, balance)
			}
			// The rebuild writes back, so later readers find it.
			if got := kv.data[admission.BuildBalanceKey(tenantID, "budget-1")]; got != strconv.FormatInt(c.want, 10) {
				t.Fatalf("expected the rebuilt balance written back as %d, got %q", c.want, got)
			}
		})
	}
}

func TestRecomputeFlags_RebuildsMissingBalance(t *testing.T) {
	// Redis lost this budget's balance (flush, failover) and the periodic
	// reconcile has not caught up: the flag recompute rebuilds it from the
	// ledger on the spot and derives the state from the rebuilt value,
	// rather than skipping the budget's contribution.
	policies := []api.BudgetPolicyResource{{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-1",
			RateRef:   "rate-1",
			Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
		},
	}}
	budget := api.Budget{Limit: 300, RenewalType: api.RenewalDrain}
	s, kv := rebuildFixture(t, budget, policies, 0, 600) // current period spent 600 → -300
	s.rates["rate-1"] = &api.RateResource{Spec: api.Rate{Name: "rate-1", Items: []api.RateItem{{
		Resource: map[string]string{},
		Costs:    map[string]int64{"input_tokens": 1},
	}}}}

	resource := map[string]string{"model": "claude"}
	if err := recomputeFlag(context.Background(), s, kv, tenantID, api.Identity{User: "alice", Tenant: tenantID}, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	flagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	if got := kv.data[flagKey]; got != string(admission.StateDeny) {
		t.Fatalf("expected deny from the rebuilt balance (-300), got %q", got)
	}
	if got := kv.data[admission.BuildBalanceKey(tenantID, "budget-1")]; got != "-300" {
		t.Fatalf("expected the rebuilt balance -300 written back, got %q", got)
	}
}

func TestRecomputeFlags_SkipsUnresolvableBudgetWithoutBalance(t *testing.T) {
	// A policy whose budget no longer resolves, with no balance state
	// either: skip its contribution rather than failing the recompute.
	policies := []api.BudgetPolicyResource{{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "deleted-budget",
			RateRef:   "rate-1",
			Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
		},
	}}
	resource := map[string]string{"model": "claude"}
	s, kv := recomputeFixture(t, nil, policies)

	if err := recomputeFlag(context.Background(), s, kv, tenantID, api.Identity{User: "alice", Tenant: tenantID}, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	flagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	if _, exists := kv.data[flagKey]; exists {
		t.Fatal("an unresolvable budget must not produce a flag")
	}
}

func TestRebuildBalance_FirstPeriodHasNoCarry(t *testing.T) {
	// A rollover budget still in its first period has no completed window:
	// nothing was saved yet, so the rebuild must not grant carry — the
	// opening is the plain limit, matching what budget creation wrote.
	// (NewBalance with prevSpent=0 would wrongly award the full carry.)
	budget := api.Budget{Limit: 300, RenewalType: api.RenewalRollover, MaxCarry: int64Ptr(100)}
	s, kv := rebuildFixture(t, budget, nil, 0, 50)
	s.budget.Spec.PeriodStart = time.Now().UTC() // anchor now: no boundary has passed

	balance, err := rebuildBalance(context.Background(), s, kv, *s.budget)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := int64(300 - 50); balance != want {
		t.Fatalf("expected balance %d (limit - current spend, no carry), got %d", want, balance)
	}
}

// --- ComputeUtilization ---

func TestComputeUtilization(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	window := period.Window{
		CurrentStart: now.AddDate(0, 0, -10),
		NextEnd:      now.AddDate(0, 0, 20),
		PrevStart:    now.AddDate(0, 0, -40), // a completed period exists
	}

	cases := []struct {
		name            string
		budget          api.Budget
		policies        []api.BudgetPolicyResource
		prevSpent       int64
		spent           int64
		wantOpening     int64
		wantRemaining   int64
		wantOverage     int64
		wantUtilization *float64
		wantCarry       int64
		wantCarriedDebt int64
		wantPrevOverage int64
		wantBurnRate    *float64
		wantProjection  bool
	}{
		{
			name: "healthy drain budget", budget: api.Budget{Limit: 1000, RenewalType: api.RenewalDrain},
			prevSpent: 100, spent: 400,
			wantOpening: 1000, wantRemaining: 600, wantUtilization: f64(0.4),
			wantPrevOverage: 0, wantBurnRate: f64(40), wantProjection: true, // 400 BU / 10 days
		},
		{
			name: "over budget", budget: api.Budget{Limit: 1000, RenewalType: api.RenewalDrain},
			prevSpent: 0, spent: 1300,
			wantOpening: 1000, wantRemaining: -300, wantOverage: 300, wantUtilization: f64(1.3),
			wantBurnRate: f64(130), wantProjection: false, // already in overage
		},
		{
			name: "deduct carries debt", budget: api.Budget{Limit: 1000, RenewalType: api.RenewalDrain},
			policies:  []api.BudgetPolicyResource{{Spec: api.BudgetPolicy{DeductOverage: true}}},
			prevSpent: 1500, spent: 200,
			wantOpening: 500, wantRemaining: 300, wantUtilization: f64(0.4),
			wantCarriedDebt: 500, wantPrevOverage: 500, wantBurnRate: f64(20), wantProjection: true,
		},
		{
			name: "rollover carries unused capped", budget: api.Budget{Limit: 1000, RenewalType: api.RenewalRollover, MaxCarry: int64Ptr(100)},
			prevSpent: 100, spent: 200,
			wantOpening: 1100, wantRemaining: 900, wantUtilization: f64(200.0 / 1100.0),
			wantCarry: 100, wantPrevOverage: 0, wantBurnRate: f64(20), wantProjection: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := api.BudgetResource{Metadata: api.Metadata{ID: "b1", TenantID: "acme-corp"}, Spec: tc.budget}
			u := ComputeUtilization(res, tc.policies, window, tc.prevSpent, tc.spent, now)

			if u.Opening != tc.wantOpening {
				t.Errorf("opening = %d, want %d", u.Opening, tc.wantOpening)
			}
			if u.Remaining != tc.wantRemaining {
				t.Errorf("remaining = %d, want %d", u.Remaining, tc.wantRemaining)
			}
			if u.Overage != tc.wantOverage {
				t.Errorf("overage = %d, want %d", u.Overage, tc.wantOverage)
			}
			if tc.wantUtilization == nil || u.Utilization == nil {
				if (tc.wantUtilization == nil) != (u.Utilization == nil) {
					t.Errorf("utilization = %v, want %v", u.Utilization, tc.wantUtilization)
				}
			} else if *u.Utilization != *tc.wantUtilization {
				t.Errorf("utilization = %v, want %v", *u.Utilization, *tc.wantUtilization)
			}
			if u.Carry != tc.wantCarry {
				t.Errorf("carry = %d, want %d", u.Carry, tc.wantCarry)
			}
			if u.CarriedDebt != tc.wantCarriedDebt {
				t.Errorf("carried debt = %d, want %d", u.CarriedDebt, tc.wantCarriedDebt)
			}
			if u.PrevOverage != tc.wantPrevOverage {
				t.Errorf("prev overage = %d, want %d", u.PrevOverage, tc.wantPrevOverage)
			}
			if tc.wantBurnRate == nil || u.BurnRate == nil {
				if (tc.wantBurnRate == nil) != (u.BurnRate == nil) {
					t.Errorf("burn rate = %v, want %v", u.BurnRate, tc.wantBurnRate)
				}
			} else if *u.BurnRate != *tc.wantBurnRate {
				t.Errorf("burn rate = %v, want %v", *u.BurnRate, *tc.wantBurnRate)
			}
			if (u.ProjectedExhaustion != nil) != tc.wantProjection {
				t.Errorf("projected exhaustion present = %v, want %v", u.ProjectedExhaustion != nil, tc.wantProjection)
			}
		})
	}
}

func f64(v float64) *float64 { return &v }

func TestComputeUtilizationFirstPeriod(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	// First period: PrevStart == CurrentStart — the limit stands, no
	// carry or debt, no burn rate before 24h elapsed.
	window := period.Window{CurrentStart: now.Add(-2 * time.Hour), NextEnd: now.AddDate(0, 0, 30), PrevStart: now.Add(-2 * time.Hour)}
	res := api.BudgetResource{Spec: api.Budget{Limit: 500, RenewalType: api.RenewalRollover}}

	u := ComputeUtilization(res, nil, window, 0, 50, now)

	if u.Opening != 500 || u.Remaining != 450 || u.Carry != 0 || u.CarriedDebt != 0 || u.PrevSpent != 0 {
		t.Errorf("first period: %+v", u)
	}
	if u.BurnRate != nil || u.ProjectedExhaustion != nil {
		t.Errorf("no burn rate or projection before 24h: %+v", u)
	}
}

// Rebuild writes per-user balance keys when any policy has user allocation,
// and the flags use user-scoped admission keys so two users are isolated.
func TestRebuild_UserAllocationWritesPerUserBalances(t *testing.T) {
	userPolicy := api.BudgetPolicyResource{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-1", RateRef: "rate-1",
			Subjects: []api.Subject{{Kind: api.SubjectKindGroup, Name: "eng"}},
			Options:  &api.PolicyOptions{Allocation: api.AllocationUser},
		},
	}
	budget := api.Budget{Limit: 1000, RenewalType: api.RenewalDrain}
	s, kv := rebuildFixture(t, budget, []api.BudgetPolicyResource{userPolicy}, 0, 0)
	s.rates["rate-1"] = &api.RateResource{Spec: api.Rate{Name: "rate-1", Items: []api.RateItem{{
		Resource: map[string]string{},
		Costs:    map[string]int64{"input_tokens": 1},
	}}}}
	s.targets = []store.ChargeTarget{
		{Identity: api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}, Resource: map[string]string{"model": "m1"}},
		{Identity: api.Identity{User: "bob", Groups: []string{"eng"}, Tenant: tenantID}, Resource: map[string]string{"model": "m1"}},
	}
	s.sumBudgetChargesForUser = func(user string, from, to time.Time) int64 {
		switch user {
		case "alice":
			return 900 // almost exhausted
		case "bob":
			return 100 // plenty left
		}
		return 0
	}

	if _, err := Rebuild(context.Background(), s, kv, *s.budget); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	aliceBalKey := admission.BuildUserBalanceKey(tenantID, "budget-1", "alice")
	bobBalKey := admission.BuildUserBalanceKey(tenantID, "budget-1", "bob")

	if got := kv.data[aliceBalKey]; got != "100" {
		t.Errorf("alice per-user balance = %q, want 100 (1000 - 900)", got)
	}
	if got := kv.data[bobBalKey]; got != "900" {
		t.Errorf("bob per-user balance = %q, want 900 (1000 - 100)", got)
	}

	// Flags: alice and bob get independent user-scoped admission keys.
	resource := map[string]string{"model": "m1"}
	aliceFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	bobFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "bob"}, resource, "")

	if got := kv.data[aliceFlagKey]; got != string(admission.StateAllow) {
		t.Errorf("alice flag = %q, want allow (balance 100 > 0)", got)
	}
	if got := kv.data[bobFlagKey]; got != string(admission.StateAllow) {
		t.Errorf("bob flag = %q, want allow (balance 900 > 0)", got)
	}

	// No group-level flag should be written.
	groupFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindGroup, Name: "eng"}, resource, "")
	if _, exists := kv.data[groupFlagKey]; exists {
		t.Error("group flag must not be written for user-allocation policy")
	}
}

// Rebuild scopes per-user balance rebuilds to the current billing period and
// deletes stale balance keys (budget-scoped) for users who only had charges
// in previous periods. Admission key cleanup is cross-budget and belongs to
// the reconcile post-pass, not Rebuild.
func TestRebuild_UserAllocationDeletesStaleBalanceKeysOnly(t *testing.T) {
	userPolicy := api.BudgetPolicyResource{
		Metadata: api.Metadata{ID: "p1", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-1", RateRef: "rate-1",
			Subjects: []api.Subject{{Kind: api.SubjectKindGroup, Name: "eng"}},
			Options:  &api.PolicyOptions{Allocation: api.AllocationUser},
		},
	}
	budget := api.Budget{Limit: 1000, RenewalType: api.RenewalDrain}
	s, kv := rebuildFixture(t, budget, []api.BudgetPolicyResource{userPolicy}, 0, 0)
	s.rates["rate-1"] = &api.RateResource{Spec: api.Rate{Name: "rate-1", Items: []api.RateItem{{
		Resource: map[string]string{},
		Costs:    map[string]int64{"input_tokens": 1},
	}}}}

	resource := map[string]string{"model": "m1"}

	// All-time targets: alice, bob, carol all ever charged against the budget.
	s.targets = []store.ChargeTarget{
		{Identity: api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}, Resource: resource},
		{Identity: api.Identity{User: "bob", Groups: []string{"eng"}, Tenant: tenantID}, Resource: resource},
		{Identity: api.Identity{User: "carol", Groups: []string{"eng"}, Tenant: tenantID}, Resource: resource},
	}
	// Current-period targets: only alice is active. Bob and carol had no
	// charges in the current period (they left the group).
	s.windowTargets = []store.ChargeTarget{
		{Identity: api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}, Resource: resource},
	}
	s.sumBudgetChargesForUser = func(user string, from, to time.Time) int64 {
		if user == "alice" {
			return 200
		}
		return 0
	}

	// Seed stale keys for bob and carol as if a previous rebuild wrote them.
	bobBalKey := admission.BuildUserBalanceKey(tenantID, "budget-1", "bob")
	carolBalKey := admission.BuildUserBalanceKey(tenantID, "budget-1", "carol")
	bobFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "bob"}, resource, "")
	carolFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "carol"}, resource, "")
	kv.data[bobBalKey] = "500"
	kv.data[carolBalKey] = "-100"
	kv.data[bobFlagKey] = string(admission.StateAllow)
	kv.data[carolFlagKey] = string(admission.StateDeny)

	if _, err := Rebuild(context.Background(), s, kv, *s.budget); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Alice's balance was rebuilt (1000 - 200 = 800).
	aliceBalKey := admission.BuildUserBalanceKey(tenantID, "budget-1", "alice")
	if got := kv.data[aliceBalKey]; got != "800" {
		t.Errorf("alice per-user balance = %q, want 800", got)
	}

	// Bob and carol's balance keys were deleted (budget-scoped, safe per-budget).
	if !kv.deleted[bobBalKey] {
		t.Error("expected bob's balance key deletion to be recorded")
	}
	if !kv.deleted[carolBalKey] {
		t.Error("expected carol's balance key deletion to be recorded")
	}

	// Admission keys are NOT deleted by Rebuild — they are cross-budget and
	// belong to the reconcile post-pass (cleanupOrphanedAdmissionKeys).
	if kv.deleted[bobFlagKey] {
		t.Error("Rebuild must not delete admission keys — that is the reconcile post-pass's job")
	}
	if kv.deleted[carolFlagKey] {
		t.Error("Rebuild must not delete admission keys — that is the reconcile post-pass's job")
	}
}

// cleanupOrphanedAdmissionKeys preserves a deny driven by a different active
// budget. This is the scenario the reviewer flagged: two user-allocation
// budgets for the same group and resource; Alice is stale in budget A but
// actively denied by budget B. Per-budget cleanup must not remove budget B's
// deny. The cross-budget resolution inside cleanupOrphanedAdmissionKeys
// correctly keeps the key.
func TestCleanupOrphanedAdmissionKeys_PreservesDenyFromActiveBudget(t *testing.T) {
	resource := map[string]string{"model": "m1"}

	policyA := api.BudgetPolicyResource{
		Metadata: api.Metadata{ID: "pA", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-A", RateRef: "rate-1",
			Subjects: []api.Subject{{Kind: api.SubjectKindGroup, Name: "eng"}},
			Options:  &api.PolicyOptions{Allocation: api.AllocationUser},
		},
	}
	policyB := api.BudgetPolicyResource{
		Metadata: api.Metadata{ID: "pB", TenantID: tenantID},
		Spec: api.BudgetPolicy{
			BudgetRef: "budget-B", RateRef: "rate-1",
			Subjects: []api.Subject{{Kind: api.SubjectKindGroup, Name: "eng"}},
			Options:  &api.PolicyOptions{Allocation: api.AllocationUser},
		},
	}

	s, kv := recomputeFixture(t, map[string]int64{}, []api.BudgetPolicyResource{policyA, policyB})
	s.budgetPolicies = []api.BudgetPolicyResource{policyA, policyB}

	// Alice's per-user balance: healthy in A, exhausted in B.
	kv.data[admission.BuildUserBalanceKey(tenantID, "budget-A", "alice")] = "100"
	kv.data[admission.BuildUserBalanceKey(tenantID, "budget-B", "alice")] = "-1"

	// Budget B exists so resolveFlagStates can look it up.
	budgetB := &api.BudgetResource{
		Metadata: api.Metadata{ID: "budget-B", TenantID: tenantID},
		Spec:     api.Budget{Limit: 1000},
	}
	// Override GetBudget to return both budgets.
	origBudget := s.budget
	s.budget = origBudget // budget-1 from fixture — but we need budget-B
	// Use a custom store that knows about budget-B.
	multiStore := &multiBudgetStore{
		fakeRenewalStore: s,
		budgets: map[string]*api.BudgetResource{
			"budget-A": {Metadata: api.Metadata{ID: "budget-A", TenantID: tenantID}, Spec: api.Budget{Limit: 1000}},
			"budget-B": budgetB,
		},
	}

	aliceFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv.data[aliceFlagKey] = string(admission.StateDeny)

	// Alice is stale in budget A — this is a candidate for cleanup.
	candidates := []store.ChargeTarget{
		{Identity: api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}, Resource: resource},
	}

	if err := cleanupOrphanedAdmissionKeys(context.Background(), multiStore, kv, candidates); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Alice's admission key must NOT be deleted — budget B still denies her.
	if kv.deleted[aliceFlagKey] {
		t.Fatal("cleanupOrphanedAdmissionKeys deleted Alice's admission key, but budget B still denies her")
	}
	if got := kv.data[aliceFlagKey]; got != string(admission.StateDeny) {
		t.Errorf("alice flag = %q, want deny (budget B exhausted)", got)
	}
}

// cleanupOrphanedAdmissionKeys deletes keys when no policy writes to them.
func TestCleanupOrphanedAdmissionKeys_DeletesTrulyOrphanedKey(t *testing.T) {
	resource := map[string]string{"model": "m1"}

	// No policies match — the user left the group and the policy was updated.
	s, kv := recomputeFixture(t, map[string]int64{}, nil)

	aliceFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv.data[aliceFlagKey] = string(admission.StateDeny)

	candidates := []store.ChargeTarget{
		{Identity: api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}, Resource: resource},
	}

	if err := cleanupOrphanedAdmissionKeys(context.Background(), s, kv, candidates); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !kv.deleted[aliceFlagKey] {
		t.Fatal("orphaned admission key should have been deleted")
	}
}
