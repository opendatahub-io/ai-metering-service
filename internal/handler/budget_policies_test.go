package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/config"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

// policyStore serves the budget-policy validation tests: GetBudget and
// GetRate resolve everything, FindPoliciesForBudget returns the configured
// set, and the write methods echo the policy back with an id.
type policyStore struct {
	store.Store
	byBudget   map[string][]api.BudgetPolicyResource
	nextID     int
	policy     *api.BudgetPolicyResource
	targets    []store.ChargeTarget
	deleted    bool
	applicable []store.PolicyWithRates

	getPolicyErr    store.StoreError
	updatePolicyErr store.StoreError
	deletePolicyErr store.StoreError
	listTargetsErr  store.StoreError
}

func (s *policyStore) GetBudget(ctx context.Context, tenantID, id string) (*api.BudgetResource, store.StoreError) {
	return &api.BudgetResource{}, nil
}

func (s *policyStore) GetRate(ctx context.Context, tenantID, id string) (*api.RateResource, store.StoreError) {
	return &api.RateResource{}, nil
}

func (s *policyStore) FindPoliciesForBudget(ctx context.Context, tenantID, budgetID string) ([]api.BudgetPolicyResource, store.StoreError) {
	return s.byBudget[budgetID], nil
}

func (s *policyStore) GetBudgetPolicy(ctx context.Context, tenantID, id string) (*api.BudgetPolicyResource, store.StoreError) {
	if s.getPolicyErr != nil {
		return nil, s.getPolicyErr
	}
	if s.policy == nil {
		return &api.BudgetPolicyResource{Metadata: api.Metadata{ID: id}}, nil
	}
	return s.policy, nil
}

func (s *policyStore) DeleteBudgetPolicy(ctx context.Context, tenantID, id string) store.StoreError {
	if s.deletePolicyErr != nil {
		return s.deletePolicyErr
	}
	s.deleted = true
	return nil
}

func (s *policyStore) ListChargeTargets(ctx context.Context, tenantID, budgetID string) ([]store.ChargeTarget, store.StoreError) {
	if s.listTargetsErr != nil {
		return nil, s.listTargetsErr
	}
	return s.targets, nil
}

func (s *policyStore) ListChargeTargetsInWindow(_ context.Context, _, _ string, _, _ time.Time) ([]store.ChargeTarget, store.StoreError) {
	return s.targets, nil
}

func (s *policyStore) FindPoliciesWithRates(ctx context.Context, tenantID string, identity api.Identity) ([]store.PolicyWithRates, store.StoreError) {
	return s.applicable, nil
}

func (s *policyStore) CreateBudgetPolicy(ctx context.Context, tenantID string, policy *api.BudgetPolicy, actor string) (*api.BudgetPolicyResource, store.StoreError) {
	s.nextID++
	return &api.BudgetPolicyResource{Metadata: api.Metadata{ID: fmt.Sprintf("p%d", s.nextID), CreatedBy: actor, UpdatedBy: actor}, Spec: *policy}, nil
}

func (s *policyStore) UpdateBudgetPolicy(ctx context.Context, tenantID, id string, policy *api.BudgetPolicy, actor string) (*api.BudgetPolicyResource, store.StoreError) {
	if s.updatePolicyErr != nil {
		return nil, s.updatePolicyErr
	}
	return &api.BudgetPolicyResource{Metadata: api.Metadata{ID: id, UpdatedBy: actor}, Spec: *policy}, nil
}

func submitPolicy(t *testing.T, ps *policyStore, method, path string, policy api.BudgetPolicy) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewBudgetPoliciesHandler(ps, nil, &config.Config{})
	router.POST("/policies", RequireTenant(), h.Create)
	router.PUT("/policies/:id", RequireTenant(), h.Update)

	body, err := json.Marshal(policy)
	if err != nil {
		t.Fatalf("marshal policy: %v", err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code
}

func existingPolicy(id, budgetRef, rateRef string, subjects ...api.Subject) api.BudgetPolicyResource {
	return api.BudgetPolicyResource{
		Metadata: api.Metadata{ID: id},
		Spec:     api.BudgetPolicy{BudgetRef: budgetRef, RateRef: rateRef, Subjects: subjects},
	}
}

func subj(kind api.SubjectKind, name string) api.Subject {
	return api.Subject{Kind: kind, Name: name}
}

// The literal case the ADR's creation rule names: the same subject entry in
// two policies referencing one budget with different rate_refs is rejected.
func TestCreatePolicyRejectsSharedSubjectDifferentRate(t *testing.T) {
	ps := &policyStore{byBudget: map[string][]api.BudgetPolicyResource{
		"shared": {existingPolicy("p1", "shared", "r1", subj(api.SubjectKindUser, "alice"))},
	}}
	new := api.BudgetPolicy{BudgetRef: "shared", RateRef: "r2", Subjects: []api.Subject{subj(api.SubjectKindUser, "alice")}}
	if code := submitPolicy(t, ps, http.MethodPost, "/policies", new); code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d (shared subject, different rate)", code, http.StatusBadRequest)
	}
}

// The same shared subject with the same rate_ref is fine: any overlap
// prices the event identically.
func TestCreatePolicyAllowsSharedSubjectSameRate(t *testing.T) {
	ps := &policyStore{byBudget: map[string][]api.BudgetPolicyResource{
		"shared": {existingPolicy("p1", "shared", "r1", subj(api.SubjectKindUser, "alice"))},
	}}
	new := api.BudgetPolicy{BudgetRef: "shared", RateRef: "r1", Subjects: []api.Subject{subj(api.SubjectKindUser, "alice")}}
	if code := submitPolicy(t, ps, http.MethodPost, "/policies", new); code != http.StatusCreated {
		t.Errorf("status = %d, want %d (shared subject, same rate)", code, http.StatusCreated)
	}
}

// A live tenant subject matches every identity in the tenant, so it
// conflicts with any other policy for the same budget at a different rate —
// in both directions.
func TestCreatePolicyRejectsTenantSubjectOverlap(t *testing.T) {
	newTenant := api.BudgetPolicy{BudgetRef: "shared", RateRef: "r2",
		Subjects: []api.Subject{subj(api.SubjectKindTenant, "acme-corp")}}
	existingUser := &policyStore{byBudget: map[string][]api.BudgetPolicyResource{
		"shared": {existingPolicy("p1", "shared", "r1", subj(api.SubjectKindUser, "bob"))},
	}}
	if code := submitPolicy(t, existingUser, http.MethodPost, "/policies", newTenant); code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d (new tenant subject vs existing user policy)", code, http.StatusBadRequest)
	}

	newUser := api.BudgetPolicy{BudgetRef: "shared", RateRef: "r2",
		Subjects: []api.Subject{subj(api.SubjectKindUser, "bob")}}
	existingTenant := &policyStore{byBudget: map[string][]api.BudgetPolicyResource{
		"shared": {existingPolicy("p1", "shared", "r1", subj(api.SubjectKindTenant, "acme-corp"))},
	}}
	if code := submitPolicy(t, existingTenant, http.MethodPost, "/policies", newUser); code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d (new user policy vs existing tenant subject)", code, http.StatusBadRequest)
	}
}

// Cross-level overlaps (user vs group) and dead tenant subjects (naming a
// different tenant) are not provable at write time — creation must not
// reject them; ingest warns if they ever collide with different costs.
func TestCreatePolicyAllowsUndetectableOverlaps(t *testing.T) {
	ps := &policyStore{byBudget: map[string][]api.BudgetPolicyResource{
		"shared": {existingPolicy("p1", "shared", "r1", subj(api.SubjectKindUser, "alice"))},
	}}

	userVsGroup := api.BudgetPolicy{BudgetRef: "shared", RateRef: "r2",
		Subjects: []api.Subject{subj(api.SubjectKindGroup, "team")}}
	if code := submitPolicy(t, ps, http.MethodPost, "/policies", userVsGroup); code != http.StatusCreated {
		t.Errorf("status = %d, want %d (user vs group: membership unknown at write time)", code, http.StatusCreated)
	}

	deadTenant := api.BudgetPolicy{BudgetRef: "shared", RateRef: "r2",
		Subjects: []api.Subject{subj(api.SubjectKindTenant, "other-corp")}}
	if code := submitPolicy(t, ps, http.MethodPost, "/policies", deadTenant); code != http.StatusCreated {
		t.Errorf("status = %d, want %d (tenant subject naming another tenant never matches)", code, http.StatusCreated)
	}
}

// An update changing the rate_ref must not trip on the policy being
// updated — only on genuinely other policies.
func TestUpdatePolicyExcludesSelf(t *testing.T) {
	ps := &policyStore{byBudget: map[string][]api.BudgetPolicyResource{
		"shared": {existingPolicy("p1", "shared", "r1", subj(api.SubjectKindUser, "alice"))},
	}}
	update := api.BudgetPolicy{BudgetRef: "shared", RateRef: "r2", Subjects: []api.Subject{subj(api.SubjectKindUser, "alice")}}
	if code := submitPolicy(t, ps, http.MethodPut, "/policies/p1", update); code != http.StatusOK {
		t.Errorf("status = %d, want %d (self excluded from the conflicting-rate check)", code, http.StatusOK)
	}
}

func policyDeleteRouter(ps *policyStore, kv store.KeyStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewBudgetPoliciesHandler(ps, kv, &config.Config{})
	router.DELETE("/policies/:id", RequireTenant(), h.Delete)
	return router
}

func deletePolicy(t *testing.T, ps *policyStore, kv store.KeyStore, id string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/policies/"+id, nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	policyDeleteRouter(ps, kv).ServeHTTP(rec, req)
	return rec.Code
}

// Moving a policy to a different budget with the same subjects must still
// recompute: the flags written from the old budget's balance no longer
// describe the policy, even though no subject was dropped.
func TestUpdatePolicyBudgetRefChangeRecomputesFlags(t *testing.T) {
	subject := subj(api.SubjectKindUser, "alice")
	resource := map[string]string{"model": "m1"}
	key := admission.BuildAdmissionKey("acme-corp", subject, resource, "")
	kv := &budgetKV{keys: map[string]string{
		key: "deny",
		// The new budget's balance is positive, so the recompute must lift
		// the deny the old (exhausted) budget wrote.
		admission.BuildBalanceKey("acme-corp", "b2"): "100",
	}}
	ps := &policyStore{
		policy: &api.BudgetPolicyResource{
			Metadata: api.Metadata{ID: "p1"},
			Spec:     api.BudgetPolicy{BudgetRef: "b1", RateRef: "r1", Subjects: []api.Subject{subject}},
		},
		targets: []store.ChargeTarget{{Identity: api.Identity{User: "alice"}, Resource: resource}},
		applicable: []store.PolicyWithRates{{
			Policy: api.BudgetPolicyResource{
				Spec: api.BudgetPolicy{BudgetRef: "b2", Subjects: []api.Subject{subject}},
			},
			Items: []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 1}}},
		}},
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewBudgetPoliciesHandler(ps, kv, &config.Config{})
	router.PUT("/policies/:id", RequireTenant(), h.Update)
	body, err := json.Marshal(api.BudgetPolicy{BudgetRef: "b2", RateRef: "r1", Subjects: []api.Subject{subject}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "/policies/p1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := kv.keys[key]; got != "allow" {
		t.Fatalf("admission flag after the budget_ref change = %q, want allow", got)
	}
}

// Deleting the last policy for a subject must clear the admission key it
// produced: absent means "no budget applies", while a leftover deny would
// enforce a policy that no longer exists, forever.
func TestDeletePolicyClearsOrphanedAdmissionFlag(t *testing.T) {
	subject := subj(api.SubjectKindUser, "alice")
	resource := map[string]string{"model": "m1"}
	key := admission.BuildAdmissionKey("acme-corp", subject, resource, "")
	kv := &budgetKV{keys: map[string]string{key: "deny"}}
	ps := &policyStore{
		policy: &api.BudgetPolicyResource{
			Metadata: api.Metadata{ID: "p1"},
			Spec:     api.BudgetPolicy{BudgetRef: "b1", Subjects: []api.Subject{subject}},
		},
		targets: []store.ChargeTarget{{Identity: api.Identity{User: "alice"}, Resource: resource}},
	}

	if code := deletePolicy(t, ps, kv, "p1"); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}
	if !ps.deleted {
		t.Fatal("policy row was not deleted")
	}
	if _, ok := kv.keys[key]; ok {
		t.Fatalf("orphaned admission flag %s was not cleared", key)
	}
}

// A key another still-matching policy produces must survive the delete.
func TestDeletePolicyKeepsFlagAnotherPolicyProduces(t *testing.T) {
	subject := subj(api.SubjectKindUser, "alice")
	resource := map[string]string{"model": "m1"}
	key := admission.BuildAdmissionKey("acme-corp", subject, resource, "")
	kv := &budgetKV{keys: map[string]string{
		key: "allow",
		// Balance of the surviving policy's budget, so the recompute folds
		// it without going to Postgres for a rebuild.
		admission.BuildBalanceKey("acme-corp", "b2"): "100",
	}}
	ps := &policyStore{
		policy: &api.BudgetPolicyResource{
			Metadata: api.Metadata{ID: "p1"},
			Spec:     api.BudgetPolicy{BudgetRef: "b1", Subjects: []api.Subject{subject}},
		},
		targets: []store.ChargeTarget{{Identity: api.Identity{User: "alice"}, Resource: resource}},
		applicable: []store.PolicyWithRates{{
			Policy: api.BudgetPolicyResource{
				Spec: api.BudgetPolicy{BudgetRef: "b2", Subjects: []api.Subject{subject}},
			},
			Items: []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 1}}},
		}},
	}

	if code := deletePolicy(t, ps, kv, "p1"); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}
	if got := kv.keys[key]; got != "allow" {
		t.Fatalf("key produced by the surviving policy = %q, want allow", got)
	}
}

func TestBudgetPolicyGet_MapsStoreErrors(t *testing.T) {
	cases := []struct {
		name string
		err  store.StoreError
		want int
	}{
		{"missing row is 404", store.NewErrNotFound("not found"), http.StatusNotFound},
		{"store failure is 500", store.NewErrInternal("connection reset"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.GET("/policies/:id", RequireTenant(), NewBudgetPoliciesHandler(&policyStore{getPolicyErr: tc.err}, nil, &config.Config{}).Get)
			req := httptest.NewRequest(http.MethodGet, "/policies/p1", nil)
			req.Header.Set("X-Tenant", "acme-corp")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestBudgetPolicyUpdate_MapsStoreErrors(t *testing.T) {
	update := api.BudgetPolicy{BudgetRef: "b1", RateRef: "r1", Subjects: []api.Subject{subj(api.SubjectKindUser, "alice")}}
	cases := []struct {
		name string
		ps   *policyStore
		want int
	}{
		{"pre-read missing row is 404", &policyStore{getPolicyErr: store.NewErrNotFound("not found")}, http.StatusNotFound},
		{"pre-read failure is 500", &policyStore{getPolicyErr: store.NewErrInternal("connection reset")}, http.StatusInternalServerError},
		{"write failure is 500", &policyStore{updatePolicyErr: store.NewErrInternal("deadlock detected")}, http.StatusInternalServerError},
		{"success", &policyStore{}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if code := submitPolicy(t, tc.ps, http.MethodPut, "/policies/p1", update); code != tc.want {
				t.Fatalf("status = %d, want %d", code, tc.want)
			}
		})
	}
}

func TestBudgetPolicyDelete_MissingRowIs404(t *testing.T) {
	ps := &policyStore{getPolicyErr: store.NewErrNotFound("not found")}
	if code := deletePolicy(t, ps, nil, "missing"); code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", code, http.StatusNotFound)
	}
}

func TestBudgetPolicyDelete_StoreFailureIs500(t *testing.T) {
	ps := &policyStore{getPolicyErr: store.NewErrInternal("connection reset")}
	if code := deletePolicy(t, ps, nil, "p1"); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", code, http.StatusInternalServerError)
	}
}

func TestBudgetPolicyDelete_RecomputeFailureStillDeletesRow(t *testing.T) {
	ps := &policyStore{
		policy: &api.BudgetPolicyResource{
			Metadata: api.Metadata{ID: "p1"},
			Spec:     api.BudgetPolicy{BudgetRef: "b1", RateRef: "r1", Subjects: []api.Subject{subj(api.SubjectKindUser, "alice")}},
		},
		listTargetsErr: store.NewErrInternal("redis timeout"),
	}
	code := deletePolicy(t, ps, &budgetKV{keys: map[string]string{}}, "p1")
	if code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}
	if !ps.deleted {
		t.Fatal("policy row was not deleted")
	}
}

// Deleting a user-allocation policy must clear the user-scoped admission keys
// it produced. The recompute runs after the row is deleted so resolveFlagStates
// no longer sees the policy and correctly identifies its keys as orphaned.
func TestDeleteUserAllocationPolicyClearsUserAdmissionKeys(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	userKey := admission.BuildAdmissionKey("acme-corp", api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv := &budgetKV{keys: map[string]string{userKey: "deny"}}
	ps := &policyStore{
		policy: &api.BudgetPolicyResource{
			Metadata: api.Metadata{ID: "p1"},
			Spec: api.BudgetPolicy{
				BudgetRef: "b1", RateRef: "r1",
				Subjects: []api.Subject{subj(api.SubjectKindGroup, "eng")},
				Options:  &api.PolicyOptions{Allocation: "user"},
			},
		},
		targets: []store.ChargeTarget{{Identity: api.Identity{User: "alice"}, Resource: resource}},
	}

	if code := deletePolicy(t, ps, kv, "p1"); code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", code, http.StatusNoContent)
	}
	if !ps.deleted {
		t.Fatal("policy row was not deleted")
	}
	if _, ok := kv.keys[userKey]; ok {
		t.Fatalf("orphaned user admission key %s was not cleared", userKey)
	}
}

// Switching a policy from shared to user allocation is a key-shape change:
// the group-level admission keys the old allocation produced must be dropped,
// even though the subjects haven't changed.
func TestUpdatePolicySharedToUserDropsGroupKeys(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	groupSubject := subj(api.SubjectKindGroup, "eng")
	groupKey := admission.BuildAdmissionKey("acme-corp", groupSubject, resource, "")
	userKey := admission.BuildAdmissionKey("acme-corp", api.Subject{Kind: api.SubjectKindUser, Name: "alice"}, resource, "")
	kv := &budgetKV{keys: map[string]string{
		groupKey: "deny",
		admission.BuildBalanceKey("acme-corp", "b1"):              "100",
		admission.BuildUserBalanceKey("acme-corp", "b1", "alice"): "100",
	}}
	ps := &policyStore{
		policy: &api.BudgetPolicyResource{
			Metadata: api.Metadata{ID: "p1"},
			Spec: api.BudgetPolicy{
				BudgetRef: "b1", RateRef: "r1",
				Subjects: []api.Subject{groupSubject},
			},
		},
		targets: []store.ChargeTarget{{Identity: api.Identity{User: "alice", Groups: []string{"eng"}}, Resource: resource}},
		applicable: []store.PolicyWithRates{{
			Policy: api.BudgetPolicyResource{
				Spec: api.BudgetPolicy{
					BudgetRef: "b1",
					Subjects:  []api.Subject{groupSubject},
					Options:   &api.PolicyOptions{Allocation: "user"},
				},
			},
			Items: []api.RateItem{{Resource: resource, Costs: map[string]int64{"input_tokens": 1}}},
		}},
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewBudgetPoliciesHandler(ps, kv, &config.Config{})
	router.PUT("/policies/:id", RequireTenant(), h.Update)
	body, err := json.Marshal(api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "r1",
		Subjects: []api.Subject{groupSubject},
		Options:  &api.PolicyOptions{Allocation: "user"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "/policies/p1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if _, ok := kv.keys[groupKey]; ok {
		t.Fatalf("stale group-level key %s not deleted after shared→user switch", groupKey)
	}
	if got := kv.keys[userKey]; got != "allow" {
		t.Fatalf("user admission key = %q, want allow", got)
	}
}

func TestCreatePolicyAcceptsValidAllocation(t *testing.T) {
	ps := &policyStore{}
	for _, alloc := range []string{"shared", "user"} {
		p := api.BudgetPolicy{
			BudgetRef: "b1", RateRef: "r1",
			Subjects: []api.Subject{subj(api.SubjectKindGroup, "eng")},
			Options:  &api.PolicyOptions{Allocation: alloc},
		}
		if code := submitPolicy(t, ps, http.MethodPost, "/policies", p); code != http.StatusCreated {
			t.Errorf("allocation %q: status = %d, want %d", alloc, code, http.StatusCreated)
		}
	}
}

func TestCreatePolicyRejectsInvalidAllocation(t *testing.T) {
	ps := &policyStore{}
	p := api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "r1",
		Subjects: []api.Subject{subj(api.SubjectKindGroup, "eng")},
		Options:  &api.PolicyOptions{Allocation: "bogus"},
	}
	if code := submitPolicy(t, ps, http.MethodPost, "/policies", p); code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d (invalid allocation)", code, http.StatusBadRequest)
	}
}

func TestCreatePolicyAcceptsNilOptions(t *testing.T) {
	ps := &policyStore{}
	p := api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "r1",
		Subjects: []api.Subject{subj(api.SubjectKindUser, "alice")},
	}
	if code := submitPolicy(t, ps, http.MethodPost, "/policies", p); code != http.StatusCreated {
		t.Errorf("status = %d, want %d (nil options)", code, http.StatusCreated)
	}
}

func TestCreatePolicyAcceptsEmptyAllocation(t *testing.T) {
	ps := &policyStore{}
	p := api.BudgetPolicy{
		BudgetRef: "b1", RateRef: "r1",
		Subjects: []api.Subject{subj(api.SubjectKindUser, "alice")},
		Options:  &api.PolicyOptions{},
	}
	if code := submitPolicy(t, ps, http.MethodPost, "/policies", p); code != http.StatusCreated {
		t.Errorf("status = %d, want %d (empty allocation)", code, http.StatusCreated)
	}
}
