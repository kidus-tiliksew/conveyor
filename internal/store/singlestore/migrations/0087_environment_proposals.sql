-- An environment can hold a link that people open, in environments.preview_url
-- (LONGTEXT NULL), and an automatic fix policy, in environments.auto_fix_enabled
-- (BOOLEAN NOT NULL DEFAULT false). SingleStore DDL commits implicitly and has no
-- ADD COLUMN IF NOT EXISTS, so migrate.go adds both columns behind an
-- information_schema check. A row stored before them has no link, and its policy
-- is off.
--
-- One proposed environment change and the single decision of a person on it. The
-- payload is JSON kept as LONGTEXT, and it holds no key value and no key hash.
-- request_digest covers the request, and target_digest covers the environment as
-- the proposal found it. SingleStore has no CHECK or foreign key, so the Go
-- writers keep the values and check the workspace and the target. revision is the
-- witness of the workspace environment claim, as it is on the environment tables.
-- A decision locks and updates one row in place, so the table is rowstore.
CREATE ROWSTORE TABLE IF NOT EXISTS environment_proposals (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(64) NOT NULL,
 kind VARCHAR(32) NOT NULL,
 environment_id VARCHAR(64) NULL,
 payload LONGTEXT NOT NULL,
 request_digest VARCHAR(64) NOT NULL,
 target_digest VARCHAR(64) NOT NULL DEFAULT '',
 proposed_by VARCHAR(255) NOT NULL,
 created_at DATETIME(6) NOT NULL,
 state VARCHAR(16) NOT NULL,
 decided_by VARCHAR(255) NOT NULL DEFAULT '',
 decided_at DATETIME(6) NULL,
 decision_reason LONGTEXT NOT NULL,
 result_environment_id VARCHAR(64) NOT NULL DEFAULT '',
 result_key_id VARCHAR(64) NOT NULL DEFAULT '',
 revision BIGINT NOT NULL,
 PRIMARY KEY (workspace_id, id),
 KEY environment_proposals_state (workspace_id, state, created_at, id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
