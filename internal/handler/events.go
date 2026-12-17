package handler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/accounting"
	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/balance"
	"github.com/opendatahub-io/ai-metering-service/internal/metrics"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

type EventsHandler struct {
	store   store.Store
	kvStore store.KeyStore
}

func NewEventsHandler(s store.Store, kv store.KeyStore) *EventsHandler {
	return &EventsHandler{store: s, kvStore: kv}
}

// settlement is the accounting outcome of one event delivery, carried
// between the ingest pipeline's stages: the resolved charges, the budgets
// whose charges were newly settled (and the winning charge's cost for
// each), and the post-decrement balance per budget that the flag fold
// derives admission state from.
type settlement struct {
	charges  []accounting.ResolvedCharge
	settled  map[string]bool  // budget refs newly settled by this delivery
	costs    map[string]int64 // budget ref -> BU cost applied by the winning charge
	balances map[string]int64 // budget ref -> balance after all decrements
}

// outcome is the EventsIngested result label for a delivery that reached
// the end of the pipeline: charged, metered at 0 (no policy matched), or
// a redelivery that settled nothing. Error paths never get here and keep
// the "error" the counter was initialized with.
func (s *settlement) outcome() string {
	switch {
	case len(s.charges) == 0:
		return "unmetered"
	case len(s.settled) == 0:
		return "replayed"
	default:
		return "accepted"
	}
}

// validateEvent checks the CloudEvent envelope: the spec version, the
// required envelope fields, and the identity fields the metering contract
// needs. The tenant-binding check stays in Ingest — it needs the
// authenticated tenant to compare against.
func validateEvent(event *api.CloudEvent) error {
	if event.SpecVersion != "1.0" {
		return errors.New("unsupported specversion")
	}
	if event.ID == "" || event.Source == "" || event.Type == "" {
		return errors.New("missing required CloudEvent fields")
	}
	if event.Data.Identity.User == "" || event.Data.Identity.Tenant == "" {
		return errors.New("missing required identity fields")
	}
	return nil
}

// Ingest is the orchestration of the accounting pipeline plus the
// HTTP/error mapping; the stages themselves are single-purpose functions:
//
//	resolveCharges  which policies rate the event's identity and resource
//	settleUsage      pass 1 — persist the event and its charges, one round trip
//	decrementBalances apply the settled charges to the Redis counters
//	observeCost      the per-request cost and spend metrics
//	publishFlags     passes 2-3 — fold and publish the admission flags
func (h *EventsHandler) Ingest(c *gin.Context) {
	var event api.CloudEvent
	if err := c.ShouldBindJSON(&event); err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest, err.Error()))
		return
	}
	if err := validateEvent(&event); err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest, err.Error()))
		return
	}

	// Tenant: unlike the management APIs — client-called, scoped by the
	// authenticated X-Tenant header — ingest is machine-to-machine: Praxis
	// (the gateway) emits the event, possibly through an OTEL Collector
	// that forwards no management headers. The tenant is therefore the
	// payload's identity.tenant (validated non-empty above), and the
	// events route is registered outside the tenant-scoped group. When
	// real authentication lands (TokenReview, a Praxis service identity),
	// revisit: the caller's identity, not the payload, should then bound
	// which tenants an emitter may write.
	tenantID := event.Data.Identity.Tenant

	// Observability: outcome counter and duration for every event that
	// passes validation, plus the event-time lag — the width of the
	// accepted overshoot window. The result label flips on the outcome
	// paths below; "error" is the default so a failure between checks
	// still counts.
	start := time.Now()
	result := "error"
	defer func() {
		metrics.EventsIngested.WithLabelValues(tenantID, result).Inc()
		metrics.IngestDuration.Observe(time.Since(start).Seconds())
	}()
	if !event.Time.IsZero() {
		metrics.EventLag.WithLabelValues(tenantID).Observe(time.Since(event.Time).Seconds())
	}

	charges, err := accounting.ResolveCharges(c.Request.Context(), h.store, h.kvStore, tenantID, &event)
	if err != nil {
		log.Printf("resolve charges for event %s: %v", event.ID, err)
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotResolveCharges, "failed to resolve charges"))
		return
	}

	s, err := h.settleUsage(c.Request.Context(), tenantID, &event, charges)
	if err != nil {
		log.Printf("settle usage for event %s: %v", event.ID, err)
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotPersistUsage, "failed to persist usage"))
		return
	}

	if err := h.decrementBalances(c.Request.Context(), tenantID, &event, s); err != nil {
		log.Printf("account for event %s: %v", event.ID, err)
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotUpdateBalance, "failed to update balance"))
		return
	}

	observeCost(tenantID, &event, s)

	if err := h.publishFlags(c.Request.Context(), tenantID, event.ID, s); err != nil {
		log.Printf("account for event %s: %v", event.ID, err)
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotSetAdmission, "failed to set admission flag"))
		return
	}

	result = s.outcome()
	c.Status(http.StatusNoContent)
}

// settleUsage is pass 1 of the accounting pipeline: persist the event and
// its per-budget charges in one store round trip, then resolve which
// charge priced each newly settled budget and warn about the duplicates
// it skipped.
//
// SettleUsage returns the budgets whose charges were newly settled;
// duplicates — a redelivered event, or another policy resolving to the
// same budget — settle no ledger row and move no balance, exactly like
// the per-charge loop this replaces.
//
// The usage row is persisted for EVERY event, charged or not — the
// ledger is one row per CloudEvent (ADR: Storage Schema). An event
// that resolved no charges (no policy matched, or no rate item
// covered the resource) meters at 0 BU but stays visible: the usage
// queries count it, and group_by=budget shows it in the empty-budget
// group — the unmetered-traffic view.
func (h *EventsHandler) settleUsage(ctx context.Context, tenantID string, event *api.CloudEvent, charges []accounting.ResolvedCharge) (*settlement, error) {
	record := &store.UsageRecord{
		TenantID:  tenantID,
		EventID:   event.ID,
		RequestID: event.Data.RequestID,
		Timestamp: event.Time,
		Identity: map[string]any{
			"user":         event.Data.Identity.User,
			"groups":       event.Data.Identity.Groups,
			"organization": event.Data.Identity.Organization,
		},
		Resource:   event.Data.Resource,
		Usage:      event.Data.Usage,
		Attributes: event.Data.Attributes,
	}
	usageCharges := make([]store.UsageCharge, len(charges))
	for i, charge := range charges {
		usageCharges[i] = store.UsageCharge{
			BudgetRef:       charge.Policy.Spec.BudgetRef,
			RateRef:         charge.RateRef,
			BUCost:          charge.BUCost,
			BUCostBreakdown: charge.Breakdown,
		}
	}

	settled, err := h.store.SettleUsage(ctx, record, usageCharges)
	if err != nil {
		return nil, fmt.Errorf("settle usage: %w", err)
	}

	s := &settlement{
		charges: charges,
		settled: make(map[string]bool, len(settled)),
		costs:   make(map[string]int64, len(settled)),
	}
	for _, ref := range settled {
		s.settled[ref] = true
	}

	// The settling charge for each budget is the first in resolution
	// order — SettleUsage settles charges in argument order, so the
	// earliest policy for a budget prices the event (the deterministic
	// oldest-policy rule FindPoliciesWithRates orders by).
	winner := make(map[string]int, len(settled))
	for i, charge := range charges {
		ref := charge.Policy.Spec.BudgetRef
		if s.settled[ref] {
			if _, ok := s.costs[ref]; !ok {
				s.costs[ref] = charge.BUCost
				winner[ref] = i
			}
		}
	}

	// A charge that did not settle its budget is either part of a
	// redelivery (nothing settled) or an overlapping policy (a different
	// charge won the budget). The two are distinguishable here: an
	// overlapping policy's charge was resolved in this same pass, so the
	// winning cost is known. Equal costs are benign — either rate prices
	// the event identically. Differing costs mean two policies share this
	// budget with different rates, and the earlier one priced the event:
	// an ambiguous configuration the operator must resolve. A full
	// redelivery settles nothing, so it warns about nothing.
	for i, charge := range charges {
		ref := charge.Policy.Spec.BudgetRef
		if s.settled[ref] && winner[ref] == i {
			continue // this charge settled the budget
		}
		if cost, ok := s.costs[ref]; ok && cost != charge.BUCost {
			log.Printf("WARNING: ambiguous pricing for event %s: budget %s charged %d BU by an earlier matching policy, but policy %s (rate %s) computes %d BU for the same usage — two policies share this budget with different rates; align their rate_refs",
				event.ID, ref, cost,
				charge.Policy.Metadata.ID, charge.Policy.Spec.RateRef, charge.BUCost)
		}
		log.Printf("event %s already charged budget %s (redelivery or overlapping policy), skipping ledger row and balance update", event.ID, ref)
	}
	return s, nil
}

// decrementBalances applies the settled charges to the Redis balance
// counters — one decrement per budget, at the winning charge's cost — and
// records the post-decrement balances (and their gauges). Balances may go
// negative — that is overage, not an error.
//
// For per-user allocation policies the counter is per (budget, user);
// for shared allocation (the default) it is per budget.
func (h *EventsHandler) decrementBalances(ctx context.Context, tenantID string, event *api.CloudEvent, s *settlement) error {
	s.balances = make(map[string]int64, len(s.settled))
	decremented := make(map[string]bool)
	user := event.Data.Identity.User
	for _, charge := range s.charges {
		ref := charge.Policy.Spec.BudgetRef
		if !s.settled[ref] || decremented[ref] {
			continue
		}
		decremented[ref] = true

		balanceKey := admission.BuildBalanceKey(tenantID, ref)
		allocUser := ""
		if charge.Policy.Spec.EffectiveAllocation() == api.AllocationUser {
			if user == "" {
				log.Printf("skipping user-allocation charge for budget %s: event %s has no user identity", ref, event.ID)
				continue
			}
			balanceKey = admission.BuildUserBalanceKey(tenantID, ref, user)
			allocUser = user
		}

		remaining, err := h.applyCharge(ctx, tenantID, ref, balanceKey, s.costs[ref], allocUser)
		if err != nil {
			return err
		}
		s.balances[ref] = remaining
		metrics.SetBudgetBalance(tenantID, ref, remaining)
		if remaining < 0 {
			log.Printf("overage for event %s budget %s: %d", event.ID, ref, remaining)
		}
	}
	return nil
}

// applyCharge decrements a budget's balance counter. For shared allocation,
// the key is rebuilt from the ledger when missing (a DECRBY on a missing key
// would start at zero and immediately go negative). For per-user allocation,
// SETNX initializes the key to the budget limit on first use, then DECRBY
// proceeds — no ledger query on the hot path.
//
// After a Redis flush the per-user SETNX resets to the full limit (slightly
// optimistic until reconcile repairs it), which is the same drift class the
// shared rebuild already accepts. The shared path's rebuild is more precise
// but costs a DB round trip; per-user avoids that because the common case is
// a genuinely new user, not a flush recovery.
func (h *EventsHandler) applyCharge(ctx context.Context, tenantID, budgetRef, balanceKey string, cost int64, allocUser string) (int64, error) {
	if allocUser != "" {
		return h.applyUserCharge(ctx, tenantID, budgetRef, balanceKey, cost)
	}
	return h.applySharedCharge(ctx, tenantID, budgetRef, balanceKey, cost)
}

// applyUserCharge uses SETNX to initialize a new user's balance to the budget
// limit, then DECRBY to apply the charge. SETNX is a no-op when the key
// already exists.
func (h *EventsHandler) applyUserCharge(ctx context.Context, tenantID, budgetRef, balanceKey string, cost int64) (int64, error) {
	budget, err := h.store.GetBudget(ctx, tenantID, budgetRef)
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get budget %s: %w", budgetRef, err)
	}
	if _, err := h.kvStore.SetKeyNX(ctx, tenantID, balanceKey, strconv.FormatInt(budget.Spec.Limit, 10)); err != nil {
		return 0, fmt.Errorf("initialize user balance for budget %s: %w", budgetRef, err)
	}
	remaining, err := h.kvStore.DecrKey(ctx, tenantID, balanceKey, cost)
	if err != nil {
		return 0, fmt.Errorf("decrement balance for budget %s: %w", budgetRef, err)
	}
	return remaining, nil
}

// applySharedCharge rebuilds the shared balance from the ledger when missing,
// then decrements. The rebuild already includes this event's charge (settlement
// runs before the counter update), so the decrement is skipped in that case.
func (h *EventsHandler) applySharedCharge(ctx context.Context, tenantID, budgetRef, balanceKey string, cost int64) (int64, error) {
	if _, err := h.kvStore.GetKey(ctx, tenantID, balanceKey); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return 0, fmt.Errorf("read balance for budget %s: %w", budgetRef, err)
		}
		budget, err := h.store.GetBudget(ctx, tenantID, budgetRef)
		if errors.Is(err, store.ErrNotFound) {
			return 0, nil
		}
		if err != nil {
			return 0, fmt.Errorf("get budget %s: %w", budgetRef, err)
		}
		rebuilt, rebuildErr := balance.RebuildBalance(ctx, h.store, h.kvStore, *budget)
		if rebuildErr != nil {
			return 0, fmt.Errorf("rebuild balance for budget %s: %w", budgetRef, rebuildErr)
		}
		return rebuilt, nil
	}
	remaining, err := h.kvStore.DecrKey(ctx, tenantID, balanceKey, cost)
	if err != nil {
		return 0, fmt.Errorf("decrement balance for budget %s: %w", budgetRef, err)
	}
	return remaining, nil
}

// observeCost records the event's token-cost and spend metrics (RHAIRFE
// 3984 AC4): the total charged BU feeds the per-request cost histogram
// and the cumulative spend counter, by model. The total sums the winning
// charge per settled budget — the same per-event bu_cost the usage API
// reports — so an unmetered event meters as 0 and a full redelivery
// (charges resolved, nothing settled) is skipped entirely: its ledger row
// already counted on first delivery.
func observeCost(tenantID string, event *api.CloudEvent, s *settlement) {
	if len(s.charges) == 0 || len(s.settled) == 0 {
		return
	}
	total := int64(0)
	for _, cost := range s.costs {
		total += cost
	}
	model := event.Data.Resource["model"]
	metrics.RequestCost.WithLabelValues(tenantID, model).Observe(float64(total))
	metrics.SpendTotal.WithLabelValues(tenantID, model).Add(float64(total))
}

// publishFlags is passes 2 and 3 of the accounting pipeline: fold one
// admission state per key, then write only the flags that changed. Timed
// as one region — the fold plus the publish — per the ADR's flag
// recompute latency.
//
// The fold iterates all resolved charges, not just the ones whose ledger
// row was inserted: two policies sharing a budget collapse to a single
// decrement, but the state derives from that budget's post-decrement
// balance, so every identity object any matching policy names still gets
// its flag rewritten, under its own policy's overage semantics. Folding
// after all decrements keeps the outcome independent of charge order.
// The balances membership check keeps a full redelivery a no-op: no
// budget was decremented, so no flags are written and the first
// delivery's writes stand.
//
// Writing allow again is what un-denies an identity whose budget was
// topped up or renewed; every accounting pass rewrites the flag from
// current state, so a stale deny cannot outlive the debt that produced
// it.
func (h *EventsHandler) publishFlags(ctx context.Context, tenantID, eventID string, s *settlement) error {
	recomputeStart := time.Now()
	defer func() {
		metrics.FlagRecomputeDuration.Observe(time.Since(recomputeStart).Seconds())
	}()

	states := make(map[string]admission.State)
	for _, charge := range s.charges {
		balance, ok := s.balances[charge.Policy.Spec.BudgetRef]
		if !ok {
			continue
		}
		state := admission.StateForBalance(balance, charge.Policy.Spec.Overage)
		for _, key := range charge.AdmissionKeys {
			states[key] = admission.MostRestrictive(states[key], state)
		}
	}

	for key, state := range states {
		current, err := h.kvStore.GetKey(ctx, tenantID, key)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("read admission flag %s for event %s: %w", key, eventID, err)
		}
		if current == string(state) {
			continue
		}
		if err := h.kvStore.SetKey(ctx, tenantID, key, string(state)); err != nil {
			return fmt.Errorf("set admission flag %s for event %s: %w", key, eventID, err)
		}
	}
	return nil
}
