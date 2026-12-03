-- component-web-task-surfaces invariant 18 and component-persistence.
--
-- One row for each workspace counts the writes to the tables of
-- store.ActivityValidationTables. Every store write that changes a column the
-- activity signature covers advances its workspace's row in the same
-- transaction, and a write to users advances the shared __global_users__ row.
-- ReadActivityValidation reads these rows in place of hashing every scoped row
-- of those tables on each Board poll. A missing row reads as revision 0. Rows
-- are updated in place on every such write, so the table is rowstore and
-- shares the workspace as shard key with the tables it counts. The statement
-- is idempotent, so an interrupted startup can run it again. No backfill: the
-- signature changes once at the first read after this migration, because it
-- folds revisions in place of row hashes.
CREATE ROWSTORE TABLE IF NOT EXISTS workspace_activity_revisions (
 workspace_id VARCHAR(255) NOT NULL,
 revision BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY (workspace_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
