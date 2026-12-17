package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/balance"
	"github.com/opendatahub-io/ai-metering-service/internal/config"
)

func TestHealth_WithSweeper(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()

	sweeper := balance.New(nil, nil, &config.Config{})
	h := NewHealthHandler(sweeper)
	router.GET("/health", h.Health)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var body map[string]any
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "ok" {
		t.Errorf("status = %v, want ok", body["status"])
	}
	if body["service"] != "MeteringService" {
		t.Errorf("service = %v, want MeteringService", body["service"])
	}
	renewal, ok := body["renewal"].(map[string]any)
	if !ok {
		t.Fatal("missing renewal section")
	}
	if _, ok := renewal["interval"]; !ok {
		t.Error("missing interval in renewal")
	}
}

func TestHealth_NilSweeper(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()

	h := NewHealthHandler(nil)
	router.GET("/health", h.Health)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var body map[string]any
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "ok" {
		t.Errorf("status = %v, want ok", body["status"])
	}
	if body["renewal"] != nil {
		t.Error("renewal section should be absent when sweeper is nil")
	}
}
