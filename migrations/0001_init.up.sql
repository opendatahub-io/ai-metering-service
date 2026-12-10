-- AI Metering Service schema.
--
-- The usage ledger is normalized: `usage` is 1:1 with the CloudEvent and
-- holds the event-level facts (identity, resource, usage) exactly once;
-- `usage_charges` holds the per-charge facts — one row per budget charged,
-- keyed by (usage_id, budget_ref), which is also the per-charge idempotency
-- marker for redelivered events.
--
-- Every object is created IF NOT EXISTS so this migration is also a safe
-- baseline for databases that were initialised from the previous hand-applied
-- schema.sql (see the baseline step in the runner).

CREATE TABLE IF NOT EXISTS rates (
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

CREATE TABLE IF NOT EXISTS budgets (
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
    next_renewal_at TIMESTAMPTZ NOT NULL,
    created_by      TEXT NOT NULL DEFAULT '',
    updated_by      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name)
);

CREATE INDEX IF NOT EXISTS idx_budgets_next_renewal ON budgets (next_renewal_at);

CREATE TABLE IF NOT EXISTS budget_policies (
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

CREATE INDEX IF NOT EXISTS idx_budget_policies_tenant ON budget_policies (tenant_id);
-- Backs the per-event `subjects @>` lookups: a GIN index makes each
-- containment condition an index scan. The jsonb_path_ops opclass is smaller
-- and faster than the default and supports the containment operator these
-- queries use exclusively.
CREATE INDEX IF NOT EXISTS idx_budget_policies_subjects ON budget_policies USING GIN (subjects jsonb_path_ops);

-- Catalog of resource rates, seeded from an external pricing source. Global,
-- not tenant-scoped: a catalog entry is a template a tenant's rate items are
-- copied from, with the entry id kept in the item as provenance. Uniqueness
-- is on the canonical jsonb text (jsonb normalises key order, so text
-- equality is jsonb equality) via md5, which works on every Postgres version.
CREATE TABLE IF NOT EXISTS resource_rates_catalog (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    resource   JSONB NOT NULL,
    costs      JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_resource_rates_catalog_resource ON resource_rates_catalog (md5(resource::text));

-- Event-level facts, one row per CloudEvent. attributes are query-only
-- dimensions and never influence admission or charging.
CREATE TABLE IF NOT EXISTS usage (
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
-- folded total; bu_cost_breakdown keeps the per-dimension partials frozen at
-- charge time — the composition of the cost, exact across later rate changes.
CREATE TABLE IF NOT EXISTS usage_charges (
    id                 BIGSERIAL PRIMARY KEY,
    usage_id           BIGINT NOT NULL REFERENCES usage(id) ON DELETE CASCADE,
    budget_ref         TEXT NOT NULL,
    rate_ref           TEXT NOT NULL DEFAULT '',
    bu_cost            BIGINT NOT NULL,
    bu_cost_breakdown  JSONB NOT NULL DEFAULT '{}',
    UNIQUE (usage_id, budget_ref)
);

CREATE INDEX IF NOT EXISTS idx_usage_charges_budget ON usage_charges (budget_ref);
CREATE INDEX IF NOT EXISTS idx_usage_tenant_timestamp ON usage (tenant_id, "timestamp");
CREATE INDEX IF NOT EXISTS idx_usage_identity ON usage USING GIN (identity);

-- Aggregate function: merges JSONB objects by summing numeric values per key,
-- used by the usage query to aggregate dynamic usage maps across rows. The
-- iteration is over the union of keys so keys dropped from later rows survive,
-- while each side's value is read from its own object.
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

-- CREATE AGGREGATE has no IF NOT EXISTS form; the duplicate_function guard
-- keeps this migration safe to baseline (see 0002 for the columns added after
-- the first deployments).
DO $$
BEGIN
  CREATE AGGREGATE jsonb_sum_agg(jsonb) (
    SFUNC = jsonb_sum_sfunc,
    STYPE = jsonb,
    INITCOND = '{}'
  );
EXCEPTION
  WHEN duplicate_function THEN NULL;
END
$$;
