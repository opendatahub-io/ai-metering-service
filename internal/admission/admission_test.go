package admission

import (
	"testing"

	"github.com/opendatahub-io/ai-metering-service/internal/api"
)

func TestResourceHash_Deterministic(t *testing.T) {
	resource := map[string]string{"model": "claude-sonnet-5-5", "provider": "anthropic"}
	h1 := ResourceHash(resource)
	h2 := ResourceHash(resource)
	if h1 != h2 {
		t.Fatalf("hash not deterministic: %s != %s", h1, h2)
	}
}

func TestResourceHash_Length(t *testing.T) {
	resource := map[string]string{"model": "claude-sonnet-5-5", "provider": "anthropic"}
	h := ResourceHash(resource)
	if len(h) != 16 {
		t.Fatalf("expected 16 hex chars, got %d: %s", len(h), h)
	}
}

func TestResourceHash_OrderIndependent(t *testing.T) {
	r1 := map[string]string{"model": "claude-sonnet-5-5", "provider": "anthropic"}
	r2 := map[string]string{"provider": "anthropic", "model": "claude-sonnet-5-5"}
	if ResourceHash(r1) != ResourceHash(r2) {
		t.Fatal("hash should be order-independent")
	}
}

func TestResourceHash_DifferentResources(t *testing.T) {
	r1 := map[string]string{"model": "claude-sonnet-5-5", "provider": "anthropic"}
	r2 := map[string]string{"model": "granite-3.3-8b", "provider": "ibm"}
	if ResourceHash(r1) == ResourceHash(r2) {
		t.Fatal("different resources should produce different hashes")
	}
}

func TestResourceHash_NoCollisionOnDelimiters(t *testing.T) {
	r1 := map[string]string{"a": "b|c=d"}
	r2 := map[string]string{"a": "b", "c": "d"}
	if ResourceHash(r1) == ResourceHash(r2) {
		t.Fatal("delimiter characters in values should not cause collisions")
	}
}

func TestBalanceKey(t *testing.T) {
	key := BuildBalanceKey("acme-corp", "budget-premium")
	expected := "ai-metering:acme-corp:balance:budget-premium"
	if key != expected {
		t.Fatalf("expected %s, got %s", expected, key)
	}
}

func TestBuildAdmissionKey(t *testing.T) {
	resource := map[string]string{"model": "claude-sonnet-5-5", "provider": "anthropic"}
	hash := ResourceHash(resource)

	cases := []struct {
		subject api.Subject
		org     string
		want    string
	}{
		{api.Subject{Kind: "user", Name: "alice"}, "", "ai-metering:acme-corp:admit:user:alice:" + hash},
		{api.Subject{Kind: "group", Name: "engineering"}, "", "ai-metering:acme-corp:admit:group:engineering:" + hash},
		{api.Subject{Kind: "group", Name: "engineering"}, "research", "ai-metering:acme-corp:admit:group:research/engineering:" + hash},
		{api.Subject{Kind: "organization", Name: "research"}, "", "ai-metering:acme-corp:admit:organization:research:" + hash},
		{api.Subject{Kind: "tenant", Name: "acme-corp"}, "", "ai-metering:acme-corp:admit:tenant:acme-corp:" + hash},
	}
	for _, c := range cases {
		got := BuildAdmissionKey("acme-corp", c.subject, resource, c.org)
		if got != c.want {
			t.Errorf("BuildAdmissionKey(%+v, org=%q): expected %s, got %s", c.subject, c.org, c.want, got)
		}
	}
}

// A group name that literally contains "/" must not alias with the qualified
// segment of an organization. Identity-side names are escaped whole; policy
// subjects use the first "/" as the qualification separator.
func TestGroupKeySegmentEscapesLiteralSlash(t *testing.T) {
	resource := map[string]string{"model": "m1"}
	qualified := api.Subject{Kind: "group", Name: "eng"}

	// Identity side: org research + group eng, versus org-less group "research/eng".
	withOrg := BuildAdmissionKeys("acme-corp", api.Identity{Groups: []string{"eng"}, Organization: "research"}, resource)
	literal := BuildAdmissionKeys("acme-corp", api.Identity{Groups: []string{"research/eng"}}, resource)
	hash := ResourceHash(resource)
	if want := "ai-metering:acme-corp:admit:group:research/eng:" + hash; withOrg.Groups[0] != want {
		t.Fatalf("qualified group key: got %q, want %q", withOrg.Groups[0], want)
	}
	if want := "ai-metering:acme-corp:admit:group:research%2Feng:" + hash; literal.Groups[0] != want {
		t.Fatalf("literal-slash group key: got %q, want %q", literal.Groups[0], want)
	}
	if withOrg.Groups[0] == literal.Groups[0] {
		t.Fatal("literal-slash group and qualified org/group must not share a key")
	}

	// Policy subjects: a qualified subject resolves to the same segment the
	// identity side builds; an unqualified subject is qualified by the
	// identity's organization.
	if got, want := BuildAdmissionKey("acme-corp", qualified, resource, "research"), withOrg.Groups[0]; got != want {
		t.Fatalf("policy subject key: got %q, want %q", got, want)
	}
	explicit := api.Subject{Kind: "group", Name: "research/eng"}
	if got, want := BuildAdmissionKey("acme-corp", explicit, resource, "research"), withOrg.Groups[0]; got != want {
		t.Fatalf("explicitly qualified subject key: got %q, want %q", got, want)
	}

	// A literal name containing "%" is escaped as well, keeping the encoding
	// unambiguous ("%" is not a legal MaaS group character today, but the
	// escape must be reversible).
	pct := BuildAdmissionKeys("acme-corp", api.Identity{Groups: []string{"a%b"}}, resource)
	if want := "ai-metering:acme-corp:admit:group:a%25b:" + hash; pct.Groups[0] != want {
		t.Fatalf("percent group key: got %q, want %q", pct.Groups[0], want)
	}
	// A name that already spells the escape sequence stays distinct from the
	// name it would encode to.
	literalEscape := BuildAdmissionKeys("acme-corp", api.Identity{Groups: []string{"a%2Fb"}}, resource)
	slash := BuildAdmissionKeys("acme-corp", api.Identity{Groups: []string{"a/b"}}, resource)
	if literalEscape.Groups[0] == slash.Groups[0] {
		t.Fatalf("literal %q and %q group names must not share a key", "a%2Fb", "a/b")
	}
}

func TestBuildAdmissionKey_MatchesBuildAdmissionKeys(t *testing.T) {
	// The subject-based builder must agree with the identity-based builder
	// for the same (kind, name, resource) — the Rust crate reads these keys.
	identity := api.Identity{
		User:         "alice",
		Groups:       []string{"engineering"},
		Organization: "research",
		Tenant:       "acme-corp",
	}
	resource := map[string]string{"model": "granite-3.3-8b", "provider": "ibm"}

	keys := BuildAdmissionKeys("acme-corp", identity, resource)

	pairs := map[string]string{
		BuildAdmissionKey("acme-corp", api.Subject{Kind: "user", Name: "alice"}, resource, "research"):            keys.User,
		BuildAdmissionKey("acme-corp", api.Subject{Kind: "group", Name: "engineering"}, resource, "research"):     keys.Groups[0],
		BuildAdmissionKey("acme-corp", api.Subject{Kind: "organization", Name: "research"}, resource, "research"): keys.Organization,
		BuildAdmissionKey("acme-corp", api.Subject{Kind: "tenant", Name: "acme-corp"}, resource, "research"):      keys.Tenant,
	}
	for subjectKey, identityKey := range pairs {
		if subjectKey != identityKey {
			t.Errorf("subject-based key %s does not match identity-based key %s", subjectKey, identityKey)
		}
	}
}

func TestBuildAdmitKeys_AllFields(t *testing.T) {
	identity := api.Identity{
		User:         "alice",
		Groups:       []string{"engineering", "ml-team"},
		Organization: "research",
		Tenant:       "acme-corp",
	}
	resource := map[string]string{"model": "claude-sonnet-5-5", "provider": "anthropic"}
	hash := ResourceHash(resource)

	keys := BuildAdmissionKeys("acme-corp", identity, resource)

	expected := "ai-metering:acme-corp:admit:user:alice:" + hash
	if keys.User != expected {
		t.Errorf("User key: expected %s, got %s", expected, keys.User)
	}

	if len(keys.Groups) != 2 {
		t.Fatalf("expected 2 group keys, got %d", len(keys.Groups))
	}
	if keys.Groups[0] != "ai-metering:acme-corp:admit:group:research/engineering:"+hash {
		t.Errorf("Group[0]: got %s", keys.Groups[0])
	}
	if keys.Groups[1] != "ai-metering:acme-corp:admit:group:research/ml-team:"+hash {
		t.Errorf("Group[1]: got %s", keys.Groups[1])
	}

	expected = "ai-metering:acme-corp:admit:organization:research:" + hash
	if keys.Organization != expected {
		t.Errorf("Organization key: expected %s, got %s", expected, keys.Organization)
	}

	expected = "ai-metering:acme-corp:admit:tenant:acme-corp:" + hash
	if keys.Tenant != expected {
		t.Errorf("Tenant key: expected %s, got %s", expected, keys.Tenant)
	}
}

func TestBuildAdmitKeys_EmptyGroups(t *testing.T) {
	identity := api.Identity{
		User:         "bob",
		Organization: "research",
		Tenant:       "acme-corp",
	}
	resource := map[string]string{"model": "granite-3.3-8b", "provider": "ibm"}

	keys := BuildAdmissionKeys("acme-corp", identity, resource)

	if len(keys.Groups) != 0 {
		t.Fatalf("expected 0 group keys, got %d", len(keys.Groups))
	}
	if keys.User == "" {
		t.Error("expected user key to be set")
	}
	if keys.Tenant == "" {
		t.Error("expected tenant key to be set")
	}
}

func TestBuildAdmitKeys_NoUser(t *testing.T) {
	identity := api.Identity{
		Groups: []string{"data-science"},
		Tenant: "acme-corp",
	}
	resource := map[string]string{"model": "granite-3.3-8b", "provider": "ibm"}

	keys := BuildAdmissionKeys("acme-corp", identity, resource)

	if keys.User != "" {
		t.Errorf("expected empty user key, got %s", keys.User)
	}
	if keys.Organization != "" {
		t.Errorf("expected empty org key, got %s", keys.Organization)
	}
	if len(keys.Groups) != 1 {
		t.Fatalf("expected 1 group key, got %d", len(keys.Groups))
	}
}

func TestBuildUserBalanceKey(t *testing.T) {
	key := BuildUserBalanceKey("acme-corp", "budget-1", "alice")
	want := "ai-metering:acme-corp:balance:budget-1:user:alice"
	if key != want {
		t.Errorf("BuildUserBalanceKey = %q, want %q", key, want)
	}
}

func TestBuildUserBalanceKey_DifferentUsersGetDifferentKeys(t *testing.T) {
	k1 := BuildUserBalanceKey("acme-corp", "budget-1", "alice")
	k2 := BuildUserBalanceKey("acme-corp", "budget-1", "bob")
	if k1 == k2 {
		t.Error("different users must produce different balance keys")
	}
}

func TestBuildBalanceKey_SharedIsPrefix(t *testing.T) {
	shared := BuildBalanceKey("acme-corp", "budget-1")
	perUser := BuildUserBalanceKey("acme-corp", "budget-1", "alice")
	if shared == perUser {
		t.Error("shared and per-user keys must differ")
	}
}
