-- The receipt of an interview's one Build. The primary key admits one Build for
-- each interview. result holds the created IDs, so a repeated request gets the
-- first answer and creates nothing. The workspace is the shard key, as it is for
-- requirement_interviews, so the interview's row lock also covers its receipt.
CREATE ROWSTORE TABLE IF NOT EXISTS interview_builds (
 workspace_id VARCHAR(255) NOT NULL,
 interview_id VARCHAR(255) NOT NULL,
 revision BIGINT NOT NULL,
 request_fingerprint VARCHAR(255) NOT NULL,
 actor_id VARCHAR(255) NOT NULL,
 result LONGTEXT NOT NULL,
 created_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, interview_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
