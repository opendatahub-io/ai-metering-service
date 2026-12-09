---
alwaysApply: true
---

# AI Metering Service

Event-driven usage accounting and budget enforcement for AI Gateway: ingest CloudEvents, price against policies, persist to PostgreSQL, publish admission state to Redis. Praxis reads flags via the **`metering-admission`** Rust crate (not HTTP per request).

**Integration branch:** `v2` (open PRs against `opendatahub-io/ai-metering-service` `v2` from fork `ishitasequeira/ai-metering-service` unless told otherwise).

## Repository structure

Single Go module at the repo root plus one Rust crate. Run Go tooling from the repo root.

| Path | Purpose |
|------|---------|
| `cmd/metering-service/` | Service entrypoint |
| `internal/` | HTTP handlers, accounting, balances, stores (Postgres, Redis), config, metrics |
| `migrations/schema.sql` | PostgreSQL schema (source of truth for persistence) |
| `metering-admission/` | Rust library: Redis key layout, flag read/fold (linked by Praxis) |
| `e2e-tests/` | Go E2E against live service + Postgres + Redis |
| `docs/apidocs.yaml` | OpenAPI-style API description |
| `docs/testing-requirements.md` | Cross-team test ownership (service vs AGO/AGC/MaaS/QE) |
| `deploy/` | Example deploy manifests (operator-owned production wiring lives in **ai-gateway-operator**) |
| `.tekton/` | Konflux PipelineRun templates (build uses root `Dockerfile` + **odh-konflux-central**) |
| `Dockerfile` | Production image (Konflux); FIPS-oriented Go build flags |

## Architecture contracts (do not break casually)

1. **Ledger authoritative** — `usage` / `usage_charges` in Postgres are source of truth; Redis balances and admission flags are **derived** and rebuilt by reconcile.
2. **Single writer** — only the metering service writes admission-related Redis keys; Praxis and the Rust crate are **read-only**.
3. **Go ↔ Rust key contract** — Redis key encoding and fold order (`deny` > `over` > `allow`) must stay aligned between `internal/` and `metering-admission/`. Changes on either side need tests on **both** (`make test`, `make test-rust`, `e2e-tests/crate_test.go`).
4. **Ingest idempotency** — CloudEvent redelivery must not double-charge; preserve idempotency markers documented in handler/accounting code.
5. **Tenant header** — management APIs use `X-Tenant`; event ingest takes tenant from payload identity (see README).

## Build and test

From repo root:

```bash
make fmt          # gofmt + cargo fmt
make test         # Go unit tests (excludes e2e-tests)
make test-rust    # metering-admission unit tests
make test-e2e     # requires running service, PostgreSQL, Redis; always uses -count=1
make run          # local service (.local/config.yaml)
```

CI on `v2` (when merged): `.github/workflows/go-test.yml` runs `gofmt`, `go vet`, `make test`, `make test-rust`. E2E is **not** in default GHA.

## Schema changes

- Edit `migrations/schema.sql` deliberately; there is no separate migration runner documented in-repo — coordinate how schema rolls out to environments with operators/QE.
- After schema changes, update store code, tests, and `docs/apidocs.yaml` if API shapes change.

## Changes outside this repo

| Area | Repo | When agents must flag it |
|------|------|---------------------------|
| Metering Deployment, ServiceMonitor, sub-component | [ai-gateway-operator](https://github.com/opendatahub-io/ai-gateway-operator) | Image, env, RBAC, monitoring, enable/disable metering |
| Per-tenant Redis credential, Praxis admission config | [ai-gateway-controller](https://github.com/opendatahub-io/ai-gateway-controller) | Tenant metering opt-in, ExtProc/admission wiring |
| Cluster product E2E | [opendatahub-tests](https://github.com/opendatahub-io/opendatahub-tests) | Cross-component metering scenarios |
| Konflux pipeline `-rhel10` / central build | [odh-konflux-central](https://github.com/opendatahub-io/odh-konflux-central) | UBI or pipeline retargets (often **not** in service Dockerfile PRs) |

Before opening a PR that changes **deploy contracts, metrics names, Redis layout, or CloudEvent shape**, ask whether companion PRs exist in AGO/AGC. Link them in the PR body under **Related PRs**.

## PR titles

Semantic format: `type: subject` (subject does not start with a capital letter).

Types: `feat`, `fix`, `docs`, `style`, `refactor`, `perf`, `test`, `build`, `ci`, `chore`, `revert`.

Draft/WIP PRs may use `draft` or `wip` label to skip title validation.

## PR description: risk analysis

Include **Risk analysis** in PR bodies:

- **Risk rating:** 0–5
- **Why:** what could break, test coverage, blast radius

| Rating | Typical meaning |
|--------|-----------------|
| 0 | Docs-only (`docs/`, `README`, `AGENTS.md`, `CLAUDE.md`, `CODEX.md`, `SECURITY.md`) with no behavior change |
| 1–3 | Go/Rust code, `Makefile`, CI, `Dockerfile` — at least 1; 2–3 for accounting, ingest, renewal, or admission paths |
| 4–5 | Redis key layout, CloudEvent schema, schema.sql, FIPS/build image, or tight AGO/AGC coupling without updated integration tests |
| 4–5 | Behavior not covered by `make test` + `make test-rust` and not exercised in `e2e-tests/` |

Use the **highest** justified rating when multiple rules apply.

## Testing conventions

- Prefer table-driven Go tests next to the package under test (`*_test.go`).
- New accounting, ingest, renewal, or admission behavior needs unit coverage; cross-store behavior belongs in `e2e-tests/` when it needs Postgres/Redis.
- Do not treat a skipped Rust toolchain as a passing admission-contract gate in integration scenarios.
- Product/cluster E2E is owned in **opendatahub-tests** — see `docs/testing-requirements.md`.

## AI tooling files

| File | Consumers |
|------|-----------|
| **`AGENTS.md`** | Canonical instructions (Cursor, OpenAI Codex, and other agents that read repo guidance) |
| **`CLAUDE.md`** | Claude Code — re-exports `AGENTS.md` via `@AGENTS.md` |
| **`CODEX.md`** | Codex convenience alias — same content via `@AGENTS.md` |

Edit **`AGENTS.md` only**; keep the stubs one line so guidance does not drift.

## Documentation policy

- **Search before writing:** `README.md`, `docs/`, and existing markdown for the topic.
- **API surface:** keep `README.md` and `docs/apidocs.yaml` consistent for REST paths and semantics.
- **One source of truth:** link to canonical docs instead of duplicating long API tables in new files.
- **No shadow docs:** do not add parallel architecture write-ups if `README.md` or `docs/testing-requirements.md` already covers the area.

## Things to never do

- Do not add a second root `go.mod` or split modules without an explicit repo decision.
- Do not change Redis key formats in only Go or only Rust — update both and run `make test-rust` and relevant e2e tests.
- Do not run `go test ./e2e-tests/` without `-count=1` (use `make test-e2e`).
- Do not commit secrets or realistic credentials (use test fixtures only).
- Do not assume Tekton/pipeline UBI retargets belong in the same PR as Dockerfile-only migrations — follow konflux-central process (see org UBI migration PRs).