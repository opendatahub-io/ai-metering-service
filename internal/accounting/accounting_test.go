package accounting

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

// fakeStore implements only the resolution path of store.Store; any other
// method panics via the nil embedded interface.
type fakeStore struct {
	store.Store
	policies []api.BudgetPolicyResource
	rates    map[string]*api.RateResource
}

func (f *fakeStore) FindPoliciesWithRates(ctx context.Context, tenantID string, identity api.Identity) ([]store.PolicyWithRates, store.StoreError) {
	var resolved []store.PolicyWithRates
	for _, policy := range f.policies {
		rate, ok := f.rates[policy.Spec.RateRef]
		if !ok {
			return nil, store.NewErrInternal(fmt.Sprintf("rate %s does not resolve", policy.Spec.RateRef))
		}
		entry := store.PolicyWithRates{Policy: policy, Items: rate.Spec.Items}
		if policy.Spec.Overage != nil && policy.Spec.Overage.RateRef != "" {
			if ovr, ok := f.rates[policy.Spec.Overage.RateRef]; ok {
				entry.OverageItems = ovr.Spec.Items
			}
		}
		resolved = append(resolved, entry)
	}
	return resolved, nil
}

type fakeKVStore struct {
	balances map[string]int64
}

func (f *fakeKVStore) SetKey(ctx context.Context, tenantID, key, value string) store.StoreError {
	return nil
}
func (f *fakeKVStore) SetKeyNX(ctx context.Context, tenantID, key, value string) (bool, store.StoreError) {
	return true, nil
}
func (f *fakeKVStore) DeleteKey(ctx context.Context, tenantID, key string) store.StoreError {
	return nil
}
func (f *fakeKVStore) DecrKey(ctx context.Context, tenantID, key string, value int64) (int64, store.StoreError) {
	return 0, nil
}
func (f *fakeKVStore) GetKey(ctx context.Context, tenantID, key string) (string, store.StoreError) {
	if f.balances == nil {
		return "", store.NewErrNotFound("key not found")
	}
	if v, ok := f.balances[key]; ok {
		return fmt.Sprintf("%d", v), nil
	}
	return "", store.NewErrNotFound("key not found")
}

func policy(id, budgetRef, rateRef string, subjects ...api.Subject) api.BudgetPolicyResource {
	return api.BudgetPolicyResource{
		Metadata: api.Metadata{ID: id, TenantID: "acme-corp"},
		Spec: api.BudgetPolicy{
			BudgetRef: budgetRef,
			RateRef:   rateRef,
			Subjects:  subjects,
		},
	}
}

func rate(id string, items ...api.RateItem) *api.RateResource {
	return &api.RateResource{
		Metadata: api.Metadata{ID: id, TenantID: "acme-corp"},
		Spec:     api.Rate{Name: id, Items: items},
	}
}

func usageEvent(user string, groups []string, org, model string, usage map[string]int64) *api.CloudEvent {
	return &api.CloudEvent{
		ID: "evt-test",
		Data: api.CloudEventData{
			Identity: api.Identity{
				User:         user,
				Groups:       groups,
				Organization: org,
				Tenant:       "acme-corp",
			},
			Resource: map[string]string{"model": model, "provider": "test"},
			Usage:    usage,
		},
	}
}

func chargeKeys(t *testing.T, charges []ResolvedCharge) []string {
	t.Helper()
	var keys []string
	for _, c := range charges {
		keys = append(keys, c.AdmissionKeys...)
	}
	return keys
}

func assertContains(t *testing.T, items []string, want ...string) {
	t.Helper()
	for _, w := range want {
		found := false
		for _, item := range items {
			if item == w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected %v to contain %q", items, w)
		}
	}
}

func assertNotContains(t *testing.T, items []string, want ...string) {
	t.Helper()
	for _, w := range want {
		for _, item := range items {
			if item == w {
				t.Fatalf("expected %v to NOT contain %q", items, w)
			}
		}
	}
}

func tenantKey(kind, name string, resource map[string]string, org ...string) string {
	o := ""
	if len(org) > 0 {
		o = org[0]
	}
	return admission.BuildAdmissionKey("acme-corp", api.Subject{Kind: api.SubjectKind(kind), Name: name}, resource, o)
}

// --- ResolveCharges ---

func TestResolveCharges_NoPolicies(t *testing.T) {
	s := &fakeStore{rates: map[string]*api.RateResource{}}
	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", usageEvent("alice", nil, "", "claude", map[string]int64{"input_tokens": 10}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(charges) != 0 {
		t.Fatalf("expected no charges, got %+v", charges)
	}
}

func TestResolveCharges_SingleTenantPolicy(t *testing.T) {
	s := &fakeStore{
		policies: []api.BudgetPolicyResource{
			policy("p1", "budget-1", "rate-1", api.Subject{Kind: api.SubjectKindTenant, Name: "acme-corp"}),
		},
		rates: map[string]*api.RateResource{
			"rate-1": rate("rate-1", api.RateItem{
				Resource: map[string]string{"model": "claude"},
				Costs:    map[string]int64{"input_tokens": 3, "output_tokens": 15},
			}),
		},
	}
	event := usageEvent("alice", nil, "", "claude", map[string]int64{"input_tokens": 10, "output_tokens": 4})

	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(charges) != 1 {
		t.Fatalf("expected 1 charge, got %d", len(charges))
	}
	if want := int64(10*3 + 4*15); charges[0].BUCost != want {
		t.Fatalf("expected cost %d, got %d", want, charges[0].BUCost)
	}
	if charges[0].Policy.Spec.BudgetRef != "budget-1" {
		t.Fatalf("expected budget-1, got %s", charges[0].Policy.Spec.BudgetRef)
	}
	assertContains(t, chargeKeys(t, charges), tenantKey("tenant", "acme-corp", event.Data.Resource))
}

func TestResolveCharges_RateDoesNotResolve(t *testing.T) {
	s := &fakeStore{
		policies: []api.BudgetPolicyResource{
			policy("p1", "budget-1", "missing-rate", api.Subject{Kind: api.SubjectKindTenant, Name: "acme-corp"}),
		},
		rates: map[string]*api.RateResource{},
	}
	if _, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", usageEvent("alice", nil, "", "claude", nil)); err == nil {
		t.Fatal("expected an error for an unresolvable rate_ref")
	}
}

func TestResolveCharges_RateItemMismatchSkipsCharge(t *testing.T) {
	// The policy matches the identity, but its rate covers a different
	// model: the policy contributes no charge and no error.
	s := &fakeStore{
		policies: []api.BudgetPolicyResource{
			policy("p1", "budget-1", "rate-1", api.Subject{Kind: api.SubjectKindTenant, Name: "acme-corp"}),
		},
		rates: map[string]*api.RateResource{
			"rate-1": rate("rate-1", api.RateItem{
				Resource: map[string]string{"model": "granite"},
				Costs:    map[string]int64{"input_tokens": 3},
			}),
		},
	}
	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", usageEvent("alice", nil, "", "claude", map[string]int64{"input_tokens": 10}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(charges) != 0 {
		t.Fatalf("expected no charges for a non-matching rate item, got %+v", charges)
	}
}

func TestResolveCharges_MultiplePoliciesChargedIndependently(t *testing.T) {
	// A user policy (BU budget) and a tenant policy (token budget): both
	// match, both charge, each with its own rate and cost.
	s := &fakeStore{
		policies: []api.BudgetPolicyResource{
			policy("p1", "budget-bu", "rate-bu", api.Subject{Kind: api.SubjectKindUser, Name: "alice"}),
			policy("p2", "budget-tokens", "rate-tokens", api.Subject{Kind: api.SubjectKindTenant, Name: "acme-corp"}),
		},
		rates: map[string]*api.RateResource{
			"rate-bu": rate("rate-bu", api.RateItem{
				Resource: map[string]string{},
				Costs:    map[string]int64{"input_tokens": 3, "output_tokens": 15},
			}),
			"rate-tokens": rate("rate-tokens", api.RateItem{
				Resource: map[string]string{},
				Costs:    map[string]int64{"input_tokens": 1, "output_tokens": 1},
			}),
		},
	}
	event := usageEvent("alice", nil, "", "claude", map[string]int64{"input_tokens": 10, "output_tokens": 4})

	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(charges) != 2 {
		t.Fatalf("expected 2 charges, got %d", len(charges))
	}

	byBudget := map[string]int64{}
	for _, c := range charges {
		byBudget[c.Policy.Spec.BudgetRef] = c.BUCost
	}
	if byBudget["budget-bu"] != 10*3+4*15 {
		t.Fatalf("budget-bu: expected 90, got %d", byBudget["budget-bu"])
	}
	if byBudget["budget-tokens"] != 10+4 {
		t.Fatalf("budget-tokens: expected 14, got %d", byBudget["budget-tokens"])
	}

	// The user policy writes only the user flag; the tenant policy only the
	// tenant flag — each charge carries the subjects of its own policy.
	keys := chargeKeys(t, charges)
	assertContains(t, keys, tenantKey("user", "alice", event.Data.Resource))
	assertContains(t, keys, tenantKey("tenant", "acme-corp", event.Data.Resource))
}

func TestResolveCharges_MixedSubjectsPartialMatch(t *testing.T) {
	// One policy subjects alice, bob, and the engineering group. Alice (an
	// engineering member) triggers charges keyed to alice and the group;
	// bob's key must not appear.
	s := &fakeStore{
		policies: []api.BudgetPolicyResource{
			policy("p1", "budget-1", "rate-1",
				api.Subject{Kind: api.SubjectKindUser, Name: "alice"},
				api.Subject{Kind: api.SubjectKindUser, Name: "bob"},
				api.Subject{Kind: api.SubjectKindGroup, Name: "engineering"},
			),
		},
		rates: map[string]*api.RateResource{
			"rate-1": rate("rate-1", api.RateItem{
				Resource: map[string]string{},
				Costs:    map[string]int64{"input_tokens": 1},
			}),
		},
	}
	event := usageEvent("alice", []string{"engineering"}, "", "claude", map[string]int64{"input_tokens": 7})

	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(charges) != 1 {
		t.Fatalf("expected 1 charge, got %d", len(charges))
	}
	if charges[0].BUCost != 7 {
		t.Fatalf("expected cost 7, got %d", charges[0].BUCost)
	}
	keys := chargeKeys(t, charges)
	assertContains(t, keys,
		tenantKey("user", "alice", event.Data.Resource),
		tenantKey("group", "engineering", event.Data.Resource))
	assertNotContains(t, keys, tenantKey("user", "bob", event.Data.Resource))
}

func TestResolveCharges_GroupAndOrgPolicies(t *testing.T) {
	s := &fakeStore{
		policies: []api.BudgetPolicyResource{
			policy("p1", "budget-group", "rate-1", api.Subject{Kind: api.SubjectKindGroup, Name: "engineering"}),
			policy("p2", "budget-org", "rate-1", api.Subject{Kind: api.SubjectKindOrganization, Name: "research"}),
		},
		rates: map[string]*api.RateResource{
			"rate-1": rate("rate-1", api.RateItem{
				Resource: map[string]string{},
				Costs:    map[string]int64{"input_tokens": 2},
			}),
		},
	}
	event := usageEvent("alice", []string{"engineering"}, "research", "claude", map[string]int64{"input_tokens": 5})

	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(charges) != 2 {
		t.Fatalf("expected 2 charges, got %d", len(charges))
	}
	keys := chargeKeys(t, charges)
	assertContains(t, keys,
		tenantKey("group", "engineering", event.Data.Resource, "research"),
		tenantKey("organization", "research", event.Data.Resource))
}

func TestResolveCharges_CatchAllVsExactRateItem(t *testing.T) {
	// The rate offers a catch-all item (empty resource map) and an exact
	// item for the event's model; the exact one (more keys, tighter
	// constraint set) must price the charge.
	s := &fakeStore{
		policies: []api.BudgetPolicyResource{
			policy("p1", "budget-1", "rate-1", api.Subject{Kind: api.SubjectKindTenant, Name: "acme-corp"}),
		},
		rates: map[string]*api.RateResource{
			"rate-1": rate("rate-1",
				api.RateItem{
					Resource: map[string]string{},
					Costs:    map[string]int64{"input_tokens": 1},
				},
				api.RateItem{
					Resource: map[string]string{"model": "claude"},
					Costs:    map[string]int64{"input_tokens": 100},
				},
			),
		},
	}
	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", usageEvent("alice", nil, "", "claude", map[string]int64{"input_tokens": 1}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(charges) != 1 || charges[0].BUCost != 100 {
		t.Fatalf("expected the exact item to price the charge at 100, got %+v", charges)
	}
}

// --- Overage rate selection ---

func TestResolveCharges_OverageRateAppliedWhenBudgetExhausted(t *testing.T) {
	overagePolicy := policy("p1", "budget-1", "rate-normal", api.Subject{Kind: api.SubjectKindTenant, Name: "acme-corp"})
	overagePolicy.Spec.Overage = &api.OverageSpec{RateRef: "rate-overage"}

	s := &fakeStore{
		policies: []api.BudgetPolicyResource{overagePolicy},
		rates: map[string]*api.RateResource{
			"rate-normal":  rate("rate-normal", api.RateItem{Resource: map[string]string{}, Costs: map[string]int64{"input_tokens": 10, "output_tokens": 50}}),
			"rate-overage": rate("rate-overage", api.RateItem{Resource: map[string]string{}, Costs: map[string]int64{"input_tokens": 20, "output_tokens": 100}}),
		},
	}
	event := usageEvent("alice", nil, "", "claude", map[string]int64{"input_tokens": 5, "output_tokens": 2})

	// Budget has remaining balance — normal rate applies.
	kv := &fakeKVStore{balances: map[string]int64{
		"ai-metering:acme-corp:balance:budget-1": 1000,
	}}
	charges, err := ResolveCharges(context.Background(), s, kv, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	normalCost := int64(5*10 + 2*50)
	if charges[0].BUCost != normalCost {
		t.Fatalf("expected normal cost %d, got %d", normalCost, charges[0].BUCost)
	}
	if charges[0].RateRef != "rate-normal" {
		t.Fatalf("expected rate_ref rate-normal, got %s", charges[0].RateRef)
	}

	// Budget exhausted — overage rate applies.
	kv.balances["ai-metering:acme-corp:balance:budget-1"] = -500
	charges, err = ResolveCharges(context.Background(), s, kv, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	overageCost := int64(5*20 + 2*100)
	if charges[0].BUCost != overageCost {
		t.Fatalf("expected overage cost %d, got %d", overageCost, charges[0].BUCost)
	}
	if charges[0].RateRef != "rate-overage" {
		t.Fatalf("expected rate_ref rate-overage, got %s", charges[0].RateRef)
	}

	// Budget exactly at zero — overage rate applies (a limit=0 budget
	// must deny or charge at overage from the first request).
	kv.balances["ai-metering:acme-corp:balance:budget-1"] = 0
	charges, err = ResolveCharges(context.Background(), s, kv, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if charges[0].BUCost != overageCost {
		t.Fatalf("at zero balance expected overage cost %d, got %d", overageCost, charges[0].BUCost)
	}
	if charges[0].RateRef != "rate-overage" {
		t.Fatalf("at zero balance expected rate_ref rate-overage, got %s", charges[0].RateRef)
	}
}

func TestResolveCharges_UserAllocationOverageReadsPerUserBalance(t *testing.T) {
	overagePolicy := policy("p1", "budget-1", "rate-normal", api.Subject{Kind: api.SubjectKindGroup, Name: "eng"})
	overagePolicy.Spec.Overage = &api.OverageSpec{RateRef: "rate-overage"}
	overagePolicy.Spec.Options = &api.PolicyOptions{Allocation: api.AllocationUser}

	s := &fakeStore{
		policies: []api.BudgetPolicyResource{overagePolicy},
		rates: map[string]*api.RateResource{
			"rate-normal":  rate("rate-normal", api.RateItem{Resource: map[string]string{}, Costs: map[string]int64{"input_tokens": 10}}),
			"rate-overage": rate("rate-overage", api.RateItem{Resource: map[string]string{}, Costs: map[string]int64{"input_tokens": 100}}),
		},
	}

	// Shared balance is positive, but alice's per-user balance is exhausted.
	kv := &fakeKVStore{balances: map[string]int64{
		admission.BuildBalanceKey("acme-corp", "budget-1"):              1000,
		admission.BuildUserBalanceKey("acme-corp", "budget-1", "alice"): -50,
	}}
	event := usageEvent("alice", []string{"eng"}, "", "claude", map[string]int64{"input_tokens": 5})
	charges, err := ResolveCharges(context.Background(), s, kv, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if charges[0].RateRef != "rate-overage" {
		t.Fatalf("user-allocation overage: expected rate-overage, got %s", charges[0].RateRef)
	}
	if want := int64(5 * 100); charges[0].BUCost != want {
		t.Fatalf("expected overage cost %d, got %d", want, charges[0].BUCost)
	}
}

func TestResolveCharges_UserAllocationAdmissionKeysAreUserScoped(t *testing.T) {
	p := policy("p1", "budget-1", "rate-1", api.Subject{Kind: api.SubjectKindGroup, Name: "eng"})
	p.Spec.Options = &api.PolicyOptions{Allocation: api.AllocationUser}

	s := &fakeStore{
		policies: []api.BudgetPolicyResource{p},
		rates:    map[string]*api.RateResource{"rate-1": rate("rate-1", api.RateItem{Resource: map[string]string{}, Costs: map[string]int64{"input_tokens": 1}})},
	}
	event := usageEvent("alice", []string{"eng"}, "", "claude", map[string]int64{"input_tokens": 5})
	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp", event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	keys := chargeKeys(t, charges)
	userKey := tenantKey("user", "alice", event.Data.Resource)
	groupKey := tenantKey("group", "eng", event.Data.Resource)
	assertContains(t, keys, userKey)
	assertNotContains(t, keys, groupKey)
}

func TestResolveCharges_NoOverageRateUsesNormalRate(t *testing.T) {
	// Policy has soft overage but no overage rate_ref — normal rate applies
	// even when the budget is exhausted.
	overagePolicy := policy("p1", "budget-1", "rate-normal", api.Subject{Kind: api.SubjectKindTenant, Name: "acme-corp"})
	overagePolicy.Spec.Overage = &api.OverageSpec{}

	s := &fakeStore{
		policies: []api.BudgetPolicyResource{overagePolicy},
		rates: map[string]*api.RateResource{
			"rate-normal": rate("rate-normal", api.RateItem{Resource: map[string]string{}, Costs: map[string]int64{"input_tokens": 10}}),
		},
	}
	kv := &fakeKVStore{balances: map[string]int64{
		"ai-metering:acme-corp:balance:budget-1": -500,
	}}
	charges, err := ResolveCharges(context.Background(), s, kv, "acme-corp",
		usageEvent("alice", nil, "", "claude", map[string]int64{"input_tokens": 5}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if charges[0].BUCost != 50 {
		t.Fatalf("expected normal cost 50, got %d", charges[0].BUCost)
	}
	if charges[0].RateRef != "rate-normal" {
		t.Fatalf("expected rate_ref rate-normal, got %s", charges[0].RateRef)
	}
}

func TestResolveCharges_RateRefTracked(t *testing.T) {
	s := &fakeStore{
		policies: []api.BudgetPolicyResource{
			policy("p1", "budget-1", "rate-1", api.Subject{Kind: api.SubjectKindTenant, Name: "acme-corp"}),
		},
		rates: map[string]*api.RateResource{
			"rate-1": rate("rate-1", api.RateItem{Resource: map[string]string{}, Costs: map[string]int64{"input_tokens": 1}}),
		},
	}
	charges, err := ResolveCharges(context.Background(), s, &fakeKVStore{}, "acme-corp",
		usageEvent("alice", nil, "", "claude", map[string]int64{"input_tokens": 10}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if charges[0].RateRef != "rate-1" {
		t.Fatalf("expected rate_ref rate-1, got %s", charges[0].RateRef)
	}
}

// --- MatchSubjects ---

func TestMatchSubjects_AllKinds(t *testing.T) {
	subjects := []api.Subject{
		{Kind: api.SubjectKindUser, Name: "alice"},
		{Kind: api.SubjectKindUser, Name: "bob"}, // different user: must not match
		{Kind: api.SubjectKindGroup, Name: "engineering"},
		{Kind: api.SubjectKindGroup, Name: "data-science"}, // not a member: must not match
		{Kind: api.SubjectKindOrganization, Name: "research"},
		{Kind: api.SubjectKindTenant, Name: "acme-corp"},
		{Kind: "workspace", Name: "acme-corp"}, // unknown kind: must not match
	}
	identity := api.Identity{
		User:         "alice",
		Groups:       []string{"engineering", "ml-team"},
		Organization: "research",
		Tenant:       "acme-corp",
	}

	matched := MatchSubjects(subjects, identity)

	want := []api.Subject{
		{Kind: api.SubjectKindUser, Name: "alice"},
		{Kind: api.SubjectKindGroup, Name: "engineering"},
		{Kind: api.SubjectKindOrganization, Name: "research"},
		{Kind: api.SubjectKindTenant, Name: "acme-corp"},
	}
	if len(matched) != len(want) {
		t.Fatalf("expected %d matched subjects, got %d: %+v", len(want), len(matched), matched)
	}
	for i, subject := range matched {
		if subject != want[i] {
			t.Errorf("matched[%d]: expected %+v, got %+v", i, want[i], subject)
		}
	}
}

// Group subjects may be org-qualified ("org/name", the first "/" is the
// separator) or plain ("name", matching any organization). Identity group
// names are names, not patterns: a literal "research/eng" group never matches
// a qualified subject, because the subject's slash always reads as
// qualification.
func TestMatchSubjects_QualifiedGroups(t *testing.T) {
	qualified := api.Subject{Kind: api.SubjectKindGroup, Name: "research/eng"}
	otherOrg := api.Subject{Kind: api.SubjectKindGroup, Name: "other/eng"}
	plain := api.Subject{Kind: api.SubjectKindGroup, Name: "eng"}

	withOrg := api.Identity{Groups: []string{"eng"}, Organization: "research", Tenant: "acme-corp"}
	if got := MatchSubjects([]api.Subject{qualified, otherOrg, plain}, withOrg); len(got) != 2 ||
		got[0] != qualified || got[1] != plain {
		t.Fatalf("org research/eng: expected the qualified and the plain subject, got %+v", got)
	}

	noOrg := api.Identity{Groups: []string{"eng"}, Tenant: "acme-corp"}
	if got := MatchSubjects([]api.Subject{qualified, plain}, noOrg); len(got) != 1 || got[0] != plain {
		t.Fatalf("no organization: expected the plain subject only, got %+v", got)
	}

	literalSlash := api.Identity{Groups: []string{"research/eng"}, Tenant: "acme-corp"}
	if got := MatchSubjects([]api.Subject{qualified, plain}, literalSlash); len(got) != 0 {
		t.Fatalf("literal-slash group name must not match either subject, got %+v", got)
	}
}

func TestMatchSubjects_NoMatch(t *testing.T) {
	subjects := []api.Subject{
		{Kind: api.SubjectKindUser, Name: "bob"},
		{Kind: api.SubjectKindGroup, Name: "data-science"},
	}
	identity := api.Identity{
		User:   "alice",
		Groups: []string{"engineering"},
		Tenant: "acme-corp",
	}

	if matched := MatchSubjects(subjects, identity); len(matched) != 0 {
		t.Fatalf("expected no matches, got %+v", matched)
	}
}

// --- MatchRateItem ---

func TestMatchRateItem_ExactMatch(t *testing.T) {
	item := api.RateItem{Resource: map[string]string{"model": "claude", "provider": "anthropic"}, Costs: nil}
	items := []api.RateItem{item}
	if _, ok := MatchRateItem(items, map[string]string{"model": "claude", "provider": "anthropic", "region": "us-east"}); !ok {
		t.Fatal("exact item must match a resource with extra keys")
	}
	if _, ok := MatchRateItem(items, map[string]string{"model": "claude"}); ok {
		t.Fatal("item must not match a resource missing an item key")
	}
	if _, ok := MatchRateItem(items, map[string]string{"model": "granite", "provider": "anthropic"}); ok {
		t.Fatal("item must not match a different value")
	}
}

// A "*" value has no matching semantics: item values compare literally, so a
// stored wildcard (rejected by rate validation, compared literally here as
// defense in depth) matches only a resource literally carrying "*".
func TestMatchRateItem_WildcardValueIsLiteral(t *testing.T) {
	items := []api.RateItem{{Resource: map[string]string{"model": "*", "provider": "anthropic"}}}
	if _, ok := MatchRateItem(items, map[string]string{"model": "claude", "provider": "anthropic"}); ok {
		t.Fatal("literal comparison: a \"*\" value must not match a concrete model")
	}
	if _, ok := MatchRateItem(items, map[string]string{"model": "*", "provider": "anthropic"}); !ok {
		t.Fatal("a resource literally carrying \"*\" matches the literal item")
	}
}

// Among matching items, the one with the most keys — the tightest constraint
// set — prices the event, regardless of list order. This is the fix for the
// wildcard-count tie-break, which could not distinguish a one-key item from a
// two-key item and let list order decide.
func TestMatchRateItem_MostKeysWins(t *testing.T) {
	items := []api.RateItem{
		{Resource: map[string]string{"model": "claude"}},                          // vague, listed first
		{Resource: map[string]string{"model": "claude", "provider": "anthropic"}}, // specific, listed second
		{Resource: map[string]string{}},                                           // catch-all
	}
	item, ok := MatchRateItem(items, map[string]string{"model": "claude", "provider": "anthropic"})
	if !ok {
		t.Fatal("expected a match")
	}
	if len(item.Resource) != 2 {
		t.Fatalf("expected the two-key item to win over the vague one-key item, got %+v", item.Resource)
	}

	// Equal key counts keep the first item in the list.
	tie := []api.RateItem{
		{Resource: map[string]string{"model": "claude", "provider": "anthropic"}, Costs: map[string]int64{"input_tokens": 1}},
		{Resource: map[string]string{"model": "claude", "region": "us-east"}, Costs: map[string]int64{"input_tokens": 2}},
	}
	item, ok = MatchRateItem(tie, map[string]string{"model": "claude", "provider": "anthropic", "region": "us-east"})
	if !ok {
		t.Fatal("expected a match")
	}
	if item.Costs["input_tokens"] != 1 {
		t.Fatalf("expected the first equally-specific item to win, got %+v", item)
	}
}

func TestMatchRateItem_EmptyResourceIsCatchAll(t *testing.T) {
	items := []api.RateItem{
		{Resource: map[string]string{"model": "granite"}},
		{Resource: map[string]string{}}, // matches any resource
	}
	item, ok := MatchRateItem(items, map[string]string{"model": "claude"})
	if !ok {
		t.Fatal("empty-resource item must match")
	}
	if len(item.Resource) != 0 {
		t.Fatalf("expected the empty-resource item (the only match), got %+v", item.Resource)
	}

	// When a concrete item also matches, its tighter constraint set wins
	// over the catch-all.
	both := []api.RateItem{
		{Resource: map[string]string{}},
		{Resource: map[string]string{"model": "claude"}},
	}
	item, ok = MatchRateItem(both, map[string]string{"model": "claude"})
	if !ok {
		t.Fatal("expected a match")
	}
	if item.Resource["model"] != "claude" {
		t.Fatalf("expected the one-key item to beat the catch-all, got %+v", item.Resource)
	}
}

// --- ComputeBUCost ---

func TestComputeBUCost(t *testing.T) {
	usage := map[string]int64{"input_tokens": 10, "output_tokens": 4, "unrelated": 100}
	costs := map[string]int64{"input_tokens": 3, "output_tokens": 15, "unused_key": 7}

	cost, breakdown := ComputeBUCost(usage, costs)
	if cost != 10*3+4*15 {
		t.Fatalf("expected %d, got %d", 10*3+4*15, cost)
	}
	// The breakdown holds the per-dimension partials that sum to the
	// total — priced keys only, at their own rate.
	want := map[string]int64{"input_tokens": 30, "output_tokens": 60}
	if !reflect.DeepEqual(breakdown, want) {
		t.Fatalf("breakdown: got %v, want %v", breakdown, want)
	}
	var sum int64
	for _, v := range breakdown {
		sum += v
	}
	if sum != cost {
		t.Fatalf("breakdown sum %d != total %d", sum, cost)
	}

	if cost, _ := ComputeBUCost(map[string]int64{}, costs); cost != 0 {
		t.Fatalf("expected 0 for empty usage, got %d", cost)
	}
	if cost, breakdown := ComputeBUCost(usage, map[string]int64{}); cost != 0 || len(breakdown) != 0 {
		t.Fatalf("expected 0/empty for empty costs, got %d/%v", cost, breakdown)
	}
	if cost, breakdown := ComputeBUCost(nil, nil); cost != 0 || len(breakdown) != 0 {
		t.Fatalf("expected 0/empty for nil maps, got %d/%v", cost, breakdown)
	}
}
