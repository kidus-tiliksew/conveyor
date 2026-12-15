-- req-crates AC-5.2 and AC-7.8, component-crates, component-persistence.
-- migrate.go runs the Go step of this version when it applies this file.
-- SingleStore DDL commits implicitly and has no ADD COLUMN IF NOT EXISTS, so
-- the add lives in Go behind an information_schema check, and an interrupted
-- startup can run it again. The step adds the nullable
-- crates.consolidation_task_id column. The writer names only a member task of
-- the same crate and workspace. No backfill: every existing crate names none.
SELECT 1;
