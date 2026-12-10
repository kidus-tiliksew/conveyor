-- req-operator-notifications AC-1.1, AC-1.2, and AC-5.1,
-- component-operator-notifications (Public surfaces, invariants 2, 4, and
-- 16), and DEC-163(1), (2), and (5).
--
-- task_subscriptions holds each person's explicit subscription state on one
-- task. A row exists only for an explicit or automatic subscription, so a
-- missing row means the person's effective task scope decides. Deleting the
-- person or the task deletes the row.
--
-- The task scope assigned_to_me is replaced by subscribed. The default scope
-- and each workspace override that holds exactly assigned_to_me become
-- subscribed. The override rewrite reads the column as a JSON object and
-- changes only values, so workspace keys and every other value stay as they
-- are. Neither rewrite changes a preference version or update time.
--
-- The backfill subscribes, on every task that is not merged or closed, the
-- task's current assignee and each human who created the task through a
-- task.created event with a user:<id> actor. A user that no longer exists is
-- left out. ON CONFLICT DO NOTHING keeps one row per key and never changes a
-- row that already exists.
CREATE TABLE IF NOT EXISTS task_subscriptions (
 workspace_id text NOT NULL,
 task_id text NOT NULL,
 user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 state text NOT NULL CHECK (state IN ('subscribed', 'unsubscribed')),
 updated_at timestamptz NOT NULL,
 PRIMARY KEY (workspace_id, task_id, user_id),
 FOREIGN KEY (workspace_id, task_id) REFERENCES tasks(workspace_id, id) ON DELETE CASCADE
);

UPDATE user_notification_preferences
SET default_task_scope = 'subscribed'
WHERE default_task_scope = 'assigned_to_me';

UPDATE user_notification_preferences
SET workspace_task_scopes_json = (
 SELECT jsonb_object_agg(scope.key, CASE WHEN scope.value = '"assigned_to_me"'::jsonb THEN '"subscribed"'::jsonb ELSE scope.value END)::text
 FROM jsonb_each(user_notification_preferences.workspace_task_scopes_json::jsonb) AS scope
)
WHERE EXISTS (
 SELECT 1
 FROM jsonb_each(user_notification_preferences.workspace_task_scopes_json::jsonb) AS scope
 WHERE scope.value = '"assigned_to_me"'::jsonb
);

INSERT INTO task_subscriptions (workspace_id, task_id, user_id, state, updated_at)
SELECT t.workspace_id, t.id, u.id, 'subscribed', now()
FROM tasks t
JOIN users u ON u.id = t.assignee_user_id
WHERE t.assignee_user_id IS NOT NULL
 AND t.assignee_user_id <> ''
 AND t.state NOT IN ('merged', 'closed')
UNION
SELECT t.workspace_id, t.id, u.id, 'subscribed', now()
FROM events e
JOIN tasks t ON t.workspace_id = e.workspace_id AND t.id = e.task_id
JOIN users u ON u.id = substr(e.actor_id, length('user:') + 1)
WHERE e.kind = 'task.created'
 AND e.actor_role = 'human'
 AND e.actor_id LIKE 'user:%'
 AND t.state NOT IN ('merged', 'closed')
ON CONFLICT (workspace_id, task_id, user_id) DO NOTHING;
