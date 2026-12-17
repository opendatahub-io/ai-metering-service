package server

import (
	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/balance"
	"github.com/opendatahub-io/ai-metering-service/internal/config"
	"github.com/opendatahub-io/ai-metering-service/internal/handler"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Server struct {
	engine *gin.Engine
	cfg    *config.Config
}

func New(cfg *config.Config, s store.Store, kv store.KeyStore, sweeper *balance.Sweeper) *Server {
	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()

	r.GET("/health", handler.NewHealthHandler(sweeper).Health)
	// Scraped by Prometheus, not proxied through Praxis: no tenant scope.
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))

	v1 := r.Group("/api/v1",
		handler.RequireTenant(),
		handler.ForwardedIdentity(cfg.UserHeader, cfg.GroupsHeader, cfg.OrganizationHeader))

	rates := handler.NewRatesHandler(s)
	v1.GET("/rates", rates.List)
	v1.GET("/rates/:id", rates.Get)
	v1.POST("/rates", rates.Create)
	v1.PUT("/rates/:id", rates.Update)
	v1.DELETE("/rates/:id", rates.Delete)

	resourceRates := handler.NewCatalogRatesHandler(s)
	v1.GET("/catalog-rates", resourceRates.List)
	v1.GET("/catalog-rates/:id", resourceRates.Get)

	budgets := handler.NewBudgetsHandler(s, kv)
	v1.GET("/budgets", budgets.List)
	v1.GET("/budgets/:id", budgets.Get)
	v1.GET("/budgets/:id/utilization", budgets.Utilization)
	v1.POST("/budgets", budgets.Create)
	v1.PUT("/budgets/:id", budgets.Update)
	v1.DELETE("/budgets/:id", budgets.Delete)

	policies := handler.NewBudgetPoliciesHandler(s, kv, cfg)
	v1.GET("/budget_policies", policies.List)
	v1.GET("/budget_policies/:id", policies.Get)
	v1.POST("/budget_policies", policies.Create)
	v1.PUT("/budget_policies/:id", policies.Update)
	v1.DELETE("/budget_policies/:id", policies.Delete)

	usage := handler.NewUsageHandler(s)
	v1.GET("/usage", usage.Query)
	if cfg.Debug {
		v1.DELETE("/usage", usage.DeleteAll)
	}

	// The /my namespace: the same projections with the subject bound to
	// the caller's forwarded identity — no admin role, never another
	// user's data. Everything else in this group is tenant-admin-scoped
	// today and gets the RBAC gate when authentication lands; the
	// boundary is the path, so the future middleware is purely
	// path-based.
	v1.GET("/my/usage", usage.QueryMe)

	utilization := handler.NewUtilizationHandler(s)
	v1.GET("/utilization", utilization.List)
	v1.GET("/my/utilization", utilization.Me)

	// Ingest is machine-to-machine — Praxis (the gateway) emits usage
	// events, possibly via an OTEL Collector that forwards no management
	// headers — so it sits OUTSIDE the tenant-scoped group: the tenant is
	// the event payload's identity.tenant, not the X-Tenant header the
	// management APIs require. See the tenant note in the ingest handler.
	events := handler.NewEventsHandler(s, kv)
	r.POST("/api/v1/events", events.Ingest)

	return &Server{engine: r, cfg: cfg}
}

func (s *Server) Run(addr string) error {
	if s.cfg.TLS.CertFile != "" && s.cfg.TLS.KeyFile != "" {
		return s.engine.RunTLS(addr, s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
	}

	return s.engine.Run(addr)
}
