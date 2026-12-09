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
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

type budgetStore struct {
	store.Store
	budgets    map[string]*api.BudgetResource
	listing    *api.Listing[api.BudgetResource]
	createErr  error
	deleteErr  error
	deletedKey string
}

func (s *budgetStore) ListBudgets(ctx context.Context, tenantID string, pg store.Pagination) (*api.Listing[api.BudgetResource], error) {
	if s.listing == nil {
		return &api.Listing[api.BudgetResource]{}, nil
	}
	return s.listing, nil
}

func (s *budgetStore) GetBudget(ctx context.Context, tenantID, id string) (*api.BudgetResource, error) {
	b, ok := s.budgets[id]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	return b, nil
}

func (s *budgetStore) CreateBudget(ctx context.Context, tenantID string, budget *api.Budget, actor string, callback func(res *api.BudgetResource) error) (*api.BudgetResource, error) {
	if s.createErr != nil {
		return nil, s.createErr
	}
	res := &api.BudgetResource{
		Metadata: api.Metadata{ID: "b1", TenantID: tenantID, CreatedBy: actor, UpdatedBy: actor},
		Spec:     *budget,
	}
	if callback != nil {
		if err := callback(res); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (s *budgetStore) DeleteBudget(ctx context.Context, tenantID, id string, callback func() error) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	if callback != nil {
		return callback()
	}
	return nil
}

type budgetKV struct {
	store.KeyStore
	keys map[string]string
}

func (k *budgetKV) SetKey(ctx context.Context, tenantID, key, value string) error {
	k.keys[key] = value
	return nil
}

func (k *budgetKV) DeleteKey(ctx context.Context, tenantID, key string) error {
	delete(k.keys, key)
	return nil
}

func (k *budgetKV) GetKey(ctx context.Context, tenantID, key string) (string, error) {
	value, ok := k.keys[key]
	if !ok {
		return "", store.ErrKeyNotFound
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
	if len(kv.keys) == 0 {
		t.Error("balance key not set in KV store")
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

func TestBudgetDeleteRefusesWhileReferenced(t *testing.T) {
	bs := &budgetStore{deleteErr: store.ErrInUse}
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
	kv := &budgetKV{keys: map[string]string{"some-key": "100"}}
	bs := &budgetStore{}
	router := budgetRouter(bs, kv)

	req := httptest.NewRequest(http.MethodDelete, "/budgets/b1", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
}
