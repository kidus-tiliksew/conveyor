-- What a requirement version states beside its Markdown: its format, its related
-- requirements, and what replaced each statement and criterion of its legacy
-- versions. requirement_versions.requirement_metadata is JSON in a nullable
-- LONGTEXT. NULL means a legacy version without links, so every row stored before
-- this file, and every row that an older server still inserts, is one.
--
-- SingleStore DDL commits implicitly and has no ADD COLUMN IF NOT EXISTS, so
-- migrate.go adds the column behind an information_schema check. An interrupted
-- startup runs it again.
SELECT 1;
