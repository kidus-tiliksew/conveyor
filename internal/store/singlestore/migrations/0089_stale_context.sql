-- A task saves the confirmed version of each document it holds and the
-- decision in effect for each decision it cites, so a later confirmation,
-- retirement, or replacement marks it stale until its first implementation,
-- verification, or review claim. A read compares these rows with the committed
-- authority, so no confirmation writes to every task. migrate.go fills the rows
-- of every open task after this file runs, by replaying its recorded events.
-- SingleStore has no CHECK, so the Go writers keep kind to requirement,
-- system_design, or decision. sources names why a decision pin exists,
-- comma-separated: text, plan, scope, or design:<id>. A document pin has none.
CREATE ROWSTORE TABLE IF NOT EXISTS task_stale_context_pins (
 workspace_id VARCHAR(255) NOT NULL,
 task_id VARCHAR(255) NOT NULL,
 kind VARCHAR(32) NOT NULL,
 subject_id VARCHAR(255) NOT NULL,
 version INT NOT NULL DEFAULT 0,
 retired BOOLEAN NOT NULL DEFAULT false,
 resolved_id VARCHAR(255) NOT NULL DEFAULT '',
 sources LONGTEXT NOT NULL DEFAULT '',
 pinned_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, task_id, kind, subject_id),
 KEY task_stale_context_pins_subject (workspace_id, kind, subject_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

-- The first implementation, verification, or review claim of a task ends
-- detection. claim_json keeps the difference that claim saw under the warn
-- policy, so its work order shows it after a restart.
CREATE ROWSTORE TABLE IF NOT EXISTS task_stale_context (
 workspace_id VARCHAR(255) NOT NULL,
 task_id VARCHAR(255) NOT NULL,
 delivery_claimed_at DATETIME(6) NOT NULL,
 claim_json LONGTEXT NULL,
 PRIMARY KEY (workspace_id, task_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

-- A workspace without a row uses the warn policy. The Go writer keeps policy
-- to warn or block.
CREATE ROWSTORE TABLE IF NOT EXISTS workspace_stale_context_policies (
 workspace_id VARCHAR(255) NOT NULL,
 policy VARCHAR(16) NOT NULL,
 updated_by VARCHAR(255) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
