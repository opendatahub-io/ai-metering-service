---
alwaysApply: true
---

# AI Metering Service

Event-driven usage accounting and budget enforcement for AI Gateway: ingest CloudEvents, price against policies, persist to PostgreSQL, publish admission state to Redis. Praxis reads flags via the **`metering-admission`** Rust crate (not HTTP per request).

**Integration branch:** `v2` in `redhat-et/pricetag-metering`. The `opendatahub-io/ai-metering-service` fork tracks `v2` and merges from upstream; do not open feature PRs there.

## Design reference

The canonical ADR is `ODH-ADR-0001-Tokenomics` in `opendatahub-io/architecture-decision-records`
(`architecture-decision-records/ai-gateway/ODH-ADR-0001-Tokenomics.md`). It is authoritative for the
admission contract, budget object model, storage schema, API surface, and federated mode. Consult it
when a design question is not answered by the code. Per-user allocation is specified in its addendum,
`ODH-ADR-0001-Tokenomics-add-1.md`.

Related: `ODH-ADR-MS-0007` (shared OIDC identity contract) defines the org/group conventions the
service relies on.

## Requirements

- Go 1.26+ (see `go.mod`)
- Rust stable 1.96+ (see `rust-toolchain.toml`); `cargo fmt` and `clippy` are gated in CI
- PostgreSQL (durable ledger) and Redis (balances and admission flags)
- Docker or Podman (container builds)

## Repository structure

Single Go module at the repo root plus one Rust crate. Run Go tooling from the repo root.

| Path | Purpose |
|------|---------|
| `cmd/metering-service/` | Service entrypoint |
| `internal/` | HTTP handlers, accounting, balances, stores (Postgres, Redis), config, metrics |
| `migrations/` | Numbered `golang-migrate` files, embedded and applied at startup |
| `metering-admission/` | Rust library: Redis key layout, flag read/fold (linked by Praxis) |
| `e2e-tests/` | Go E2E: `internal/harness` plus `tier1`/`tier2`/`tier3` |
| `deploy/` | This service's workload manifests: `base/` and `overlays/odh/` |
| `docs/apidocs.yaml` | OpenAPI-style API description |
| `docs/testing-requirements.md` | Cross-team test ownership (service vs AGO/AGC/MaaS/QE) |
| `.tekton/` | Konflux PipelineRun templates (root `Dockerfile` + **odh-konflux-central**) |
| `Dockerfile` | Production image (Konflux); FIPS-oriented Go build flags |

### Go package layout

```
cmd/metering-service    # binary entrypoint
internal/
  accounting/           # usage pricing and charge settlement
  admission/            # flag computation (allow / over / deny), key construction
  api/                  # API types: CloudEvent, model, usage, errors
  balance/              # balance counters, flags, renewal, utilization
  catalog/              # LiteLLM catalog rate import
  config/               # YAML config loading and validation
  handler/              # Gin HTTP handlers (CRUD, events, usage, utilization)
  metrics/              # Prometheus metrics
  period/               # budget period arithmetic
  server/               # HTTP server setup and routing
  store/                # store interface and error types
    postgres/           # PostgreSQL store implementation
    redis/              # Redis store (flags, balances)
  utils/                # pagination helpers
```

### Rust crate layout

```
metering-admission/
  src/admission/
    mod.rs              # Identity, Subject, Resource, KVStore trait, errors
    client.rs           # AdmissionClient: read + fold flags
    keys.rs             # key construction, resource hashing
    redis/mod.rs        # RedisKVStore
    utils.rs            # key escaping
  examples/admission-check.rs  # CLI harness the e2e crate tests invoke
```

## Architecture contracts (do not break casually)

1. **Ledger authoritative** — `usage` / `usage_charges` in Postgres are the source of truth; Redis balances and admission flags are **derived**, rebuilt by renewal and reconcile.
2. **Single writer** — only this service writes admission-related Redis keys; Praxis and the crate are read-only.
3. **Go ↔ Rust key contract** — key encoding, resource hash, escaping, and fold order must stay aligned across `internal/` and `metering-admission/`. Change both sides, with tests on both (`make test`, `make test-rust`, the tier1 crate tests).
4. **Ingest idempotency** — CloudEvent redelivery must not double-charge; `UNIQUE (usage_id, budget_ref)` is the per-charge marker.
5. **Tenant isolation** — every Redis key and row is tenant-scoped. Management APIs take `X-Tenant`; ingest takes the tenant from the payload identity.

### The two-language contract

1. **Key format:** `ai-metering:{tenant}:admit:{kind}:{id}:{resource_hash}`
2. **Resource hash:** sorted `key=value` pairs, pipe-joined, SHA-256 truncated to 16 hex chars
3. **Flag values:** `allow`, `over`, `deny`
4. **Group key escaping:** `%` → `%25`, `/` → `%2F`
5. **Fold:** `deny` beats `over` beats `allow`; a missing key means no budget applies (allowed)
6. **Balance keys:** `ai-metering:{tenant}:balance:{budget}`, plus `:user:{user}` for per-user allocation

## Build and test

```bash
make fmt          # gofmt + cargo fmt
make test         # Go unit tests (excludes e2e-tests)
make test-rust    # metering-admission unit tests
make e2e          # provision compose stack, run every tier, tear down
make test-e2e     # every tier against an already-running stack (TIER=tier1 for one)
make run          # local service (.local/config.yaml)
```

Single test:

```bash
go test -race -run TestName ./internal/handler/
cargo test --manifest-path metering-admission/Cargo.toml -- test_name
```

**E2E cache warning:** always run e2e with `-count=1` (the make targets do). The tests depend on a live service, Postgres, and Redis, none of which are part of the cache key.

**Cargo is required for e2e.** The crate tests fail — they do not skip — when the toolchain is missing; they are the only proof the Go writer and Rust reader agree.

## E2E tiers

`e2e-tests/` is FVT (service + data stores), not product E2E. The directory is the tier:

- `tier1` — enforcement path: settle, balance, flags, crate read
- `tier2` — reporting, query, management surface
- `tier3` — negative and failure cases

All three have their own `TestMain` cleaning the shared stack, so they must not run concurrently (`-p 1`, which the make target sets). Product E2E lives in `opendatahub-tests`.

## Store layer conventions

- **Error containment:** `store.StoreError` carries typed codes (`not_found`, `in_use`, `internal`). The cause goes to the service log, never to API clients.
- **Interface first:** add operations to `store/defs.go`, implement in `store/postgres/` and `store/redis/`.
- **Migrations:** numbered `NNNN_name.up.sql` / `.down.sql`, applied at startup; convergent DDL (`IF NOT EXISTS`) so a hand-applied schema converges.

## API conventions

- Management endpoints require `X-Tenant`.
- `/my` endpoints scope to forwarded identity: `X-MaaS-Username`, `X-MaaS-Group`, `X-MaaS-Organization-ID`.
- `POST /api/v1/events` takes CloudEvents; the tenant comes from `data.identity.tenant`, not a header.
- Errors use `api.ErrorResponse`; never return raw store or database errors.

## Changes outside this repo

| Area | Repo | Flag it when |
|------|------|--------------|
| Metering Deployment, enablement, readiness | [ai-gateway-operator](https://github.com/opendatahub-io/ai-gateway-operator) | Image, env, RBAC, monitoring, enable/disable. It vendors `deploy/` from here at a pin |
| Per-tenant Redis credential, Praxis admission config | [ai-gateway-controller](https://github.com/opendatahub-io/ai-gateway-controller) | Tenant metering config, ExtProc/admission wiring |
| Cluster product E2E | [opendatahub-tests](https://github.com/opendatahub-io/opendatahub-tests) | Cross-component scenarios |
| Konflux pipeline and UBI retargets | [odh-konflux-central](https://github.com/opendatahub-io/odh-konflux-central) | UBI or pipeline changes (usually not a Dockerfile PR here) |

`deploy/` is the source of truth for the workload; ai-gateway-operator vendors it and supplies the
namespace and image. Changing a manifest, probe path, port, or config key therefore needs a re-pin
there — mention it under **Related PRs**.

## PR conventions

- Titles: `type: subject`, subject lowercase. Types: `feat`, `fix`, `docs`, `style`, `refactor`, `perf`, `test`, `build`, `ci`, `chore`, `revert`.
- Include a **Risk analysis**: rating 0–5 and why. Docs-only is 0; code at least 1; 2–3 for accounting, ingest, renewal, admission; 4–5 for Redis key layout, CloudEvent schema, migrations, FIPS/build image, or AGO/AGC coupling without updated integration tests.
- **Never amend commits**; add fixups. PRs are squash-merged, so intermediate commits are fine.

## Testing conventions

- Table-driven Go tests beside the package under test.
- New accounting, ingest, renewal, or admission behaviour needs unit coverage; cross-store behaviour belongs in the tier that can prove it — do not duplicate an assertion in two tiers, or here and in the product suite.
- Never treat a skipped prerequisite (cargo, stack) as a passing gate.
- Product/cluster E2E is owned in `opendatahub-tests`; see `docs/testing-requirements.md` for the split.

## Documentation policy

- **Search before writing** — `README.md`, `docs/`, and existing markdown.
- **One source of truth** — link to the canonical doc instead of restating API tables or architecture.
- **No shadow docs** — do not add parallel write-ups where `README.md` or `docs/testing-requirements.md` already covers the area.
- Keep `README.md` and `docs/apidocs.yaml` consistent for REST paths and semantics.

## AI tooling files

| File | Consumers |
|------|-----------|
| **`AGENTS.md`** | Canonical instructions (Cursor, Codex, and other agents) |
| **`CLAUDE.md`** | Claude Code — `@AGENTS.md` |
| **`CODEX.md`** | Codex alias — `@AGENTS.md` |

Edit **`AGENTS.md` only**; keep the stubs one line so guidance cannot drift.

## Things to never do

- Do not add a second root `go.mod` or split modules without an explicit repo decision.
- Do not change Redis key formats in only Go or only Rust.
- Do not run e2e without `-count=1` (use the make targets).
- Do not commit secrets or realistic credentials (test fixtures only).
- Do not assume UBI/pipeline retargets belong in a Dockerfile-only PR — follow konflux-central.
