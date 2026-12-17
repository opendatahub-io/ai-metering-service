package balance

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/opendatahub-io/ai-metering-service/internal/accounting"
	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

// recomputeFlags rewrites the admission flags for every (identity, resource)
// pair ever charged against the budget (see store.ListChargeTargets for why
// the set is unbounded in time). It must run after the balance refill, not
// before, so the states below derive from the new balance.
func recomputeFlags(ctx context.Context, s store.Store, kv store.KeyStore, tenantID, budgetID string) error {
	targets, err := s.ListChargeTargets(ctx, tenantID, budgetID)
	if err != nil {
		return fmt.Errorf("list charge targets for budget %s: %w", budgetID, err)
	}
	for _, target := range targets {
		if err := recomputeFlag(ctx, s, kv, tenantID, target.Identity, target.Resource); err != nil {
			return fmt.Errorf("recompute admission flag for budget %s: %w", budgetID, err)
		}
	}
	return nil
}

// recomputeFlag derives the admission states for one (identity, resource)
// pair from current state — the full fold across every policy that matches
// the identity and rates the resource, most restrictive outcome per key,
// exactly the ADR's definition of a fully resolved flag. The policy
// resolution is shared with the ingest path (accounting.ResolveApplicable);
// unlike ingest, which folds only the current event's charges against the
// balances it just decremented, this reads every matching budget's live
// balance — so it both lifts a deny whose budget was renewed and keeps a
// deny driven by a different, still-exhausted budget.
//
// Keys whose policies no longer match (a policy was deleted, or its rate no
// longer covers the resource) are left untouched rather than deleted:
// deleting would read as "no budget applies" and fail open, and renewal cannot
// tell a key it should clear from one another budget still owns. Policy
// deletion is the one path that knows exactly which subjects stopped applying,
// so it clears their keys explicitly (see RecomputeTargets).
func recomputeFlag(ctx context.Context, s store.Store, kv store.KeyStore, tenantID string, identity api.Identity, resource map[string]string) error {
	states, err := resolveFlagStates(ctx, s, kv, tenantID, identity, resource)
	if err != nil {
		return err
	}
	return writeFlagStates(ctx, kv, tenantID, states)
}

// resolveFlagStates derives the current admission state for every key the
// (identity, resource) pair maps to, folded across every policy that applies.
func resolveFlagStates(ctx context.Context, s store.Store, kv store.KeyStore, tenantID string, identity api.Identity, resource map[string]string) (map[string]admission.State, error) {
	applicable, err := accounting.ResolveApplicable(ctx, s, tenantID, identity, resource)
	if err != nil {
		return nil, fmt.Errorf("resolve applicable policies: %w", err)
	}

	states := make(map[string]admission.State)
	for _, a := range applicable {
		var balance int64
		balanceKey := admission.BuildBalanceKey(tenantID, a.Policy.Spec.BudgetRef)
		if a.Policy.Spec.EffectiveAllocation() == api.AllocationUser && identity.User != "" {
			balanceKey = admission.BuildUserBalanceKey(tenantID, a.Policy.Spec.BudgetRef, identity.User)
		}
		balanceStr, err := kv.GetKey(ctx, tenantID, balanceKey)
		switch {
		case errors.Is(err, store.ErrNotFound):
			// Redis has no balance state for this budget — lost to a flush
			// or failover, with the periodic reconcile not yet caught up.
			// Rebuild it from the ledger rather than skipping the budget's
			// contribution: the rebuild writes the key back, so later
			// readers find it too. A budget that no longer resolves (policy
			// outliving its budget) keeps the skip behavior — it must not
			// fail the whole recompute.
			budget, err := s.GetBudget(ctx, tenantID, a.Policy.Spec.BudgetRef)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("get budget %s: %w", a.Policy.Spec.BudgetRef, err)
			}
			var rebuildErr error
			if a.Policy.Spec.EffectiveAllocation() == api.AllocationUser && identity.User != "" {
				balance, rebuildErr = rebuildUserBalance(ctx, s, kv, *budget, identity.User)
			} else {
				balance, rebuildErr = rebuildBalance(ctx, s, kv, *budget)
			}
			if rebuildErr != nil {
				return nil, fmt.Errorf("rebuild balance for budget %s: %w", a.Policy.Spec.BudgetRef, rebuildErr)
			}
		case err != nil:
			return nil, fmt.Errorf("read balance for budget %s: %w", a.Policy.Spec.BudgetRef, err)
		default:
			var parseErr error
			balance, parseErr = strconv.ParseInt(balanceStr, 10, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("parse balance %q for budget %s: %w", balanceStr, a.Policy.Spec.BudgetRef, parseErr)
			}
		}

		state := admission.StateForBalance(balance, a.Policy.Spec.Overage)
		for _, key := range a.AdmissionKeys {
			states[key] = admission.MostRestrictive(states[key], state)
		}
	}

	return states, nil
}

// writeFlagStates writes only the flags that changed — the same rule as the
// ingest path.
func writeFlagStates(ctx context.Context, kv store.KeyStore, tenantID string, states map[string]admission.State) error {
	for key, state := range states {
		current, err := kv.GetKey(ctx, tenantID, key)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("read admission flag %s: %w", key, err)
		}
		if current == string(state) {
			continue
		}
		if err := kv.SetKey(ctx, tenantID, key, string(state)); err != nil {
			return fmt.Errorf("set admission flag %s: %w", key, err)
		}
	}
	return nil
}

// RecomputeTargets recomputes the admission flags for the given charge targets
// after a policy change, and clears the keys the change removed.
//
// dropSubjects are the subjects of the policy that no longer applies. For each
// target, a key derived from a dropped subject that the recompute does not
// produce is deleted: absent means "no budget applies", while the stale value
// would keep enforcing a deleted policy — a deny that never lifts, or an over
// that never clears. A key another still-matching policy produces is kept.
func RecomputeTargets(
	ctx context.Context, s store.Store, kv store.KeyStore, tenantID string,
	targets []store.ChargeTarget, dropSubjects []api.Subject, dropUserKeys bool,
) error {
	for _, target := range targets {
		states, err := resolveFlagStates(ctx, s, kv, tenantID, target.Identity, target.Resource)
		if err != nil {
			return fmt.Errorf("recompute flags for %s: %w", target.Identity.User, err)
		}
		for _, subject := range dropSubjects {
			key := admission.BuildAdmissionKey(tenantID, subject, target.Resource, target.Identity.Organization)
			if _, kept := states[key]; kept {
				continue
			}
			if err := kv.DeleteKey(ctx, tenantID, key); err != nil {
				return fmt.Errorf("delete stale admission flag %s: %w", key, err)
			}
		}
		if dropUserKeys && target.Identity.User != "" {
			key := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: target.Identity.User}, target.Resource, target.Identity.Organization)
			if _, kept := states[key]; !kept {
				if err := kv.DeleteKey(ctx, tenantID, key); err != nil {
					return fmt.Errorf("delete stale user admission flag %s: %w", key, err)
				}
			}
		}
		if err := writeFlagStates(ctx, kv, tenantID, states); err != nil {
			return err
		}
	}
	return nil
}
