package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

type usageStore struct {
	store.Store
	result     *api.UsageResult
	deleted    int64
	lastQ      *api.UsageQuery
	lastTenant string
}

func (s *usageStore) QueryUsage(ctx context.Context, tenantID string, query *api.UsageQuery) (*api.UsageResult, store.StoreError) {
	s.lastQ = query
	s.lastTenant = tenantID
	return s.result, nil
}

func (s *usageStore) DeleteAllUsage(ctx context.Context, tenantID string) (int64, store.StoreError) {
	return s.deleted, nil
}

func usageRouter(us *usageStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	h := NewUsageHandler(us)
	router.GET("/usage", RequireTenant(), h.Query)
	router.GET("/my/usage", RequireTenant(), ForwardedIdentity("X-User", "X-Groups", "X-Org"), h.QueryMe)
	router.DELETE("/usage", RequireTenant(), h.DeleteAll)
	return router
}

func TestUsageQuery(t *testing.T) {
	us := &usageStore{result: &api.UsageResult{}}
	router := usageRouter(us)

	req := httptest.NewRequest(http.MethodGet, "/usage?group_by=model,user&granularity=day&order_by=bu_cost&direction=desc", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if len(us.lastQ.GroupBy) != 2 || us.lastQ.GroupBy[0] != "model" || us.lastQ.GroupBy[1] != "user" {
		t.Errorf("group_by = %v, want [model user]", us.lastQ.GroupBy)
	}
	if us.lastQ.Granularity != "day" {
		t.Errorf("granularity = %q, want day", us.lastQ.Granularity)
	}
	if us.lastQ.OrderBy != "bu_cost" {
		t.Errorf("order_by = %q, want bu_cost", us.lastQ.OrderBy)
	}
	if us.lastQ.Direction != "desc" {
		t.Errorf("direction = %q, want desc", us.lastQ.Direction)
	}
}

func TestUsageQueryMe_ForcesUserScope(t *testing.T) {
	us := &usageStore{result: &api.UsageResult{}}
	router := usageRouter(us)

	req := httptest.NewRequest(http.MethodGet, "/my/usage?user=bob&group=team&org=acme&group_by=model", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	req.Header.Set("X-User", "alice")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if us.lastQ.User != "alice" {
		t.Errorf("user = %q, want alice (forced from identity)", us.lastQ.User)
	}
	if us.lastQ.Group != "" {
		t.Errorf("group = %q, want empty (cleared by /my)", us.lastQ.Group)
	}
	if us.lastQ.Org != "" {
		t.Errorf("org = %q, want empty (cleared by /my)", us.lastQ.Org)
	}
	if us.lastTenant != "acme-corp" {
		t.Errorf("tenant = %q, want acme-corp", us.lastTenant)
	}
}

func TestUsageQueryMe_MissingIdentity(t *testing.T) {
	us := &usageStore{result: &api.UsageResult{}}
	router := usageRouter(us)

	req := httptest.NewRequest(http.MethodGet, "/my/usage", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if us.lastQ != nil {
		t.Fatal("missing identity must not query usage")
	}
}

func TestUsageQueryMe_RejectsIdentityGroupBy(t *testing.T) {
	us := &usageStore{result: &api.UsageResult{}}
	router := usageRouter(us)

	for _, dim := range []string{"user", "group", "org"} {
		req := httptest.NewRequest(http.MethodGet, "/my/usage?group_by="+dim, nil)
		req.Header.Set("X-Tenant", "acme-corp")
		req.Header.Set("X-User", "alice")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("group_by=%s: status = %d, want %d", dim, rec.Code, http.StatusBadRequest)
		}
	}
}

func TestUsageDeleteAll(t *testing.T) {
	us := &usageStore{deleted: 42}
	router := usageRouter(us)

	req := httptest.NewRequest(http.MethodDelete, "/usage", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var body map[string]any
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["deleted"] != float64(42) {
		t.Errorf("deleted = %v, want 42", body["deleted"])
	}
}

func TestValidateGroupBy(t *testing.T) {
	if err := validateGroupBy([]string{"model", "user", "attr:subscription"}); err != nil {
		t.Errorf("valid dimensions rejected: %v", err)
	}
	if err := validateGroupBy([]string{"model; DROP TABLE"}); err == nil {
		t.Error("SQL-injection dimension not rejected")
	}
}

func TestValidateOrderBy(t *testing.T) {
	if err := validateOrderBy("bu_cost", "asc"); err != nil {
		t.Errorf("valid order_by rejected: %v", err)
	}
	if err := validateOrderBy("bu_cost", ""); err != nil {
		t.Errorf("empty direction rejected: %v", err)
	}
	if err := validateOrderBy("", ""); err != nil {
		t.Errorf("empty order_by rejected: %v", err)
	}
	if err := validateOrderBy("", "asc"); err == nil {
		t.Error("direction without order_by not rejected")
	}
	if err := validateOrderBy("invalid", "asc"); err == nil {
		t.Error("invalid order_by not rejected")
	}
	if err := validateOrderBy("bu_cost", "invalid"); err == nil {
		t.Error("invalid direction not rejected")
	}
}

func TestValidatePercentiles(t *testing.T) {
	if err := validatePercentiles("p50,p90,p95,p99"); err != nil {
		t.Errorf("valid percentiles rejected: %v", err)
	}
	if err := validatePercentiles(""); err != nil {
		t.Errorf("empty percentiles rejected: %v", err)
	}
	if err := validatePercentiles("p100"); err == nil {
		t.Error("invalid percentile not rejected")
	}
}

func TestValidateGranularity(t *testing.T) {
	for _, g := range []string{"", "total", "minute", "hour", "day", "week", "month"} {
		if err := validateGranularity(g); err != nil {
			t.Errorf("valid granularity %q rejected: %v", g, err)
		}
	}
	for _, g := range []string{"year", "1 day", "'; DROP TABLE", "DAY"} {
		if err := validateGranularity(g); err == nil {
			t.Errorf("invalid granularity %q not rejected", g)
		}
	}
}

func TestUsageQuery_RejectsInvalidGranularity(t *testing.T) {
	us := &usageStore{result: &api.UsageResult{}}
	router := usageRouter(us)

	req := httptest.NewRequest(http.MethodGet, "/usage?granularity='+OR+1%3D1--", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if us.lastQ != nil {
		t.Fatal("invalid granularity must not reach the store")
	}
}

func TestUsageQueryMe_RejectsInvalidGranularity(t *testing.T) {
	us := &usageStore{result: &api.UsageResult{}}
	router := usageRouter(us)

	req := httptest.NewRequest(http.MethodGet, "/my/usage?granularity=year", nil)
	req.Header.Set("X-Tenant", "acme-corp")
	req.Header.Set("X-User", "alice")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if us.lastQ != nil {
		t.Fatal("invalid granularity must not reach the store")
	}
}

func TestParseAttributeFilters(t *testing.T) {
	attrs, err := parseAttributeFilters([]string{"subscription==gold", "tier==free"})
	if err != nil {
		t.Fatalf("valid attributes rejected: %v", err)
	}
	if len(attrs["subscription"]) != 1 || attrs["subscription"][0] != "gold" {
		t.Errorf("subscription = %v, want [gold]", attrs["subscription"])
	}

	_, err = parseAttributeFilters([]string{"bad-format"})
	if err == nil {
		t.Error("missing == separator not rejected")
	}

	_, err = parseAttributeFilters([]string{"bad;key==value"})
	if err == nil {
		t.Error("invalid key not rejected")
	}
}
