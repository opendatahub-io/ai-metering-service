-- Reverse of 0001_init: remove every object it creates, in dependency order.
DROP AGGREGATE IF EXISTS jsonb_sum_agg(jsonb);
DROP FUNCTION IF EXISTS jsonb_sum_sfunc(jsonb, jsonb);
DROP TABLE IF EXISTS usage_charges;
DROP TABLE IF EXISTS usage;
DROP TABLE IF EXISTS resource_rates_catalog;
DROP TABLE IF EXISTS budget_policies;
DROP TABLE IF EXISTS budgets;
DROP TABLE IF EXISTS rates;
