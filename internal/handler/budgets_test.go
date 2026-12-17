package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

type budgetStore struct {
	store.Store
	budgets      map[string]*api.BudgetResource
	listing      *api.Listing[api.BudgetResource]
	createErr    store.StoreError
	getBudgetErr store.StoreError
	updateErr    store.StoreError
	deleteErr    store.StoreError
	deletedKey   string
	charges      int64
	policies     []store.PolicyWithRates
	targets      []store.ChargeTarget
}

func (s *budgetStore) ListBudgets(ctx context.Context, tenantID string, pg store.Pagination) (*api.Listing[api.BudgetResource], store.StoreError) {
	if s.listing == nil {
		return &api.Listing[api.BudgetResource]{}, nil
	}
	return s.listing, nil
}

func (s *budgetStore) GetBudget(ctx context.Context, tenantID, id string) (*api.BudgetResource, store.StoreError) {
	if s.getBudgetErr != nil {
		return nil, s.getBudgetErr
	}
	b, ok := s.budgets[id]
	if !ok {
		return nil, store.NewErrNotFound("budget not found")
	}
	return b, nil
}

func (s *budgetStore) CreateBudget(ctx context.Context, tenantID string, budget *api.Budget, actor string, callback func(res *api.BudgetResource) error) (*api.BudgetResource, store.StoreError) {
	if s.createErr != nil {
		return nil, s.createErr
	}
	res := &api.BudgetResource{
		Metadata: api.Metadata{ID: "b1", TenantID: tenantID, CreatedBy: actor, UpdatedBy: actor},
		Spec:     *budget,
	}
	if callback != nil {
		if err := callback(res); err != nil {
			return nil, store.NewErrInternal(err.Error())
		}
	}
	return res, nil
}

func (s *budgetStore) UpdateBudget(ctx context.Context, tenantID, id string, budget *api.Budget, actor string, callback func(previousLimit int64, res *api.BudgetResource) error) (*api.BudgetResource, int64, store.StoreError) {
	if s.updateErr != nil {
		return nil, 0, s.updateErr
	}
	old := s.budgets[id]
	res := &api.BudgetResource{
		Metadata: api.Metadata{ID: id, TenantID: tenantID, UpdatedBy: actor},
		Spec:     *budget,
	}
	if err := callback(old.Spec.Limit, res); err != nil {
		return nil, 0, store.NewErrInternal(err.Error())
	}
	s.budgets[id] = res
	return res, old.Spec.Limit, nil
}

func (s *budgetStore) FindPoliciesForBudget(context.Context, string, string) ([]api.BudgetPolicyResource, store.StoreError) {
	return nil, nil
}

func (s *budgetStore) SumBudgetCharges(context.Context, string, string, time.Time, time.Time) (int64, store.StoreError) {
	return s.charges, nil
}

func (s *budgetStore) ListChargeTargets(context.Context, string, string) ([]store.ChargeTarget, store.StoreError) {
	return s.targets, nil
}

func (s *budgetStore) ListChargeTargetsInWindow(context.Context, string, string, time.Time, time.Time) ([]store.ChargeTarget, store.StoreError) {
	return s.targets, nil
}

func (s *budgetStore) FindPoliciesWithRates(context.Context, string, api.Identity) ([]store.PolicyWithRates, store.StoreError) {
	return s.policies, nil
}

func (s *budgetStore) DeleteBudget(ctx context.Context, tenantID, id string, callback func() error) store.StoreError {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	if callback != nil {
		if err := callback(); err != nil {
			return store.NewErrInternal(err.Error())
		}
	}
	return nil
}

type budgetKV struct {
	store.KeyStore
	keys map[string]string
}

func (k *budgetKV) SetKey(ctx context.Context, tenantID, key, value string) store.StoreError {
	k.keys[key] = value
	return nil
}

func (k *budgetKV) SetKeyNX(_ context.Context, _, key, value string) (bool, store.StoreError) {
	if _, exists := k.keys[key]; exists {
		return false, nil
	}
	k.keys[key] = value
	return true, nil
}

func (k *budgetKV) DeleteKey(ctx context.Context, tenantID, key string) store.StoreError {
	delete(k.keys, key)
	return nil
}

func (k *budgetKV) GetKey(ctx context.Context, tenantID, key string) (string, store.StoreError) {
	value, ok := k.keys[key]
	if !ok {
		return "", store.NewErrNotFound("key not found")
	}
	return value, nil
}

func budgetRouter(bs *budgetStore, kv *budgetKV) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewBudgetsHandler(bs, kv)
	router.GET("/budgets", RequireTenant(), h.List)
	router.GET("/budgets/:id", RequireTenant(), h.Get)
	router.POST("/budgets", RequireTenant(), h.Create)
	router.PUT("/budgets/:id", RequireTenant(), h.Update)
	router.GET("/budgets/:id/utilization", RequireTenant(), h.Utilization)
	router.DELETE("/budgets/:id", RequireTenant(), h.Delete)
	return router
}

func TestBudgetList(t *testing.T) {
	bs := &budgetStore{listing: &api.Listing[api.BudgetResource]{
		Total: 1,
		Items: []api.BudgetResource{{Metadata: api.Metadata{ID: "b1"}, Spec: api.Budget{Name: "team-budget"}}},
	}}
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	req := httptest.NewRequest(http.MethodGet, "/budgets", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var listing api.Listing[api.BudgetResource]
	json.Unmarshal(rec.Body.Bytes(), &listing)
	if listing.Total != 1 {
		t.Errorf("total = %d, want 1", listing.Total)
	}
}

func TestBudgetGet(t *testing.T) {
	bs := &budgetStore{budgets: map[string]*api.BudgetResource{
		"b1": {Metadata: api.Metadata{ID: "b1"}, Spec: api.Budget{Name: "team-budget"}},
	}}
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	req := httptest.NewRequest(http.MethodGet, "/budgets/b1", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestBudgetGet_NotFound(t *testing.T) {
	bs := &budgetStore{budgets: map[string]*api.BudgetResource{}}
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	req := httptest.NewRequest(http.MethodGet, "/budgets/missing", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestBudgetCreate(t *testing.T) {
	kv := &budgetKV{keys: map[string]string{}}
	bs := &budgetStore{}
	router := budgetRouter(bs, kv)

	budget := api.Budget{
		Name:           "team-budget",
		Limit:          1000,
		PeriodStart:    time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		PeriodDuration: "P30D",
		RenewalType:    "drain",
	}
	body, _ := json.Marshal(budget)
	req := httptest.NewRequest(http.MethodPost, "/budgets", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusCreated)
	}
	if got := kv.keys[admission.BuildBalanceKey("acme-corp", "b1")]; got != "1000" {
		t.Errorf("initial balance = %q, want 1000", got)
	}
}

func TestBudgetCreate_InvalidPeriod(t *testing.T) {
	bs := &budgetStore{}
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	budget := api.Budget{
		Name:           "bad",
		Limit:          1000,
		PeriodStart:    time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		PeriodDuration: "invalid",
		RenewalType:    "drain",
	}
	body, _ := json.Marshal(budget)
	req := httptest.NewRequest(http.MethodPost, "/budgets", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestBudgetUpdateRebuildsBalanceAndAdmissionFlag(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oldLimit   int64
		newLimit   int64
		oldBalance string
		newBalance string
		oldFlag    admission.State
		newFlag    admission.State
	}{
		{"raise limit clears deny", 100, 200, "-50", "50", admission.StateDeny, admission.StateAllow},
		{"lower limit sets deny", 200, 100, "50", "-50", admission.StateAllow, admission.StateDeny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := api.Budget{
				Name: "team-budget", Limit: tc.newLimit, PeriodStart: time.Now().UTC().Add(-48 * time.Hour),
				PeriodDuration: "P30D", RenewalType: api.RenewalDrain,
			}
			resource := map[string]string{"model": "m1"}
			identity := api.Identity{User: "alice", Tenant: "acme-corp"}
			subject := api.Subject{Kind: api.SubjectKindUser, Name: "alice"}
			policy := api.BudgetPolicyResource{Spec: api.BudgetPolicy{
				BudgetRef: "b1", RateRef: "r1", Subjects: []api.Subject{subject},
			}}
			bs := &budgetStore{
				budgets:  map[string]*api.BudgetResource{"b1": {Metadata: api.Metadata{ID: "b1", TenantID: "acme-corp"}, Spec: api.Budget{Limit: tc.oldLimit}}},
				charges:  150,
				policies: []store.PolicyWithRates{{Policy: policy, Items: []api.RateItem{{Resource: map[string]string{}, Costs: map[string]int64{"input_tokens": 1}}}}},
				targets:  []store.ChargeTarget{{Identity: identity, Resource: resource}},
			}
			balanceKey := admission.BuildBalanceKey("acme-corp", "b1")
			flagKey := admission.BuildAdmissionKey("acme-corp", subject, resource, "")
			kv := &budgetKV{keys: map[string]string{balanceKey: tc.oldBalance, flagKey: string(tc.oldFlag)}}
			router := budgetRouter(bs, kv)
			body, _ := json.Marshal(budget)
			req := httptest.NewRequest(http.MethodPut, "/budgets/b1", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Tenant", "acme-corp")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if got := kv.keys[balanceKey]; got != tc.newBalance {
				t.Errorf("balance after limit change = %q, want %s", got, tc.newBalance)
			}
			if got := kv.keys[flagKey]; got != string(tc.newFlag) {
				t.Errorf("admission flag = %q, want %s", got, tc.newFlag)
			}
			if got := bs.budgets["b1"].Spec.Limit; got != tc.newLimit {
				t.Errorf("stored limit = %d, want %d", got, tc.newLimit)
			}
		})
	}
}

func TestBudgetUtilizationUsesLedgerCharges(t *testing.T) {
	budget := &api.BudgetResource{
		Metadata: api.Metadata{ID: "b1", TenantID: "acme-corp"},
		Spec:     api.Budget{Name: "team-budget", Limit: 200, PeriodStart: time.Now().UTC().Add(-48 * time.Hour), PeriodDuration: "P30D", RenewalType: api.RenewalDrain},
	}
	bs := &budgetStore{budgets: map[string]*api.BudgetResource{"b1": budget}, charges: 150}
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})
	req := httptest.NewRequest(http.MethodGet, "/budgets/b1/utilization", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var got api.BudgetUtilization
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Spent != 150 || got.Remaining != 50 || got.Utilization == nil || *got.Utilization != 0.75 {
		t.Errorf("utilization = %+v, want spent=150 remaining=50 ratio=0.75", got)
	}
}

func TestBudgetUtilizationReportsOverage(t *testing.T) {
	budget := &api.BudgetResource{
		Metadata: api.Metadata{ID: "b1", TenantID: "acme-corp"},
		Spec: api.Budget{
			Name: "team-budget", Limit: 100, PeriodStart: time.Now().UTC().Add(-48 * time.Hour),
			PeriodDuration: "P30D", RenewalType: api.RenewalDrain,
		},
	}
	bs := &budgetStore{budgets: map[string]*api.BudgetResource{"b1": budget}, charges: 150}
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})
	req := httptest.NewRequest(http.MethodGet, "/budgets/b1/utilization", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var got api.BudgetUtilization
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Spent != 150 || got.Remaining != -50 || got.Overage != 50 || got.Utilization == nil || *got.Utilization != 1.5 {
		t.Errorf("utilization = %+v, want spent=150 remaining=-50 overage=50 ratio=1.5", got)
	}
}

func TestBudgetDelete_MissingRowIs404(t *testing.T) {
	bs := &budgetStore{deleteErr: store.NewErrNotFound("not found")}
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	req := httptest.NewRequest(http.MethodDelete, "/budgets/missing", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestBudgetDeleteRefusesWhileReferenced(t *testing.T) {
	bs := &budgetStore{deleteErr: store.NewErrInUse("budget is referenced by a budget policy")}
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	req := httptest.NewRequest(http.MethodDelete, "/budgets/b1", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
	}
}

func TestBudgetDelete(t *testing.T) {
	key := admission.BuildBalanceKey("acme-corp", "b1")
	kv := &budgetKV{keys: map[string]string{key: "100"}}
	bs := &budgetStore{}
	router := budgetRouter(bs, kv)

	req := httptest.NewRequest(http.MethodDelete, "/budgets/b1", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	if _, exists := kv.keys[key]; exists {
		t.Fatal("deleted budget's balance key remains")
	}
}

// Budget deletion must clean up per-user balance keys alongside the shared one.
func TestBudgetDelete_CleansUpUserBalanceKeys(t *testing.T) {
	sharedKey := admission.BuildBalanceKey("acme-corp", "b1")
	aliceKey := admission.BuildUserBalanceKey("acme-corp", "b1", "alice")
	bobKey := admission.BuildUserBalanceKey("acme-corp", "b1", "bob")
	kv := &budgetKV{keys: map[string]string{
		sharedKey: "100",
		aliceKey:  "40",
		bobKey:    "60",
	}}
	bs := &budgetStore{
		targets: []store.ChargeTarget{
			{Identity: api.Identity{User: "alice"}, Resource: map[string]string{"model": "m1"}},
			{Identity: api.Identity{User: "bob"}, Resource: map[string]string{"model": "m1"}},
		},
	}
	router := budgetRouter(bs, kv)

	req := httptest.NewRequest(http.MethodDelete, "/budgets/b1", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	for _, key := range []string{sharedKey, aliceKey, bobKey} {
		if _, exists := kv.keys[key]; exists {
			t.Errorf("key %s not deleted", key)
		}
	}
}

// A store failure that is not "no such row" must be a 500, not a 404: a lost
// database is not a missing budget.
func TestBudgetGet_StoreFailureIs500(t *testing.T) {
	bs := &budgetStore{budgets: map[string]*api.BudgetResource{}}
	bs.getBudgetErr = store.NewErrInternal("connection reset")
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	req := httptest.NewRequest(http.MethodGet, "/budgets/b1", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

func TestBudgetUpdate_NotFoundIs404(t *testing.T) {
	bs := &budgetStore{budgets: map[string]*api.BudgetResource{}}
	bs.updateErr = store.NewErrNotFound("not found")
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	body, _ := json.Marshal(api.Budget{Name: "b", Limit: 10, PeriodStart: time.Now().UTC(), PeriodDuration: "P1M", RenewalType: api.RenewalDrain})
	req := httptest.NewRequest(http.MethodPut, "/budgets/missing", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestBudgetUpdate_StoreFailureIs500(t *testing.T) {
	bs := &budgetStore{budgets: map[string]*api.BudgetResource{}}
	bs.updateErr = store.NewErrInternal("deadlock detected")
	router := budgetRouter(bs, &budgetKV{keys: map[string]string{}})

	body, _ := json.Marshal(api.Budget{Name: "b", Limit: 10, PeriodStart: time.Now().UTC(), PeriodDuration: "P1M", RenewalType: api.RenewalDrain})
	req := httptest.NewRequest(http.MethodPut, "/budgets/b1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}
