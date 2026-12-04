# AI Metering Service metrics discovery

This Kustomize base supplies the Service and ServiceMonitor for RHAI-58857.
The service serves `/metrics` on the same HTTP listener as the API (port 8080).
The ServiceMonitor carries the label selected by the modular ODH observability
stack's Target Allocator. A separate PodMonitor is unnecessary for this single
Service endpoint; deploying both would scrape each pod twice.

The module operator must include this base when it deploys the application,
place the resources in the application's namespace, and give the Deployment's
pod template the label `app.kubernetes.io/name: ai-metering-service`. The
ServiceMonitor selects the labeled Service in its own namespace. If the
operator gives the application Service a different name, port, or labels,
update this base to match the deployed resources.

Only apply the ServiceMonitor where the `monitoring.coreos.com/v1` CRD is
available. The operator should keep the Service for API traffic when the
monitoring stack is unavailable and create the ServiceMonitor when monitoring
is enabled.

The module operator must also allow ingress to TCP 8080 from the configured
ODH monitoring namespace in its application NetworkPolicy. Add that rule to
the policy governing the application so other required API traffic remains
allowed. Do not apply a separate ingress policy without checking the existing
rules: selecting the pod with a new policy could affect API access.

Verify the rendered resources with `kubectl kustomize deploy/monitoring`.
After deploying through the operator, confirm that the Service has ready
endpoints, the ServiceMonitor has the scrape label, and the ODH Target
Allocator discovers an up target for `/metrics`.

The service already exports ingestion, event lag, flag recompute latency,
budget utilization, and overage metrics. Admission state distribution and
accepted overshoot metrics remain open design items in `internal/metrics`;
the scrape configuration does not add those collectors.
