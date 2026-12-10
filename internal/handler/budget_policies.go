package handler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/balance"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
	"github.com/opendatahub-io/ai-metering-service/internal/utils"
)

type BudgetPoliciesHandler struct {
	store   store.Store
	kvStore store.KeyStore
}

func NewBudgetPoliciesHandler(s store.Store, kv store.KeyStore) *BudgetPoliciesHandler {
	return &BudgetPoliciesHandler{store: s, kvStore: kv}
}

func (h *BudgetPoliciesHandler) List(c *gin.Context) {
	policies, err := h.store.ListBudgetPolicies(c.Request.Context(), getTenantID(c), utils.ParsePagination(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotListBudgetPolicies, "failed to list budget policies"))
		return
	}
	c.JSON(http.StatusOK, policies)
}

func (h *BudgetPoliciesHandler) Get(c *gin.Context) {
	policy, err := h.store.GetBudgetPolicy(c.Request.Context(), getTenantID(c), c.Param("id"))
	if err != nil {
		respondStoreError(c, err, api.ErrCannotGetBudgetPolicy, "budget policy not found", "failed to get budget policy")
		return
	}
	c.JSON(http.StatusOK, policy)
}

func (h *BudgetPoliciesHandler) Create(c *gin.Context) {
	var policy api.BudgetPolicy
	if err := c.ShouldBindJSON(&policy); err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest, err.Error()))
		return
	}
	tenantID := getTenantID(c)
	if err := h.validate(c.Request.Context(), tenantID, "", &policy); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	res, err := h.store.CreateBudgetPolicy(c.Request.Context(), tenantID, &policy, getActor(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotCreateBudgetPolicy, "failed to create budget policy"))
		return
	}
	c.JSON(http.StatusCreated, res)
}

func (h *BudgetPoliciesHandler) Update(c *gin.Context) {
	var policy api.BudgetPolicy
	if err := c.ShouldBindJSON(&policy); err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest, err.Error()))
		return
	}
	tenantID := getTenantID(c)
	id := c.Param("id")
	previous, err := h.store.GetBudgetPolicy(c.Request.Context(), tenantID, id)
	if err != nil {
		respondStoreError(c, err, api.ErrCannotGetBudgetPolicy, "budget policy not found", "failed to get budget policy")
		return
	}
	if err := h.validate(c.Request.Context(), tenantID, id, &policy); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	res, err := h.store.UpdateBudgetPolicy(c.Request.Context(), tenantID, id, &policy, getActor(c))
	if err != nil {
		respondStoreError(c, err, api.ErrCannotUpdateBudgetPolicy, "budget policy not found", "failed to update budget policy")
		return
	}
	// The old subjects/budget may no longer apply: recompute the flags they
	// derived, clearing the keys the update orphaned. A budget_ref change
	// needs the same repair even when the subjects are unchanged — the flags
	// written from the old budget's balance no longer describe this policy.
	// A failure here leaves stale flags until the next renewal reconcile, so
	// surface it.
	dropped := droppedSubjects(previous.Spec.Subjects, policy.Subjects)
	if len(dropped) > 0 || previous.Spec.BudgetRef != policy.BudgetRef {
		if err := h.recomputeAfterPolicyChange(c.Request.Context(), tenantID,
			[]string{previous.Spec.BudgetRef, policy.BudgetRef}, dropped); err != nil {
			c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotUpdateBudgetPolicy,
				"budget policy updated but admission flags could not be recomputed: "+err.Error()))
			return
		}
	}
	c.JSON(http.StatusOK, res)
}

// validate enforces the ADR's policy-creation rules: budget_ref and rate_ref
// must resolve within the tenant, and an overage rate_ref, when present, must
// also resolve. selfID is the policy's own id on update (empty on create) and
// is excluded from the conflicting-rate check so a policy never conflicts with
// itself.
func (h *BudgetPoliciesHandler) validate(ctx context.Context, tenantID, selfID string, policy *api.BudgetPolicy) *api.Error {
	if len(policy.Subjects) == 0 {
		return api.NewError(api.ErrInvalidBudgetPolicy, "at least one subject is required")
	}
	for _, subject := range policy.Subjects {
		if !subject.Kind.Valid() {
			return api.NewError(api.ErrInvalidBudgetPolicy,
				fmt.Sprintf("subject kind %q is not supported; must be one of user, group, organization, tenant", subject.Kind))
		}
		if subject.Name == "" {
			return api.NewError(api.ErrInvalidBudgetPolicy, "subject name must not be empty")
		}
	}
	if _, err := h.store.GetBudget(ctx, tenantID, policy.BudgetRef); err != nil {
		return api.NewError(api.ErrInvalidBudgetPolicy,
			fmt.Sprintf("budget_ref %q does not resolve to an existing budget", policy.BudgetRef))
	}
	if _, err := h.store.GetRate(ctx, tenantID, policy.RateRef); err != nil {
		return api.NewError(api.ErrInvalidBudgetPolicy,
			fmt.Sprintf("rate_ref %q does not resolve to an existing rate", policy.RateRef))
	}
	if policy.Overage != nil && policy.Overage.RateRef != "" {
		if _, err := h.store.GetRate(ctx, tenantID, policy.Overage.RateRef); err != nil {
			return api.NewError(api.ErrInvalidBudgetPolicy,
				fmt.Sprintf("overage rate_ref %q does not resolve to an existing rate", policy.Overage.RateRef))
		}
	}
	if err := h.conflictingRate(ctx, tenantID, selfID, policy); err != nil {
		return err
	}
	return nil
}

// conflictingRate enforces the ADR's policy-creation rule — a subject must
// not appear in multiple policies that reference the same budget_ref with
// different rate_refs — for the two cases visible at write time: literally
// shared subject entries, and a tenant-level subject, which matches every
// identity in the tenant and therefore overlaps every other policy for the
// same budget. Cross-level overlaps (a user and a group they belong to)
// depend on request-time membership and cannot be validated here; ingest
// emits a warning when they collide with different computed costs.
func (h *BudgetPoliciesHandler) conflictingRate(ctx context.Context, tenantID, selfID string, policy *api.BudgetPolicy) *api.Error {
	existing, err := h.store.FindPoliciesForBudget(ctx, tenantID, policy.BudgetRef)
	if err != nil {
		return api.NewError(api.ErrCannotListBudgetPolicies, "failed to check policies for conflicting rates")
	}

	// matchesEverything reports a subject that matches every identity in
	// the tenant: a live tenant subject. A tenant subject naming another
	// tenant never matches an identity here, so it cannot overlap anything.
	matchesEverything := func(s api.Subject) bool {
		return s.Kind == api.SubjectKindTenant && s.Name == tenantID
	}
	// live reports whether a subject can match identities in this tenant.
	live := func(s api.Subject) bool {
		return s.Kind != api.SubjectKindTenant || matchesEverything(s)
	}

	for _, other := range existing {
		if other.Metadata.ID == selfID {
			continue // the policy being updated never conflicts with itself
		}
		if other.Spec.RateRef == policy.RateRef {
			continue // same rate: any overlap prices the event identically
		}
		for _, mine := range policy.Subjects {
			for _, theirs := range other.Spec.Subjects {
				if !live(mine) || !live(theirs) {
					continue
				}
				if mine != theirs && !matchesEverything(mine) && !matchesEverything(theirs) {
					continue // overlap not provable at write time (e.g. user vs group)
				}
				return api.NewError(api.ErrInvalidBudgetPolicy,
					fmt.Sprintf("subject %s:%s is also covered by policy %s, which references budget %q with rate %q while this policy uses %q: policies sharing a budget must use the same rate_ref",
						mine.Kind, mine.Name, other.Metadata.ID, policy.BudgetRef, other.Spec.RateRef, policy.RateRef))
			}
		}
	}
	return nil
}

func (h *BudgetPoliciesHandler) Delete(c *gin.Context) {
	tenantID := getTenantID(c)
	id := c.Param("id")
	policy, err := h.store.GetBudgetPolicy(c.Request.Context(), tenantID, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.Status(http.StatusNoContent)
			return
		}
		log.Printf("failed to get budget policy for delete: %v", err)
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotDeleteBudgetPolicy, "failed to delete budget policy"))
		return
	}
	if err := h.store.DeleteBudgetPolicy(c.Request.Context(), tenantID, id); err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotDeleteBudgetPolicy, "failed to delete budget policy"))
		return
	}
	// The policy's flags outlive its row unless they are cleared: a key it
	// wrote is not re-derived by ingest (no policy writes it again) and
	// renewal only recomputes a budget's own charge targets, which cannot
	// tell this subject's key from another budget's.
	if err := h.recomputeAfterPolicyChange(c.Request.Context(), tenantID,
		[]string{policy.Spec.BudgetRef}, policy.Spec.Subjects); err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotDeleteBudgetPolicy,
			"budget policy deleted but admission flags could not be recomputed: "+err.Error()))
		return
	}
	c.Status(http.StatusNoContent)
}

// recomputeAfterPolicyChange re-derives the admission flags for every
// (identity, resource) pair ever charged against the given budgets, dropping
// the keys derived from subjects that no longer apply anywhere. It is the
// repair half of a policy mutation: the mutation itself only touches Postgres.
func (h *BudgetPoliciesHandler) recomputeAfterPolicyChange(
	ctx context.Context, tenantID string, budgetRefs []string, dropSubjects []api.Subject,
) error {
	if h.kvStore == nil || (len(budgetRefs) == 0 && len(dropSubjects) == 0) {
		return nil
	}
	seen := make(map[string]bool, len(budgetRefs))
	for _, budgetRef := range budgetRefs {
		if budgetRef == "" || seen[budgetRef] {
			continue
		}
		seen[budgetRef] = true
		targets, err := h.store.ListChargeTargets(ctx, tenantID, budgetRef)
		if err != nil {
			return fmt.Errorf("list charge targets for budget %s: %w", budgetRef, err)
		}
		if err := balance.RecomputeTargets(ctx, h.store, h.kvStore, tenantID, targets, dropSubjects); err != nil {
			return err
		}
	}
	return nil
}

// droppedSubjects returns the subjects present in old but absent from current:
// the ones whose admission keys a policy update may orphan.
func droppedSubjects(old, current []api.Subject) []api.Subject {
	kept := make(map[api.Subject]bool, len(current))
	for _, subject := range current {
		kept[subject] = true
	}
	var dropped []api.Subject
	for _, subject := range old {
		if !kept[subject] {
			dropped = append(dropped, subject)
		}
	}
	return dropped
}
