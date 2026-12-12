-- component-companions v2 invariants 1 to 9, Public surfaces, State and
-- failure, req-companion-connections REQ-1 to REQ-4, req-security-boundaries
-- AC-1.7 and AC-2.9, req-accounts-and-membership AC-3.5, and
-- component-persistence invariants 8 and 35. Every schema change of the
-- Companion foundation, so the later Companion route task adds no migration.
--
-- Every Companion table is rowstore with the workspace as shard key, and
-- every primary and unique key holds workspace_id, so all of a workspace's
-- connections, roster rows, handle claims, cursor state, and events share one
-- partition. A writer locks the workspace's companion_workspace_state row
-- first, no write spans partitions, so no lock is released before the rows it
-- guards are visible. Binary collation compares names and handles exactly.
-- Names are stored trimmed, so the collation's trailing-space rule never
-- applies. Shared Go validation bounds every user value in code points.
--
-- migrate.go runs the Go step of this version after this file: SingleStore
-- DDL commits implicitly and has no ADD COLUMN IF NOT EXISTS, so the three
-- nullable work_orders columns of a Companion claim (companion_id,
-- owner_user_id, agent_handle) are added in Go behind an information_schema
-- check, and an interrupted startup can run the step again. A claim by a
-- person stores NULL in all three. SingleStore has no events scope check, so
-- the Companion audit kinds need no change here. No backfill.
CREATE ROWSTORE TABLE IF NOT EXISTS companion_connections (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(128) NOT NULL,
 name VARCHAR(480) NOT NULL,
 owner_user_id VARCHAR(255) NOT NULL,
 token_salt VARBINARY(32) NOT NULL,
 token_hash VARBINARY(32) NOT NULL,
 webhook_secret_ciphertext VARBINARY(256) NULL,
 webhook_url TEXT NULL,
 capabilities JSON NOT NULL,
 allowed_stages JSON NOT NULL,
 subscribed_event_types JSON NOT NULL,
 last_delivery_http_status INT NULL,
 last_delivery_error_class VARCHAR(64) NULL,
 last_delivery_at DATETIME(6) NULL,
 last_delivery_id VARCHAR(128) NULL,
 revoked_at DATETIME(6) NULL,
 created_at DATETIME(6) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, id),
 UNIQUE KEY companion_connections_workspace_name_key (workspace_id, name),
 KEY companion_connections_id_idx (id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS companion_agent_roster (
 workspace_id VARCHAR(255) NOT NULL,
 companion_id VARCHAR(128) NOT NULL,
 handle VARCHAR(40) NOT NULL,
 display_name VARCHAR(480) NOT NULL,
 role_summary TEXT NOT NULL,
 is_admin BOOLEAN NOT NULL DEFAULT false,
 PRIMARY KEY (workspace_id, companion_id, handle),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS companion_active_handles (
 workspace_id VARCHAR(255) NOT NULL,
 handle VARCHAR(40) NOT NULL,
 companion_id VARCHAR(128) NOT NULL,
 PRIMARY KEY (workspace_id, handle),
 KEY companion_active_handles_companion_idx (workspace_id, companion_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS companion_events (
 workspace_id VARCHAR(255) NOT NULL,
 seq BIGINT NOT NULL,
 event_id VARCHAR(128) NOT NULL,
 event_type VARCHAR(32) NOT NULL,
 occurred_at DATETIME(6) NOT NULL,
 payload JSON NOT NULL,
 PRIMARY KEY (workspace_id, seq),
 UNIQUE KEY companion_events_workspace_event_id_key (workspace_id, event_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS companion_workspace_state (
 workspace_id VARCHAR(255) NOT NULL,
 event_seq BIGINT NOT NULL DEFAULT 0,
 mutation_revision BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY (workspace_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
