-- One proposed verification kit and the single decision of a person on it. The ID
-- is the digest of the proposal's repository, commit, kit, kit digest and text, so
-- an approval covers that content only. targets and kit are JSON kept as LONGTEXT,
-- so the reader gets the bytes that were stored. Only the decision columns change,
-- and only while state is pending. SingleStore has no CHECK or foreign key, so the
-- Go writer keeps the values and checks the workspace. A decision locks and updates
-- one row in place, so the table is rowstore. The workspace is the shard key, as it
-- is for every other workspace record. An existing kit gets no row here.
CREATE ROWSTORE TABLE IF NOT EXISTS verification_kit_proposals (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(255) NOT NULL,
 repository VARCHAR(255) NOT NULL,
 source_sha VARCHAR(64) NOT NULL,
 kit_id VARCHAR(255) NOT NULL,
 kit_digest VARCHAR(64) NOT NULL,
 scenario LONGTEXT NOT NULL,
 expected_result LONGTEXT NOT NULL,
 targets LONGTEXT NOT NULL,
 kit LONGTEXT NOT NULL,
 proposed_by VARCHAR(255) NOT NULL,
 created_at DATETIME(6) NOT NULL,
 state VARCHAR(16) NOT NULL,
 decided_by VARCHAR(255) NOT NULL DEFAULT '',
 decided_at DATETIME(6) NULL,
 decision_reason LONGTEXT NOT NULL,
 PRIMARY KEY (workspace_id, id),
 KEY verification_kit_proposals_baseline (workspace_id, repository, kit_digest, kit_id),
 KEY verification_kit_proposals_state (workspace_id, state, created_at, id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
