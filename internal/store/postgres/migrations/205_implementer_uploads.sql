-- Staging of the optional review evidence that an implementer uploads under
-- its live claim (DEC-268; component-artifacts). One claim attempt has one
-- manifest row, with an empty upload_id and chunk_index -1, and one row for
-- each stored chunk. The rows go when the claim attempt ends. The finished
-- file is an ordinary artifact.
CREATE TABLE IF NOT EXISTS implementer_uploads (
    workspace_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    work_order_id TEXT NOT NULL,
    attempt_id TEXT NOT NULL,
    upload_id TEXT NOT NULL,
    chunk_index INTEGER NOT NULL CHECK (chunk_index >= -1),
    revision BIGINT NOT NULL,
    header JSONB NOT NULL DEFAULT '{}'::jsonb,
    content BYTEA NOT NULL DEFAULT ''::bytea,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (workspace_id, work_order_id, attempt_id, upload_id, chunk_index),
    FOREIGN KEY (workspace_id, task_id) REFERENCES tasks(workspace_id, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS implementer_uploads_expiry
    ON implementer_uploads (workspace_id, expires_at) WHERE chunk_index = -1;
