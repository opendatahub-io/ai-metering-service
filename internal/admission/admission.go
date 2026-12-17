package admission

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/opendatahub-io/ai-metering-service/internal/api"
)

type AdmissionKeys struct {
	User         string
	Groups       []string
	Organization string
	Tenant       string
}

func ResourceHash(resource map[string]string) string {
	keys := slices.Sorted(maps.Keys(resource))
	parts := make([]string, len(keys))
	for i, key := range keys {
		parts[i] = escape(key) + "=" + escape(resource[key])
	}
	seq := strings.Join(parts, "|")
	hash := sha256.Sum256([]byte(seq))
	return hex.EncodeToString(hash[:8])
}

var escaper = strings.NewReplacer(`\`, `\\`, `=`, `\=`, `|`, `\|`)

func escape(s string) string {
	return escaper.Replace(s)
}

func BuildBalanceKey(tenantID, budgetID string) string {
	return fmt.Sprintf("ai-metering:%s:balance:%s", tenantID, budgetID)
}

func BuildUserBalanceKey(tenantID, budgetID, user string) string {
	return fmt.Sprintf("ai-metering:%s:balance:%s:user:%s", tenantID, budgetID, user)
}

func BuildReverseMapEntry(tenantID string, resource map[string]string) (key string, value string, err error) {
	jsonResource, err := json.Marshal(resource)
	if err != nil {
		return "", "", err
	}
	key = fmt.Sprintf("ai-metering:%s:resource:%s", tenantID, ResourceHash(resource))
	value = string(jsonResource)
	return key, value, nil
}

// escapeKeySegment percent-encodes the two characters that carry meaning in a
// group key segment: the "/" that separates organization from name, and "%"
// itself. Group names may legally contain "/" (Keycloak full-path groups and
// similar), so without this a literal "research/eng" group would alias with
// the "eng" group of organization "research". MaaS group validation forbids
// "%", so the encoding is unambiguous; "%" is escaped anyway for safety.
func escapeKeySegment(segment string) string {
	if !strings.ContainsAny(segment, "%/") {
		return segment
	}
	return strings.NewReplacer("%", "%25", "/", "%2F").Replace(segment)
}

// policyGroupSegment builds the key segment for a group named by a policy
// subject. Subject names are either plain ("eng"), qualified with the identity's
// organization, or explicitly org-qualified ("research/eng"); the first "/"
// is the qualification separator.
//
// A group whose literal name contains "/" cannot be targeted by a policy — the
// slash always reads as qualification. Identity-side groups are different: they
// are names, not patterns, and are escaped whole (see identityGroupSegment).
func policyGroupSegment(subjectName, organization string) string {
	if org, name, qualified := strings.Cut(subjectName, "/"); qualified {
		return escapeKeySegment(org) + "/" + escapeKeySegment(name)
	}
	if organization != "" {
		return escapeKeySegment(organization) + "/" + escapeKeySegment(subjectName)
	}
	return escapeKeySegment(subjectName)
}

// identityGroupSegment builds the key segment for a group carried by the
// identity. The whole group name is one component: it may legitimately contain
// "/", and that slash must never be read as a qualification separator.
func identityGroupSegment(organization, group string) string {
	if organization != "" {
		return escapeKeySegment(organization) + "/" + escapeKeySegment(group)
	}
	return escapeKeySegment(group)
}

// BuildAdmissionKey builds the admission flag key for one (subject, resource)
// pair. The organization qualifies group names so identically named groups
// in different organizations get distinct flags (see ADR § Group and
// Organization Scoping). Pass the identity's organization; empty when none.
func BuildAdmissionKey(tenantID string, subject api.Subject, resource map[string]string, organization string) string {
	name := subject.Name
	if subject.Kind == api.SubjectKindGroup {
		name = policyGroupSegment(name, organization)
	}
	return fmt.Sprintf("ai-metering:%s:admit:%s:%s:%s",
		tenantID, subject.Kind, name, ResourceHash(resource))
}

func BuildAdmissionKeys(tenantID string, identity api.Identity, resource map[string]string) AdmissionKeys {
	hash := ResourceHash(resource)

	keys := AdmissionKeys{
		Tenant: fmt.Sprintf("ai-metering:%s:admit:tenant:%s:%s", tenantID, tenantID, hash),
	}

	if identity.User != "" {
		keys.User = fmt.Sprintf("ai-metering:%s:admit:user:%s:%s", tenantID, identity.User, hash)
	}

	for _, group := range identity.Groups {
		name := identityGroupSegment(identity.Organization, group)
		keys.Groups = append(keys.Groups, fmt.Sprintf("ai-metering:%s:admit:group:%s:%s", tenantID, name, hash))
	}

	if identity.Organization != "" {
		keys.Organization = fmt.Sprintf("ai-metering:%s:admit:organization:%s:%s", tenantID, identity.Organization, hash)
	}

	return keys
}
