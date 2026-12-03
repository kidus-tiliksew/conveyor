-- req-crates AC-7.1; DEC-155(7); component-crates invariants 40 and 41.
-- Optional crate branch. No backfill: every existing crate has no branch.
ALTER TABLE crates ADD COLUMN IF NOT EXISTS branch text NULL;
