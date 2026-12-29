-- The decision mode that a person sets on a workspace, a crate or a task. No row,
-- or a NULL mode, means that the level sets none, so every stored workspace
-- resolves to Ask with no backfill. scope_id is the ID of the workspace itself,
-- the crate or the task. SingleStore has no CHECK or foreign key, so the Go
-- writer keeps the values and checks the target. Writers lock and update a row in
-- place, so the table is rowstore. The workspace is the shard key, as it is for
-- crates and tasks, so one read joins the levels on one partition.
CREATE ROWSTORE TABLE IF NOT EXISTS decision_modes (
 workspace_id VARCHAR(255) NOT NULL,
 scope_kind VARCHAR(16) NOT NULL,
 scope_id VARCHAR(255) NOT NULL,
 mode VARCHAR(32) NULL,
 PRIMARY KEY (workspace_id, scope_kind, scope_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
