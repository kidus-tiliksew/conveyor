package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// ErrVersionConflict reports that a notification preference write named a
// version other than the stored one. The write changed nothing
// (req-operator-notifications AC-1.4; component-operator-notifications
// invariant 3).
var ErrVersionConflict = errors.New("notification preferences version conflict")

// NotificationCategories lists the six notification categories in the order
// every surface shows them, Forum last (req-operator-notifications AC-1.1;
// component-operator-notifications v5, Public surfaces; DEC-171(1)).
var NotificationCategories = []string{"approvals", "failures", "proposals", "feedback", "completions", "forum"}

// MaxNotificationSourceEventKeyBytes bounds a digest entry's source event key.
// SingleStore keeps the key in a VARCHAR(512) column of its unique key, and
// every backend applies the same bound.
const MaxNotificationSourceEventKeyBytes = 512

// maxNotificationDigestEntryIDBytes bounds a digest entry ID to SingleStore's
// VARCHAR(64) id column.
const maxNotificationDigestEntryIDBytes = 64

// NotificationStore keeps each person's one global notification preference
// set and that person's digest entries (component-operator-notifications,
// Public surfaces; DEC-159(1), (2)).
//
// GetNotificationPreferences returns the zero-value set, version 0, when the
// person never saved one, and writes nothing. PutNotificationPreferences
// replaces the whole set only when expectedVersion is the stored version, 0
// before the first save. It returns ErrVersionConflict and changes nothing
// otherwise, and a successful write advances the version by exactly one
// (invariant 3).
//
// InsertNotificationDigestEntry records one pending entry and reports false
// when the person already holds an entry with the same source event key
// (invariant 8). That duplicate answers false with no write whatever ID the
// call names, the ID of another person's entry included, because only a
// primary-key collision for a different source is an error. An
// ID that another person's entry, or another source of the same person,
// already holds is an error for a new source. ListDueNotificationDigestEntries returns one person's
// undelivered entries whose deliver_after is at or before now, across every
// workspace, ordered by deliver_after and then ID. MarkNotificationDigestEntriesDelivered
// marks only the named entries of that person that are still undelivered and
// returns the IDs this call marked, so two overlapping callers receive
// disjoint IDs (invariant 9). A requested ID matches only a stored ID with
// exactly the same bytes, on every backend.
//
// ListNotificationRecipients lists a workspace's active members with user ID,
// email, and role for notification routing only. It takes no requesting
// person and serves no REST route (invariant 14).
//
// The four task subscription methods keep each person's explicit
// subscription state on one task (component-operator-notifications, Public
// surfaces: task_subscriptions; req-operator-notifications AC-5.1;
// DEC-163(5)). GetTaskSubscription reports false, with no write, when the
// person holds no row. ListTaskSubscriptions returns every explicit row of
// one task, both states, ordered by user ID. SetTaskSubscription records an
// explicit state, replacing an earlier one. EnsureTaskSubscription records
// subscribed when the person holds no row. With overrideUnsubscribed true it
// also turns an unsubscribed row into subscribed. With overrideUnsubscribed
// false it leaves an unsubscribed row as it is. A subscribed row is never
// changed, so its update time stays. Each Set and Ensure is one atomic
// statement, so concurrent callers never make two rows for one key.
type NotificationStore interface {
	GetNotificationPreferences(ctx context.Context, userID string) (NotificationPreferences, error)
	PutNotificationPreferences(ctx context.Context, userID string, expectedVersion int64, prefs NotificationPreferences) (NotificationPreferences, error)
	InsertNotificationDigestEntry(ctx context.Context, entry NotificationDigestEntry) (inserted bool, err error)
	ListDueNotificationDigestEntries(ctx context.Context, userID string, now time.Time) ([]NotificationDigestEntry, error)
	MarkNotificationDigestEntriesDelivered(ctx context.Context, userID string, entryIDs []string, deliveredAt time.Time) (markedIDs []string, err error)
	ListNotificationRecipients(ctx context.Context, workspaceID string) ([]NotificationRecipient, error)
	GetTaskSubscription(ctx context.Context, workspaceID, taskID, userID string) (TaskSubscription, bool, error)
	ListTaskSubscriptions(ctx context.Context, workspaceID, taskID string) ([]TaskSubscription, error)
	SetTaskSubscription(ctx context.Context, workspaceID, taskID, userID, state string, at time.Time) (TaskSubscription, error)
	EnsureTaskSubscription(ctx context.Context, workspaceID, taskID, userID string, overrideUnsubscribed bool, at time.Time) error
}

// The two explicit task subscription states (component-operator-notifications,
// Public surfaces; req-operator-notifications AC-5.1).
const (
	TaskSubscriptionSubscribed   = "subscribed"
	TaskSubscriptionUnsubscribed = "unsubscribed"
)

// maxTaskSubscriptionKeyBytes bounds each key of a task subscription to
// SingleStore's VARCHAR(255) key columns. Every backend applies it.
const maxTaskSubscriptionKeyBytes = 255

// TaskSubscription is one person's explicit subscription state on one task
// (component-operator-notifications, Public surfaces).
type TaskSubscription struct {
	WorkspaceID string
	TaskID      string
	UserID      string
	State       string
	UpdatedAt   time.Time
}

// RequireTaskSubscriptionKey refuses a workspace, task, or user ID that no
// stored row can hold the same way on every backend: a blank ID, an ID with
// surrounding white space, which SingleStore's binary collation would match
// with its trailing space removed, an ID with a NUL character, which
// PostgreSQL text cannot hold, and an ID over the key length bound.
func RequireTaskSubscriptionKey(workspaceID, taskID, userID string) error {
	if err := RequireTaskSubscriptionTaskKey(workspaceID, taskID); err != nil {
		return err
	}
	return requireTaskSubscriptionID("user", userID)
}

// RequireTaskSubscriptionTaskKey applies the rule of
// RequireTaskSubscriptionKey to the workspace and task of a read that names
// no person.
func RequireTaskSubscriptionTaskKey(workspaceID, taskID string) error {
	if err := requireTaskSubscriptionID("workspace", workspaceID); err != nil {
		return err
	}
	return requireTaskSubscriptionID("task", taskID)
}

func requireTaskSubscriptionID(name, value string) error {
	if value == "" || value != strings.TrimSpace(value) || strings.ContainsRune(value, 0) || len(value) > maxTaskSubscriptionKeyBytes {
		return Refusef("a task subscription %s ID must be 1 to %d bytes with no surrounding space or NUL character", name, maxTaskSubscriptionKeyBytes)
	}
	return nil
}

// PrepareTaskSubscription checks a Set call and returns the row every
// backend stores: the closed state and the time in UTC at microsecond
// precision.
func PrepareTaskSubscription(workspaceID, taskID, userID, state string, at time.Time) (TaskSubscription, error) {
	if err := RequireTaskSubscriptionKey(workspaceID, taskID, userID); err != nil {
		return TaskSubscription{}, err
	}
	if state != TaskSubscriptionSubscribed && state != TaskSubscriptionUnsubscribed {
		return TaskSubscription{}, Refusef("a task subscription state must be subscribed or unsubscribed")
	}
	if at.IsZero() {
		return TaskSubscription{}, Refusef("a task subscription requires its update time")
	}
	return TaskSubscription{WorkspaceID: workspaceID, TaskID: taskID, UserID: userID, State: state, UpdatedAt: NotificationTime(at)}, nil
}

// NotificationStoreInspector reads notification rows exactly as stored. It
// is not part of NotificationStore or Backend, no route serves it, and
// notification routing never calls it. The shared conformance suite uses it
// to prove what the contract's reads cannot show: that a read or a refused
// write leaves no preference row, and that a second mark keeps the first
// delivery time (component-operator-notifications invariants 3 and 9).
//
// NotificationPreferencesRowExists reports whether the person has a stored
// row of any version, the transient version-0 row included.
// NotificationDigestEntry returns the person's entry with exactly that ID,
// delivered or not.
type NotificationStoreInspector interface {
	NotificationPreferencesRowExists(ctx context.Context, userID string) (bool, error)
	NotificationDigestEntry(ctx context.Context, userID, entryID string) (NotificationDigestEntry, bool, error)
}

// NotificationRecipient is one active member of a workspace as notification
// routing reads it (component-operator-notifications invariant 14).
type NotificationRecipient struct {
	UserID string
	Email  string
	Role   core.WorkspaceRole
}

// NotificationPreferences is one person's whole preference set. Version 0
// with a nil UpdatedAt means the person never saved a set. Categories maps
// each category to its delivery mode, and WorkspaceTaskScopes maps a
// workspace ID to its task scope override (req-operator-notifications
// AC-1.1). Only the store sets Version and UpdatedAt.
type NotificationPreferences struct {
	Version             int64
	Categories          map[string]string
	DefaultTaskScope    string
	DigestCadence       string
	DigestUTCHour       int
	WorkspaceTaskScopes map[string]string
	UpdatedAt           *time.Time
}

// NotificationDigestEntry is one pending or delivered digest item
// (component-operator-notifications, Public surfaces).
type NotificationDigestEntry struct {
	ID, UserID, WorkspaceID, Category, SourceEventKey  string
	SubjectType, SubjectID, Title, Summary, TargetPath string
	CreatedAt, DeliverAfter                            time.Time
	DeliveredAt                                        *time.Time
}

// NotificationTime is the time every backend records: UTC at the microsecond
// precision both durable backends keep.
func NotificationTime(at time.Time) time.Time {
	return at.UTC().Truncate(time.Microsecond)
}

// CloneNotificationPreferences returns a deep copy, so a caller's later edits
// never reach a stored set.
func CloneNotificationPreferences(prefs NotificationPreferences) NotificationPreferences {
	cloned := prefs
	cloned.Categories = cloneNotificationMap(prefs.Categories)
	cloned.WorkspaceTaskScopes = cloneNotificationMap(prefs.WorkspaceTaskScopes)
	if prefs.UpdatedAt != nil {
		at := *prefs.UpdatedAt
		cloned.UpdatedAt = &at
	}
	return cloned
}

// CloneNotificationDigestEntry returns a copy that shares no pointer with
// entry.
func CloneNotificationDigestEntry(entry NotificationDigestEntry) NotificationDigestEntry {
	cloned := entry
	if entry.DeliveredAt != nil {
		at := *entry.DeliveredAt
		cloned.DeliveredAt = &at
	}
	return cloned
}

func cloneNotificationMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	cloned := make(map[string]string, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

// NotificationPreferenceColumns is the stored form of a set's two JSON
// columns. The durable backends share it so every backend stores the same
// bytes.
type NotificationPreferenceColumns struct {
	Categories, WorkspaceTaskScopes string
}

// EncodeNotificationPreferenceColumns encodes the category modes and the
// workspace task scope overrides. A nil map is stored as an empty object.
func EncodeNotificationPreferenceColumns(prefs NotificationPreferences) (NotificationPreferenceColumns, error) {
	encode := func(values map[string]string) (string, error) {
		if values == nil {
			values = map[string]string{}
		}
		raw, err := json.Marshal(values)
		return string(raw), err
	}
	categories, err := encode(prefs.Categories)
	if err != nil {
		return NotificationPreferenceColumns{}, fmt.Errorf("encode notification categories: %w", err)
	}
	scopes, err := encode(prefs.WorkspaceTaskScopes)
	if err != nil {
		return NotificationPreferenceColumns{}, fmt.Errorf("encode notification workspace task scopes: %w", err)
	}
	return NotificationPreferenceColumns{Categories: categories, WorkspaceTaskScopes: scopes}, nil
}

// DecodeNotificationPreferenceColumns decodes the stored columns into fresh
// maps. An empty object decodes to an empty, non-nil map.
func DecodeNotificationPreferenceColumns(columns NotificationPreferenceColumns) (categories, scopes map[string]string, err error) {
	categories = map[string]string{}
	scopes = map[string]string{}
	if err := json.Unmarshal([]byte(columns.Categories), &categories); err != nil {
		return nil, nil, errors.New("decode notification categories: stored value is not a JSON object of text")
	}
	if err := json.Unmarshal([]byte(columns.WorkspaceTaskScopes), &scopes); err != nil {
		return nil, nil, errors.New("decode notification workspace task scopes: stored value is not a JSON object of text")
	}
	if categories == nil {
		categories = map[string]string{}
	}
	if scopes == nil {
		scopes = map[string]string{}
	}
	return categories, scopes, nil
}

// SavedNotificationPreferences builds the committed set every backend returns
// after a successful write: prefs at version with fresh maps and updatedAt.
func SavedNotificationPreferences(prefs NotificationPreferences, version int64, updatedAt time.Time) (NotificationPreferences, error) {
	columns, err := EncodeNotificationPreferenceColumns(prefs)
	if err != nil {
		return NotificationPreferences{}, err
	}
	categories, scopes, err := DecodeNotificationPreferenceColumns(columns)
	if err != nil {
		return NotificationPreferences{}, err
	}
	at := NotificationTime(updatedAt)
	return NotificationPreferences{
		Version: version, Categories: categories, DefaultTaskScope: prefs.DefaultTaskScope,
		DigestCadence: prefs.DigestCadence, DigestUTCHour: prefs.DigestUTCHour,
		WorkspaceTaskScopes: scopes, UpdatedAt: &at,
	}, nil
}

// RequireNotificationUser refuses a blank user ID before any store access.
func RequireNotificationUser(userID string) error {
	if strings.TrimSpace(userID) == "" {
		return Refusef("notification preferences and digest entries require a user")
	}
	return nil
}

// RequireNotificationVersion refuses a negative expected version.
func RequireNotificationVersion(expectedVersion int64) error {
	if expectedVersion < 0 {
		return Refusef("the expected notification preferences version must be 0 or more")
	}
	return nil
}

// PrepareNotificationDigestEntry checks a new entry and returns the form every
// backend stores: an entry ID from the store's random generator when the
// caller named none, and UTC times at microsecond precision. A new entry is
// always pending. The source event key is compared exactly, so a key with
// surrounding white space or a control character is refused rather than
// left to a collation.
func PrepareNotificationDigestEntry(entry NotificationDigestEntry) (NotificationDigestEntry, error) {
	if err := RequireNotificationUser(entry.UserID); err != nil {
		return NotificationDigestEntry{}, err
	}
	if strings.TrimSpace(entry.WorkspaceID) == "" {
		return NotificationDigestEntry{}, Refusef("a digest entry requires a workspace")
	}
	if !slices.Contains(NotificationCategories, entry.Category) {
		return NotificationDigestEntry{}, Refusef("a digest entry category must be one of approvals, failures, proposals, feedback, completions, or forum")
	}
	key := entry.SourceEventKey
	if key == "" || key != strings.TrimSpace(key) || len(key) > MaxNotificationSourceEventKeyBytes || strings.ContainsFunc(key, unicode.IsControl) {
		return NotificationDigestEntry{}, Refusef("a digest entry source event key must be 1 to %d bytes with no surrounding space or control character", MaxNotificationSourceEventKeyBytes)
	}
	if entry.CreatedAt.IsZero() || entry.DeliverAfter.IsZero() {
		return NotificationDigestEntry{}, Refusef("a digest entry requires its created and deliver-after times")
	}
	if entry.DeliveredAt != nil {
		return NotificationDigestEntry{}, Refusef("a new digest entry must not be delivered")
	}
	if entry.ID == "" {
		id, err := randomIdentityID("ndg", 12)
		if err != nil {
			return NotificationDigestEntry{}, err
		}
		entry.ID = id
	}
	if entry.ID != strings.TrimSpace(entry.ID) || len(entry.ID) > maxNotificationDigestEntryIDBytes || strings.ContainsRune(entry.ID, 0) {
		return NotificationDigestEntry{}, Refusef("a digest entry ID must be at most %d bytes with no surrounding space or NUL character", maxNotificationDigestEntryIDBytes)
	}
	entry.CreatedAt = NotificationTime(entry.CreatedAt)
	entry.DeliverAfter = NotificationTime(entry.DeliverAfter)
	return entry, nil
}

// NotificationDigestEntryIDs returns the distinct non-empty IDs in sorted
// order, the order the durable backends update them in.
//
// It drops every ID that no stored entry can hold under the insert rule of
// PrepareNotificationDigestEntry: an empty ID, an ID with surrounding white
// space, an ID over the length bound, and an ID with a NUL character,
// which PostgreSQL text cannot hold and which would fail the whole batch
// there. SingleStore's binary collation ignores trailing spaces when it
// compares, so without this filter a padded ID would mark the stored entry
// there and nowhere else.
func NotificationDigestEntryIDs(entryIDs []string) []string {
	ids := make([]string, 0, len(entryIDs))
	for _, id := range entryIDs {
		if id != "" && id == strings.TrimSpace(id) && len(id) <= maxNotificationDigestEntryIDBytes && !strings.ContainsRune(id, 0) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}
