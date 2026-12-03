-- Operator DDL for the SingleStore activity revision counter.
--
-- conveyord applies the same statement as migration
-- internal/store/singlestore/migrations/0057_workspace_activity_revisions.sql
-- at startup. An operator who prepares the database by hand before a deploy
-- can run this file against the Conveyor database first; the statement is
-- idempotent, so the startup migration then finds the table in place.
--
-- ReadActivityValidation reads one row per workspace from this table, plus the
-- shared __global_users__ row, in place of hashing every row of the 16 activity
-- validation tables on each Board poll. The store advances the row inside each
-- write transaction that changes a covered column.
CREATE ROWSTORE TABLE IF NOT EXISTS workspace_activity_revisions (
 workspace_id VARCHAR(255) NOT NULL,
 revision BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY (workspace_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
