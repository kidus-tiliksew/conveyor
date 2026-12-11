package postgres

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// GetNotificationPreferences implements store.NotificationStore. No row, and
// the reserved version-0 row, read as the never-saved set, and the read writes
// nothing (component-operator-notifications, State and failure).
func (s *Store) GetNotificationPreferences(ctx context.Context, userID string) (store.NotificationPreferences, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetNotificationPreferences")
	if err := store.RequireNotificationUser(userID); err != nil {
		return store.NotificationPreferences{}, err
	}
	row, err := s.queries.GetNotificationPreferences(ctx, userID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return store.NotificationPreferences{}, nil
	}
	if err != nil {
		return store.NotificationPreferences{}, translateBackendConflict(err)
	}
	return notificationPreferencesFromDB(row)
}

// PutNotificationPreferences implements store.NotificationStore. The writer
// reserves the person's row at version 0 when it is absent, takes that row's
// lock, checks the expected version, and replaces the set in one
// transaction. A mismatch or any error rolls the transaction back, which
// removes a reserved row again (component-operator-notifications
// invariant 3).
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
	err = s.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
		if err := q.ReserveNotificationPreferences(ctx, db.ReserveNotificationPreferencesParams{UserID: userID, UpdatedAt: timestamp(now)}); err != nil {
			return err
		}
		current, err := q.LockNotificationPreferences(ctx, userID)
		if err != nil {
			return err
		}
		if current.Version != expectedVersion {
			return store.ErrVersionConflict
		}
		version := expectedVersion + 1
		affected, err := q.UpdateNotificationPreferences(ctx, db.UpdateNotificationPreferencesParams{
			UserID: userID, Version: version, CategoriesJson: columns.Categories,
			DefaultTaskScope: prefs.DefaultTaskScope, DigestCadence: prefs.DigestCadence,
			DigestUtcHour: int32(prefs.DigestUTCHour), WorkspaceTaskScopesJson: columns.WorkspaceTaskScopes,
			UpdatedAt: timestamp(now), ExpectedVersion: expectedVersion,
		})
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

// InsertNotificationDigestEntry implements store.NotificationStore. Only the
// (user_id, source_event_key) pair is the statement's arbiter, so a duplicate
// source reports false and a primary-key collision for another source fails
// (component-operator-notifications invariant 8).
func (s *Store) InsertNotificationDigestEntry(ctx context.Context, entry store.NotificationDigestEntry) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "InsertNotificationDigestEntry")
	prepared, err := store.PrepareNotificationDigestEntry(entry)
	if err != nil {
		return false, err
	}
	affected, err := s.queries.InsertNotificationDigestEntry(ctx, db.InsertNotificationDigestEntryParams{
		ID: prepared.ID, UserID: prepared.UserID, WorkspaceID: prepared.WorkspaceID, Category: prepared.Category,
		SourceEventKey: prepared.SourceEventKey, SubjectType: prepared.SubjectType, SubjectID: prepared.SubjectID,
		Title: prepared.Title, Summary: prepared.Summary, TargetPath: prepared.TargetPath,
		CreatedAt: timestamp(prepared.CreatedAt), DeliverAfter: timestamp(prepared.DeliverAfter),
	})
	if err != nil {
		return false, translateBackendConflict(err)
	}
	return affected == 1, nil
}

// ListDueNotificationDigestEntries implements store.NotificationStore.
func (s *Store) ListDueNotificationDigestEntries(ctx context.Context, userID string, now time.Time) ([]store.NotificationDigestEntry, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDueNotificationDigestEntries")
	if err := store.RequireNotificationUser(userID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListDueNotificationDigestEntries(ctx, db.ListDueNotificationDigestEntriesParams{UserID: userID, Now: timestamp(store.NotificationTime(now))})
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	var entries []store.NotificationDigestEntry
	for _, row := range rows {
		entries = append(entries, notificationDigestEntryFromDB(row))
	}
	return entries, nil
}

// MarkNotificationDigestEntriesDelivered implements store.NotificationStore
// with one conditional UPDATE ... RETURNING. Its predicate on the user, the
// requested IDs, and the undelivered state runs on the write path, so two
// overlapping callers receive disjoint IDs (component-operator-notifications
// invariant 9).
func (s *Store) MarkNotificationDigestEntriesDelivered(ctx context.Context, userID string, entryIDs []string, deliveredAt time.Time) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MarkNotificationDigestEntriesDelivered")
	if err := store.RequireNotificationUser(userID); err != nil {
		return nil, err
	}
	ids := store.NotificationDigestEntryIDs(entryIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	marked, err := s.queries.MarkNotificationDigestEntriesDelivered(ctx, db.MarkNotificationDigestEntriesDeliveredParams{
		UserID: userID, IDs: ids, DeliveredAt: timestamp(store.NotificationTime(deliveredAt)),
	})
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	slices.Sort(marked)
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
	rows, err := s.queries.ListNotificationRecipients(ctx, workspaceID)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	var recipients []store.NotificationRecipient
	for _, row := range rows {
		recipients = append(recipients, store.NotificationRecipient{UserID: row.UserID, Email: row.Email, Role: core.WorkspaceRole(row.Role)})
	}
	return recipients, nil
}

// GetTaskSubscription implements store.NotificationStore. A person with no
// row reads false and nothing is written.
func (s *Store) GetTaskSubscription(ctx context.Context, workspaceID, taskID, userID string) (store.TaskSubscription, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTaskSubscription")
	if err := store.RequireTaskSubscriptionKey(workspaceID, taskID, userID); err != nil {
		return store.TaskSubscription{}, false, err
	}
	row, err := s.queries.GetTaskSubscription(ctx, db.GetTaskSubscriptionParams{WorkspaceID: workspaceID, TaskID: taskID, UserID: userID})
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return store.TaskSubscription{}, false, nil
	}
	if err != nil {
		return store.TaskSubscription{}, false, translateBackendConflict(err)
	}
	return taskSubscriptionFromDB(row), true, nil
}

// ListTaskSubscriptions implements store.NotificationStore: every explicit
// row of one task, both states, ordered by user ID.
func (s *Store) ListTaskSubscriptions(ctx context.Context, workspaceID, taskID string) ([]store.TaskSubscription, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskSubscriptions")
	if err := store.RequireTaskSubscriptionTaskKey(workspaceID, taskID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListTaskSubscriptions(ctx, db.ListTaskSubscriptionsParams{WorkspaceID: workspaceID, TaskID: taskID})
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	var subscriptions []store.TaskSubscription
	for _, row := range rows {
		subscriptions = append(subscriptions, taskSubscriptionFromDB(row))
	}
	return subscriptions, nil
}

// SetTaskSubscription implements store.NotificationStore with one upsert.
func (s *Store) SetTaskSubscription(ctx context.Context, workspaceID, taskID, userID, state string, at time.Time) (store.TaskSubscription, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetTaskSubscription")
	prepared, err := store.PrepareTaskSubscription(workspaceID, taskID, userID, state, at)
	if err != nil {
		return store.TaskSubscription{}, err
	}
	row, err := s.queries.SetTaskSubscription(ctx, db.SetTaskSubscriptionParams{
		WorkspaceID: prepared.WorkspaceID, TaskID: prepared.TaskID, UserID: prepared.UserID,
		State: prepared.State, UpdatedAt: timestamp(prepared.UpdatedAt),
	})
	if err != nil {
		return store.TaskSubscription{}, translateBackendConflict(err)
	}
	return taskSubscriptionFromDB(row), nil
}

// EnsureTaskSubscription implements store.NotificationStore with one
// conditional upsert, so the check of an existing row and the write are one
// atomic statement.
func (s *Store) EnsureTaskSubscription(ctx context.Context, workspaceID, taskID, userID string, overrideUnsubscribed bool, at time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "EnsureTaskSubscription")
	prepared, err := store.PrepareTaskSubscription(workspaceID, taskID, userID, store.TaskSubscriptionSubscribed, at)
	if err != nil {
		return err
	}
	if err := s.queries.EnsureTaskSubscription(ctx, db.EnsureTaskSubscriptionParams{
		WorkspaceID: prepared.WorkspaceID, TaskID: prepared.TaskID, UserID: prepared.UserID,
		UpdatedAt: timestamp(prepared.UpdatedAt), OverrideUnsubscribed: overrideUnsubscribed,
	}); err != nil {
		return translateBackendConflict(err)
	}
	return nil
}

func taskSubscriptionFromDB(row db.TaskSubscription) store.TaskSubscription {
	return store.TaskSubscription{
		WorkspaceID: row.WorkspaceID, TaskID: row.TaskID, UserID: row.UserID,
		State: row.State, UpdatedAt: store.NotificationTime(row.UpdatedAt.Time),
	}
}

func notificationPreferencesFromDB(row db.UserNotificationPreference) (store.NotificationPreferences, error) {
	if row.Version == 0 {
		return store.NotificationPreferences{}, nil
	}
	categories, scopes, err := store.DecodeNotificationPreferenceColumns(store.NotificationPreferenceColumns{Categories: row.CategoriesJson, WorkspaceTaskScopes: row.WorkspaceTaskScopesJson})
	if err != nil {
		return store.NotificationPreferences{}, fmt.Errorf("read notification preferences: %w", err)
	}
	at := store.NotificationTime(row.UpdatedAt.Time)
	return store.NotificationPreferences{
		Version: row.Version, Categories: categories, DefaultTaskScope: row.DefaultTaskScope,
		DigestCadence: row.DigestCadence, DigestUTCHour: int(row.DigestUtcHour),
		WorkspaceTaskScopes: scopes, UpdatedAt: &at,
	}, nil
}

func notificationDigestEntryFromDB(row db.NotificationDigestEntry) store.NotificationDigestEntry {
	return store.NotificationDigestEntry{
		ID: row.ID, UserID: row.UserID, WorkspaceID: row.WorkspaceID, Category: row.Category,
		SourceEventKey: row.SourceEventKey, SubjectType: row.SubjectType, SubjectID: row.SubjectID,
		Title: row.Title, Summary: row.Summary, TargetPath: row.TargetPath,
		CreatedAt: store.NotificationTime(row.CreatedAt.Time), DeliverAfter: store.NotificationTime(row.DeliverAfter.Time),
		DeliveredAt: notificationTimestamp(row.DeliveredAt),
	}
}

func notificationTimestamp(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	at := store.NotificationTime(value.Time)
	return &at
}

var _ store.NotificationStoreInspector = (*Store)(nil)

// NotificationPreferencesRowExists implements store.NotificationStoreInspector.
func (s *Store) NotificationPreferencesRowExists(ctx context.Context, userID string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "NotificationPreferencesRowExists")
	exists, err := s.queries.NotificationPreferencesRowExists(ctx, userID)
	if err != nil {
		return false, translateBackendConflict(err)
	}
	return exists, nil
}

// NotificationDigestEntry implements store.NotificationStoreInspector.
func (s *Store) NotificationDigestEntry(ctx context.Context, userID, entryID string) (store.NotificationDigestEntry, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "NotificationDigestEntry")
	row, err := s.queries.GetNotificationDigestEntry(ctx, db.GetNotificationDigestEntryParams{UserID: userID, ID: entryID})
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return store.NotificationDigestEntry{}, false, nil
	}
	if err != nil {
		return store.NotificationDigestEntry{}, false, translateBackendConflict(err)
	}
	return notificationDigestEntryFromDB(row), true, nil
}

// errSubscriptionTransactionLost marks a subscription write whose savepoint
// could not be opened, rolled back, or released, so the transaction of the
// change it belongs to may be gone. The caller rolls that transaction back
// and runs the change again without subscriptions, so the subscription
// failure never fails the change (component-operator-notifications
// invariant 17; DEC-163(4)).
var errSubscriptionTransactionLost = errors.New("a task subscription write ended its transaction")

// subscriptionLockTimeout bounds every lock wait of one automatic
// subscription attempt inside a change's transaction. It is set with SET
// LOCAL inside the attempt's savepoint and restored before the savepoint is
// released.
const subscriptionLockTimeout = "2s"

// recordTaskSubscriptionsTx records the automatic task subscriptions of a
// change inside that change's transaction, so every attempt finishes or logs
// its failure before the change and the work it enqueues become visible
// (component-operator-notifications invariant 17). Each attempt is advisory
// (invariant 11; DEC-163(4)) and runs under its own savepoint with a finite
// lock_timeout.
//
// Participation and creation never change an existing row: the attempt reads
// the key without a lock, skips an existing row, subscribed or unsubscribed,
// and inserts only a missing row with ON CONFLICT DO NOTHING, so a row a
// concurrent writer inserted first keeps its state. Assignment keeps its
// override upsert. A failed attempt, a lock timeout included, rolls back its
// savepoint alone, is logged, and leaves the change to commit. A savepoint
// that cannot be opened, rolled back, or released means the transaction may
// be gone: the writer logs it and returns errSubscriptionTransactionLost, and
// the caller runs the change again without subscriptions.
func recordTaskSubscriptionsTx(ctx context.Context, tx pgx.Tx, writes []store.TaskSubscriptionWrite, at time.Time) error {
	for _, write := range writes {
		if err := recordTaskSubscriptionTx(ctx, tx, write, at); err != nil {
			return err
		}
	}
	return nil
}

func recordTaskSubscriptionTx(ctx context.Context, tx pgx.Tx, write store.TaskSubscriptionWrite, at time.Time) error {
	prepared, err := store.PrepareTaskSubscription(write.WorkspaceID, write.TaskID, write.UserID, store.TaskSubscriptionSubscribed, at)
	if err == nil {
		err = store.TaskStartOverFault(ctx, store.TaskStartOverSubscriptionStep)
	}
	if err != nil {
		log.Printf(store.StartOverSubscriptionLog, write.WorkspaceID, write.TaskID, translateBackendConflict(err).Error())
		return nil
	}
	lost := func(err error) error {
		log.Printf(store.StartOverSubscriptionLog, write.WorkspaceID, write.TaskID, translateBackendConflict(err).Error())
		return errSubscriptionTransactionLost
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return lost(err)
	}
	var previousTimeout string
	attemptErr := sp.QueryRow(ctx, `SELECT current_setting('lock_timeout')`).Scan(&previousTimeout)
	if attemptErr == nil {
		_, attemptErr = sp.Exec(ctx, `SET LOCAL lock_timeout = '`+subscriptionLockTimeout+`'`)
	}
	if attemptErr == nil {
		attemptErr = writeTaskSubscriptionTx(ctx, sp, write, prepared)
	}
	if attemptErr == nil {
		// The finite timeout covers this attempt only.
		_, attemptErr = sp.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, previousTimeout)
	}
	if attemptErr != nil {
		if rollbackErr := sp.Rollback(ctx); rollbackErr != nil {
			return lost(rollbackErr)
		}
		log.Printf(store.StartOverSubscriptionLog, write.WorkspaceID, write.TaskID, translateBackendConflict(attemptErr).Error())
		return nil
	}
	if err := sp.Commit(ctx); err != nil {
		return lost(err)
	}
	return nil
}

// writeTaskSubscriptionTx runs one attempt inside its savepoint. Assignment
// upserts with override. Participation and creation read the key without a
// lock, leave an existing row as it is, and insert only a missing row.
func writeTaskSubscriptionTx(ctx context.Context, sp pgx.Tx, write store.TaskSubscriptionWrite, prepared store.TaskSubscription) error {
	if write.Override {
		return db.New(sp).EnsureTaskSubscription(ctx, db.EnsureTaskSubscriptionParams{
			WorkspaceID: prepared.WorkspaceID, TaskID: prepared.TaskID, UserID: prepared.UserID,
			UpdatedAt: timestamp(prepared.UpdatedAt), OverrideUnsubscribed: true,
		})
	}
	var state string
	err := sp.QueryRow(ctx, `SELECT state FROM task_subscriptions WHERE workspace_id=$1 AND task_id=$2 AND user_id=$3`,
		prepared.WorkspaceID, prepared.TaskID, prepared.UserID).Scan(&state)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := store.TaskStartOverFault(ctx, store.TaskStartOverSubscriptionInsertStep); err != nil {
		return err
	}
	_, err = sp.Exec(ctx, `INSERT INTO task_subscriptions (workspace_id, task_id, user_id, state, updated_at)
VALUES ($1, $2, $3, 'subscribed', $4) ON CONFLICT (workspace_id, task_id, user_id) DO NOTHING`,
		prepared.WorkspaceID, prepared.TaskID, prepared.UserID, timestamp(prepared.UpdatedAt))
	return err
}

// logSkippedTaskSubscriptions logs each automatic subscription that a change
// run again after errSubscriptionTransactionLost does not record.
func logSkippedTaskSubscriptions(writes []store.TaskSubscriptionWrite) {
	for _, write := range writes {
		log.Printf(store.StartOverSubscriptionLog, write.WorkspaceID, write.TaskID, errSubscriptionTransactionLost.Error())
	}
}
