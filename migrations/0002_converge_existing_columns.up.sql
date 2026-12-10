-- Columns added after the first deployments. A database initialised from the
-- old hand-applied schema.sql is baselined at version 1 and converges here;
-- on a database created by 0001 these are no-ops.
--
-- Keep every ALTER idempotent and additive: this migration also runs on fresh
-- installs, where 0001 has already created the columns.

-- Event attributes: query-only dimensions carried alongside the usage facts.
ALTER TABLE usage ADD COLUMN IF NOT EXISTS attributes JSONB NOT NULL DEFAULT '{}';

-- Per-dimension cost partials frozen at charge time (bu_cost is their sum).
ALTER TABLE usage_charges ADD COLUMN IF NOT EXISTS bu_cost_breakdown JSONB NOT NULL DEFAULT '{}';

-- Which rate table priced each charge (normal or overage rate).
ALTER TABLE usage_charges ADD COLUMN IF NOT EXISTS rate_ref TEXT NOT NULL DEFAULT '';

-- Audit trail on budgets: who changed the configuration.
ALTER TABLE budgets ADD COLUMN IF NOT EXISTS created_by TEXT NOT NULL DEFAULT '';
ALTER TABLE budgets ADD COLUMN IF NOT EXISTS updated_by TEXT NOT NULL DEFAULT '';

-- No down migration on purpose: the columns this version adds may have been
-- created by 0001 on a fresh database, so dropping them here would corrupt a
-- schema the rollback of 0001 alone would not expect. Rolling back past this
-- version means restoring from the previous image and re-applying 0001.
