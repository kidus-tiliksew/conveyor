-- Mode C crate consolidation task primitive: nullable link from a crate to its consolidation task.
-- migrate.go runs the Go step of this version when it applies this file.
-- SingleStore DDL commits implicitly and has no ADD COLUMN IF NOT EXISTS, so
-- the add lives in Go behind an information_schema check, and an interrupted
-- startup can run it again. The step adds crates.consolidation_task_id VARCHAR(64) NULL.
SELECT 1;
