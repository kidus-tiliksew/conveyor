-- The start-up check of lifecycle history keeps its progress here, so a restart
-- reads only the events that the last check did not cover. Only that check
-- writes these tables. Neither table is authority: a missing, damaged or
-- outdated row makes the next start check the whole history again. The
-- statements can run again on a database that already has the tables.
--
-- progress is the JSON text that checksum was computed over. It is text and not
-- jsonb, because jsonb does not keep the bytes.
CREATE TABLE IF NOT EXISTS lifecycle_audit_heads (
    workspace_id text PRIMARY KEY,
    progress text NOT NULL,
    checksum text NOT NULL
);

-- One row holds the last state and the last judged event of a task or a work
-- order. entity_digest is the SHA-256 of entity, because the ID of a corrupt
-- order has no length limit and an index entry has one. last_at is in
-- microseconds since 1970. A row of an earlier generation is ignored and later
-- overwritten.
CREATE TABLE IF NOT EXISTS lifecycle_audit_states (
    workspace_id text NOT NULL,
    space text NOT NULL,
    entity_digest text NOT NULL,
    entity text NOT NULL,
    generation text NOT NULL,
    state text NOT NULL,
    last_at bigint NOT NULL,
    last_id bigint NOT NULL,
    checksum text NOT NULL,
    PRIMARY KEY (workspace_id, space, entity_digest)
);
