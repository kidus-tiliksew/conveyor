-- One resumable requirement interview that the dashboard, a local agent and a
-- Companion share. state holds the whole draft as one value. It is LONGTEXT, so
-- the text returns byte for byte. project_kind and repository repeat two of its
-- fields, so a list never reads whole drafts. SingleStore has no CHECK or foreign
-- key, so the Go writer keeps the values and checks the workspace. A save locks
-- and updates one row in place, so the table is rowstore. The workspace is the
-- shard key, as it is for every other workspace record.
CREATE ROWSTORE TABLE IF NOT EXISTS requirement_interviews (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(255) NOT NULL,
 revision BIGINT NOT NULL,
 project_kind VARCHAR(16) NOT NULL,
 repository VARCHAR(255) NOT NULL,
 state LONGTEXT NOT NULL,
 created_at DATETIME(6) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, id),
 KEY requirement_interviews_recent (workspace_id, updated_at, id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
