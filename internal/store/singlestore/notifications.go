package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

const (
	notificationPreferenceColumns = `version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at`
	notificationPreferenceSelect  = `SELECT ` + notificationPreferenceColumns + ` FROM user_notification_preferences WHERE user_id=?`
	// notificationPreferenceReserve creates the person's row at version 0
	// when it is absent, so concurrent first writers queue on one row lock.
	// The row and its lock share one partition, so the next holder reads the
	// previous holder's committed write. Every required column holds a valid
	// placeholder. A rolled back write removes the row again.
	notificationPreferenceReserve = `INSERT INTO user_notification_preferences (user_id, version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at) VALUES (?, 0, '{}', 'all', 'daily', 9, '{}', ?) ON DUPLICATE KEY UPDATE user_id=user_id`
	notificationPreferenceUpdate  = `UPDATE user_notification_preferences SET version=?, categories_json=?, default_task_scope=?, digest_cadence=?, digest_utc_hour=?, workspace_task_scopes_json=?, updated_at=? WHERE user_id=? AND version=?`

	notificationDigestColumns = `id, user_id, workspace_id, category, source_event_key, subject_type, subject_id, title, summary, target_path, created_at, deliver_after, delivered_at`
	// notificationDigestInsert is a plain INSERT routed by user_id. Only the
	// named pair key duplicate becomes a false result.
	notificationDigestInsert = `INSERT INTO notification_digest_entries (user_id, id, workspace_id, category, source_event_key, subject_type, subject_id, title, summary, target_path, created_at, deliver_after, delivered_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`
	notificationDigestSource = `SELECT source_event_key FROM notification_digest_entries WHERE user_id=? AND id=?`
	// notificationDigestIDOtherUsers counts committed entries of other people
	// that hold an ID. It runs only when the ID's lock row has no holder.
	notificationDigestIDOtherUsers = `SELECT COUNT(*) FROM notification_digest_entries WHERE id=? AND user_id<>?`
	// notificationDigestOwnSource counts the person's own entries with a
	// source event key, on that person's partition.
	notificationDigestOwnSource = `SELECT COUNT(*) FROM notification_digest_entries WHERE user_id=? AND source_event_key=?`
	// The inspector reads (store.NotificationStoreInspector).
	notificationPreferenceRowExists = `SELECT COUNT(*) FROM user_notification_preferences WHERE user_id=?`
	notificationDigestByID          = `SELECT ` + notificationDigestColumns + ` FROM notification_digest_entries WHERE user_id=? AND id=?`
	notificationDigestDue           = `SELECT ` + notificationDigestColumns + ` FROM notification_digest_entries WHERE user_id=? AND delivered_at IS NULL AND deliver_after <= ? ORDER BY deliver_after, id`
	notificationDigestMark          = `UPDATE notification_digest_entries SET delivered_at=? WHERE user_id=? AND id=? AND delivered_at IS NULL`

	notificationRecipients = `SELECT b.user_id, u.email, b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id WHERE b.workspace_id=? AND u.status='active' ORDER BY b.user_id`
)

// GetNotificationPreferences implements store.NotificationStore. No row, and
// the reserved version-0 row, read as the never-saved set, and the read writes
// nothing (component-operator-notifications, State and failure).
func (s *Store) GetNotificationPreferences(ctx context.Context, userID string) (store.NotificationPreferences, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetNotificationPreferences")
	if err := store.RequireNotificationUser(userID); err != nil {
		return store.NotificationPreferences{}, err
	}
	return scanNotificationPreferences(backendRow(ctx, s.db, notificationPreferenceSelect, userID))
}

// PutNotificationPreferences implements store.NotificationStore. The writer
// reserves the person's row at version 0 when it is absent, locks that row
// with SELECT ... FOR UPDATE, checks the expected version, and replaces the
// set in one transaction on the person's partition. A mismatch or any error
// rolls the transaction back, which removes a reserved row again
// (component-operator-notifications invariant 3).
func (s *Store) PutNotificationPreferences(ctx context.Context, userID string, expectedVersion int64, prefs store.NotificationPreferences) (store.NotificationPreferences, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "PutNotificationPreferences")
	if err := store.RequireNotificationUser(userID); err != nil {
		return store.NotificationPreferences{}, err
	}
	if err := store.RequireNotificationVersion(expectedVersion); err != nil {
		return store.NotificationPreferences{}, err
	}
	columns, err := store.EncodeNotificationPreferenceColumns(prefs)
	if err != nil {
		return store.NotificationPreferences{}, err
	}
	now := store.NotificationTime(time.Now())
	var saved store.NotificationPreferences
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, notificationPreferenceReserve, userID, now); err != nil {
			return err
		}
		var current int64
		if err := tx.QueryRowContext(ctx, `SELECT version FROM user_notification_preferences WHERE user_id=? FOR UPDATE`, userID).Scan(&current); err != nil {
			return err
		}
		if current != expectedVersion {
			return store.ErrVersionConflict
		}
		version := expectedVersion + 1
		result, err := tx.ExecContext(ctx, notificationPreferenceUpdate, version, columns.Categories, prefs.DefaultTaskScope, prefs.DigestCadence, prefs.DigestUTCHour, columns.WorkspaceTaskScopes, now, userID, expectedVersion)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errors.New("notification preferences changed under the row lock")
		}
		saved, err = store.SavedNotificationPreferences(prefs, version, now)
		return err
	})
	if err != nil {
		return store.NotificationPreferences{}, err
	}
	return saved, nil
}

// InsertNotificationDigestEntry implements store.NotificationStore. A
// duplicate of the named (user_id, source_event_key) key reports false. A
// primary-key duplicate reports false only when the stored entry with that
// user and ID holds the same source event key, as a retried insert does.
// Every other collision is an error (component-operator-notifications
// invariant 8).
//
// The physical key (user_id, id) cannot keep an ID unique across people,
// because each person's rows live on that person's partition. The insert
// therefore claims the ID's lock row in its own transaction and records the
// person on it, as identifierRule does for task IDs, so an ID that another
// person's entry holds is refused, as the id key of PostgreSQL and the
// volatile backend refuses it. A lock row with no holder also checks the
// committed rows, which covers an entry written without a claim. Entries
// are never deleted or given another ID, so a claim is never released
// (component-persistence invariant 9; DEC-70).
func (s *Store) InsertNotificationDigestEntry(ctx context.Context, entry store.NotificationDigestEntry) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "InsertNotificationDigestEntry")
	prepared, err := store.PrepareNotificationDigestEntry(entry)
	if err != nil {
		return false, err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		// A duplicate of the person's own source answers false with no write
		// whatever ID it names, as the PostgreSQL pair arbiter answers it.
		// The read runs on the person's partition before the claim and the
		// insert, so a retry never reaches a primary-key report that would
		// depend on which unique key the server checks first.
		var duplicates int
		if err := tx.QueryRowContext(ctx, notificationDigestOwnSource, prepared.UserID, prepared.SourceEventKey).Scan(&duplicates); err != nil {
			return err
		}
		if duplicates > 0 {
			return errNotificationDigestDuplicate
		}
		claim := notificationDigestIDClaimPrefix + prepared.ID
		holder, err := claimKey(ctx, tx, claim)
		if err != nil {
			return err
		}
		heldElsewhere := holder != "" && holder != prepared.UserID
		if holder == "" {
			var others int
			if err := tx.QueryRowContext(ctx, notificationDigestIDOtherUsers, prepared.ID, prepared.UserID).Scan(&others); err != nil {
				return err
			}
			heldElsewhere = others > 0
		}
		if heldElsewhere {
			// The source is new for this person, so another person's ID is
			// refused.
			return errNotificationDigestIDOtherUser
		}
		_, err = tx.ExecContext(ctx, notificationDigestInsert,
			prepared.UserID, prepared.ID, prepared.WorkspaceID, prepared.Category, prepared.SourceEventKey,
			prepared.SubjectType, prepared.SubjectID, prepared.Title, prepared.Summary, prepared.TargetPath,
			prepared.CreatedAt, prepared.DeliverAfter)
		if isDuplicateKey(err, "PRIMARY") {
			return errNotificationDigestIDTaken
		}
		if err != nil || holder != "" {
			return err
		}
		return setClaim(ctx, tx, claim, prepared.UserID)
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errNotificationDigestDuplicate):
		return false, nil
	case !errors.Is(err, errNotificationDigestIDTaken):
		return false, err
	}
	var stored string
	if err := backendRow(ctx, s.db, notificationDigestSource, prepared.UserID, prepared.ID).Scan(&stored); err != nil {
		return false, err
	}
	if stored != prepared.SourceEventKey {
		return false, errNotificationDigestIDOtherSource
	}
	return false, nil
}

// ListDueNotificationDigestEntries implements store.NotificationStore. The
// read names the user, so it runs on that person's partition.
func (s *Store) ListDueNotificationDigestEntries(ctx context.Context, userID string, now time.Time) ([]store.NotificationDigestEntry, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDueNotificationDigestEntries")
	if err := store.RequireNotificationUser(userID); err != nil {
		return nil, err
	}
	rows, err := backendRows(ctx, s.db, notificationDigestDue, userID, store.NotificationTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []store.NotificationDigestEntry
	for rows.Next() {
		var (
			entry       store.NotificationDigestEntry
			deliveredAt sql.NullTime
		)
		if err := rows.Scan(&entry.ID, &entry.UserID, &entry.WorkspaceID, &entry.Category, &entry.SourceEventKey,
			&entry.SubjectType, &entry.SubjectID, &entry.Title, &entry.Summary, &entry.TargetPath,
			&entry.CreatedAt, &entry.DeliverAfter, &deliveredAt); err != nil {
			return nil, err
		}
		entry.CreatedAt = store.NotificationTime(entry.CreatedAt)
		entry.DeliverAfter = store.NotificationTime(entry.DeliverAfter)
		if deliveredAt.Valid {
			at := store.NotificationTime(deliveredAt.Time)
			entry.DeliveredAt = &at
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(entries, func(a, b store.NotificationDigestEntry) int {
		if c := a.DeliverAfter.Compare(b.DeliverAfter); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return entries, nil
}

// MarkNotificationDigestEntriesDelivered implements store.NotificationStore
// in one transaction on the person's partition. It updates the sorted,
// distinct IDs one by one by (user_id, id) with the undelivered predicate on
// the write path, collects an ID only when its update changed one row, and
// commits once before it returns any ID. Two overlapping callers therefore
// receive disjoint IDs (component-operator-notifications invariant 9).
func (s *Store) MarkNotificationDigestEntriesDelivered(ctx context.Context, userID string, entryIDs []string, deliveredAt time.Time) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MarkNotificationDigestEntriesDelivered")
	if err := store.RequireNotificationUser(userID); err != nil {
		return nil, err
	}
	ids := store.NotificationDigestEntryIDs(entryIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	at := store.NotificationTime(deliveredAt)
	var marked []string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		marked = nil
		for _, id := range ids {
			result, err := tx.ExecContext(ctx, notificationDigestMark, at, userID, id)
			if err != nil {
				return err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if affected == 1 {
				marked = append(marked, id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return marked, nil
}

// ListNotificationRecipients implements store.NotificationStore: the
// workspace's bound members whose accounts are active, ordered by user ID.
// It takes no requesting person (component-operator-notifications
// invariant 14).
func (s *Store) ListNotificationRecipients(ctx context.Context, workspaceID string) ([]store.NotificationRecipient, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListNotificationRecipients")
	if workspaceID == "" {
		return nil, store.ErrWorkspaceRequired
	}
	rows, err := backendRows(ctx, s.db, notificationRecipients, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var recipients []store.NotificationRecipient
	for rows.Next() {
		var (
			recipient store.NotificationRecipient
			role      string
		)
		if err := rows.Scan(&recipient.UserID, &recipient.Email, &role); err != nil {
			return nil, err
		}
		recipient.Role = core.WorkspaceRole(role)
		recipients = append(recipients, recipient)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(recipients, func(a, b store.NotificationRecipient) int { return strings.Compare(a.UserID, b.UserID) })
	return recipients, nil
}

// scanNotificationPreferences reads one row. No row, and the reserved
// version-0 row, read as the never-saved set.
func scanNotificationPreferences(row interface{ Scan(...any) error }) (store.NotificationPreferences, error) {
	var (
		version   int64
		columns   store.NotificationPreferenceColumns
		scope     string
		cadence   string
		hour      int
		updatedAt time.Time
	)
	err := row.Scan(&version, &columns.Categories, &scope, &cadence, &hour, &columns.WorkspaceTaskScopes, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.NotificationPreferences{}, nil
	}
	if err != nil {
		return store.NotificationPreferences{}, translateBackendConflict(err)
	}
	if version == 0 {
		return store.NotificationPreferences{}, nil
	}
	categories, scopes, err := store.DecodeNotificationPreferenceColumns(columns)
	if err != nil {
		return store.NotificationPreferences{}, fmt.Errorf("read notification preferences: %w", err)
	}
	at := store.NotificationTime(updatedAt)
	return store.NotificationPreferences{
		Version: version, Categories: categories, DefaultTaskScope: scope, DigestCadence: cadence,
		DigestUTCHour: hour, WorkspaceTaskScopes: scopes, UpdatedAt: &at,
	}, nil
}

var _ store.NotificationStoreInspector = (*Store)(nil)

// NotificationPreferencesRowExists implements store.NotificationStoreInspector.
func (s *Store) NotificationPreferencesRowExists(ctx context.Context, userID string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "NotificationPreferencesRowExists")
	var rows int
	if err := backendRow(ctx, s.db, notificationPreferenceRowExists, userID).Scan(&rows); err != nil {
		return false, err
	}
	return rows > 0, nil
}

// NotificationDigestEntry implements store.NotificationStoreInspector. The
// stored ID must equal entryID byte for byte, so a padded ID that the
// binary collation would match reads as absent.
func (s *Store) NotificationDigestEntry(ctx context.Context, userID, entryID string) (store.NotificationDigestEntry, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "NotificationDigestEntry")
	var (
		entry       store.NotificationDigestEntry
		deliveredAt sql.NullTime
	)
	err := backendRow(ctx, s.db, notificationDigestByID, userID, entryID).Scan(&entry.ID, &entry.UserID, &entry.WorkspaceID, &entry.Category, &entry.SourceEventKey,
		&entry.SubjectType, &entry.SubjectID, &entry.Title, &entry.Summary, &entry.TargetPath,
		&entry.CreatedAt, &entry.DeliverAfter, &deliveredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.NotificationDigestEntry{}, false, nil
	}
	if err != nil {
		return store.NotificationDigestEntry{}, false, err
	}
	if entry.ID != entryID {
		return store.NotificationDigestEntry{}, false, nil
	}
	entry.CreatedAt = store.NotificationTime(entry.CreatedAt)
	entry.DeliverAfter = store.NotificationTime(entry.DeliverAfter)
	if deliveredAt.Valid {
		at := store.NotificationTime(deliveredAt.Time)
		entry.DeliveredAt = &at
	}
	return entry, true, nil
}
