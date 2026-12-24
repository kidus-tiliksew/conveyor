-- Columns that tie a review round to the polish pass that failed verification.
-- A new verify order for a polished commit stores that a failure opens a
-- review round. The verify order that failed and every seat of its round store
-- the failed context and the text of the failure. NULL reads as false or
-- empty, so an order stored before this migration keeps its old route and no
-- row is rewritten.
ALTER TABLE work_orders
    ADD COLUMN IF NOT EXISTS polish_failure_review_enabled BOOLEAN,
    ADD COLUMN IF NOT EXISTS failed_polish_context_id TEXT,
    ADD COLUMN IF NOT EXISTS failed_polish_feedback TEXT;
