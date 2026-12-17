package balance

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/period"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

func (r *Sweeper) reconcileLogged(ctx context.Context) {
	start := time.Now().UTC()
	n, err := r.Reconcile(ctx)

	r.statusMu.Lock()
	r.lastReconcile = ReconcileStatus{At: time.Now().UTC(), Reconciled: n}
	if err != nil {
		r.lastReconcile.Err = err.Error()
	}
	r.statusMu.Unlock()

	if err != nil {
		log.Printf("reconcile: %v", err)
		return
	}
	if n > 0 {
		log.Printf("reconcile: rebuilt %d budget(s) in %s", n, time.Since(start).Round(time.Millisecond))
	}
}

// Reconcile rebuilds every budget's balance from the usage ledger and
// republishes the admission flags the balances derive. Safe to run at any
// time: the Metering Service is the only writer of balances and flags, and
// the rebuild is deterministic — it reproduces exactly what the renewal
// state machine holds (see rebuildBalance), so a reconcile that races a
// renewal converges rather than fights it. It runs at startup (Redis may
// have lost state while the service was down — absent keys read as "no
// budget applies") and periodically as a self-heal that bounds any drift
// between the ledger and the Redis counters, in either direction, by the
// reconcile interval.
func (r *Sweeper) Reconcile(ctx context.Context) (int, error) {
	reconciled := 0
	var staleCandidates []store.ChargeTarget
	batchSize := r.ReconcileBatchSize()
	for offset := 0; ; offset += batchSize {
		listing, err := r.store.ListAllBudgets(ctx, store.Pagination{Limit: batchSize, Offset: offset})
		if err != nil {
			return reconciled, fmt.Errorf("list budgets: %w", err)
		}
		for _, budget := range listing.Items {
			stale, err := r.reconcileBudget(ctx, budget)
			if err != nil {
				return reconciled, fmt.Errorf("budget %s: %w", budget.Metadata.ID, err)
			}
			staleCandidates = append(staleCandidates, stale...)
			reconciled++
		}
		if offset+len(listing.Items) >= int(listing.Total) {
			break
		}
	}
	if len(staleCandidates) > 0 {
		if err := cleanupOrphanedAdmissionKeys(ctx, r.store, r.kv, staleCandidates); err != nil {
			return reconciled, fmt.Errorf("cleanup orphaned admission keys: %w", err)
		}
	}
	return reconciled, nil
}

func (r *Sweeper) reconcileBudget(ctx context.Context, budget api.BudgetResource) ([]store.ChargeTarget, error) {
	stale, err := Rebuild(ctx, r.store, r.kv, budget)
	if err != nil {
		return nil, err
	}
	return stale, nil
}

// staleUserTargets returns charge targets for users who had charges against
// the budget in previous periods but not the current one, for budgets with
// at least one user-allocation policy. Returns nil when no user-allocation
// policy applies or when every charged user is active in the current period.
func staleUserTargets(ctx context.Context, s store.Store, budget api.BudgetResource) ([]store.ChargeTarget, error) {
	tenantID := budget.Metadata.TenantID
	policies, err := s.FindPoliciesForBudget(ctx, tenantID, budget.Metadata.ID)
	if err != nil {
		return nil, fmt.Errorf("find policies: %w", err)
	}
	hasUserAlloc := false
	for _, p := range policies {
		if p.Spec.EffectiveAllocation() == api.AllocationUser {
			hasUserAlloc = true
			break
		}
	}
	if !hasUserAlloc {
		return nil, nil
	}

	now := time.Now().UTC()
	d, parseErr := period.Parse(budget.Spec.PeriodDuration)
	if parseErr != nil {
		return nil, fmt.Errorf("parse period duration %q: %w", budget.Spec.PeriodDuration, parseErr)
	}
	window, parseErr := period.WindowAt(budget.Spec.PeriodStart, d, now)
	if parseErr != nil {
		return nil, parseErr
	}

	currentTargets, err := s.ListChargeTargetsInWindow(ctx, tenantID, budget.Metadata.ID, window.CurrentStart, now)
	if err != nil {
		return nil, fmt.Errorf("list current-period charge targets: %w", err)
	}
	activeUsers := make(map[string]bool)
	for _, t := range currentTargets {
		if t.Identity.User != "" {
			activeUsers[t.Identity.User] = true
		}
	}

	allTargets, err := s.ListChargeTargets(ctx, tenantID, budget.Metadata.ID)
	if err != nil {
		return nil, fmt.Errorf("list all charge targets: %w", err)
	}
	var stale []store.ChargeTarget
	for _, t := range allTargets {
		if t.Identity.User == "" || activeUsers[t.Identity.User] {
			continue
		}
		stale = append(stale, t)
	}
	return stale, nil
}

func deleteStaleUserBalanceKeys(ctx context.Context, s store.Store, kv store.KeyStore, budget api.BudgetResource) error {
	stale, err := staleUserTargets(ctx, s, budget)
	if err != nil {
		return err
	}
	return deleteStaleUserBalanceKeysFrom(ctx, s, kv, budget, stale)
}

func deleteStaleUserBalanceKeysFrom(ctx context.Context, _ store.Store, kv store.KeyStore, budget api.BudgetResource, stale []store.ChargeTarget) error {
	tenantID := budget.Metadata.TenantID
	seen := make(map[string]bool)
	for _, t := range stale {
		user := t.Identity.User
		if seen[user] {
			continue
		}
		seen[user] = true
		balanceKey := admission.BuildUserBalanceKey(tenantID, budget.Metadata.ID, user)
		if err := kv.DeleteKey(ctx, tenantID, balanceKey); err != nil {
			return fmt.Errorf("delete stale user balance key for %s: %w", user, err)
		}
	}
	return nil
}

// cleanupOrphanedAdmissionKeys deletes user admission keys that no policy
// writes to. It resolves the admission flags for each candidate across all
// policies; a key that no policy produces is orphaned and safe to delete.
// Runs once after all budgets have been reconciled so the resolution reflects
// the full cross-budget state.
func cleanupOrphanedAdmissionKeys(ctx context.Context, s store.Store, kv store.KeyStore, candidates []store.ChargeTarget) error {
	seen := make(map[string]bool)
	for _, t := range candidates {
		user := t.Identity.User
		if user == "" {
			continue
		}
		tenantID := t.Identity.Tenant
		key := admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: user}, t.Resource, t.Identity.Organization)
		if seen[key] {
			continue
		}
		seen[key] = true

		states, err := resolveFlagStates(ctx, s, kv, tenantID, t.Identity, t.Resource)
		if err != nil {
			return fmt.Errorf("resolve flags for user %s: %w", user, err)
		}
		if _, kept := states[key]; !kept {
			if err := kv.DeleteKey(ctx, tenantID, key); err != nil {
				return fmt.Errorf("delete orphaned admission key for %s: %w", user, err)
			}
		}
	}
	return nil
}
