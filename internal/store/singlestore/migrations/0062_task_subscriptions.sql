-- req-operator-notifications AC-1.1, AC-1.2, and AC-5.1,
-- component-operator-notifications (Public surfaces, invariants 2, 4, and
-- 16), and DEC-163(1), (2), and (5).
--
-- task_subscriptions holds each person's explicit subscription state on one
-- task. It shards by (workspace_id, task_id), so the routing read of every
-- state of one task reads one partition. The binary collation compares IDs
-- exactly. SingleStore has no CHECK or foreign key, so the Go writer keeps
-- state to subscribed or unsubscribed.
--
-- The task scope assigned_to_me is replaced by subscribed. The default scope
-- that is exactly assigned_to_me becomes subscribed. Each workspace override
-- value that is exactly assigned_to_me becomes subscribed. The Go writer
-- stores the override column as compact JSON from encoding/json, so a
-- value-position token is the closing quote of its key, a colon, and the
-- quoted value. A key or a value can hold a quote only as an escaped quote,
-- so that token never matches inside a key or a value, and a key named
-- assigned_to_me is not changed. Neither rewrite changes a preference
-- version or update time.
--
-- The backfill subscribes, on every task that is not merged or closed, the
-- task's current assignee and each human who created the task through a
-- task.created event with a user:<id> actor. Current task events are in
-- events_columnstore, which the version 60 migration also reads. A user
-- that no longer exists is left out. INSERT IGNORE keeps one row per key and
-- never changes a row that already exists, so an explicit unsubscribe stays.
--
-- SingleStore commits each DDL statement on its own. Every statement here is
-- safe to run again, so a rerun after a stop between them completes the file
-- and changes nothing that an earlier run wrote.
CREATE ROWSTORE TABLE IF NOT EXISTS task_subscriptions (
 workspace_id VARCHAR(255) NOT NULL,
 task_id VARCHAR(255) NOT NULL,
 user_id VARCHAR(255) NOT NULL,
 state VARCHAR(16) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, task_id, user_id),
 SHARD KEY (workspace_id, task_id)
) COLLATE utf8mb4_bin;

UPDATE user_notification_preferences
SET default_task_scope = 'subscribed'
WHERE default_task_scope = 'assigned_to_me';

UPDATE user_notification_preferences
SET workspace_task_scopes_json = REPLACE(workspace_task_scopes_json, '":"assigned_to_me"', '":"subscribed"')
WHERE INSTR(workspace_task_scopes_json, '":"assigned_to_me"') > 0;

INSERT IGNORE INTO task_subscriptions (workspace_id, task_id, user_id, state, updated_at)
SELECT t.workspace_id, t.id, u.id, 'subscribed', CURRENT_TIMESTAMP(6)
FROM tasks t
JOIN users u ON u.id = t.assignee_user_id
WHERE t.assignee_user_id IS NOT NULL
 AND t.assignee_user_id <> ''
 AND t.state NOT IN ('merged', 'closed');

INSERT IGNORE INTO task_subscriptions (workspace_id, task_id, user_id, state, updated_at)
SELECT DISTINCT t.workspace_id, t.id, u.id, 'subscribed', CURRENT_TIMESTAMP(6)
FROM events_columnstore e
JOIN tasks t ON t.workspace_id = e.workspace_id AND t.id = e.task_id
JOIN users u ON u.id = SUBSTRING(e.actor_id, 6)
WHERE e.kind = 'task.created'
 AND e.actor_role = 'human'
 AND e.actor_id LIKE 'user:%'
 AND t.state NOT IN ('merged', 'closed');
