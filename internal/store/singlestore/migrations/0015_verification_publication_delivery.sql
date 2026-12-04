-- feature-verification-kit-execution VK-9, DEC-43. Shared locked guards enforce invariants.
-- Columnstore with no unique key on a new database: every writer holds the
-- pull-request delivery lock and updates an existing id or inserts a new one
-- (DEC-139(2)).
CREATE TABLE IF NOT EXISTS verification_publication_deliveries (
 workspace_id VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
 id VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
 task_id VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
 context_id VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
 source_publication_id VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
 pr_key VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
 generation BIGINT NOT NULL,
 state VARCHAR(32) COLLATE utf8mb4_bin NOT NULL,
 body JSON NOT NULL,
 next_attempt_at DATETIME(6),
 SORT KEY (workspace_id,pr_key,generation),
 SHARD KEY (workspace_id)
);
