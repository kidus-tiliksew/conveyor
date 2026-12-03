-- req-crates AC-7.1, DEC-155(7), component-crates invariants 40 and 41.
-- migrate.go runs the Go step of this version when it applies this file.
-- SingleStore DDL commits implicitly and has no ADD COLUMN IF NOT EXISTS, so
-- the add lives in Go behind an information_schema check, and an interrupted
-- startup can run it again. The step adds crates.branch TEXT NULL. No
-- backfill: every existing crate has no branch.
SELECT 1;
