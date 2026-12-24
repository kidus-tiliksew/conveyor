// Hand-maintained sqlc-style bindings; see component-persistence and AGENTS.md.
// versions:
//   sqlc v1.28.0
// source: notifications.sql

package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
)

// UserNotificationPreference is one user_notification_preferences row without
// its key (migration 191; component-operator-notifications).
type UserNotificationPreference struct {
	Version                 int64              `json:"version"`
	CategoriesJson          string             `json:"categories_json"`
	DefaultTaskScope        string             `json:"default_task_scope"`
	DigestCadence           string             `json:"digest_cadence"`
	DigestUtcHour           int32              `json:"digest_utc_hour"`
	WorkspaceTaskScopesJson string             `json:"workspace_task_scopes_json"`
	UpdatedAt               pgtype.Timestamptz `json:"updated_at"`
}

// NotificationDigestEntry is one notification_digest_entries row
// (migration 191; component-operator-notifications).
type NotificationDigestEntry struct {
	ID             string             `json:"id"`
	UserID         string             `json:"user_id"`
	WorkspaceID    string             `json:"workspace_id"`
	Category       string             `json:"category"`
	SourceEventKey string             `json:"source_event_key"`
	SubjectType    string             `json:"subject_type"`
	SubjectID      string             `json:"subject_id"`
	Title          string             `json:"title"`
	Summary        string             `json:"summary"`
	TargetPath     string             `json:"target_path"`
	CreatedAt      pgtype.Timestamptz `json:"created_at"`
	DeliverAfter   pgtype.Timestamptz `json:"deliver_after"`
	DeliveredAt    pgtype.Timestamptz `json:"delivered_at"`
}

// TaskSubscription is one task_subscriptions row (migration 192;
// component-operator-notifications).
type TaskSubscription struct {
	WorkspaceID string             `json:"workspace_id"`
	TaskID      string             `json:"task_id"`
	UserID      string             `json:"user_id"`
	State       string             `json:"state"`
	UpdatedAt   pgtype.Timestamptz `json:"updated_at"`
}

const getNotificationPreferences = `-- name: GetNotificationPreferences :one
SELECT version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at
FROM user_notification_preferences
WHERE user_id = $1
`

func (q *Queries) GetNotificationPreferences(ctx context.Context, userID string) (UserNotificationPreference, error) {
	row := q.db.QueryRow(ctx, getNotificationPreferences, userID)
	var i UserNotificationPreference
	err := row.Scan(
		&i.Version,
		&i.CategoriesJson,
		&i.DefaultTaskScope,
		&i.DigestCadence,
		&i.DigestUtcHour,
		&i.WorkspaceTaskScopesJson,
		&i.UpdatedAt,
	)
	return i, err
}

const reserveNotificationPreferences = `-- name: ReserveNotificationPreferences :exec
INSERT INTO user_notification_preferences (user_id, version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at)
VALUES ($1, 0, '{}', 'subscribed', 'daily', 9, '{}', $2)
ON CONFLICT (user_id) DO NOTHING
`

type ReserveNotificationPreferencesParams struct {
	UserID    string             `json:"user_id"`
	UpdatedAt pgtype.Timestamptz `json:"updated_at"`
}

func (q *Queries) ReserveNotificationPreferences(ctx context.Context, arg ReserveNotificationPreferencesParams) error {
	_, err := q.db.Exec(ctx, reserveNotificationPreferences, arg.UserID, arg.UpdatedAt)
	return err
}

const lockNotificationPreferences = `-- name: LockNotificationPreferences :one
SELECT version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at
FROM user_notification_preferences
WHERE user_id = $1
FOR UPDATE
`

func (q *Queries) LockNotificationPreferences(ctx context.Context, userID string) (UserNotificationPreference, error) {
	row := q.db.QueryRow(ctx, lockNotificationPreferences, userID)
	var i UserNotificationPreference
	err := row.Scan(
		&i.Version,
		&i.CategoriesJson,
		&i.DefaultTaskScope,
		&i.DigestCadence,
		&i.DigestUtcHour,
		&i.WorkspaceTaskScopesJson,
		&i.UpdatedAt,
	)
	return i, err
}

const updateNotificationPreferences = `-- name: UpdateNotificationPreferences :execrows
UPDATE user_notification_preferences
SET version = $2, categories_json = $3, default_task_scope = $4, digest_cadence = $5, digest_utc_hour = $6, workspace_task_scopes_json = $7, updated_at = $8
WHERE user_id = $1 AND version = $9
`

type UpdateNotificationPreferencesParams struct {
	UserID                  string             `json:"user_id"`
	Version                 int64              `json:"version"`
	CategoriesJson          string             `json:"categories_json"`
	DefaultTaskScope        string             `json:"default_task_scope"`
	DigestCadence           string             `json:"digest_cadence"`
	DigestUtcHour           int32              `json:"digest_utc_hour"`
	WorkspaceTaskScopesJson string             `json:"workspace_task_scopes_json"`
	UpdatedAt               pgtype.Timestamptz `json:"updated_at"`
	ExpectedVersion         int64              `json:"expected_version"`
}

func (q *Queries) UpdateNotificationPreferences(ctx context.Context, arg UpdateNotificationPreferencesParams) (int64, error) {
	result, err := q.db.Exec(ctx, updateNotificationPreferences,
		arg.UserID,
		arg.Version,
		arg.CategoriesJson,
		arg.DefaultTaskScope,
		arg.DigestCadence,
		arg.DigestUtcHour,
		arg.WorkspaceTaskScopesJson,
		arg.UpdatedAt,
		arg.ExpectedVersion,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected(), nil
}

const insertNotificationDigestEntry = `-- name: InsertNotificationDigestEntry :execrows
INSERT INTO notification_digest_entries (id, user_id, workspace_id, category, source_event_key, subject_type, subject_id, title, summary, target_path, created_at, deliver_after)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (user_id, source_event_key) DO NOTHING
`

type InsertNotificationDigestEntryParams struct {
	ID             string             `json:"id"`
	UserID         string             `json:"user_id"`
	WorkspaceID    string             `json:"workspace_id"`
	Category       string             `json:"category"`
	SourceEventKey string             `json:"source_event_key"`
	SubjectType    string             `json:"subject_type"`
	SubjectID      string             `json:"subject_id"`
	Title          string             `json:"title"`
	Summary        string             `json:"summary"`
	TargetPath     string             `json:"target_path"`
	CreatedAt      pgtype.Timestamptz `json:"created_at"`
	DeliverAfter   pgtype.Timestamptz `json:"deliver_after"`
}

func (q *Queries) InsertNotificationDigestEntry(ctx context.Context, arg InsertNotificationDigestEntryParams) (int64, error) {
	result, err := q.db.Exec(ctx, insertNotificationDigestEntry,
		arg.ID,
		arg.UserID,
		arg.WorkspaceID,
		arg.Category,
		arg.SourceEventKey,
		arg.SubjectType,
		arg.SubjectID,
		arg.Title,
		arg.Summary,
		arg.TargetPath,
		arg.CreatedAt,
		arg.DeliverAfter,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected(), nil
}

const listDueNotificationDigestEntries = `-- name: ListDueNotificationDigestEntries :many
SELECT id, user_id, workspace_id, category, source_event_key, subject_type, subject_id, title, summary, target_path, created_at, deliver_after, delivered_at
FROM notification_digest_entries
WHERE user_id = $1 AND delivered_at IS NULL AND deliver_after <= $2
ORDER BY deliver_after, id COLLATE "C"
`

type ListDueNotificationDigestEntriesParams struct {
	UserID string             `json:"user_id"`
	Now    pgtype.Timestamptz `json:"now"`
}

func (q *Queries) ListDueNotificationDigestEntries(ctx context.Context, arg ListDueNotificationDigestEntriesParams) ([]NotificationDigestEntry, error) {
	rows, err := q.db.Query(ctx, listDueNotificationDigestEntries, arg.UserID, arg.Now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []NotificationDigestEntry
	for rows.Next() {
		var i NotificationDigestEntry
		if err := rows.Scan(
			&i.ID,
			&i.UserID,
			&i.WorkspaceID,
			&i.Category,
			&i.SourceEventKey,
			&i.SubjectType,
			&i.SubjectID,
			&i.Title,
			&i.Summary,
			&i.TargetPath,
			&i.CreatedAt,
			&i.DeliverAfter,
			&i.DeliveredAt,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const markNotificationDigestEntriesDelivered = `-- name: MarkNotificationDigestEntriesDelivered :many
UPDATE notification_digest_entries
SET delivered_at = $3
WHERE user_id = $1 AND id = ANY($2::text[]) AND delivered_at IS NULL
RETURNING id
`

type MarkNotificationDigestEntriesDeliveredParams struct {
	UserID      string             `json:"user_id"`
	IDs         []string           `json:"ids"`
	DeliveredAt pgtype.Timestamptz `json:"delivered_at"`
}

func (q *Queries) MarkNotificationDigestEntriesDelivered(ctx context.Context, arg MarkNotificationDigestEntriesDeliveredParams) ([]string, error) {
	rows, err := q.db.Query(ctx, markNotificationDigestEntriesDelivered, arg.UserID, arg.IDs, arg.DeliveredAt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		items = append(items, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listNotificationRecipients = `-- name: ListNotificationRecipients :many
SELECT b.user_id, u.email, b.role
FROM workspace_role_bindings b
JOIN users u ON u.id = b.user_id
JOIN workspaces w ON w.id = b.workspace_id AND NOT w.archived
WHERE b.workspace_id = $1 AND u.status = 'active'
ORDER BY b.user_id COLLATE "C"
`

type ListNotificationRecipientsRow struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Role   string `json:"role"`
}

func (q *Queries) ListNotificationRecipients(ctx context.Context, workspaceID string) ([]ListNotificationRecipientsRow, error) {
	rows, err := q.db.Query(ctx, listNotificationRecipients, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ListNotificationRecipientsRow
	for rows.Next() {
		var i ListNotificationRecipientsRow
		if err := rows.Scan(&i.UserID, &i.Email, &i.Role); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const notificationPreferencesRowExists = `-- name: NotificationPreferencesRowExists :one
SELECT EXISTS (SELECT 1 FROM user_notification_preferences WHERE user_id = $1)
`

func (q *Queries) NotificationPreferencesRowExists(ctx context.Context, userID string) (bool, error) {
	row := q.db.QueryRow(ctx, notificationPreferencesRowExists, userID)
	var exists bool
	err := row.Scan(&exists)
	return exists, err
}

const getNotificationDigestEntry = `-- name: GetNotificationDigestEntry :one
SELECT id, user_id, workspace_id, category, source_event_key, subject_type, subject_id, title, summary, target_path, created_at, deliver_after, delivered_at
FROM notification_digest_entries
WHERE user_id = $1 AND id = $2
`

type GetNotificationDigestEntryParams struct {
	UserID string `json:"user_id"`
	ID     string `json:"id"`
}

func (q *Queries) GetNotificationDigestEntry(ctx context.Context, arg GetNotificationDigestEntryParams) (NotificationDigestEntry, error) {
	row := q.db.QueryRow(ctx, getNotificationDigestEntry, arg.UserID, arg.ID)
	var i NotificationDigestEntry
	err := row.Scan(
		&i.ID,
		&i.UserID,
		&i.WorkspaceID,
		&i.Category,
		&i.SourceEventKey,
		&i.SubjectType,
		&i.SubjectID,
		&i.Title,
		&i.Summary,
		&i.TargetPath,
		&i.CreatedAt,
		&i.DeliverAfter,
		&i.DeliveredAt,
	)
	return i, err
}

const getTaskSubscription = `-- name: GetTaskSubscription :one
SELECT workspace_id, task_id, user_id, state, updated_at
FROM task_subscriptions
WHERE workspace_id = $1 AND task_id = $2 AND user_id = $3
`

type GetTaskSubscriptionParams struct {
	WorkspaceID string `json:"workspace_id"`
	TaskID      string `json:"task_id"`
	UserID      string `json:"user_id"`
}

func (q *Queries) GetTaskSubscription(ctx context.Context, arg GetTaskSubscriptionParams) (TaskSubscription, error) {
	row := q.db.QueryRow(ctx, getTaskSubscription, arg.WorkspaceID, arg.TaskID, arg.UserID)
	var i TaskSubscription
	err := row.Scan(
		&i.WorkspaceID,
		&i.TaskID,
		&i.UserID,
		&i.State,
		&i.UpdatedAt,
	)
	return i, err
}

const listTaskSubscriptions = `-- name: ListTaskSubscriptions :many
SELECT workspace_id, task_id, user_id, state, updated_at
FROM task_subscriptions
WHERE workspace_id = $1 AND task_id = $2
ORDER BY user_id COLLATE "C"
`

type ListTaskSubscriptionsParams struct {
	WorkspaceID string `json:"workspace_id"`
	TaskID      string `json:"task_id"`
}

func (q *Queries) ListTaskSubscriptions(ctx context.Context, arg ListTaskSubscriptionsParams) ([]TaskSubscription, error) {
	rows, err := q.db.Query(ctx, listTaskSubscriptions, arg.WorkspaceID, arg.TaskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []TaskSubscription
	for rows.Next() {
		var i TaskSubscription
		if err := rows.Scan(
			&i.WorkspaceID,
			&i.TaskID,
			&i.UserID,
			&i.State,
			&i.UpdatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const setTaskSubscription = `-- name: SetTaskSubscription :one
INSERT INTO task_subscriptions (workspace_id, task_id, user_id, state, updated_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (workspace_id, task_id, user_id) DO UPDATE
SET state = EXCLUDED.state, updated_at = EXCLUDED.updated_at
RETURNING workspace_id, task_id, user_id, state, updated_at
`

type SetTaskSubscriptionParams struct {
	WorkspaceID string             `json:"workspace_id"`
	TaskID      string             `json:"task_id"`
	UserID      string             `json:"user_id"`
	State       string             `json:"state"`
	UpdatedAt   pgtype.Timestamptz `json:"updated_at"`
}

func (q *Queries) SetTaskSubscription(ctx context.Context, arg SetTaskSubscriptionParams) (TaskSubscription, error) {
	row := q.db.QueryRow(ctx, setTaskSubscription,
		arg.WorkspaceID,
		arg.TaskID,
		arg.UserID,
		arg.State,
		arg.UpdatedAt,
	)
	var i TaskSubscription
	err := row.Scan(
		&i.WorkspaceID,
		&i.TaskID,
		&i.UserID,
		&i.State,
		&i.UpdatedAt,
	)
	return i, err
}

const ensureTaskSubscription = `-- name: EnsureTaskSubscription :exec
INSERT INTO task_subscriptions (workspace_id, task_id, user_id, state, updated_at)
VALUES ($1, $2, $3, 'subscribed', $4)
ON CONFLICT (workspace_id, task_id, user_id) DO UPDATE
SET state = 'subscribed', updated_at = EXCLUDED.updated_at
WHERE $5::boolean AND task_subscriptions.state = 'unsubscribed'
`

type EnsureTaskSubscriptionParams struct {
	WorkspaceID          string             `json:"workspace_id"`
	TaskID               string             `json:"task_id"`
	UserID               string             `json:"user_id"`
	UpdatedAt            pgtype.Timestamptz `json:"updated_at"`
	OverrideUnsubscribed bool               `json:"override_unsubscribed"`
}

func (q *Queries) EnsureTaskSubscription(ctx context.Context, arg EnsureTaskSubscriptionParams) error {
	_, err := q.db.Exec(ctx, ensureTaskSubscription,
		arg.WorkspaceID,
		arg.TaskID,
		arg.UserID,
		arg.UpdatedAt,
		arg.OverrideUnsubscribed,
	)
	return err
}
