# AI Metering Service

Usage metering and budget enforcement for AI Gateway. This repository contains two components:

## Metering Service (Go)

An event-driven accounting service that owns all budget logic: pricing, policy resolution, balance tracking, and admission flag computation. It ingests usage events as CloudEvents from the OTEL pipeline, prices them against rate tables, persists them to PostgreSQL, and writes precomputed admission flags to Redis.

**Key responsibilities:**
- Manage rates, budgets, and budget policies via REST API
- Price usage events against versioned rate tables
- Maintain balance counters and derive admission flags (`allow` / `over` / `deny`)
- Serve usage query and reporting APIs
- Support embedded (self-contained) and federated (external metering platform) modes

## Metering Admission (Rust crate)

A library crate that Praxis (the AI Gateway proxy) links to read admission flags from Redis. The crate owns the Redis key layout, value encoding, and key escaping so that Praxis contains no key names and a layout change does not require a Praxis release.

**Key responsibilities:**
- Read admission flags per (identity, resource) pair from Redis
- Fold every identity level's flag (user, groups, organization, tenant) most restrictively: `deny` beats `over` beats `allow`
- Return the folded admission state to Praxis for enforcement

## Database schema

The service owns its PostgreSQL schema. `migrations/` holds numbered
`golang-migrate` files (`NNNN_name.up.sql`, with a `.down.sql` where a
rollback is meaningful), embedded in the binary and applied at startup before
the service serves traffic — the same mechanism models-as-a-service uses.

The only prerequisites are a database and a role with DDL rights on it; there
is no manual SQL step on install, and upgrading is deploying a new image.

A database created by the previous hand-applied `schema.sql` needs no special
treatment: the initial migration creates every object with `IF NOT EXISTS`, so
it converges an existing schema in place and records the version. A failed or
interrupted migration stops startup rather than serving a partially applied
schema; the version stays marked dirty until an operator repairs it.

## REST API

All management endpoints require the `X-Tenant` header.

### Rates

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/api/v1/rates` | List all rates |
| `GET` | `/api/v1/rates/{id}` | Get a rate by ID |
| `POST` | `/api/v1/rates` | Create a rate |
| `PUT` | `/api/v1/rates/{id}` | Update a rate |
| `DELETE` | `/api/v1/rates/{id}` | Delete a rate |

### Catalog Rates

Read-only global pricing imported from the model catalog (e.g. LiteLLM's `model_prices_and_context_window.json`); not tenant-scoped.

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/api/v1/catalog-rates` | List catalog rates (filterable by any resource dimension, e.g. `?model=...&provider=...`) |
| `GET` | `/api/v1/catalog-rates/{id}` | Get a catalog rate by ID |

### Budgets

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/api/v1/budgets` | List all budgets |
| `GET` | `/api/v1/budgets/{id}` | Get a budget by ID |
| `GET` | `/api/v1/budgets/{id}/utilization` | Get a budget's current-period utilization: opening balance, spend, remaining, overage, carry/debt, burn rate, projected exhaustion |
| `POST` | `/api/v1/budgets` | Create a budget |
| `PUT` | `/api/v1/budgets/{id}` | Update a budget |
| `DELETE` | `/api/v1/budgets/{id}` | Delete a budget |

### Budget Policies

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/api/v1/budget_policies` | List all policies |
| `GET` | `/api/v1/budget_policies/{id}` | Get a policy by ID |
| `POST` | `/api/v1/budget_policies` | Create a policy |
| `PUT` | `/api/v1/budget_policies/{id}` | Update a policy |
| `DELETE` | `/api/v1/budget_policies/{id}` | Delete a policy |

### Usage

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/api/v1/usage` | Aggregated usage with flexible grouping and time bucketing (admin). Event attributes: `group_by=attr:<name>`, repeatable filter `attribute=<name>==<value>` (same key = OR, different keys = AND) |
| `GET` | `/api/v1/utilization` | Current-period utilization for every budget in the tenant (admin), paginated |
| `DELETE` | `/api/v1/usage` | Delete all usage records for the tenant — **debug builds only** (`--debug`), for test cleanup |

### Self-scoped (`/my`)

The `/my` namespace binds the subject to the caller's forwarded identity — `userHeader` (default `X-MaaS-Username`), `groupsHeader` (default `X-MaaS-Group`, a comma-separated list), and `organizationHeader` (default `X-MaaS-Organization-ID`) — no admin role, never another user's data. When RBAC lands, this path prefix is the authz boundary: everything under `/my/` needs only a user identity; everything else becomes admin-gated.

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/api/v1/my/usage` | The caller's own usage — same query surface as `/usage` (attributes included), identity dimensions rejected, identity filters forced |
| `GET` | `/api/v1/my/utilization` | The budgets governing the caller: allocation vs consumption per budget, plus `my_spent` (the caller's own charges). Matches the full subject space admission uses — `user`, `group` (when forwarded), `organization` (when forwarded), `tenant`. Empty list = no budget applies = unlimited |

### Events

| Method | Endpoint | Description |
|--------|----------|-------------|
| `POST` | `/api/v1/events` | Ingest CloudEvent usage events — machine-to-machine (gateway-emitted), no `X-Tenant` header: the tenant is the payload's `identity.tenant` |

## Metrics

The service exposes Prometheus metrics on `GET /metrics` (no tenant scope — scraped directly, never proxied through Praxis).

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `metering_cloudevents_ingested_total` | counter | `tenant`, `result` | CloudEvents processed by the ingest endpoint. `result` is `accepted` (settled at least one charge), `replayed` (a redelivery — nothing settled), `unmetered` (no policy matched; the event meters at 0 BU), or `error` |
| `metering_cloudevents_ingest_duration_seconds` | histogram | — | End-to-end ingest duration: resolution, settlement, balance decrements, flag writes |
| `metering_usage_event_lag_seconds` | histogram | `tenant` | Delay between an event's `time` and its ingest — the width of the accepted overshoot window. Buckets span seconds to days |
| `metering_flag_recompute_duration_seconds` | histogram | — | Duration of the admission-flag fold and publish after an accounting pass |
| `metering_budget_balance` | gauge | `tenant`, `budget` | Current BU balance per budget as of its last write (ingest decrement or renewal refill); negative is overage. Stale between writes by design — the reconcile loop refreshes it |
| `metering_budget_overage` | gauge | `tenant`, `budget` | Current BU overage (spend past the opening balance) per budget, for direct alert thresholds |
| `metering_budget_limit` | gauge | `tenant`, `budget` | Allocated budget limit (BU) per budget. Written where the opening balance is computed: renewal, reconcile, budget updates, and the utilization API |
| `metering_budget_spent` | gauge | `tenant`, `budget` | Current-period spend (BU) per budget — the budget-used figure, with the same refresh points as `metering_budget_limit` |
| `metering_budget_remaining` | gauge | `tenant`, `budget` | Remaining budget before the limit (BU), floored at 0 — exact at every balance write (ingest included); the negative part is overage |
| `metering_budget_utilization_ratio` | gauge | `tenant`, `budget` | Current-period utilization: spent / opening balance (carry- and debt-adjusted), so a fresh budget reads 0; >1 in overage; 0 when the opening balance is not positive |
| `metering_request_cost_bu` | histogram | `tenant`, `model` | Total BU charged per usage event — the cost-per-request distribution behind the usage API's percentiles. Unmetered events observe 0; full redeliveries are skipped |
| `metering_spend_bu_total` | counter | `tenant`, `model` | Cumulative BU charged by model — total spend; use `increase()` over a range for period spend |

Alerting is handled by the operator's existing Prometheus/Alertmanager infrastructure; recommended starting points are budget overage growth and sustained event lag.

## Running

```bash
make run        # start the service against .local/config.yaml
make test       # unit tests
make test-e2e   # e2e tests (requires the service, PostgreSQL, and Redis to be up)
```

> **Note:** always run the e2e suite with `-count=1` (as `make test-e2e` does).
> The tests depend on a running service and live data stores, which are not part
> of the test binary's cache key — a plain `go test ./e2e-tests/` can replay a
> stale cached result and print a pass without sending any requests.

## Deployment

`deploy/` holds the service's own manifests, laid out the way `praxis-extproc`
is so a controller can vendor and render them:

```
deploy/
  base/                 ServiceAccount, Deployment, Service, ConfigMap
  overlays/odh/         the deployable entrypoint: base + networking + monitoring
```

They carry no namespace and a placeholder image (`metering-service:dev`): the
AI Gateway Operator vendors this tree at a pinned commit, supplies the
namespace, substitutes the image, and reconciles the objects. This repository
is the source of truth for how the service is deployed; the operator does not
carry a second copy.

The ODH overlay adds the two cluster-integration resources that do not belong
in a portable base: a NetworkPolicy, and a ServiceMonitor carrying the
`monitoring.opendatahub.io/scrape` label.

The policy allows TCP 8080 from the gateway namespace — every tenant's
Gateway and its Praxis deployment land there, so one namespace-scoped rule
covers all tenants without listing gateway names — and from the monitoring
namespaces for scraping. It covers both the API calls and the CloudEvent
ingest, because the Praxis pod also runs the OTEL Collector and posts usage
directly rather than through the gateway.

Kubelet probes reach `/health` from the node rather than a namespace, so on a
CNI that applies policy to node→pod traffic the node subnet must be allowed
too; the policy carries the commented rule and the reason.

Rendering locally:

```bash
kustomize build deploy/overlays/odh
```

Credentials come from the `metering-db-config` and `metering-redis-config`
Secrets, mounted alongside the ConfigMap into `/etc/metering` and merged by
the loader; both are optional, so a deployment without them starts with the
database and Redis URLs unset.

## Architecture

```
Client → Praxis → Redis (admission read via crate)
                     ↑
           Metering Service (sole writer)
                     ↑
           OTEL Collector (CloudEvents)
                     ↑
                  Praxis (usage emission)
```

Praxis reads a single flag per request. The Metering Service is the only writer. Accounting is asynchronous — usage is priced and persisted after the response, and flags are updated when balances change.

## Project Layout

```
├── cmd/                    # Go entrypoints
├── internal/               # Go packages (handlers, store, config, server)
├── migrations/             # PostgreSQL schema migrations
├── deploy/                 # Deployment manifests
├── metering-admission/     # Rust admission crate (linked by Praxis)
│   ├── Cargo.toml
│   └── src/
├── go.mod
├── go.sum
└── Dockerfile
```
