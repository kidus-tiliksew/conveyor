-- req-usage-telemetry AC-2.1 and AC-2.4; component-persistence; DEC-1. A usage
-- report can carry cumulative cache token counts, a cost, and the model the
-- harness resolved. All of it is telemetry that no lifecycle decision reads.
--
-- cost_reported tells a reported zero cost from an unknown one, because
-- work_orders.cost_usd is NOT NULL DEFAULT 0. resolved_model stays apart from
-- work_orders.model, the claim's model. No backfill: an existing row reads as
-- zero counts, no reported cost, and no resolved model, and a nonzero
-- historical cost_usd stays known by its value.
ALTER TABLE work_orders
    ADD COLUMN IF NOT EXISTS cost_reported boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS cache_read_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    ADD COLUMN IF NOT EXISTS cache_write_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    ADD COLUMN IF NOT EXISTS resolved_model text NOT NULL DEFAULT '';

ALTER TABLE jobs
    ADD COLUMN IF NOT EXISTS cache_read_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    ADD COLUMN IF NOT EXISTS cache_write_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0);
