-- A person who narrows a decision mode must confirm each pending factory decision
-- that the new mode no longer permits. The row stays when the mode widens again,
-- because only an adoption or a dismissal answers it. The workspace is the shard
-- key, as it is for decisions and decision_modes, so one transaction that holds
-- the workspace's mode row reads all of them from one partition.
CREATE ROWSTORE TABLE IF NOT EXISTS decision_confirmations (
 workspace_id VARCHAR(255) NOT NULL,
 task_id VARCHAR(255) NOT NULL,
 decision_id VARCHAR(255) NOT NULL,
 required_by VARCHAR(255) NOT NULL,
 required_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, task_id, decision_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

-- The decisions that one review verdict judged, bound to its round, seat and
-- head. A merge puts a decision into effect only when an approving row names it.
CREATE ROWSTORE TABLE IF NOT EXISTS decision_reviews (
 workspace_id VARCHAR(255) NOT NULL,
 task_id VARCHAR(255) NOT NULL,
 review_round BIGINT NOT NULL,
 review_seat BIGINT NOT NULL,
 head_sha VARCHAR(255) NOT NULL,
 work_order_id VARCHAR(255) NOT NULL,
 approved BOOLEAN NOT NULL,
 decision_ids JSON NOT NULL,
 recorded_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, task_id, review_round, review_seat, head_sha),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
