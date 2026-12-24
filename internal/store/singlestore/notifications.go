package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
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
	notificationPreferenceReserve = `INSERT INTO user_notification_preferences (user_id, version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at) VALUES (?, 0, '{}', 'subscribed', 'daily', 9, '{}', ?) ON DUPLICATE KEY UPDATE user_id=user_id`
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

	notificationRecipients = `SELECT b.user_id, u.email, b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id JOIN workspaces w ON w.id=b.workspace_id WHERE b.workspace_id=? AND u.status='active' AND w.archived=FALSE ORDER BY b.user_id`

	// The task subscription statements name the workspace and task, so each
	// runs on the task's partition (component-operator-notifications,
	// Public surfaces: task_subscriptions).
	taskSubscriptionColumns = `workspace_id, task_id, user_id, state, updated_at`
	taskSubscriptionGet     = `SELECT ` + taskSubscriptionColumns + ` FROM task_subscriptions WHERE workspace_id=? AND task_id=? AND user_id=?`
	taskSubscriptionList    = `SELECT ` + taskSubscriptionColumns + ` FROM task_subscriptions WHERE workspace_id=? AND task_id=? ORDER BY user_id`
	// taskSubscriptionSet records the explicit state in one upsert.
	taskSubscriptionSet = `INSERT INTO task_subscriptions (` + taskSubscriptionColumns + `) VALUES (?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE state=VALUES(state), updated_at=VALUES(updated_at)`
	// taskSubscriptionEnsureKeep inserts subscribed when no row exists and
	// leaves an existing row as it is.
	taskSubscriptionEnsureKeep = `INSERT INTO task_subscriptions (` + taskSubscriptionColumns + `) VALUES (?, ?, ?, 'subscribed', ?) ON DUPLICATE KEY UPDATE user_id=user_id`
	// taskSubscriptionEnsureOverride also turns an unsubscribed row into
	// subscribed. The update time changes only for that row, and its
	// assignment comes first, so it reads the state before the change
	// whether the server applies assignments in order or all at once.
	taskSubscriptionEnsureOverride = `INSERT INTO task_subscriptions (` + taskSubscriptionColumns + `) VALUES (?, ?, ?, 'subscribed', ?) ON DUPLICATE KEY UPDATE updated_at=IF(state='unsubscribed', VALUES(updated_at), updated_at), state='subscribed'`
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

// GetTaskSubscription implements store.NotificationStore. A person with no
// row reads false and nothing is written.
func (s *Store) GetTaskSubscription(ctx context.Context, workspaceID, taskID, userID string) (store.TaskSubscription, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTaskSubscription")
	if err := store.RequireTaskSubscriptionKey(workspaceID, taskID, userID); err != nil {
		return store.TaskSubscription{}, false, err
	}
	subscription, err := scanTaskSubscription(backendRow(ctx, s.db, taskSubscriptionGet, workspaceID, taskID, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.TaskSubscription{}, false, nil
	}
	if err != nil {
		return store.TaskSubscription{}, false, translateBackendConflict(err)
	}
	return subscription, true, nil
}

// ListTaskSubscriptions implements store.NotificationStore: every explicit
// row of one task, both states, ordered by user ID.
func (s *Store) ListTaskSubscriptions(ctx context.Context, workspaceID, taskID string) ([]store.TaskSubscription, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskSubscriptions")
	if err := store.RequireTaskSubscriptionTaskKey(workspaceID, taskID); err != nil {
		return nil, err
	}
	rows, err := backendRows(ctx, s.db, taskSubscriptionList, workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subscriptions []store.TaskSubscription
	for rows.Next() {
		subscription, err := scanTaskSubscription(rows)
		if err != nil {
			return nil, err
		}
		subscriptions = append(subscriptions, subscription)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(subscriptions, func(a, b store.TaskSubscription) int { return strings.Compare(a.UserID, b.UserID) })
	return subscriptions, nil
}

// SetTaskSubscription implements store.NotificationStore with one upsert on
// the task's partition.
func (s *Store) SetTaskSubscription(ctx context.Context, workspaceID, taskID, userID, state string, at time.Time) (store.TaskSubscription, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetTaskSubscription")
	prepared, err := store.PrepareTaskSubscription(workspaceID, taskID, userID, state, at)
	if err != nil {
		return store.TaskSubscription{}, err
	}
	if _, err := backendExec(ctx, s.db, taskSubscriptionSet, prepared.WorkspaceID, prepared.TaskID, prepared.UserID, prepared.State, prepared.UpdatedAt); err != nil {
		return store.TaskSubscription{}, err
	}
	return prepared, nil
}

// EnsureTaskSubscription implements store.NotificationStore with one
// conditional upsert on the task's partition, so the check of an existing
// row and the write are one atomic statement.
func (s *Store) EnsureTaskSubscription(ctx context.Context, workspaceID, taskID, userID string, overrideUnsubscribed bool, at time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "EnsureTaskSubscription")
	prepared, err := store.PrepareTaskSubscription(workspaceID, taskID, userID, store.TaskSubscriptionSubscribed, at)
	if err != nil {
		return err
	}
	statement := taskSubscriptionEnsureKeep
	if overrideUnsubscribed {
		statement = taskSubscriptionEnsureOverride
	}
	if _, err := backendExec(ctx, s.db, statement, prepared.WorkspaceID, prepared.TaskID, prepared.UserID, prepared.UpdatedAt); err != nil {
		return err
	}
	return nil
}

func scanTaskSubscription(row interface{ Scan(...any) error }) (store.TaskSubscription, error) {
	var subscription store.TaskSubscription
	if err := row.Scan(&subscription.WorkspaceID, &subscription.TaskID, &subscription.UserID, &subscription.State, &subscription.UpdatedAt); err != nil {
		return store.TaskSubscription{}, err
	}
	subscription.UpdatedAt = store.NotificationTime(subscription.UpdatedAt)
	return subscription, nil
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

// subscriptionExecKey carries a test's replacement for the statement a
// start over runs to record one automatic subscription. Only package tests
// set it, to make the server reject that statement.
type subscriptionExecKey struct{}

type subscriptionExec func(ctx context.Context, tx *sql.Tx, statement string, args ...any) error

func execSubscription(ctx context.Context, tx *sql.Tx, statement string, args ...any) error {
	if exec, ok := ctx.Value(subscriptionExecKey{}).(subscriptionExec); ok {
		return exec(ctx, tx, statement, args...)
	}
	_, err := tx.ExecContext(ctx, statement, args...)
	return err
}

// errSubscriptionTransactionLost marks a subscription write whose failure
// may have ended the transaction of the change it belongs to. The caller
// rolls that transaction back and runs the change again without
// subscriptions, so the subscription failure never fails the change
// (component-operator-notifications invariant 17; DEC-163(4)).
var errSubscriptionTransactionLost = errors.New("a task subscription write ended its transaction")

// taskSubscriptionRead reads one subscription key without a lock. A
// SingleStore read never waits on a row lock.
const taskSubscriptionRead = `SELECT state FROM task_subscriptions WHERE workspace_id=? AND task_id=? AND user_id=?`

// recordTaskSubscriptionsTx records the automatic task subscriptions of a
// change inside that change's transaction, so every attempt finishes or logs
// its failure before the change and the work it enqueues become visible
// (component-operator-notifications invariant 17). Each write is advisory
// (invariant 11; DEC-163(4)).
//
// Participation and creation never change an existing row: the writer reads
// the key without a lock, skips an existing row, subscribed or unsubscribed,
// and inserts only a missing row. That insert leaves a row a concurrent
// writer inserted first as it is. Only an insert of a missing key can wait,
// and only on another in-flight insert of that key, which has no hard limit
// on SingleStore (accepted in plan v2). Assignment keeps its override upsert.
//
// SingleStore has no savepoint. A statement the server rejects is rolled
// back alone and leaves the transaction open, as advanceTaskEventCounter also
// relies on. The writer does not assume it: after a rejected statement,
// survived must find the change's own earlier write on the transaction's
// connection. When it does, the failure is logged and the change commits.
// When it does not, or when the error is a lock timeout, a deadlock, an
// aborted transaction, or a lost connection, the transaction may be gone.
// The writer never goes on in it: it logs the failure and returns
// errSubscriptionTransactionLost, and the caller runs the change again
// without subscriptions.
func recordTaskSubscriptionsTx(ctx context.Context, tx *sql.Tx, writes []store.TaskSubscriptionWrite, at time.Time, survived func() (bool, error)) error {
	for _, write := range writes {
		if err := recordTaskSubscriptionTx(ctx, tx, write, at, survived); err != nil {
			return err
		}
	}
	return nil
}

func recordTaskSubscriptionTx(ctx context.Context, tx *sql.Tx, write store.TaskSubscriptionWrite, at time.Time, survived func() (bool, error)) error {
	prepared, err := store.PrepareTaskSubscription(write.WorkspaceID, write.TaskID, write.UserID, store.TaskSubscriptionSubscribed, at)
	if err == nil {
		err = store.TaskStartOverFault(ctx, store.TaskStartOverSubscriptionStep)
	}
	if err != nil {
		log.Printf(store.StartOverSubscriptionLog, write.WorkspaceID, write.TaskID, translateBackendConflict(err).Error())
		return nil
	}
	statement := taskSubscriptionEnsureOverride
	if !write.Override {
		var state string
		err = tx.QueryRowContext(ctx, taskSubscriptionRead, prepared.WorkspaceID, prepared.TaskID, prepared.UserID).Scan(&state)
		switch {
		case err == nil:
			// An existing row stays exactly as it is.
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return subscriptionFailure(write, err, survived)
		}
		if err = store.TaskStartOverFault(ctx, store.TaskStartOverSubscriptionInsertStep); err != nil {
			log.Printf(store.StartOverSubscriptionLog, write.WorkspaceID, write.TaskID, translateBackendConflict(err).Error())
			return nil
		}
		statement = taskSubscriptionEnsureKeep
	}
	if err = execSubscription(ctx, tx, statement, prepared.WorkspaceID, prepared.TaskID, prepared.UserID, prepared.UpdatedAt); err != nil {
		return subscriptionFailure(write, err, survived)
	}
	return nil
}

// subscriptionFailure logs a failed subscription read or write and reports
// errSubscriptionTransactionLost when the transaction may be gone.
func subscriptionFailure(write store.TaskSubscriptionWrite, err error, survived func() (bool, error)) error {
	lost := true
	var driverErr *mysql.MySQLError
	if errors.As(err, &driverErr) && driverErr.Number != 1205 && driverErr.Number != 1213 && driverErr.Number != 1857 {
		ok, probeErr := survived()
		lost = probeErr != nil || !ok
	}
	log.Printf(store.StartOverSubscriptionLog, write.WorkspaceID, write.TaskID, translateBackendConflict(err).Error())
	if lost {
		return errSubscriptionTransactionLost
	}
	return nil
}

// logSkippedTaskSubscriptions logs each automatic subscription that a change
// run again after errSubscriptionTransactionLost does not record.
func logSkippedTaskSubscriptions(writes []store.TaskSubscriptionWrite) {
	for _, write := range writes {
		log.Printf(store.StartOverSubscriptionLog, write.WorkspaceID, write.TaskID, errSubscriptionTransactionLost.Error())
	}
}
