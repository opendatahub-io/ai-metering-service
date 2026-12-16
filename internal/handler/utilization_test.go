package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

type utilizationStore struct {
	store.Store
	budgets    map[string]*api.BudgetResource
	listing    *api.Listing[api.BudgetResource]
	policies   []store.PolicyWithRates
	byBudget   []api.BudgetPolicyResource
	charges    int64
	userCharge int64
}

func (s *utilizationStore) ListBudgets(ctx context.Context, tenantID string, pg store.Pagination) (*api.Listing[api.BudgetResource], store.StoreError) {
	return s.listing, nil
}

func (s *utilizationStore) GetBudget(ctx context.Context, tenantID, id string) (*api.BudgetResource, store.StoreError) {
	b, ok := s.budgets[id]
	if !ok {
		return nil, store.NewErrNotFound("not found")
	}
	return b, nil
}

func (s *utilizationStore) FindPoliciesWithRates(ctx context.Context, tenantID string, identity api.Identity) ([]store.PolicyWithRates, store.StoreError) {
	return s.policies, nil
}

func (s *utilizationStore) FindPoliciesForBudget(ctx context.Context, tenantID, budgetID string) ([]api.BudgetPolicyResource, store.StoreError) {
	return s.byBudget, nil
}

func (s *utilizationStore) SumBudgetCharges(ctx context.Context, tenantID, budgetID string, from, to time.Time) (int64, store.StoreError) {
	return s.charges, nil
}

func (s *utilizationStore) SumBudgetChargesForUser(ctx context.Context, tenantID, budgetID, user string, from, to time.Time) (int64, store.StoreError) {
	return s.userCharge, nil
}

func testBudget() *api.BudgetResource {
	return &api.BudgetResource{
		Metadata: api.Metadata{ID: "b1", TenantID: "acme-corp"},
		Spec: api.Budget{
			Name:           "team-budget",
			Limit:          10000,
			PeriodStart:    time.Now().UTC().Add(-48 * time.Hour),
			PeriodDuration: "P30D",
			RenewalType:    "drain",
		},
	}
}

func TestUtilizationList(t *testing.T) {
	budget := testBudget()
	us := &utilizationStore{
		listing: &api.Listing[api.BudgetResource]{Total: 1, Items: []api.BudgetResource{*budget}},
		charges: 500,
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewUtilizationHandler(us)
	router.GET("/utilization", RequireTenant(), h.List)

	req := httptest.NewRequest(http.MethodGet, "/utilization", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var listing UtilizationListing
	json.Unmarshal(rec.Body.Bytes(), &listing)
	if listing.Total != 1 {
		t.Errorf("total = %d, want 1", listing.Total)
	}
	if len(listing.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(listing.Items))
	}
	if listing.Items[0].BudgetID != "b1" {
		t.Errorf("budget_id = %q, want b1", listing.Items[0].BudgetID)
	}
	if listing.Items[0].Spent != 500 {
		t.Errorf("spent = %d, want 500", listing.Items[0].Spent)
	}
}

func TestUtilizationMe(t *testing.T) {
	budget := testBudget()
	us := &utilizationStore{
		budgets: map[string]*api.BudgetResource{"b1": budget},
		policies: []store.PolicyWithRates{{
			Policy: api.BudgetPolicyResource{
				Metadata: api.Metadata{ID: "p1"},
				Spec: api.BudgetPolicy{
					BudgetRef: "b1",
					RateRef:   "r1",
					Subjects:  []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}},
				},
			},
		}},
		charges:    300,
		userCharge: 100,
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewUtilizationHandler(us)
	router.GET("/my/utilization", RequireTenant(), ForwardedIdentity("X-User", "X-Groups", "X-Org"), h.Me)

	req := httptest.NewRequest(http.MethodGet, "/my/utilization", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	req.Header.Set("X-User", "alice")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp MyUtilization
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	if resp.Items[0].Spent != 300 {
		t.Errorf("spent = %d, want 300", resp.Items[0].Spent)
	}
	if resp.Items[0].MySpent == nil || *resp.Items[0].MySpent != 100 {
		t.Errorf("my_spent = %v, want 100", resp.Items[0].MySpent)
	}
}

func TestUtilizationMe_MissingIdentity(t *testing.T) {
	us := &utilizationStore{}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewUtilizationHandler(us)
	router.GET("/my/utilization", RequireTenant(), ForwardedIdentity("X-User", "X-Groups", "X-Org"), h.Me)

	req := httptest.NewRequest(http.MethodGet, "/my/utilization", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestUtilizationMe_DeduplicatesSharedBudget(t *testing.T) {
	budget := testBudget()
	us := &utilizationStore{
		budgets: map[string]*api.BudgetResource{"b1": budget},
		policies: []store.PolicyWithRates{
			{Policy: api.BudgetPolicyResource{Spec: api.BudgetPolicy{BudgetRef: "b1", Subjects: []api.Subject{{Kind: api.SubjectKindUser, Name: "alice"}}}}},
			{Policy: api.BudgetPolicyResource{Spec: api.BudgetPolicy{BudgetRef: "b1", Subjects: []api.Subject{{Kind: api.SubjectKindGroup, Name: "team"}}}}},
		},
		charges:    300,
		userCharge: 100,
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewUtilizationHandler(us)
	router.GET("/my/utilization", RequireTenant(), ForwardedIdentity("X-User", "X-Groups", "X-Org"), h.Me)

	req := httptest.NewRequest(http.MethodGet, "/my/utilization", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	req.Header.Set("X-User", "alice")
	req.Header.Set("X-Groups", "team")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp MyUtilization
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Items) != 1 {
		t.Errorf("items = %d, want 1 (two policies sharing a budget should collapse)", len(resp.Items))
	}
}
