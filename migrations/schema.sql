-- AI Metering Service schema.
--
-- The usage ledger is normalized: `usage` is 1:1 with the CloudEvent and
-- holds the event-level facts (identity, resource, usage) exactly once;
-- `usage_charges` holds the per-charge facts — one row per budget charged,
-- keyed by (usage_id, budget_ref), which is also the per-charge idempotency
-- marker for redelivered events.

CREATE TABLE rates (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   TEXT NOT NULL,
    name        TEXT NOT NULL,
    items       JSONB NOT NULL DEFAULT '[]',
    created_by  TEXT NOT NULL DEFAULT '',
    updated_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name)
);

CREATE TABLE budgets (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       TEXT NOT NULL,
    name            TEXT NOT NULL,
    "limit"         BIGINT NOT NULL,
    period_start    TIMESTAMPTZ NOT NULL,
    period_duration TEXT NOT NULL,
    renewal_type    TEXT NOT NULL CHECK (renewal_type IN ('drain', 'rollover')),
    max_carry       BIGINT,
    -- Next period boundary at which the Metering Service refills the
    -- balance. Derived from period_start + period_duration on create and
    -- update, advanced by the renewal loop when a boundary is processed.
    -- The unindexed scan would be fine at this scale (one sweep per
    -- interval over a small table), but the index keeps the sweep O(due).
    next_renewal_at TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name)
);

CREATE INDEX idx_budgets_next_renewal ON budgets (next_renewal_at);

CREATE TABLE budget_policies (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       TEXT NOT NULL,
    budget_ref      TEXT NOT NULL,
    rate_ref        TEXT NOT NULL,
    subjects        JSONB NOT NULL DEFAULT '[]',
    overage         JSONB,
    deduct_overage  BOOLEAN NOT NULL DEFAULT false,
    created_by      TEXT NOT NULL DEFAULT '',
    updated_by      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_budget_policies_tenant ON budget_policies (tenant_id);
-- Backs FindPoliciesForIdentity's per-event `subjects @>` lookups: a GIN
-- index makes each containment condition an index scan (combined via
-- BitmapOr) instead of filtering every policy row in the tenant. The
-- jsonb_path_ops opclass is smaller and faster than the default jsonb_ops
-- and supports the containment operator these queries use exclusively.
CREATE INDEX idx_budget_policies_subjects ON budget_policies USING GIN (subjects jsonb_path_ops);

-- Catalog of resource rates, seeded from an external pricing source (the
-- LiteLLM pricing file). Global, not tenant-scoped: a catalog entry is a
-- template a tenant's rate items are copied from, with the entry id kept
-- in the item (RateItem.catalog_rate_ref) as provenance so the copy can
-- be refreshed later. Costs are integer BU, converted from USD once at
-- seed time — every copy and refresh gets bit-identical values.
-- The resource map carries any dimensions (model, provider, modality,
-- region, ...) with no schema commitment, mirroring RateItem exactly;
-- the same model can carry different rates for different modalities as
-- distinct entries. Uniqueness is on the canonical jsonb text (jsonb
-- normalizes key order, so text equality is jsonb equality) via md5, which
-- works on every Postgres version — Postgres 18+ also allows a plain
-- UNIQUE on the jsonb column itself.
CREATE TABLE resource_rates_catalog (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    resource   JSONB NOT NULL,
    costs      JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX idx_resource_rates_catalog_resource ON resource_rates_catalog (md5(resource::text));

-- Event-level facts, one row per CloudEvent. attributes are query-only
-- dimensions (usage filters, group_by=attr:<name>): they never influence
-- admission or charging.
CREATE TABLE usage (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   TEXT NOT NULL,
    event_id    TEXT NOT NULL,
    request_id  TEXT NOT NULL,
    "timestamp" TIMESTAMPTZ NOT NULL,
    identity    JSONB NOT NULL,
    resource    JSONB NOT NULL,
    usage       JSONB NOT NULL,
    attributes  JSONB NOT NULL DEFAULT '{}',
    UNIQUE (tenant_id, event_id)
);

-- Per-charge facts, one row per budget charged per event. bu_cost is the
-- folded total; bu_cost_breakdown keeps the per-dimension partials
-- ({"input_tokens": 600, "output_tokens": 2400}) frozen at charge time —
-- the composition of the cost, exact across later rate changes.
CREATE TABLE usage_charges (
    id                 BIGSERIAL PRIMARY KEY,
    usage_id           BIGINT NOT NULL REFERENCES usage(id) ON DELETE CASCADE,
    budget_ref         TEXT NOT NULL,
    rate_ref           TEXT NOT NULL DEFAULT '',
    bu_cost            BIGINT NOT NULL,
    bu_cost_breakdown  JSONB NOT NULL DEFAULT '{}',
    UNIQUE (usage_id, budget_ref)
);

CREATE INDEX idx_usage_charges_budget ON usage_charges (budget_ref);
CREATE INDEX idx_usage_tenant_timestamp ON usage (tenant_id, "timestamp");
CREATE INDEX idx_usage_identity ON usage USING GIN (identity);

-- Aggregate function: merges JSONB objects by summing numeric values per key.
-- Used by the usage query to aggregate dynamic usage maps across rows.
-- The iteration is over the keys of state || val (the union) so keys
-- dropped from later rows survive, but each side's value is read from its
-- own object — reading the union's value would double-count any key
-- present in state and absent from val.
CREATE OR REPLACE FUNCTION jsonb_sum_sfunc(state jsonb, val jsonb) RETURNS jsonb AS $$
  SELECT CASE
    WHEN state IS NULL THEN val
    WHEN val IS NULL THEN state
    ELSE (
      SELECT jsonb_object_agg(key, COALESCE((state->>key)::bigint, 0) + COALESCE((val->>key)::bigint, 0))
      FROM jsonb_each_text(state || val)
    )
  END;
$$ LANGUAGE sql IMMUTABLE;

CREATE AGGREGATE jsonb_sum_agg(jsonb) (
  SFUNC = jsonb_sum_sfunc,
  STYPE = jsonb,
  INITCOND = '{}'
);

-- Incremental migration for existing deployments (schema.sql is applied
-- manually, so new columns also appear here as idempotent ALTERs): event
-- attributes, query-only dimensions carried alongside the usage facts.
ALTER TABLE usage ADD COLUMN IF NOT EXISTS attributes JSONB NOT NULL DEFAULT '{}';

-- Incremental migration for existing deployments: per-dimension cost
-- partials frozen at charge time (bu_cost is the sum of these values).
ALTER TABLE usage_charges ADD COLUMN IF NOT EXISTS bu_cost_breakdown JSONB NOT NULL DEFAULT '{}';

-- Incremental migration: which rate table priced each charge — the normal
-- rate or the overage rate, so the switch is visible per charge row.
ALTER TABLE usage_charges ADD COLUMN IF NOT EXISTS rate_ref TEXT NOT NULL DEFAULT '';
