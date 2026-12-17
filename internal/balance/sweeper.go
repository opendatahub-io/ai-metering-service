// Package balance refills budget balances at period boundaries, recomputes
// the admission flags the refill affects, and reconciles Redis state
// against the durable ledger.
//
// Trigger: every Metering Service pod runs a sweep loop. This is safe with
// multiple pods and no leader election because the claim of a due budget is
// a row lock in Postgres (SELECT ... FOR UPDATE SKIP LOCKED) — pods pick
// disjoint budgets and extra pods become extra workers. A separate CronJob
// was considered and rejected: it buys no timeliness (its minimum
// granularity is the same minute-level cadence as this loop) at the cost of
// a second deployment artifact that must stay schema-compatible with the
// service.
//
// Timeliness: period boundaries are P7D/P1M-scale, so a renewal landing a
// sweep-interval after the boundary is fine, and it fails closed — briefly
// denying traffic whose budget should now allow it — the safe direction,
// within the drift the ADR's overshoot model already accepts.
//
// Why not renew lazily, on the next usage event: a hard-denied budget
// rejects requests at admission, so no events arrive for it, so no
// accounting pass would ever renew it. A proactive sweep is the only
// trigger that cannot deadlock.
//
// Reconcile is the repair path: balances and flags in Redis are derived
// state, rebuildable at any time from the usage ledger in Postgres. It runs
// at startup (an empty Redis and a tenant with no budgets are
// indistinguishable to a reader — absent keys read as "no budget applies",
// i.e. unlimited), periodically as a self-heal bounding ledger/counter
// drift, and lazily when a flag recompute finds a balance key missing.
package balance

import (
	"context"
	"sync"
	"time"

	"github.com/opendatahub-io/ai-metering-service/internal/config"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

type Sweeper struct {
	store store.Store
	kv    store.KeyStore
	cfg   *config.Config

	// lastSweep and lastReconcile track the loops' liveness for /health:
	// a stale timestamp (older than a couple of intervals) means the loop
	// is stuck — flags frozen at their last values. In-memory and per-pod
	// by design: they answer "is this pod's loop alive", not "when did any
	// budget last renew" (that is what budgets.next_renewal_at records).
	statusMu      sync.RWMutex
	lastSweep     SweepStatus
	lastReconcile ReconcileStatus
}

// SweepStatus is the outcome of the most recent sweep pass.
type SweepStatus struct {
	At      time.Time `json:"last_sweep_at"`
	Renewed int       `json:"renewed"`
	Err     string    `json:"error,omitempty"`
}

// ReconcileStatus is the outcome of the most recent reconcile pass.
type ReconcileStatus struct {
	At         time.Time `json:"last_reconcile_at"`
	Reconciled int       `json:"reconciled"`
	Err        string    `json:"error,omitempty"`
}

// New builds a Sweeper from the service configuration. Zero values in
// either config fall back to defaults via the Effective* accessors.
func New(s store.Store, kv store.KeyStore, cfg *config.Config) *Sweeper {
	return &Sweeper{
		store: s,
		kv:    kv,
		cfg:   cfg,
	}
}

// Run sweeps and reconciles on tickers until ctx is cancelled. Both run
// once immediately at startup: the sweep so a pod that comes up late — or
// a service that was down over a boundary — catches up missed renewals,
// and the reconcile because an empty Redis and a tenant with no budgets
// are indistinguishable to a reader (absent keys read as "no budget
// applies"), so a flushed Redis must be republished before it is quietly
// read as unlimited. Failures are logged and retried on the next tick;
// they never stop the loops.
func (r *Sweeper) Run(ctx context.Context) error {
	r.reconcileLogged(ctx)
	r.sweepLogged(ctx)

	ticker := time.NewTicker(r.RenewalInterval())
	defer ticker.Stop()
	reconcileTicker := time.NewTicker(r.ReconcileInterval())
	defer reconcileTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.sweepLogged(ctx)
		case <-reconcileTicker.C:
			r.reconcileLogged(ctx)
		}
	}
}

// Status reports the outcome of the most recent sweep pass. A zero
// LastSweepAt means no sweep has run yet in this pod.
func (r *Sweeper) Status() SweepStatus {
	r.statusMu.RLock()
	defer r.statusMu.RUnlock()
	return r.lastSweep
}

// LastReconcile reports the outcome of the most recent reconcile pass. A
// zero At means no reconcile has run yet in this pod.
func (r *Sweeper) LastReconcile() ReconcileStatus {
	r.statusMu.RLock()
	defer r.statusMu.RUnlock()
	return r.lastReconcile
}

// RenewalInterval reports the configured sweep interval, so a watcher of
// the liveness signal knows how stale last_sweep_at may legitimately be.
func (r *Sweeper) RenewalInterval() time.Duration {
	return r.cfg.Renewal.RenewalInterval()
}

// RenewalBatchSize reports the configured sweep batch size.
func (r *Sweeper) RenewalBatchSize() int {
	return r.cfg.Renewal.RenewalBatchSize()
}

// ReconcileInterval reports the configured reconcile interval.
func (r *Sweeper) ReconcileInterval() time.Duration {
	return r.cfg.Reconcile.ReconcileInterval()
}

// ReconcileBatchSize reports the configured reconcile batch size.
func (r *Sweeper) ReconcileBatchSize() int {
	return r.cfg.Reconcile.ReconcileBatchSize()
}
