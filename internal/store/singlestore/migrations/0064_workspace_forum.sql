-- component-forum v2 invariants 1 to 5 and 9 to 15, Public surfaces, State
-- and failure, req-forum v2 REQ-1, AC-2.1, DEC-170, and component-persistence
-- invariants 8 and 35. The Workspace Forum tables.
--
-- Every Forum table is rowstore with the workspace as shard key, a
-- binary-collated VARCHAR(255) like work_orders, and every primary and
-- unique key holds workspace_id. So a workspace's sub-forums, threads,
-- comments, links, read marks, and work orders share one partition: the
-- work_orders row lock that serializes the claim post count covers the
-- count's inputs and the insert, and no Forum write spans partitions. Binary
-- collation compares slugs, IDs, and search text byte for byte. Text columns
-- are unbounded: the size caps apply to submitted text before redaction.
--
-- migrate.go runs the Go step of this version after this file and before
-- its ledger row: it seeds the four default sub-forums of every existing
-- workspace under the workspace-registry lock, inserting only missing
-- slugs. Every statement here is IF NOT EXISTS, so a start that stops after
-- any statement, or after the Go step but before the ledger row, replays
-- the whole version safely. SingleStore has no events scope check, so the
-- Forum audit kinds need no change here.
CREATE ROWSTORE TABLE IF NOT EXISTS forum_subforums (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(128) NOT NULL,
 slug VARCHAR(40) NOT NULL,
 name VARCHAR(480) NOT NULL,
 description TEXT NOT NULL,
 humans_only BOOLEAN NOT NULL DEFAULT false,
 max_agent_rounds INT NOT NULL DEFAULT 3,
 archived_at DATETIME(6) NULL,
 created_at DATETIME(6) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, id),
 UNIQUE KEY forum_subforums_workspace_slug_key (workspace_id, slug),
 KEY forum_subforums_order_idx (workspace_id, created_at, id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS forum_threads (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(128) NOT NULL,
 subforum_id VARCHAR(128) NOT NULL,
 title TEXT NOT NULL,
 body LONGTEXT NOT NULL,
 state VARCHAR(16) NOT NULL,
 humans_only BOOLEAN NOT NULL,
 author_id VARCHAR(255) NOT NULL,
 author_role VARCHAR(16) NOT NULL,
 companion_id VARCHAR(128) NULL,
 owner_user_id VARCHAR(255) NULL,
 agent_handle VARCHAR(40) NULL,
 mentioned_user_ids JSON NOT NULL,
 mentioned_handles JSON NOT NULL,
 origin_work_order_id VARCHAR(255) NULL,
 last_activity_at DATETIME(6) NOT NULL,
 comment_count INT NOT NULL DEFAULT 0,
 created_at DATETIME(6) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, id),
 KEY forum_threads_activity_idx (workspace_id, last_activity_at, id),
 KEY forum_threads_subforum_activity_idx (workspace_id, subforum_id, last_activity_at, id),
 KEY forum_threads_origin_idx (workspace_id, origin_work_order_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS forum_comments (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(128) NOT NULL,
 thread_id VARCHAR(128) NOT NULL,
 parent_comment_id VARCHAR(128) NULL,
 body LONGTEXT NOT NULL,
 author_id VARCHAR(255) NOT NULL,
 author_role VARCHAR(16) NOT NULL,
 companion_id VARCHAR(128) NULL,
 owner_user_id VARCHAR(255) NULL,
 agent_handle VARCHAR(40) NULL,
 mentioned_user_ids JSON NOT NULL,
 mentioned_handles JSON NOT NULL,
 origin_work_order_id VARCHAR(255) NULL,
 created_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, id),
 KEY forum_comments_thread_order_idx (workspace_id, thread_id, created_at, id),
 KEY forum_comments_origin_idx (workspace_id, origin_work_order_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS forum_thread_links (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(128) NOT NULL,
 thread_id VARCHAR(128) NOT NULL,
 target_kind VARCHAR(32) NOT NULL,
 target_ref VARCHAR(1024) NOT NULL,
 relation VARCHAR(32) NOT NULL,
 created_by VARCHAR(255) NOT NULL,
 idempotency_key VARCHAR(200) NULL,
 created_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, id),
 KEY forum_thread_links_order_idx (workspace_id, thread_id, created_at, id),
 KEY forum_thread_links_key_idx (workspace_id, thread_id, idempotency_key),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS forum_read_cursors (
 workspace_id VARCHAR(255) NOT NULL,
 thread_id VARCHAR(128) NOT NULL,
 user_id VARCHAR(255) NOT NULL,
 last_read_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, thread_id, user_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
