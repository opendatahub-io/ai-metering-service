use sha2::{Digest, Sha256};

use super::utils::escape;
use super::{Identity, Resource};

/// resource_hash mirrors Go's admission.ResourceHash: sort the resource keys
/// byte-wise (Go's slices.Sorted over map keys), join `escape(key)=escape(value)`
/// pairs with `|`, SHA-256 the sequence and hex-encode the first 8 bytes —
/// 16 lowercase hex chars.
pub fn resource_hash(resource: &Resource) -> String {
    let mut keys: Vec<&str> = resource.keys().copied().collect();
    keys.sort_unstable();

    let seq = keys
        .iter()
        .map(|k| format!("{}={}", escape(k), escape(resource[*k])))
        .collect::<Vec<_>>()
        .join("|");

    let digest = Sha256::digest(seq.as_bytes());
    digest[..8].iter().map(|b| format!("{b:02x}")).collect()
}

/// AdmissionKeys mirrors Go's admission.AdmissionKeys: the admission flag
/// keys for one (identity, resource) pair. The Go service leaves optional
/// fields as empty strings; Option makes their absence explicit here.
#[derive(Debug, PartialEq, Eq)]
pub struct AdmissionKeys {
    pub user: Option<String>,
    pub groups: Vec<String>,
    pub organization: Option<String>,
    pub tenant: String,
}

impl AdmissionKeys {
    /// all returns every key in one list, for a single bulk read.
    pub fn all(&self) -> Vec<&str> {
        let mut all = Vec::with_capacity(2 + self.groups.len());
        if let Some(user) = &self.user {
            all.push(user.as_str());
        }
        all.extend(self.groups.iter().map(String::as_str));
        if let Some(organization) = &self.organization {
            all.push(organization.as_str());
        }
        all.push(self.tenant.as_str());
        all
    }
}

/// escape_key_segment mirrors Go's admission.escapeKeySegment: percent-encode
/// the two characters with meaning in a group key segment — the "/" separating
/// organization from name, and "%" itself. A group name may legally contain
/// "/" (Keycloak full-path groups), so escaping keeps a literal "research/eng"
/// group distinct from the "eng" group of organization "research".
fn escape_key_segment(segment: &str) -> String {
    if !segment.contains(['%', '/']) {
        return segment.to_string();
    }
    segment.replace('%', "%25").replace('/', "%2F")
}

/// identity_group_segment mirrors Go's admission.identityGroupSegment: the
/// whole group name is one component, escaped, optionally prefixed with the
/// identity's organization. A "/" inside the name is never a separator here.
fn identity_group_segment(organization: Option<&str>, group: &str) -> String {
    match organization.filter(|org| !org.is_empty()) {
        Some(org) => format!("{}/{}", escape_key_segment(org), escape_key_segment(group)),
        None => escape_key_segment(group),
    }
}

/// build_admission_keys mirrors Go's admission.BuildAdmissionKeys. Key shape:
/// `ai-metering:{tenant}:admit:{kind}:{name}:{resource_hash}` where kind is
/// one of user, group, organization, tenant (the closed set in api.SubjectKind).
/// The tenant key always exists; user and organization keys exist only when
/// the identity carries those fields. Group segments are qualified with the
/// identity's organization and escaped, per the ADR's Group and Organization
/// Scoping section.
pub fn build_admission_keys(tenant_id: &str, identity: &Identity, resource: &Resource) -> AdmissionKeys {
    let hash = resource_hash(resource);

    AdmissionKeys {
        tenant: format!("ai-metering:{tenant_id}:admit:tenant:{tenant_id}:{hash}"),
        user: non_empty(&identity.user).map(|user| format!("ai-metering:{tenant_id}:admit:user:{user}:{hash}")),
        groups: identity
            .groups
            .iter()
            .map(|group| {
                let name = identity_group_segment(identity.organization.as_deref(), group);
                format!("ai-metering:{tenant_id}:admit:group:{name}:{hash}")
            })
            .collect(),
        organization: identity
            .organization
            .as_deref()
            .and_then(non_empty)
            .map(|organization| format!("ai-metering:{tenant_id}:admit:organization:{organization}:{hash}")),
    }
}

fn non_empty(s: &str) -> Option<&str> {
    (!s.is_empty()).then_some(s)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn resource<'a>(pairs: &'a [(&'a str, &'a str)]) -> Resource<'a> {
        pairs.iter().copied().collect()
    }

    fn identity(user: &str, groups: &[&str], organization: Option<&str>, tenant: &str) -> Identity {
        Identity {
            user: user.to_string(),
            groups: groups.iter().map(|g| g.to_string()).collect(),
            organization: organization.map(|o| o.to_string()),
            tenant: tenant.to_string(),
        }
    }

    // Cross-language vectors: the expected values were produced by the Go
    // implementation (internal/admission.ResourceHash), so a change on
    // either side that breaks key equality fails here.
    #[test]
    fn resource_hash_matches_go() {
        assert_eq!(
            resource_hash(&resource(&[("model", "claude-sonnet-5-5"), ("provider", "anthropic")])),
            "8bd52968850872af"
        );
        assert_eq!(
            resource_hash(&resource(&[("model", "granite-3.3-8b"), ("provider", "ibm")])),
            "beea25129068c3ed"
        );
    }

    #[test]
    fn resource_hash_is_order_independent() {
        let r1 = resource(&[("model", "claude-sonnet-5-5"), ("provider", "anthropic")]);
        let r2 = resource(&[("provider", "anthropic"), ("model", "claude-sonnet-5-5")]);
        assert_eq!(resource_hash(&r1), resource_hash(&r2));
    }

    #[test]
    fn resource_hash_escapes_delimiters() {
        // Mirrors Go's TestResourceHash_NoCollisionOnDelimiters: a value
        // containing the delimiters must not collide with extra pairs.
        let h3 = resource_hash(&resource(&[("a", "b|c=d")]));
        let h4 = resource_hash(&resource(&[("a", "b"), ("c", "d")]));
        assert_eq!(h3, "721039bd3717cc71");
        assert_eq!(h4, "507e4871f0d5e620");
        assert_ne!(h3, h4);
    }

    // Mirrors Go's TestBuildAdmitKeys_AllFields.
    #[test]
    fn build_admission_keys_all_fields() {
        let id = identity("alice", &["engineering", "ml-team"], Some("research"), "acme-corp");
        let resource = resource(&[("model", "claude-sonnet-5-5"), ("provider", "anthropic")]);
        let hash = resource_hash(&resource);

        let keys = build_admission_keys("acme-corp", &id, &resource);

        assert_eq!(
            keys.user.as_deref(),
            Some("ai-metering:acme-corp:admit:user:alice:8bd52968850872af")
        );
        assert_eq!(
            keys.groups,
            vec![
                format!("ai-metering:acme-corp:admit:group:research/engineering:{hash}"),
                format!("ai-metering:acme-corp:admit:group:research/ml-team:{hash}")
            ]
        );
        assert_eq!(
            keys.organization.as_deref(),
            Some("ai-metering:acme-corp:admit:organization:research:8bd52968850872af")
        );
        assert_eq!(
            keys.tenant,
            format!("ai-metering:acme-corp:admit:tenant:acme-corp:{hash}")
        );
    }

    // Mirrors Go's TestBuildAdmitKeys_NoUser and TestBuildAdmitKeys_EmptyGroups.
    #[test]
    fn build_admission_keys_skips_absent_fields() {
        let id = identity("", &["data-science"], None, "acme-corp");
        let resource = resource(&[("model", "granite-3.3-8b"), ("provider", "ibm")]);
        let keys = build_admission_keys("acme-corp", &id, &resource);

        assert_eq!(keys.user, None);
        assert_eq!(keys.organization, None);
        assert_eq!(keys.groups.len(), 1);
        assert!(keys.tenant.starts_with("ai-metering:acme-corp:admit:tenant:acme-corp:"));
    }

    #[test]
    fn all_lists_every_key() {
        let id = identity("alice", &["engineering", "ml-team"], Some("research"), "acme-corp");
        let keys = build_admission_keys("acme-corp", &id, &resource(&[("model", "m1")]));
        assert_eq!(keys.all().len(), 5);
    }

    // A group name containing "/" is escaped, so it cannot alias with the
    // qualified "eng" group of organization "research". Mirrors Go's
    // TestGroupKeySegmentEscapesLiteralSlash.
    #[test]
    fn build_admission_keys_escapes_literal_slash_in_group_name() {
        let plain = identity("alice", &["research/eng"], None, "acme-corp");
        let qualified = identity("alice", &["eng"], Some("research"), "acme-corp");
        let resource = resource(&[("model", "m1")]);

        let plain_keys = build_admission_keys("acme-corp", &plain, &resource);
        let qualified_keys = build_admission_keys("acme-corp", &qualified, &resource);

        let hash = resource_hash(&resource);
        assert_eq!(
            plain_keys.groups,
            vec![format!("ai-metering:acme-corp:admit:group:research%2Feng:{hash}")]
        );
        assert_eq!(
            qualified_keys.groups,
            vec![format!("ai-metering:acme-corp:admit:group:research/eng:{hash}")]
        );
        assert_ne!(plain_keys.groups, qualified_keys.groups);
    }

    // Without an organization the group segment is the plain (escaped) name.
    #[test]
    fn build_admission_keys_group_without_organization() {
        let id = identity("", &["engineering"], None, "acme-corp");
        let resource = resource(&[("model", "m1")]);
        let keys = build_admission_keys("acme-corp", &id, &resource);
        assert_eq!(
            keys.groups,
            vec![format!(
                "ai-metering:acme-corp:admit:group:engineering:{}",
                resource_hash(&resource)
            )]
        );
    }
}
