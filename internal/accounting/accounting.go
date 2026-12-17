package accounting

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/opendatahub-io/ai-metering-service/internal/admission"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

// Applicable is one policy that governs an (identity, resource) pair: the
// policy, its rate item matching the resource, and the admission flag keys
// for the subjects the identity matches. It is the shared resolution step
// for both paths that need it: the ingest path (which charges the event's
// cost against the policy's budget) and the renewal recompute (which
// derives the admission state from the budget's current balance).
type Applicable struct {
	Policy   api.BudgetPolicyResource
	RateItem api.RateItem
	// OverageRateItem is the overage rate's match for this resource — nil
	// when the policy has no overage rate_ref or the overage rate doesn't
	// cover the resource. When non-nil and the budget is in overage,
	// ResolveCharges uses this item instead of RateItem.
	OverageRateItem *api.RateItem
	// AdmissionKeys holds the admission flag keys for every identity object
	// the policy's subjects matched, combined with the resource. Key names
	// only — values are derived later, from balances.
	AdmissionKeys []string
}

// ResolveApplicable returns every policy that governs the (identity,
// resource) pair, with its matching rate item and admission keys. Policies
// whose rate does not cover the resource contribute nothing and are
// skipped. Resolution is one round trip: policies arrive joined with their
// rate's items.
func ResolveApplicable(ctx context.Context, s store.Store, tenantID string, identity api.Identity, resource map[string]string) ([]Applicable, error) {
	resolved, err := s.FindPoliciesWithRates(ctx, tenantID, identity)
	if err != nil {
		return nil, fmt.Errorf("find policies: %w", err)
	}
	if len(resolved) == 0 {
		return nil, nil
	}

	var applicable []Applicable
	for _, entry := range resolved {
		policy := entry.Policy
		item, ok := MatchRateItem(entry.Items, resource)
		if !ok {
			continue
		}

		keys := make([]string, 0)
		if policy.Spec.EffectiveAllocation() == api.AllocationUser && identity.User != "" {
			keys = append(keys, admission.BuildAdmissionKey(tenantID, api.Subject{Kind: api.SubjectKindUser, Name: identity.User}, resource, identity.Organization))
		} else {
			for _, subject := range MatchSubjects(policy.Spec.Subjects, identity) {
				keys = append(keys, admission.BuildAdmissionKey(tenantID, subject, resource, identity.Organization))
			}
		}

		a := Applicable{
			Policy:        policy,
			RateItem:      item,
			AdmissionKeys: keys,
		}
		if len(entry.OverageItems) > 0 {
			if oi, ok := MatchRateItem(entry.OverageItems, resource); ok {
				a.OverageRateItem = &oi
			}
		}
		applicable = append(applicable, a)
	}

	return applicable, nil
}

// ResolvedCharge is an Applicable policy plus the BU cost the event's usage
// incurs under its rate item, with the per-dimension partials that sum to
// it — the composition of the cost, frozen at the rate in effect at charge
// time. RateRef records which rate priced the charge: the policy's normal
// rate_ref, or its overage rate_ref when the budget was in overage.
type ResolvedCharge struct {
	Applicable
	BUCost    int64
	Breakdown map[string]int64
	RateRef   string
}

func ResolveCharges(ctx context.Context, s store.Store, kv store.KeyStore, tenantID string, event *api.CloudEvent) ([]ResolvedCharge, error) {
	identity := api.Identity{
		User:         event.Data.Identity.User,
		Groups:       event.Data.Identity.Groups,
		Organization: event.Data.Identity.Organization,
		Tenant:       event.Data.Identity.Tenant,
	}

	applicable, err := ResolveApplicable(ctx, s, tenantID, identity, event.Data.Resource)
	if err != nil {
		return nil, err
	}

	var charges []ResolvedCharge
	for _, a := range applicable {
		rateItem := a.RateItem
		rateRef := a.Policy.Spec.RateRef

		if a.OverageRateItem != nil {
			balanceKey := admission.BuildBalanceKey(tenantID, a.Policy.Spec.BudgetRef)
			if a.Policy.Spec.EffectiveAllocation() == api.AllocationUser && identity.User != "" {
				balanceKey = admission.BuildUserBalanceKey(tenantID, a.Policy.Spec.BudgetRef, identity.User)
			}
			if raw, err := kv.GetKey(ctx, tenantID, balanceKey); err == nil {
				bal, _ := strconv.ParseInt(raw, 10, 64)
				if admission.StateForBalance(bal, a.Policy.Spec.Overage) == admission.StateOver {
					rateItem = *a.OverageRateItem
					rateRef = a.Policy.Spec.Overage.RateRef
				}
			}
		}

		cost, breakdown := ComputeBUCost(event.Data.Usage, rateItem.Costs)
		charges = append(charges, ResolvedCharge{
			Applicable: a,
			BUCost:     cost,
			Breakdown:  breakdown,
			RateRef:    rateRef,
		})
	}

	return charges, nil
}

// MatchSubjects returns the policy subjects that match the event's identity.
// A subject matches when its kind and name equal the corresponding identity
// dimension; group membership is only known at request time, so this is the
// sole place where policy subjects and event identities are intersected.
// A policy returned by FindPoliciesForIdentity always has at least one
// matching subject.
//
// Group subjects may be qualified with an organization prefix (org/group) to
// restrict matching to a specific organization. An unqualified group name
// matches regardless of organization. The identity's groups are always
// unqualified — the organization is a separate identity field — so the
// matching builds both forms for comparison.
func MatchSubjects(subjects []api.Subject, identity api.Identity) []api.Subject {
	matched := make([]api.Subject, 0, len(subjects))
	for _, subject := range subjects {
		switch subject.Kind {
		case api.SubjectKindUser:
			if subject.Name == identity.User {
				matched = append(matched, subject)
			}
		case api.SubjectKindGroup:
			if matchGroup(subject.Name, identity.Groups, identity.Organization) {
				matched = append(matched, subject)
			}
		case api.SubjectKindOrganization:
			if subject.Name == identity.Organization {
				matched = append(matched, subject)
			}
		case api.SubjectKindTenant:
			if subject.Name == identity.Tenant {
				matched = append(matched, subject)
			}
		}
	}
	return matched
}

// matchGroup checks whether a policy group subject name matches any of the
// identity's groups. The subject name is either plain ("eng") or qualified
// ("research/eng"). A plain name matches any group regardless of org; a
// qualified name matches only when both the org prefix and the group name
// match the identity.
func matchGroup(subjectName string, groups []string, organization string) bool {
	org, name, qualified := strings.Cut(subjectName, "/")
	if !qualified {
		return slices.Contains(groups, subjectName)
	}
	return organization == org && slices.Contains(groups, name)
}

// MatchRateItem finds the best matching rate item for the given resource keys.
// An item matches when every key in its resource map equals the corresponding
// event resource key — a subset constraint: keys absent from the item are
// unconstrained, and an empty resource map matches every resource (the
// catch-all). There are no wildcards: an unconstrained dimension is expressed
// by leaving the key out, never with a "*" value (rate validation rejects
// those). Among all matches, the item with the most keys — the tightest
// constraint set — wins; ties keep the first item in the list.
func MatchRateItem(items []api.RateItem, resource map[string]string) (api.RateItem, bool) {
	bestIdx := -1
	bestKeys := -1

	for i, item := range items {
		matched := true
		for key, value := range item.Resource {
			val, exists := resource[key]
			if !exists || val != value {
				matched = false
				break
			}
		}
		if matched && len(item.Resource) > bestKeys {
			bestIdx = i
			bestKeys = len(item.Resource)
		}
	}

	if bestIdx < 0 {
		return api.RateItem{}, false
	}
	return items[bestIdx], true
}

// ComputeBUCost calculates cost_bu = sum(usage[key] * costs[key]) for all
// keys present in the costs map, returning the total alongside the
// per-dimension partials that sum to it — the breakdown is what the cost
// is composed of, at the rate in effect right now; the total alone cannot
// be decomposed later without guessing which rate applied.
func ComputeBUCost(usage map[string]int64, costs map[string]int64) (int64, map[string]int64) {
	var total int64
	breakdown := make(map[string]int64, len(costs))
	for key, rate := range costs {
		if count, ok := usage[key]; ok {
			part := count * rate
			total += part
			breakdown[key] = part
		}
	}
	return total, breakdown
}
