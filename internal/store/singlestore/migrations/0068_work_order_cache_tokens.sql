-- Phase 5.5 BYOA token and cost telemetry: migrate.go adds the
-- cache_read_tokens and cache_write_tokens BIGINT NOT NULL DEFAULT 0 columns
-- to work_orders and jobs before this file is recorded. SingleStore DDL
-- commits implicitly and has no ADD COLUMN IF NOT EXISTS, so the add lives in
-- Go behind an information_schema check, and an interrupted startup runs it
-- again.
SELECT 1;
