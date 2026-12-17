package api

import "testing"

func TestEffectiveAllocation(t *testing.T) {
	cases := []struct {
		name    string
		options *PolicyOptions
		want    string
	}{
		{"nil options", nil, AllocationShared},
		{"empty allocation", &PolicyOptions{}, AllocationShared},
		{"explicit shared", &PolicyOptions{Allocation: AllocationShared}, AllocationShared},
		{"user allocation", &PolicyOptions{Allocation: AllocationUser}, AllocationUser},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := BudgetPolicy{Options: tc.options}
			if got := p.EffectiveAllocation(); got != tc.want {
				t.Errorf("EffectiveAllocation() = %q, want %q", got, tc.want)
			}
		})
	}
}
