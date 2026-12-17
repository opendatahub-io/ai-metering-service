package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

// fakeStore implements only the Store methods the ingest path touches; the
// embedded interface makes any other call a loud nil panic rather than a
// silent stub. chargeInserted is consumed one value per InsertUsageCharge
// call, so tests control exactly which charges the (usage_id, budget_ref)
// marker accepts — the first of two same-budget charges, or none for a full
// redelivery.
type fakeStore struct {
	store.Store
	policies          []store.PolicyWithRates
	chargeInserted    []bool
	insertChargeCalls int

	// Balance-rebuild inputs: the budget row and the ledger spend for the
	// current period. getBudgetErr makes the row (and the policy) disappear.
	budget         *api.BudgetResource
	budgetPolicies []api.BudgetPolicyResource
	currentSpent   int64
	spent          func(from, to time.Time) int64
	getBudgetErr   store.StoreError
}

func (s *fakeStore) GetBudget(_ context.Context, _, id string) (*api.BudgetResource, store.StoreError) {
	if s.getBudgetErr != nil {
		return nil, s.getBudgetErr
	}
	if s.budget == nil {
		return &api.BudgetResource{Metadata: api.Metadata{ID: id, TenantID: "acme-corp"}}, nil
	}
	return s.budget, nil
}

func (s *fakeStore) FindPoliciesForBudget(_ context.Context, _, _ string) ([]api.BudgetPolicyResource, store.StoreError) {
	return s.budgetPolicies, nil
}

// spent lets a test vary the ledger sum by window. Without it every window
// returns currentSpent, which is only sound for a budget still in its first
// period (the prev-period query is never made): a rollover test must set this
// or the carry arithmetic would silently use the current-period figure.
func (s *fakeStore) SumBudgetCharges(_ context.Context, _, _ string, from, to time.Time) (int64, store.StoreError) {
	if s.spent != nil {
		return s.spent(from, to), nil
	}
	return s.currentSpent, nil
}

func (s *fakeStore) FindPoliciesWithRates(ctx context.Context, tenantID string, identity api.Identity) ([]store.PolicyWithRates, store.StoreError) {
	return s.policies, nil
}

// SettleUsage mirrors the real CTE's semantics for the tests: each charge
// consumes one chargeInserted flag, in order; the settled refs — those the
// marker accepted — are returned for the handler to decrement.
func (s *fakeStore) SettleUsage(ctx context.Context, record *store.UsageRecord, charges []store.UsageCharge) ([]string, store.StoreError) {
	var settled []string
	for _, charge := range charges {
		inserted := s.chargeInserted[s.insertChargeCalls]
		s.insertChargeCalls++
		if inserted {
			settled = append(settled, charge.BudgetRef)
		}
	}
	return settled, nil
}

// paired joins a policy with its rate's items, the way
// FindPoliciesWithRates delivers them in one query.
func paired(policy api.BudgetPolicyResource, items []api.RateItem) store.PolicyWithRates {
	return store.PolicyWithRates{Policy: policy, Items: items}
}

// fakeKV tracks the one balance counter the overlapping-policy scenario
// drains, and records every admission flag write for assertion.
type fakeKV struct {
	store.KeyStore
	balance   int64
	decrCalls int
	decrKeys  []string
	set       map[string]string
	perKey    map[string]string
	// missing simulates a flushed Redis: the balance counter is absent.
	missing bool
}

func newFakeKV(balance int64) *fakeKV {
	return &fakeKV{balance: balance, set: make(map[string]string), perKey: make(map[string]string)}
}

func (k *fakeKV) DecrKey(ctx context.Context, tenantID, key string, value int64) (int64, store.StoreError) {
	k.decrCalls++
	k.decrKeys = append(k.decrKeys, key)
	if v, ok := k.perKey[key]; ok {
		bal, _ := strconv.ParseInt(v, 10, 64)
		bal -= value
		k.perKey[key] = strconv.FormatInt(bal, 10)
		return bal, nil
	}
	k.balance -= value
	return k.balance, nil
}

func (k *fakeKV) GetKey(ctx context.Context, tenantID, key string) (string, store.StoreError) {
	if v, ok := k.set[key]; ok {
		return v, nil
	}
	if v, ok := k.perKey[key]; ok {
		return v, nil
	}
	if !k.missing && strings.Contains(key, ":balance:") {
		return strconv.FormatInt(k.balance, 10), nil
	}
	return "", store.NewErrNotFound("key not found")
}

func (k *fakeKV) SetKey(ctx context.Context, tenantID, key, value string) store.StoreError {
	k.set[key] = value
	return nil
}

func (k *fakeKV) SetKeyNX(_ context.Context, _, key, value string) (bool, store.StoreError) {
	if _, exists := k.set[key]; exists {
		return false, nil
	}
	if _, exists := k.perKey[key]; exists {
		return false, nil
	}
	k.perKey[key] = value
	return true, nil
}

func (k *fakeKV) DeleteKey(_ context.Context, _, key string) store.StoreError {
	delete(k.set, key)
	delete(k.perKey, key)
	return nil
}

func ingestEvent(t *testing.T, fs *fakeStore, kv *fakeKV, event *api.CloudEvent) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	// Matches the deployed route: /events is registered outside the
	// tenant-scoped group — the tenant comes from the payload.
	router.POST("/events", NewEventsHandler(fs, kv).Ingest)

	body, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code
}

func usageEvent() *api.CloudEvent {
	return &api.CloudEvent{
		SpecVersion: "1.0",
		ID:          "evt-1",
		Source:      "praxis/test",
		Type:        "io.opendatahub.aigateway.usage.v1",
		Time:        time.Now(),
		Data: api.CloudEventData{
			RequestID: "req-1",
			Identity: api.Identity{
				User:   "alice",
				Groups: []string{"team"},
				Tenant: "acme-corp",
			},
			Resource: map[string]string{"model": "m1"},
			Usage:    map[string]int64{"input_tokens": 10},
		},
	}
}

// Two policies resolve for the same identity and reference the same budget:
// a user-level policy with hard enforcement and a group-level policy with
// soft overage. The budget must be charged once (the second charge's ledger
// insert collides on (usage_id, budget_ref)), yet both identity objects'
// flags must be rewritten from the shared budget's post-decrement balance —
// each under its own policy's overage semantics.
func TestIngestOverlappingPoliciesShareBudget(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	userKey := admission.BuildAdmissionKey("acme-corp", api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	groupKey := admission.BuildAdmissionKey("acme-corp", api.Subject{Kind: api.SubjectKindGroup, Name: "team"}, resource, "")

	fs := &fakeStore{
		policies: []store.PolicyWithRates{
			paired(api.BudgetPolicyResource{Spec: api.BudgetPolicy{
				BudgetRef: "shared-budget",
				RateRef:   "r-user",
				Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
				// no overage: hard enforcement
			}}, []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 2}}}),
			paired(api.BudgetPolicyResource{Spec: api.BudgetPolicy{
				BudgetRef: "shared-budget",
				RateRef:   "r-group",
				Subjects:  []api.Subject{{Kind: api.SubjectKindGroup, Name: "team"}},
				Overage:   &api.OverageSpec{},
			}}, []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 3}}}),
		},
		// The user policy's charge inserts and decrements; the group
		// policy's charge collides on the shared budget's marker.
		chargeInserted: []bool{true, false},
	}
	// Balance 10 minus the user policy's cost (10 tokens * 2) goes to -10:
	// negative, so the overage semantics decide each flag's state.
	kv := newFakeKV(10)

	if code := ingestEvent(t, fs, kv, usageEvent()); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}

	if fs.insertChargeCalls != 2 {
		t.Errorf("InsertUsageCharge calls = %d, want 2 (both charges attempted)", fs.insertChargeCalls)
	}
	if kv.decrCalls != 1 {
		t.Errorf("DecrKey calls = %d, want 1 (shared budget charged once)", kv.decrCalls)
	}
	if got, want := kv.set[userKey], string(admission.StateDeny); got != want {
		t.Errorf("user flag = %q, want %q (hard enforcement, negative balance)", got, want)
	}
	if got, want := kv.set[groupKey], string(admission.StateOver); got != want {
		t.Errorf("group flag = %q, want %q (soft overage, negative balance)", got, want)
	}
}

// A full redelivery settles nothing — every charge's marker already exists —
// so no balance moves and no flags are written; the first delivery's writes
// stand.
func TestIngestRedeliveryWritesNoFlags(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	fs := &fakeStore{
		policies: []store.PolicyWithRates{
			paired(api.BudgetPolicyResource{Spec: api.BudgetPolicy{
				BudgetRef: "shared-budget",
				RateRef:   "r-user",
				Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
			}}, []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 2}}}),
		},
		chargeInserted: []bool{false},
	}
	kv := newFakeKV(10)

	if code := ingestEvent(t, fs, kv, usageEvent()); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}

	if kv.decrCalls != 0 {
		t.Errorf("DecrKey calls = %d, want 0", kv.decrCalls)
	}
	if len(kv.set) != 0 {
		t.Errorf("flag writes = %v, want none", kv.set)
	}
}

// overlappingFixture builds the two-policies-one-budget configuration with
// configurable per-token costs, so the ambiguous-pricing warning can be
// exercised with differing and with equal computed costs.
func overlappingFixture(userCost, groupCost int64) (*fakeStore, *fakeKV) {
	resource := map[string]string{"model": "m1"}
	fs := &fakeStore{
		policies: []store.PolicyWithRates{
			paired(api.BudgetPolicyResource{Spec: api.BudgetPolicy{
				BudgetRef: "shared-budget",
				RateRef:   "r-user",
				Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
			}}, []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": userCost}}}),
			paired(api.BudgetPolicyResource{Spec: api.BudgetPolicy{
				BudgetRef: "shared-budget",
				RateRef:   "r-group",
				Subjects:  []api.Subject{{Kind: api.SubjectKindGroup, Name: "team"}},
			}}, []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": groupCost}}}),
		},
		chargeInserted: []bool{true, false},
	}
	return fs, newFakeKV(1000)
}

// When two policies sharing a budget price the same usage differently, the
// collision carries an ambiguous-pricing warning naming both costs — the
// operator-visible signal that the configuration needs aligned rate_refs.
// Equal costs stay silent: either rate prices the event identically.
func TestIngestWarnsOnAmbiguousPricing(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	fs, kv := overlappingFixture(2, 3) // 20 BU vs 30 BU for the event's 10 tokens
	if code := ingestEvent(t, fs, kv, usageEvent()); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}
	if !strings.Contains(buf.String(), "ambiguous pricing") {
		t.Errorf("missing ambiguous-pricing warning in log output:\n%s", buf.String())
	}

	buf.Reset()
	fs, kv = overlappingFixture(2, 2) // 20 BU either way
	if code := ingestEvent(t, fs, kv, usageEvent()); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}
	if strings.Contains(buf.String(), "ambiguous pricing") {
		t.Errorf("unexpected ambiguous-pricing warning for equal costs:\n%s", buf.String())
	}
}

// After a Redis flush the balance counter is gone. A DECRBY would recreate it
// at -cost — a negative balance that reads as overage and denies traffic until
// the next reconcile. The first charge must re-derive the counter from the
// ledger instead, and must not decrement: the ledger already contains the
// charge that was just settled.
func TestIngestRebuildsMissingBalance(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	fs := &fakeStore{
		policies: []store.PolicyWithRates{
			paired(api.BudgetPolicyResource{Spec: api.BudgetPolicy{
				BudgetRef: "shared-budget",
				RateRef:   "r-user",
				Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
			}}, []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 2}}}),
		},
		chargeInserted: []bool{true},
		budget: &api.BudgetResource{
			Metadata: api.Metadata{ID: "shared-budget", TenantID: "acme-corp"},
			Spec: api.Budget{
				Limit:          limit100,
				PeriodStart:    time.Now().UTC().AddDate(0, 0, -1),
				PeriodDuration: "P1M",
				RenewalType:    api.RenewalDrain,
			},
		},
		// The settled charge is already in the ledger: 20 BU spent this period.
		currentSpent: 20,
	}
	kv := newFakeKV(0)
	kv.missing = true

	if code := ingestEvent(t, fs, kv, usageEvent()); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}
	if kv.decrCalls != 0 {
		t.Errorf("DecrKey calls = %d, want 0 (the rebuild already includes this charge)", kv.decrCalls)
	}
	if got, want := kv.set[admission.BuildBalanceKey("acme-corp", "shared-budget")], "80"; got != want {
		t.Errorf("rebuilt balance = %q, want %q (limit 100 - ledger 20)", got, want)
	}
}

const limit100 = int64(100)

// A policy outliving its budget has no counter to repair and nothing to
// charge: the same skip the flag-recompute path takes.
func TestApplyChargeSkipsBudgetThatNoLongerExists(t *testing.T) {
	h := NewEventsHandler(&fakeStore{getBudgetErr: store.NewErrNotFound("not found")}, newFakeKV(0))
	kv := h.kvStore.(*fakeKV)
	kv.missing = true

	balanceKey := admission.BuildBalanceKey("acme-corp", "gone-budget")
	remaining, err := h.applyCharge(context.Background(), "acme-corp", "gone-budget", balanceKey, 10, "")
	if err != nil {
		t.Fatalf("applyCharge: %v", err)
	}
	if remaining != 0 {
		t.Errorf("remaining = %d, want 0", remaining)
	}
	if kv.decrCalls != 0 {
		t.Errorf("DecrKey calls = %d, want 0", kv.decrCalls)
	}
}

// Per-user allocation: the ingest path decrements the per-user balance key
// (balance:{budget_id}:user:{user}) instead of the shared key (balance:{budget_id}).
func TestIngestUserAllocationDecrementsPerUserKey(t *testing.T) {
	resource := map[string]string{"model": "m1"}

	fs := &fakeStore{
		policies: []store.PolicyWithRates{
			paired(api.BudgetPolicyResource{Spec: api.BudgetPolicy{
				BudgetRef: "b1",
				RateRef:   "r1",
				Subjects:  []api.Subject{{Kind: api.SubjectKindGroup, Name: "team"}},
				Options:   &api.PolicyOptions{Allocation: api.AllocationUser},
			}}, []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 2}}}),
		},
		chargeInserted: []bool{true},
		budget: &api.BudgetResource{
			Metadata: api.Metadata{ID: "b1", TenantID: "acme-corp"},
			Spec:     api.Budget{Limit: 100},
		},
	}
	kv := newFakeKV(100)

	if code := ingestEvent(t, fs, kv, usageEvent()); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}

	if kv.decrCalls != 1 {
		t.Fatalf("DecrKey calls = %d, want 1", kv.decrCalls)
	}
	wantKey := admission.BuildUserBalanceKey("acme-corp", "b1", "alice")
	if len(kv.decrKeys) == 0 || kv.decrKeys[0] != wantKey {
		t.Errorf("decremented key = %q, want per-user key %q", kv.decrKeys, wantKey)
	}
	// User-allocation writes to user-scoped admission key, not the group key.
	userFlagKey := admission.BuildAdmissionKey("acme-corp",
		api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	if got := kv.set[userFlagKey]; got != string(admission.StateAllow) {
		t.Errorf("user flag = %q, want allow (balance still positive)", got)
	}
	groupKey := admission.BuildAdmissionKey("acme-corp",
		api.Subject{Kind: api.SubjectKindGroup, Name: "team"}, resource, "")
	if _, exists := kv.set[groupKey]; exists {
		t.Error("group flag must not be written for user-allocation policy")
	}
}

// Two users under the same group policy with user allocation: Alice's
// per-user balance is exhausted, Bob's is healthy. Ingesting both events
// must produce independent flags — deny for Alice, allow for Bob —
// regardless of processing order.
func TestIngestUserAllocationTwoUsersIsolated(t *testing.T) {
	resource := map[string]string{"model": "m1"}

	policySpec := api.BudgetPolicy{
		BudgetRef: "b1",
		RateRef:   "r1",
		Subjects:  []api.Subject{{Kind: api.SubjectKindGroup, Name: "team"}},
		Options:   &api.PolicyOptions{Allocation: api.AllocationUser},
	}
	items := []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 2}}}

	aliceEvent := func(id string) *api.CloudEvent {
		return &api.CloudEvent{
			SpecVersion: "1.0", ID: id, Source: "praxis/test",
			Type: "io.opendatahub.aigateway.usage.v1", Time: time.Now(),
			Data: api.CloudEventData{
				RequestID: "req-" + id,
				Identity:  api.Identity{User: "alice", Groups: []string{"team"}, Tenant: "acme-corp"},
				Resource:  resource, Usage: map[string]int64{"input_tokens": 10},
			},
		}
	}
	bobEvent := func(id string) *api.CloudEvent {
		return &api.CloudEvent{
			SpecVersion: "1.0", ID: id, Source: "praxis/test",
			Type: "io.opendatahub.aigateway.usage.v1", Time: time.Now(),
			Data: api.CloudEventData{
				RequestID: "req-" + id,
				Identity:  api.Identity{User: "bob", Groups: []string{"team"}, Tenant: "acme-corp"},
				Resource:  resource, Usage: map[string]int64{"input_tokens": 10},
			},
		}
	}

	aliceFlagKey := admission.BuildAdmissionKey("acme-corp",
		api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	bobFlagKey := admission.BuildAdmissionKey("acme-corp",
		api.Subject{Kind: api.SubjectKindUser, Name: "bob"}, resource, "")

	for _, tc := range []struct {
		name   string
		first  func(string) *api.CloudEvent
		second func(string) *api.CloudEvent
	}{
		{"alice then bob", aliceEvent, bobEvent},
		{"bob then alice", bobEvent, aliceEvent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStore{
				policies: []store.PolicyWithRates{
					paired(api.BudgetPolicyResource{Spec: policySpec}, items),
				},
				chargeInserted: []bool{true, true},
			}
			kv := newFakeKV(0)
			// Alice's per-user balance: exhausted. Bob's: healthy.
			aliceBalKey := admission.BuildUserBalanceKey("acme-corp", "b1", "alice")
			bobBalKey := admission.BuildUserBalanceKey("acme-corp", "b1", "bob")
			kv.perKey[aliceBalKey] = "-1"
			kv.perKey[bobBalKey] = "500"

			if code := ingestEvent(t, fs, kv, tc.first("evt-1")); code != http.StatusNoContent {
				t.Fatalf("first event: status = %d, want %d", code, http.StatusNoContent)
			}
			// Reset for second event.
			fs.insertChargeCalls = 0
			if code := ingestEvent(t, fs, kv, tc.second("evt-2")); code != http.StatusNoContent {
				t.Fatalf("second event: status = %d, want %d", code, http.StatusNoContent)
			}

			if got := kv.set[aliceFlagKey]; got != string(admission.StateDeny) {
				t.Errorf("alice flag = %q, want deny (balance exhausted)", got)
			}
			if got := kv.set[bobFlagKey]; got != string(admission.StateAllow) {
				t.Errorf("bob flag = %q, want allow (balance healthy)", got)
			}
		})
	}
}
