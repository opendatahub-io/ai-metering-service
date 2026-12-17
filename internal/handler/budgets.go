package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/balance"
	"github.com/opendatahub-io/ai-metering-service/internal/period"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
	"github.com/opendatahub-io/ai-metering-service/internal/utils"
)

type BudgetsHandler struct {
	store   store.Store
	kvStore store.KeyStore
}

func NewBudgetsHandler(s store.Store, kv store.KeyStore) *BudgetsHandler {
	return &BudgetsHandler{store: s, kvStore: kv}
}

func (h *BudgetsHandler) List(c *gin.Context) {
	budgets, err := h.store.ListBudgets(c.Request.Context(), getTenantID(c), utils.ParsePagination(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotListBudgets, "failed to list budgets"))
		return
	}
	c.JSON(http.StatusOK, budgets)
}

func (h *BudgetsHandler) Get(c *gin.Context) {
	budget, err := h.store.GetBudget(c.Request.Context(), getTenantID(c), c.Param("id"))
	if err != nil {
		respondStoreError(c, err, api.ErrCannotGetBudget, "budget not found", "failed to get budget")
		return
	}
	c.JSON(http.StatusOK, budget)
}

func (h *BudgetsHandler) Create(c *gin.Context) {
	var budget api.Budget
	if err := c.ShouldBindJSON(&budget); err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest, err.Error()))
		return
	}
	if _, err := period.Parse(budget.PeriodDuration); err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest, err.Error()))
		return
	}
	tenantID := getTenantID(c)
	res, err := h.store.CreateBudget(c.Request.Context(), tenantID, &budget, getActor(c),
		func(res *api.BudgetResource) error {
			balanceKey := admission.BuildBalanceKey(tenantID, res.Metadata.ID)
			return h.kvStore.SetKey(c.Request.Context(), tenantID, balanceKey, strconv.FormatInt(res.Spec.Limit, 10))
		})
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotCreateBudget, "failed to create budget"))
		return
	}

	c.JSON(http.StatusCreated, res)
}

func (h *BudgetsHandler) Update(c *gin.Context) {
	var budget api.Budget
	if err := c.ShouldBindJSON(&budget); err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest, err.Error()))
		return
	}
	if _, err := period.Parse(budget.PeriodDuration); err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest, err.Error()))
		return
	}
	tenantID := getTenantID(c)
	res, _, err := h.store.UpdateBudget(c.Request.Context(), tenantID, c.Param("id"), &budget, getActor(c),
		func(_ int64, res *api.BudgetResource) error {
			// A limit change raises (or lowers) the ceiling going forward;
			// it does not reset the counter. Re-derive balance and flags
			// from the ledger under the new spec — the same derivation
			// renewal and reconcile use — so every writer produces the
			// same value and a later reconcile cannot partially revert
			// the update. Runs inside the update transaction like the
			// create callback: the Redis writes precede the commit, so a
			// crash rolls the claim back rather than leaving the new
			// balance behind an uncommitted spec.
			_, err := balance.Rebuild(c.Request.Context(), h.store, h.kvStore, *res)
			return err
		})
	if err != nil {
		respondStoreError(c, err, api.ErrCannotUpdateBudget, "budget not found", "failed to update budget")
		return
	}

	c.JSON(http.StatusOK, res)
}

func (h *BudgetsHandler) Delete(c *gin.Context) {
	tenantID := getTenantID(c)
	budgetID := c.Param("id")
	// Collect users with per-user balance keys before the budget row is
	// deleted. The charge targets live in the usage tables and survive the
	// budget delete.
	targets, listErr := h.store.ListChargeTargets(c.Request.Context(), tenantID, budgetID)
	if listErr != nil {
		respondStoreError(c, listErr, api.ErrCannotDeleteBudget, "budget not found", "failed to delete budget")
		return
	}
	err := h.store.DeleteBudget(c.Request.Context(), tenantID, budgetID,
		func() error {
			balanceKey := admission.BuildBalanceKey(tenantID, budgetID)
			if err := h.kvStore.DeleteKey(c.Request.Context(), tenantID, balanceKey); err != nil {
				return err
			}
			seen := make(map[string]bool)
			for _, t := range targets {
				user := t.Identity.User
				if user == "" || seen[user] {
					continue
				}
				seen[user] = true
				userKey := admission.BuildUserBalanceKey(tenantID, budgetID, user)
				if err := h.kvStore.DeleteKey(c.Request.Context(), tenantID, userKey); err != nil {
					return fmt.Errorf("delete user balance key for %s: %w", user, err)
				}
			}
			return nil
		})
	if err != nil {
		if errors.Is(err, store.ErrInUse) {
			c.JSON(http.StatusConflict, api.NewError(api.ErrCannotDeleteBudget,
				"budget is referenced by a budget policy; update or delete the policy first"))
			return
		}
		respondStoreError(c, err, api.ErrCannotDeleteBudget, "budget not found", "failed to delete budget")
		return
	}
	c.Status(http.StatusNoContent)
}

// Utilization reports one budget's current-period spend against its
// opening balance — the ledger-derived mirror of the enforcement balance,
// with the previous period's overage accounting and a burn-rate projection
// to exhaustion. The window is the budget's own current period (not a
// query range): the same period the renewal loop and the admission flags
// operate on.
func (h *BudgetsHandler) Utilization(c *gin.Context) {
	tenantID := getTenantID(c)
	budget, err := h.store.GetBudget(c.Request.Context(), tenantID, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, api.NewError(api.ErrCannotGetBudget, "budget not found"))
		return
	}

	u, utilErr := balance.Utilization(c.Request.Context(), h.store, tenantID, *budget, time.Now().UTC())
	if utilErr != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotGetBudget, utilErr.Error()))
		return
	}

	// Refresh the cost-governance gauges with the values just computed:
	// the utilization read already derives the opening balance and
	// current-period spend, so a dashboard polling this endpoint keeps
	// the Prometheus view as fresh as the API view. Metrics as a side
	// effect of a read is deliberate — the alternative (maintaining
	// spent at ingest) would need the opening-balance rules on the hot
	// path.
	refreshUtilizationGauges(tenantID, u)

	c.JSON(http.StatusOK, u)
}
