-- Columns that tie a review round to the polish pass that failed verification.
-- migrate.go runs the Go step of this version when it applies this file.
-- SingleStore DDL commits implicitly and has no ADD COLUMN IF NOT EXISTS, so
-- the adds live in Go behind an information_schema check, and an interrupted
-- startup can run them again.
SELECT 1;
