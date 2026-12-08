-- req-operator-notifications REQ-1 and REQ-2, component-operator-notifications
-- (Public surfaces), and DEC-159(1) and (2).
--
-- user_notification_preferences holds one person's global notification
-- preference set. The set applies in every workspace, so the row carries no
-- workspace and shards by user. The row lock and the stored version live on
-- that one row and partition. SingleStore has no CHECK or foreign key, so the
-- Go writer keeps the version at 1 or later on every committed write. Version
-- 0 is the transient row a writer inserts to take the person's row lock.
--
-- notification_digest_entries holds pending and delivered digest items. It
-- shards by user, and every unique key starts with user_id as feedback_deploys does.
-- The physical primary key (user_id, id) is the SingleStore form of the
-- design's id key. The pair (user_id, source_event_key) is unique, so a hook
-- that runs again records no second entry (invariant 8). The binary collation
-- compares event keys exactly. The due index serves the one read of a
-- person's undelivered entries whose deliver_after has passed (invariant 9).
-- The id key serves the insert's check for an ID that another person's
-- entry holds, which names no user and so reads every partition.
-- Nothing polls this table (invariant 10).
--
-- SingleStore commits each DDL statement on its own. Each statement creates
-- one table with its named keys only when the table is absent, so a rerun
-- after a stop between them completes the file.
CREATE ROWSTORE TABLE IF NOT EXISTS user_notification_preferences (
 user_id VARCHAR(255) NOT NULL,
 version BIGINT NOT NULL,
 categories_json LONGTEXT NOT NULL,
 default_task_scope VARCHAR(32) NOT NULL,
 digest_cadence VARCHAR(16) NOT NULL,
 digest_utc_hour INT NOT NULL,
 workspace_task_scopes_json LONGTEXT NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (user_id),
 SHARD KEY (user_id)
) COLLATE utf8mb4_bin;

CREATE ROWSTORE TABLE IF NOT EXISTS notification_digest_entries (
 user_id VARCHAR(255) NOT NULL,
 id VARCHAR(64) NOT NULL,
 workspace_id VARCHAR(255) NOT NULL,
 category VARCHAR(32) NOT NULL,
 source_event_key VARCHAR(512) NOT NULL,
 subject_type LONGTEXT NOT NULL,
 subject_id LONGTEXT NOT NULL,
 title LONGTEXT NOT NULL,
 summary LONGTEXT NOT NULL,
 target_path LONGTEXT NOT NULL,
 created_at DATETIME(6) NOT NULL,
 deliver_after DATETIME(6) NOT NULL,
 delivered_at DATETIME(6) NULL,
 PRIMARY KEY (user_id, id),
 UNIQUE KEY notification_digest_user_source (user_id, source_event_key),
 KEY notification_digest_due (user_id, delivered_at, deliver_after),
 KEY notification_digest_id (id),
 SHARD KEY (user_id)
) COLLATE utf8mb4_bin;
