package balance

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/metrics"
	"github.com/opendatahub-io/ai-metering-service/internal/period"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

// Rebuild re-derives a budget's derived state — the balance counter and
// the admission flags affected by it — from the ledger, under the given
// (possibly just-updated) spec. Every path that writes a balance on any
// grounds other than a usage-event charge funnels through here — renewal
// refills, reconcile passes, lazy rebuilds, budget updates — so they all
// produce the same value and cannot fight each other.
//
// When any policy referencing the budget has user allocation, Rebuild also
// writes per-user balance keys for every user who has been charged in the
// current period. It returns the stale user charge targets (users with
// previous-period but no current-period charges) so the caller can
// aggregate them for cross-budget admission key cleanup.
func Rebuild(ctx context.Context, s store.Store, kv store.KeyStore, budget api.BudgetResource) ([]store.ChargeTarget, error) {
	if _, err := RebuildBalance(ctx, s, kv, budget); err != nil {
		return nil, err
	}
	if err := rebuildUserBalances(ctx, s, kv, budget); err != nil {
		return nil, err
	}
	stale, err := staleUserTargets(ctx, s, budget)
	if err != nil {
		return nil, err
	}
	if err := deleteStaleUserBalanceKeysFrom(ctx, s, kv, budget, stale); err != nil {
		return nil, err
	}
	if err := recomputeFlags(ctx, s, kv, budget.Metadata.TenantID, budget.Metadata.ID); err != nil {
		return nil, err
	}
	return stale, nil
}

// RebuildBalance derives a budget's current balance from the ledger and writes
// it back to Redis, without recomputing flags. The ingest path uses it when a
// charge finds no balance counter: the flags for that event are published
// immediately after, so repairing the counter is all that is owed here.
func RebuildBalance(ctx context.Context, s store.Store, kv store.KeyStore, budget api.BudgetResource) (int64, error) {
	return rebuildBalance(ctx, s, kv, budget)
}

// rebuildBalance derives a budget's current balance from the ledger and
// writes it back to Redis. It reproduces exactly what the renewal state
// machine holds, including catch-up over missed boundaries: the current
// period's opening balance — computed by the same NewBalance rule from the
// most recently completed period's spend — minus the charges already
// accrued in the current period. That identity is what makes reconcile a
// repair rather than a second writer with opinions: renewal and rebuild
// agree by construction.
//
// A budget still in its first period has no completed window, so its
// opening is the plain limit — no rollover carry (nothing was saved to
// carry) and no overage deduction (nothing was overspent) — matching what
// budget creation writes.
func rebuildBalance(ctx context.Context, s store.Store, kv store.KeyStore, budget api.BudgetResource) (int64, error) {
	tenantID := budget.Metadata.TenantID
	now := time.Now().UTC()

	d, err := period.Parse(budget.Spec.PeriodDuration)
	if err != nil {
		return 0, fmt.Errorf("parse period duration %q: %w", budget.Spec.PeriodDuration, err)
	}
	window, err := period.WindowAt(budget.Spec.PeriodStart, d, now)
	if err != nil {
		return 0, err
	}

	policies, err := s.FindPoliciesForBudget(ctx, tenantID, budget.Metadata.ID)
	if err != nil {
		return 0, fmt.Errorf("find policies: %w", err)
	}

	// The opening balance of the current period. During the first period
	// (PrevStart == CurrentStart) no period has completed to earn carry or
	// accrue overage, so the limit stands as the opening — NewBalance with
	// prevSpent=0 would wrongly grant a rollover budget its full carry.
	opening := budget.Spec.Limit
	if !window.PrevStart.Equal(window.CurrentStart) {
		prevSpent, err := s.SumBudgetCharges(ctx, tenantID, budget.Metadata.ID, window.PrevStart, window.CurrentStart)
		if err != nil {
			return 0, fmt.Errorf("sum previous period charges: %w", err)
		}
		opening = NewBalance(budget.Spec, policies, prevSpent)
	}
	currentSpent, err := s.SumBudgetCharges(ctx, tenantID, budget.Metadata.ID, window.CurrentStart, now)
	if err != nil {
		return 0, fmt.Errorf("sum current period charges: %w", err)
	}

	balance := opening - currentSpent

	metrics.SetBudgetPeriod(tenantID, budget.Metadata.ID, budget.Spec.Limit, opening, currentSpent)
	balanceKey := admission.BuildBalanceKey(tenantID, budget.Metadata.ID)
	metrics.SetBudgetBalance(tenantID, budget.Metadata.ID, balance)
	if err := kv.SetKey(ctx, tenantID, balanceKey, strconv.FormatInt(balance, 10)); err != nil {
		return 0, fmt.Errorf("set balance: %w", err)
	}
	return balance, nil
}

// RebuildUserBalance derives one user's balance for a budget from the ledger
// and writes it to Redis. Used by the ingest path when a per-user balance key
// is missing.
func RebuildUserBalance(ctx context.Context, s store.Store, kv store.KeyStore, budget api.BudgetResource, user string) (int64, error) {
	return rebuildUserBalance(ctx, s, kv, budget, user)
}

// rebuildUserBalance derives one user's current balance from the ledger and
// writes it to the per-user Redis key. The logic mirrors rebuildBalance but
// scopes spend to a single user via SumBudgetChargesForUser.
func rebuildUserBalance(ctx context.Context, s store.Store, kv store.KeyStore, budget api.BudgetResource, user string) (int64, error) {
	tenantID := budget.Metadata.TenantID
	now := time.Now().UTC()

	d, err := period.Parse(budget.Spec.PeriodDuration)
	if err != nil {
		return 0, fmt.Errorf("parse period duration %q: %w", budget.Spec.PeriodDuration, err)
	}
	window, err := period.WindowAt(budget.Spec.PeriodStart, d, now)
	if err != nil {
		return 0, err
	}

	policies, err := s.FindPoliciesForBudget(ctx, tenantID, budget.Metadata.ID)
	if err != nil {
		return 0, fmt.Errorf("find policies: %w", err)
	}

	opening := budget.Spec.Limit
	if !window.PrevStart.Equal(window.CurrentStart) {
		prevSpent, err := s.SumBudgetChargesForUser(ctx, tenantID, budget.Metadata.ID, user, window.PrevStart, window.CurrentStart)
		if err != nil {
			return 0, fmt.Errorf("sum previous period user charges: %w", err)
		}
		opening = NewBalance(budget.Spec, policies, prevSpent)
	}
	currentSpent, err := s.SumBudgetChargesForUser(ctx, tenantID, budget.Metadata.ID, user, window.CurrentStart, now)
	if err != nil {
		return 0, fmt.Errorf("sum current period user charges: %w", err)
	}

	bal := opening - currentSpent
	balanceKey := admission.BuildUserBalanceKey(tenantID, budget.Metadata.ID, user)
	if err := kv.SetKey(ctx, tenantID, balanceKey, strconv.FormatInt(bal, 10)); err != nil {
		return 0, fmt.Errorf("set user balance: %w", err)
	}
	return bal, nil
}

// rebuildUserBalances rebuilds per-user balance keys for users with charges
// in the current billing period, and deletes stale user admission and balance
// keys for users who only had charges in previous periods. A user who left
// the group and has no current-period charges gets their keys cleaned up
// rather than perpetually rewritten from historical data.
func rebuildUserBalances(ctx context.Context, s store.Store, kv store.KeyStore, budget api.BudgetResource) error {
	tenantID := budget.Metadata.TenantID
	policies, err := s.FindPoliciesForBudget(ctx, tenantID, budget.Metadata.ID)
	if err != nil {
		return fmt.Errorf("find policies: %w", err)
	}
	hasUserAlloc := false
	for _, p := range policies {
		if p.Spec.EffectiveAllocation() == api.AllocationUser {
			hasUserAlloc = true
			break
		}
	}
	if !hasUserAlloc {
		return nil
	}

	now := time.Now().UTC()
	d, parseErr := period.Parse(budget.Spec.PeriodDuration)
	if parseErr != nil {
		return fmt.Errorf("parse period duration %q: %w", budget.Spec.PeriodDuration, parseErr)
	}
	window, parseErr := period.WindowAt(budget.Spec.PeriodStart, d, now)
	if parseErr != nil {
		return parseErr
	}

	// Rebuild balances only for users active in the current period.
	currentTargets, err := s.ListChargeTargetsInWindow(ctx, tenantID, budget.Metadata.ID, window.CurrentStart, now)
	if err != nil {
		return fmt.Errorf("list current-period charge targets: %w", err)
	}
	activeUsers := make(map[string]bool)
	for _, t := range currentTargets {
		user := t.Identity.User
		if user == "" || activeUsers[user] {
			continue
		}
		activeUsers[user] = true
		if _, err := rebuildUserBalance(ctx, s, kv, budget, user); err != nil {
			return fmt.Errorf("rebuild user balance for %s: %w", user, err)
		}
	}

	return nil
}
