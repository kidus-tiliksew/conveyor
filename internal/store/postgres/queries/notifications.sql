-- component-operator-notifications (Public surfaces, invariants 3, 8, 9,
-- and 14). Mirrored by hand in db/notifications.go: sqlc cannot parse
-- migration 035's template.

-- name: GetNotificationPreferences :one
SELECT version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at
FROM user_notification_preferences
WHERE user_id = $1;

-- name: ReserveNotificationPreferences :exec
-- Creates the person's row at version 0 when it is absent, so concurrent
-- first writers queue on one row lock. Every required column holds a valid
-- placeholder. A rolled back write removes the reserved row again.
INSERT INTO user_notification_preferences (user_id, version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at)
VALUES ($1, 0, '{}', 'all', 'daily', 9, '{}', $2)
ON CONFLICT (user_id) DO NOTHING;

-- name: LockNotificationPreferences :one
SELECT version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at
FROM user_notification_preferences
WHERE user_id = $1
FOR UPDATE;

-- name: UpdateNotificationPreferences :execrows
UPDATE user_notification_preferences
SET version = $2, categories_json = $3, default_task_scope = $4, digest_cadence = $5, digest_utc_hour = $6, workspace_task_scopes_json = $7, updated_at = $8
WHERE user_id = $1 AND version = $9;

-- name: InsertNotificationDigestEntry :execrows
-- Only the (user_id, source_event_key) pair is the arbiter. A primary-key
-- collision for another source still fails.
INSERT INTO notification_digest_entries (id, user_id, workspace_id, category, source_event_key, subject_type, subject_id, title, summary, target_path, created_at, deliver_after)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (user_id, source_event_key) DO NOTHING;

-- name: ListDueNotificationDigestEntries :many
SELECT id, user_id, workspace_id, category, source_event_key, subject_type, subject_id, title, summary, target_path, created_at, deliver_after, delivered_at
FROM notification_digest_entries
WHERE user_id = $1 AND delivered_at IS NULL AND deliver_after <= $2
ORDER BY deliver_after, id COLLATE "C";

-- name: MarkNotificationDigestEntriesDelivered :many
-- One conditional statement checks and marks each entry on the write path,
-- so overlapping callers receive disjoint IDs.
UPDATE notification_digest_entries
SET delivered_at = $3
WHERE user_id = $1 AND id = ANY($2::text[]) AND delivered_at IS NULL
RETURNING id;

-- name: ListNotificationRecipients :many
SELECT b.user_id, u.email, b.role
FROM workspace_role_bindings b
JOIN users u ON u.id = b.user_id
WHERE b.workspace_id = $1 AND u.status = 'active'
ORDER BY b.user_id COLLATE "C";

-- name: NotificationPreferencesRowExists :one
-- Reads any stored row, the transient version-0 row included, for the
-- conformance suite's no-write checks.
SELECT EXISTS (SELECT 1 FROM user_notification_preferences WHERE user_id = $1);

-- name: GetNotificationDigestEntry :one
SELECT id, user_id, workspace_id, category, source_event_key, subject_type, subject_id, title, summary, target_path, created_at, deliver_after, delivered_at
FROM notification_digest_entries
WHERE user_id = $1 AND id = $2;
