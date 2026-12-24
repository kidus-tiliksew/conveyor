-- One row per claim attempt. It saves which decisions the claim listed, so a
-- later read shows the same list after the task, the plan, or a design
-- changes. It also saves the size and digest of the parent plan text, so a
-- refresh does not read that plan. The row holds no document text, session, or
-- token. An attempt that an older server claimed has no row, and nothing
-- backfills one. The table is written once per attempt and no reader locks its
-- rows, so it is columnstore with its one unique key. Go checks the values.
CREATE TABLE IF NOT EXISTS work_order_delivery (
 workspace_id VARCHAR(191) NOT NULL,
 work_order_id VARCHAR(191) NOT NULL,
 attempt_id VARCHAR(191) NOT NULL,
 selected_ids JSON NOT NULL,
 diff_design_ids JSON NOT NULL,
 parent_present BOOL NOT NULL,
 parent_digest VARCHAR(64) NOT NULL,
 parent_bytes INT NOT NULL,
 parent_fence_bytes INT NOT NULL,
 SORT KEY (workspace_id, work_order_id, attempt_id),
 PRIMARY KEY (workspace_id, work_order_id, attempt_id) USING HASH,
 SHARD KEY (work_order_id)
) COLLATE utf8mb4_bin;
