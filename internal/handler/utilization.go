package handler

import (
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/balance"
	"github.com/opendatahub-io/ai-metering-service/internal/metrics"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
	"github.com/opendatahub-io/ai-metering-service/internal/utils"
)

// UtilizationHandler serves the utilization projection as collections:
// GET /utilization for admins (every budget in the tenant) and
// GET /my/utilization for the caller (every budget whose policies match
// the caller's identity). The per-budget form stays on
// GET /budgets/:id/utilization; these are the same projection with the
// budget set resolved differently.
type UtilizationHandler struct {
	store store.Store
}

func NewUtilizationHandler(s store.Store) *UtilizationHandler {
	return &UtilizationHandler{store: s}
}

// UtilizationListing is the admin collection response: the pagination of
// the budget listing it projects, with each budget's utilization in place
// of its spec.
type UtilizationListing struct {
	Limit  int64                   `json:"limit"`
	Offset int64                   `json:"offset"`
	Total  int64                   `json:"total"`
	Items  []api.BudgetUtilization `json:"items"`
}

// MyUtilization is the self-scoped response: one utilization per budget
// governing the caller. Empty items is a real answer — no budget applies,
// so admission reads the caller as unlimited.
type MyUtilization struct {
	Items []api.BudgetUtilization `json:"items"`
}

// List is the admin view: every budget in the tenant, projected.
func (h *UtilizationHandler) List(c *gin.Context) {
	tenantID := getTenantID(c)
	pg := utils.ParsePagination(c)

	listing, err := h.store.ListBudgets(c.Request.Context(), tenantID, pg)
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotListBudgets, "failed to list budgets"))
		return
	}

	now := time.Now().UTC()
	items := make([]api.BudgetUtilization, 0, len(listing.Items))
	for _, budget := range listing.Items {
		u, err := balance.Utilization(c.Request.Context(), h.store, tenantID, budget, now)
		if err != nil {
			c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotGetBudget, err.Error()))
			return
		}
		refreshUtilizationGauges(tenantID, u)
		items = append(items, u)
	}
	c.JSON(http.StatusOK, UtilizationListing{
		Limit:  listing.Limit,
		Offset: listing.Offset,
		Total:  listing.Total,
		Items:  items,
	})
}

// Me is the self-scoped view (RHAIRFE-3984 AC6): the budgets that govern
// the caller, each with allocation vs consumption and the caller's own
// spend within it. No admin role — the caller's forwarded identity is the
// only authorization basis, exactly like /my/usage.
//
// Identity scope: the full subject space admission matches — user and
// tenant always; groups when the proxy forwarded them (config
// groupsHeader, comma-separated); organization when forwarded (config
// organizationHeader). The matching itself is the store's
// FindPoliciesWithRates — the same subject matching the admission path
// applies, minus what cannot be known at query time.
func (h *UtilizationHandler) Me(c *gin.Context) {
	tenantID := getTenantID(c)
	user := getActor(c)
	if user == "" {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest,
			"missing forwarded identity: /my endpoints require the user identity header (config userHeader)"))
		return
	}

	identity := api.Identity{
		User:         user,
		Groups:       getGroups(c),
		Organization: getOrganization(c),
		Tenant:       tenantID,
	}
	policies, err := h.store.FindPoliciesWithRates(c.Request.Context(), tenantID, identity)
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotGetBudget, "failed to find applicable policies"))
		return
	}

	now := time.Now().UTC()
	items := make([]api.BudgetUtilization, 0, len(policies))
	seen := make(map[string]bool, len(policies))
	for _, p := range policies {
		ref := p.Policy.Spec.BudgetRef
		if seen[ref] {
			continue // two policies sharing a budget collapse to one view
		}
		seen[ref] = true

		budget, err := h.store.GetBudget(c.Request.Context(), tenantID, ref)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotGetBudget, "failed to get budget"))
			return
		}

		u, utilErr := balance.Utilization(c.Request.Context(), h.store, tenantID, *budget, now)
		if utilErr != nil {
			c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotGetBudget, utilErr.Error()))
			return
		}
		// The caller's own charges in the same window Spent sums — on a
		// shared budget the two numbers answer different questions ("is
		// the pot running out" vs "am I the one draining it").
		mySpent, err := h.store.SumBudgetChargesForUser(c.Request.Context(), tenantID, ref, user, u.Period.Start, now)
		if err != nil {
			c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotGetBudget, "failed to sum caller charges"))
			return
		}
		u.MySpent = &mySpent
		refreshUtilizationGauges(tenantID, u)
		items = append(items, u)
	}

	// The policy order is a pricing decision, not a display order; name
	// makes the response deterministic for consumers.
	sort.Slice(items, func(i, j int) bool { return items[i].BudgetName < items[j].BudgetName })
	c.JSON(http.StatusOK, MyUtilization{Items: items})
}

// refreshUtilizationGauges publishes the cost-governance gauges from a
// freshly computed utilization, keeping the Prometheus view as fresh as
// whichever utilization surface was just read.
func refreshUtilizationGauges(tenantID string, u api.BudgetUtilization) {
	metrics.SetBudgetPeriod(tenantID, u.BudgetID, u.Limit, u.Opening, u.Spent)
	metrics.SetBudgetBalance(tenantID, u.BudgetID, u.Remaining)
}
