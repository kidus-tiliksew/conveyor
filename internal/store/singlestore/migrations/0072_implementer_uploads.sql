-- Staging of the optional review evidence that an implementer uploads under
-- its live claim (DEC-268, component-artifacts). One claim attempt has one
-- manifest row, with an empty upload_id and chunk_index -1, and one row for
-- each stored chunk. The rows go when the claim attempt ends. The finished
-- file is an ordinary artifact.
CREATE ROWSTORE TABLE IF NOT EXISTS implementer_uploads (
    workspace_id VARCHAR(191) NOT NULL,
    task_id VARCHAR(191) NOT NULL,
    work_order_id VARCHAR(191) NOT NULL,
    attempt_id VARCHAR(191) NOT NULL,
    upload_id VARCHAR(64) NOT NULL,
    chunk_index INT NOT NULL,
    revision BIGINT NOT NULL,
    header LONGTEXT NOT NULL,
    content LONGBLOB NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (workspace_id, work_order_id, attempt_id, upload_id, chunk_index),
    KEY implementer_uploads_expiry (workspace_id, chunk_index, expires_at),
    SHARD KEY (workspace_id, work_order_id)
) COLLATE utf8mb4_bin;
