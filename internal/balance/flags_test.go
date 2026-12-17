package balance

import (
	"context"
	"errors"
	"testing"

	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

type failingFlagStore struct {
	*fakeKeyStore
	readErr   store.StoreError
	writeErr  store.StoreError
	deleteErr store.StoreError
}

func (f *failingFlagStore) GetKey(ctx context.Context, tenant, key string) (string, store.StoreError) {
	if f.readErr != nil {
		return "", f.readErr
	}
	return f.fakeKeyStore.GetKey(ctx, tenant, key)
}

func (f *failingFlagStore) SetKey(ctx context.Context, tenant, key, value string) store.StoreError {
	if f.writeErr != nil {
		return f.writeErr
	}
	return f.fakeKeyStore.SetKey(ctx, tenant, key, value)
}

func (f *failingFlagStore) DeleteKey(ctx context.Context, tenant, key string) store.StoreError {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.fakeKeyStore.DeleteKey(ctx, tenant, key)
}

func TestRecomputeTargetsDeletesStaleFlag(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindUser, Name: "alice"}
	key := admission.BuildAdmissionKey(tenantID, subject, resource, "")
	kv := newFakeKeyStore()
	kv.data[key] = string(admission.StateDeny)
	targets := []store.ChargeTarget{{Identity: api.Identity{User: "alice", Tenant: tenantID}, Resource: resource}}
	s := &fakeRenewalStore{rates: map[string]*api.RateResource{}}

	if err := RecomputeTargets(context.Background(), s, kv, tenantID, targets, []api.Subject{subject}, false); err != nil {
		t.Fatal(err)
	}
	if _, exists := kv.data[key]; exists {
		t.Fatal("stale deny flag remains after its policy was removed")
	}
	if !kv.deleted[key] {
		t.Fatal("stale flag was not explicitly deleted")
	}
}

func TestRecomputeTargetsKeepsFlagStillOwnedByPolicy(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindUser, Name: "alice"}
	policy := api.BudgetPolicyResource{Spec: api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "rate-1", Subjects: []api.Subject{subject},
	}}
	s, kv := recomputeFixture(t, map[string]int64{"b1": -1}, []api.BudgetPolicyResource{policy})
	key := admission.BuildAdmissionKey(tenantID, subject, resource, "")
	kv.data[key] = string(admission.StateAllow)
	targets := []store.ChargeTarget{{Identity: api.Identity{User: "alice", Tenant: tenantID}, Resource: resource}}

	if err := RecomputeTargets(context.Background(), s, kv, tenantID, targets, []api.Subject{subject}, false); err != nil {
		t.Fatal(err)
	}
	if kv.deleted[key] {
		t.Fatal("flag still owned by another policy was deleted")
	}
	if got := kv.data[key]; got != string(admission.StateDeny) {
		t.Fatalf("flag = %q, want deny from remaining policy", got)
	}
}

// With an organization on the identity the group flag lives at the qualified
// key ("org/name"); the plain key must stay untouched, or a second identity
// without the organization would read a flag that is not its own.
func TestRecomputeFlag_GroupQualifiedByOrganization(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindGroup, Name: "engineering"}
	identity := api.Identity{Groups: []string{"engineering"}, Organization: "research", Tenant: tenantID}
	policies := []api.BudgetPolicyResource{{Spec: api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "rate-1", Subjects: []api.Subject{subject},
	}}}
	s, kv := recomputeFixture(t, map[string]int64{"b1": -1}, policies)

	if err := recomputeFlag(context.Background(), s, kv, tenantID, identity, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	qualified := admission.BuildAdmissionKey(tenantID, subject, resource, "research")
	plain := admission.BuildAdmissionKey(tenantID, subject, resource, "")
	if got := kv.data[qualified]; got != string(admission.StateDeny) {
		t.Fatalf("qualified group flag = %q, want deny", got)
	}
	if _, exists := kv.data[plain]; exists {
		t.Fatal("plain group flag must not be written for an org-scoped identity")
	}
}

// The stale-flag drop builds its key from the charge target's organization, so
// deleting a group policy clears the qualified key and leaves the plain one.
func TestRecomputeTargetsDeletesQualifiedGroupFlag(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindGroup, Name: "engineering"}
	qualified := admission.BuildAdmissionKey(tenantID, subject, resource, "research")
	plain := admission.BuildAdmissionKey(tenantID, subject, resource, "")
	kv := newFakeKeyStore()
	kv.data[qualified] = string(admission.StateDeny)
	kv.data[plain] = string(admission.StateAllow)
	targets := []store.ChargeTarget{{
		Identity: api.Identity{Groups: []string{"engineering"}, Organization: "research", Tenant: tenantID},
		Resource: resource,
	}}
	s := &fakeRenewalStore{rates: map[string]*api.RateResource{}}

	if err := RecomputeTargets(context.Background(), s, kv, tenantID, targets, []api.Subject{subject}, false); err != nil {
		t.Fatal(err)
	}
	if !kv.deleted[qualified] {
		t.Fatal("qualified group flag was not deleted")
	}
	if got := kv.data[plain]; got != string(admission.StateAllow) {
		t.Fatalf("plain group flag = %q, want it untouched", got)
	}
}

// dropUserKeys: when a user-allocation policy is deleted, its user-scoped
// admission keys must be cleaned up even though they aren't in dropSubjects.
func TestRecomputeTargetsDeletesStaleUserKey(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindGroup, Name: "eng"}

	// The user-allocation policy wrote a user-scoped flag. Now the policy
	// is gone — no policies remain.
	userFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv := newFakeKeyStore()
	kv.data[userFlagKey] = string(admission.StateDeny)

	targets := []store.ChargeTarget{{Identity: api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}, Resource: resource}}
	s := &fakeRenewalStore{rates: map[string]*api.RateResource{}}

	if err := RecomputeTargets(context.Background(), s, kv, tenantID, targets, []api.Subject{subject}, true); err != nil {
		t.Fatal(err)
	}
	if _, exists := kv.data[userFlagKey]; exists {
		t.Fatal("stale user flag remains after user-allocation policy was deleted")
	}
	if !kv.deleted[userFlagKey] {
		t.Fatal("user flag was not explicitly deleted")
	}
}

// dropUserKeys=false must NOT delete user keys — they may belong to another
// policy that is still active.
func TestRecomputeTargetsKeepsUserKeyWhenNotDropping(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindGroup, Name: "eng"}

	userFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv := newFakeKeyStore()
	kv.data[userFlagKey] = string(admission.StateDeny)

	targets := []store.ChargeTarget{{Identity: api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}, Resource: resource}}
	s := &fakeRenewalStore{rates: map[string]*api.RateResource{}}

	if err := RecomputeTargets(context.Background(), s, kv, tenantID, targets, []api.Subject{subject}, false); err != nil {
		t.Fatal(err)
	}
	if kv.deleted[userFlagKey] {
		t.Fatal("user flag was deleted when dropUserKeys=false")
	}
}

func TestFlagStorageErrorsStopRecompute(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindUser, Name: "alice"}
	key := admission.BuildAdmissionKey(tenantID, subject, resource, "")
	targets := []store.ChargeTarget{{Identity: api.Identity{User: "alice", Tenant: tenantID}, Resource: resource}}
	wantErr := store.NewErrInternal("redis unavailable")

	for _, tc := range []struct {
		name string
		kv   *failingFlagStore
	}{
		{"read", &failingFlagStore{fakeKeyStore: newFakeKeyStore(), readErr: wantErr}},
		{"write", &failingFlagStore{fakeKeyStore: newFakeKeyStore(), writeErr: wantErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := writeFlagStates(context.Background(), tc.kv, tenantID, map[string]admission.State{key: admission.StateDeny})
			if !errors.Is(err, wantErr) {
				t.Fatalf("error = %v, want Redis failure", err)
			}
			if _, exists := tc.kv.data[key]; exists {
				t.Fatal("failed flag operation changed stored state")
			}
		})
	}

	kv := &failingFlagStore{fakeKeyStore: newFakeKeyStore(), deleteErr: wantErr}
	kv.data[key] = string(admission.StateDeny)
	s := &fakeRenewalStore{rates: map[string]*api.RateResource{}}
	if err := RecomputeTargets(context.Background(), s, kv, tenantID, targets, []api.Subject{subject}, false); !errors.Is(err, wantErr) {
		t.Fatalf("delete error = %v, want Redis failure", err)
	}
	if got := kv.data[key]; got != string(admission.StateDeny) {
		t.Fatalf("failed delete changed flag to %q", got)
	}
}

// Per-user allocation: the flag recompute reads the per-user balance key,
// not the shared one.
func TestRecomputeFlag_UserAllocationReadsPerUserBalance(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindGroup, Name: "eng"}
	policy := api.BudgetPolicyResource{Spec: api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "rate-1",
		Subjects: []api.Subject{subject},
		Options:  &api.PolicyOptions{Allocation: api.AllocationUser},
	}}

	s, kv := recomputeFixture(t, map[string]int64{}, []api.BudgetPolicyResource{policy})
	// Set the per-user balance key for alice (positive → allow).
	userKey := admission.BuildUserBalanceKey(tenantID, "b1", "alice")
	kv.data[userKey] = "100"
	// Set the shared balance key to negative (would deny if read).
	sharedKey := admission.BuildBalanceKey(tenantID, "b1")
	kv.data[sharedKey] = "-50"

	identity := api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}
	if err := recomputeFlag(context.Background(), s, kv, tenantID, identity, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// User-allocation policies write to user-scoped admission keys, not group keys.
	userFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	if got := kv.data[userFlagKey]; got != string(admission.StateAllow) {
		t.Fatalf("user flag = %q, want allow (per-user balance is positive)", got)
	}
	groupFlagKey := admission.BuildAdmissionKey(tenantID, subject, resource, "")
	if _, exists := kv.data[groupFlagKey]; exists {
		t.Fatal("group flag must not be written for user-allocation policy")
	}
}

// Two users under the same group policy with user allocation must get
// independent admission flags. Recomputing in either order must not
// overwrite the other user's state.
func TestRecomputeFlag_UserAllocationIsolatesTwoUsers(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindGroup, Name: "eng"}
	policy := api.BudgetPolicyResource{Spec: api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "rate-1",
		Subjects: []api.Subject{subject},
		Options:  &api.PolicyOptions{Allocation: api.AllocationUser},
	}}

	s, kv := recomputeFixture(t, map[string]int64{}, []api.BudgetPolicyResource{policy})

	aliceKey := admission.BuildUserBalanceKey(tenantID, "b1", "alice")
	bobKey := admission.BuildUserBalanceKey(tenantID, "b1", "bob")
	kv.data[aliceKey] = "-1"
	kv.data[bobKey] = "100"

	alice := api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}
	bob := api.Identity{User: "bob", Groups: []string{"eng"}, Tenant: tenantID}

	aliceFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	bobFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "bob"}, resource, "")

	for _, tc := range []struct {
		name  string
		order []api.Identity
	}{
		{"alice then bob", []api.Identity{alice, bob}},
		{"bob then alice", []api.Identity{bob, alice}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delete(kv.data, aliceFlagKey)
			delete(kv.data, bobFlagKey)
			kv.written = map[string]bool{}

			for _, id := range tc.order {
				if err := recomputeFlag(context.Background(), s, kv, tenantID, id, resource); err != nil {
					t.Fatalf("recomputeFlag for %s: %v", id.User, err)
				}
			}

			if got := kv.data[aliceFlagKey]; got != string(admission.StateDeny) {
				t.Errorf("alice flag = %q, want deny (balance -1)", got)
			}
			if got := kv.data[bobFlagKey]; got != string(admission.StateAllow) {
				t.Errorf("bob flag = %q, want allow (balance 100)", got)
			}
		})
	}
}

// Mixed policies: a shared policy and a user-allocation policy on the same
// group. The shared policy writes to the group key; the user-allocation
// policy writes to per-user keys.
func TestRecomputeFlag_MixedSharedAndUserAllocation(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindGroup, Name: "eng"}

	sharedPolicy := api.BudgetPolicyResource{Spec: api.BudgetPolicy{
		BudgetRef: "b-shared", RateRef: "rate-1",
		Subjects: []api.Subject{subject},
	}}
	userPolicy := api.BudgetPolicyResource{Spec: api.BudgetPolicy{
		BudgetRef: "b-user", RateRef: "rate-1",
		Subjects: []api.Subject{subject},
		Options:  &api.PolicyOptions{Allocation: api.AllocationUser},
	}}

	s, kv := recomputeFixture(t, map[string]int64{}, []api.BudgetPolicyResource{sharedPolicy, userPolicy})

	// Shared budget has balance, user budget is exhausted.
	kv.data[admission.BuildBalanceKey(tenantID, "b-shared")] = "500"
	kv.data[admission.BuildUserBalanceKey(tenantID, "b-user", "alice")] = "-10"

	alice := api.Identity{User: "alice", Groups: []string{"eng"}, Tenant: tenantID}
	if err := recomputeFlag(context.Background(), s, kv, tenantID, alice, resource); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	groupFlagKey := admission.BuildAdmissionKey(tenantID, subject, resource, "")
	if got := kv.data[groupFlagKey]; got != string(admission.StateAllow) {
		t.Errorf("group flag = %q, want allow (shared budget positive)", got)
	}

	userFlagKey := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	if got := kv.data[userFlagKey]; got != string(admission.StateDeny) {
		t.Errorf("user flag = %q, want deny (per-user budget exhausted)", got)
	}
}

func TestRecomputeFlagRejectsUnreadableBalance(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	subject := api.Subject{Kind: api.SubjectKindUser, Name: "alice"}
	policy := api.BudgetPolicyResource{Spec: api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "rate-1", Subjects: []api.Subject{subject},
	}}
	s, baseKV := recomputeFixture(t, map[string]int64{"b1": -1}, []api.BudgetPolicyResource{policy})
	flagKey := admission.BuildAdmissionKey(tenantID, subject, resource, "")
	baseKV.data[flagKey] = string(admission.StateDeny)
	identity := api.Identity{User: "alice", Tenant: tenantID}
	wantErr := store.NewErrInternal("redis unavailable")

	for _, tc := range []struct {
		name string
		kv   *failingFlagStore
	}{
		{"read failure", &failingFlagStore{fakeKeyStore: baseKV, readErr: wantErr}},
		{"invalid balance", &failingFlagStore{fakeKeyStore: newFakeKeyStore()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "invalid balance" {
				tc.kv.data[admission.BuildBalanceKey(tenantID, "b1")] = "not-a-number"
				tc.kv.data[flagKey] = string(admission.StateDeny)
			}
			err := recomputeFlag(context.Background(), s, tc.kv, tenantID, identity, resource)
			if err == nil {
				t.Fatal("unreadable balance must fail recompute")
			}
			if tc.name == "read failure" && !errors.Is(err, wantErr) {
				t.Fatalf("error = %v, want Redis failure", err)
			}
			if got := tc.kv.data[flagKey]; got != string(admission.StateDeny) {
				t.Fatalf("admission flag changed to %q after balance failure", got)
			}
			if tc.kv.written[flagKey] {
				t.Fatal("admission flag was written after balance failure")
			}
		})
	}
}
