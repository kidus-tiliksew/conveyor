-- The start-up check of lifecycle history keeps its progress here, so a restart
-- reads only the events that the last check did not cover. Only that check
-- writes these tables. Neither table is authority: a missing, damaged or
-- outdated row makes the next start check the whole history again.
--
-- Both tables are rowstore and share the workspace shard with the event
-- counters and witnesses, so one partition commits a page's progress and its
-- counters together. The check locks its progress row when it reads it. The
-- statements are idempotent, so an interrupted startup can run them again.
CREATE ROWSTORE TABLE IF NOT EXISTS lifecycle_audit_heads (
    workspace_id VARCHAR(255) NOT NULL,
    progress LONGTEXT NOT NULL,
    checksum VARCHAR(64) NOT NULL,
    PRIMARY KEY (workspace_id),
    SHARD KEY (workspace_id)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;

-- One row holds the last state and the last judged event of a task or a work
-- order. entity_digest is the SHA-256 of entity, because the ID of a corrupt
-- order has no length limit and a key has one. last_at is in microseconds since
-- 1970. A row of an earlier generation is ignored and later overwritten.
CREATE ROWSTORE TABLE IF NOT EXISTS lifecycle_audit_states (
    workspace_id VARCHAR(255) NOT NULL,
    space VARCHAR(32) NOT NULL,
    entity_digest VARCHAR(64) NOT NULL,
    entity LONGTEXT NOT NULL,
    generation VARCHAR(64) NOT NULL,
    state LONGTEXT NOT NULL,
    last_at BIGINT NOT NULL,
    last_id BIGINT NOT NULL,
    checksum VARCHAR(64) NOT NULL,
    PRIMARY KEY (workspace_id, space, entity_digest),
    SHARD KEY (workspace_id)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
