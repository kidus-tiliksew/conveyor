-- Editable document categories: requirements gain the category label that
-- System Designs already carry. migrate.go runs the Go step of this version
-- when it applies this file. SingleStore DDL commits implicitly and has no
-- ADD COLUMN IF NOT EXISTS, so the add lives in Go behind an
-- information_schema check, and an interrupted startup can run it again.
SELECT 1;
