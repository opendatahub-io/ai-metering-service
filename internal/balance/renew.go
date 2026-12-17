package balance

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/metrics"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

// sweep runs one renewal pass and records its outcome for the liveness
// signal exposed by Status.
func (r *Sweeper) sweep(ctx context.Context) (int, error) {
	n, err := r.store.RenewDueBudgets(ctx, time.Now().UTC(), r.RenewalBatchSize(), r.renew)

	r.statusMu.Lock()
	r.lastSweep = SweepStatus{At: time.Now().UTC(), Renewed: n}
	if err != nil {
		r.lastSweep.Err = err.Error()
	}
	r.statusMu.Unlock()

	return n, err
}

func (r *Sweeper) sweepLogged(ctx context.Context) {
	log.Printf("renewal sweep: starting at %s", time.Now().UTC())
	n, err := r.sweep(ctx)
	if err != nil {
		log.Printf("renewal sweep: %v", err)
		return
	}
	if n > 0 {
		log.Printf("renewal sweep: renewed %d budget(s)", n)
	}
}

// renew applies one due budget's renewal. It runs inside the store's
// renewal transaction: the Redis writes below precede the claim's commit,
// so a crash mid-renewal is retried rather than skipped.
func (r *Sweeper) renew(ctx context.Context, rn *store.BudgetRenewal) error {
	budget := rn.Budget
	tenantID := budget.Metadata.TenantID

	policies, err := r.store.FindPoliciesForBudget(ctx, tenantID, budget.Metadata.ID)
	if err != nil {
		return fmt.Errorf("find policies for budget %s: %w", budget.Metadata.ID, err)
	}

	// The refill: the new period's opening balance minus the charges
	// already accrued in the new period. Ingest does not wait for the
	// renewal loop, so by the time the sweep processes a boundary, the
	// current period may already carry decrements — a plain SET to the
	// opening balance would erase them from the counter. This is the same
	// identity rebuildBalance uses, which is what keeps renewal and
	// reconcile from disagreeing.
	//
	// The SET can still overwrite a concurrent in-flight DECRBY (a charge
	// landing between the ledger sum inside the claim and this write): the
	// ledger stays authoritative, reconcile rebuilds the balance from it,
	// and the next accounting pass re-derives the flag from the current
	// balance — the same class of accepted drift as out-of-order flag
	// writes.
	opening := NewBalance(budget.Spec, policies, rn.PrevSpent)
	newBalance := opening - rn.CurrentSpent
	metrics.SetBudgetPeriod(tenantID, budget.Metadata.ID, budget.Spec.Limit, opening, rn.CurrentSpent)
	balanceKey := admission.BuildBalanceKey(tenantID, budget.Metadata.ID)
	metrics.SetBudgetBalance(tenantID, budget.Metadata.ID, newBalance)
	if err := r.kv.SetKey(ctx, tenantID, balanceKey, strconv.FormatInt(newBalance, 10)); err != nil {
		return fmt.Errorf("set balance for budget %s: %w", budget.Metadata.ID, err)
	}

	// Rebuild per-user balance keys when any policy has user allocation.
	if err := rebuildUserBalances(ctx, r.store, r.kv, budget); err != nil {
		return fmt.Errorf("rebuild user balances for budget %s: %w", budget.Metadata.ID, err)
	}

	if err := deleteStaleUserBalanceKeys(ctx, r.store, r.kv, budget); err != nil {
		return fmt.Errorf("delete stale user balance keys for budget %s: %w", budget.Metadata.ID, err)
	}

	// Lift the flags the old balance had driven to deny/over — without
	// this, a renewed budget keeps denying its identities until their next
	// event, and a hard-denied identity produces no events at all.
	return recomputeFlags(ctx, r.store, r.kv, tenantID, budget.Metadata.ID)
}
