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

var _ store.CompanionStore = (*Store)(nil)

// companionMigrationVersion is migration 0063. Its Go step adds the claim
// attribution columns of a Companion claim (component-companions).
const companionMigrationVersion = 63

var companionClaimColumns = []nullableColumn{
	{"work_orders", "companion_id", "VARCHAR(128) NULL"},
	{"work_orders", "owner_user_id", "VARCHAR(255) NULL"},
	{"work_orders", "agent_handle", "VARCHAR(40) NULL"},
}

// Every Companion write runs in one transaction that locks the workspace's
// companion_workspace_state row before any Companion row. A revoke, and an
// update that can remove claim_work, first take the task-operation locks and
// then the rows of the tasks assigned to the connection, as the assignment
// cascade below describes. All Companion rows of a workspace
// share its partition, so the lock serializes name, roster, revocation, and
// cursor writes, and a refusal rolls the whole transaction back with no
// savepoint and no compensating write (component-companions;
// component-persistence invariant 8).

const companionConnectionColumns = `workspace_id, id, name, owner_user_id, token_salt, token_hash, webhook_secret_ciphertext,
webhook_url, capabilities, allowed_stages, subscribed_event_types, last_delivery_http_status, last_delivery_error_class,
last_delivery_at, last_delivery_id, revoked_at, created_at, updated_at`

const companionNameKey = "companion_connections_workspace_name_key"

const companionTxAttempts = 3

// companionTx runs fn in one transaction with the workspace in the context
// and retries the whole transaction after a deadlock or lock-wait refusal.
func (s *Store) companionTx(ctx context.Context, workspaceID string, fn func(context.Context, *sql.Tx) error) error {
	ctx = store.WithWorkspace(ctx, workspaceID)
	var err error
	for range companionTxAttempts {
		err = s.withTx(ctx, func(tx *sql.Tx) error { return fn(ctx, tx) })
		if !errors.Is(err, store.ErrRetryable) {
			return err
		}
	}
	return err
}

func lockCompanionWorkspaceTx(ctx context.Context, tx *sql.Tx, workspaceID string) (int64, error) {
	if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO companion_workspace_state (workspace_id, event_seq, mutation_revision) VALUES (?, 0, 0)`, workspaceID); err != nil {
		return 0, err
	}
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT event_seq FROM companion_workspace_state WHERE workspace_id=? FOR UPDATE`, workspaceID).Scan(&seq)
	return seq, err
}

// The assignment cascade (component-companions invariant 10;
// req-companion-connections AC-1.5; req-task-lifecycle-and-queue AC-2.7,
// AC-2.8). A revoke, and an update whose capability list leaves out
// claim_work, lock in this order on each companionTx attempt:
//
//  1. A plain discovery read of the tasks assigned to the connection, every
//     state included, ordered child first and then by ID as crate locking
//     orders them (store.ChildFirstOrder).
//  2. The task-operation lock O of every candidate in that order, the lock
//     taskTx takes, then each candidate task row T FOR UPDATE that still
//     names the connection.
//  3. The Companion workspace row W and the connection row C, as every
//     Companion write takes them.
//
// This is the one Companion write that takes O and T before W. Assignment
// (O, T, W, C), the member claim (O, T, then W and C for a connection
// assignee), the Companion claim and renewal (O, W, C, owner rows, then T at
// the final recheck) all take O first, so a path on a candidate task waits
// for O before it holds T, W, or C, and the cascade never waits for a task
// lock while it holds W or C. The task-operation lock is the conveyor_locks
// row, not the task row: taking O alone proves no visibility. Tasks, W, and
// C share the workspace_id shard key, so under W and C a fresh read of that
// partition compares the matches with the locked set. A match that appeared
// after discovery, an assignment that committed before W was granted, rolls
// the attempt back with store.ErrRetryable, and companionTx discovers again
// within its three attempts. A later assignment waits for W and then sees
// the revocation or the lost capability. Only locked IDs are cleared, so a
// reassignment away from the connection keeps its new assignee
// (component-persistence invariants 5, 7, and 8; component-task-lifecycle
// invariant 8).

// lockCompanionCascadeCandidatesTx discovers the tasks of workspaceID
// assigned to companionID, takes their task-operation locks and then their
// rows in child-first order, and returns the IDs whose locked row still
// names the connection, in lock order. It takes no Companion lock.
func (s *Store) lockCompanionCascadeCandidatesTx(ctx context.Context, tx *sql.Tx, workspaceID, companionID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(parent_task_id, '') FROM tasks WHERE workspace_id=? AND assignee_companion_id=?`, workspaceID, companionID)
	if err != nil {
		return nil, err
	}
	var ids []string
	parentOf := map[string]string{}
	for rows.Next() {
		var id, parent string
		if err := rows.Scan(&id, &parent); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
		parentOf[id] = parent
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	// Ancestors give depth only; they are not candidates.
	if err := loadTaskAncestorsTx(ctx, tx, workspaceID, parentOf); err != nil {
		return nil, err
	}
	order := store.ChildFirstOrder(ids, parentOf)
	if err := store.RunCompanionClaimTestHook(ctx, store.CompanionHookCascadeDiscovered); err != nil {
		return nil, err
	}
	for _, id := range order {
		if err := s.lockTaskOperation(ctx, tx, workspaceID, id); err != nil {
			return nil, err
		}
	}
	locked := make([]string, 0, len(order))
	for _, id := range order {
		var found string
		err := tx.QueryRowContext(ctx, `SELECT id FROM tasks WHERE workspace_id=? AND id=? AND assignee_companion_id=? FOR UPDATE`, workspaceID, id, companionID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			// Reassigned or cleared after discovery: not a match.
			continue
		}
		if err != nil {
			return nil, err
		}
		locked = append(locked, id)
	}
	if err := store.RunCompanionClaimTestHook(ctx, store.CompanionHookCascadeCandidatesLocked); err != nil {
		return nil, err
	}
	return locked, nil
}

// recheckCompanionCascadeTx reads every task that names companionID again,
// under W and C, and returns store.ErrRetryable when one is not in locked.
func recheckCompanionCascadeTx(ctx context.Context, tx *sql.Tx, workspaceID, companionID string, locked []string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM tasks WHERE workspace_id=? AND assignee_companion_id=?`, workspaceID, companionID)
	if err != nil {
		return err
	}
	held := make(map[string]bool, len(locked))
	for _, id := range locked {
		held[id] = true
	}
	grew := false
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if !held[id] {
			grew = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if grew {
		if err := store.RunCompanionClaimTestHook(ctx, store.CompanionHookCascadeRestart); err != nil {
			return err
		}
		return fmt.Errorf("companion assignment cascade: a task was assigned to the connection after discovery: %w", store.ErrRetryable)
	}
	return store.RunCompanionClaimTestHook(ctx, store.CompanionHookCascadeLocked)
}

// clearCompanionAssignmentsTx clears the locked assignments to companionID
// in task ID order and appends one task.assignee.cleared per task with the
// connection's name at the clear. Each update is conditional on the locked
// row still naming the connection and must change exactly that row.
func clearCompanionAssignmentsTx(ctx context.Context, tx *sql.Tx, workspaceID, companionID, name string, locked []string) error {
	ids := slices.Clone(locked)
	slices.Sort(ids)
	for _, id := range ids {
		result, err := activityExec(ctx, tx, workspaceID, "UPDATE tasks SET assignee_companion_id=NULL WHERE workspace_id=? AND id=? AND assignee_companion_id=?", workspaceID, id, companionID)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return fmt.Errorf("companion assignment cascade changed %d rows of locked task %s", affected, id)
		}
		if err := taskEvent(ctx, tx, core.Event{TaskID: id, Kind: store.TaskAssigneeClearedEvent, Payload: core.JSONPayload(store.CompanionAssigneeClearedPayload(companionID, name))}); err != nil {
			return err
		}
	}
	return nil
}

func bumpCompanionRevisionTx(ctx context.Context, tx *sql.Tx, workspaceID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE companion_workspace_state SET mutation_revision=mutation_revision+1 WHERE workspace_id=?`, workspaceID)
	return err
}

// companionOwnerStateSQL reads no role in an archived workspace, where a role
// grants nothing.
const companionOwnerStateSQL = `SELECT u.status, CASE WHEN w.archived=FALSE THEN b.role END FROM users u
LEFT JOIN workspace_role_bindings b ON b.user_id=u.id AND b.workspace_id=?
LEFT JOIN workspaces w ON w.id=b.workspace_id
WHERE u.id=?`

func companionOwnerResult(row interface{ Scan(...any) error }) (bool, error) {
	var status string
	var role sql.NullString
	err := row.Scan(&status, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return store.CompanionOwnerEligible(status, core.WorkspaceRole(role.String), role.Valid), nil
}

// companionOwnerEligibleTx reads the live owner rule: an active account that holds the operator role in the workspace
// (component-companions invariant 3).
func companionOwnerEligibleTx(ctx context.Context, tx *sql.Tx, workspaceID, userID string) (bool, error) {
	return companionOwnerResult(tx.QueryRowContext(ctx, companionOwnerStateSQL, workspaceID, userID))
}

func scanCompanionRecord(row interface{ Scan(...any) error }, extra ...any) (store.CompanionConnectionRecord, error) {
	var record store.CompanionConnectionRecord
	var webhookURL, errorClass, deliveryID sql.NullString
	var httpStatus sql.NullInt64
	var deliveryAt, revokedAt sql.NullTime
	var capabilities, stages, eventTypes []byte
	err := row.Scan(append([]any{&record.WorkspaceID, &record.ID, &record.Name, &record.OwnerUserID, &record.TokenSalt, &record.TokenHash, &record.WebhookSecretCiphertext,
		&webhookURL, &capabilities, &stages, &eventTypes, &httpStatus, &errorClass,
		&deliveryAt, &deliveryID, &revokedAt, &record.CreatedAt, &record.UpdatedAt}, extra...)...)
	if err != nil {
		return store.CompanionConnectionRecord{}, err
	}
	if record.Capabilities, err = store.DecodeCompanionList(capabilities, store.CompanionCapabilityAdmitted); err != nil {
		return store.CompanionConnectionRecord{}, err
	}
	if record.AllowedStages, err = store.DecodeCompanionList(stages, store.CompanionStageAdmitted); err != nil {
		return store.CompanionConnectionRecord{}, err
	}
	if record.SubscribedEventTypes, err = store.DecodeCompanionList(eventTypes, store.CompanionEventTypeAdmitted); err != nil {
		return store.CompanionConnectionRecord{}, err
	}
	record.WebhookURL = webhookURL.String
	record.WebhookConfigured = webhookURL.Valid && len(record.WebhookSecretCiphertext) > 0
	if deliveryAt.Valid {
		record.LastDelivery = &store.CompanionDeliveryStatus{HTTPStatus: int(httpStatus.Int64), ErrorClass: errorClass.String, At: deliveryAt.Time.UTC(), DeliveryID: deliveryID.String}
	}
	if revokedAt.Valid {
		at := revokedAt.Time.UTC()
		record.RevokedAt = &at
	}
	record.CreatedAt, record.UpdatedAt = record.CreatedAt.UTC(), record.UpdatedAt.UTC()
	record.RosterHandles = []string{}
	return record, nil
}

// companionOwnerSelect reads each connection with its owner's live account
// status and workspace role in the same statement, so the active check and
// the owner check see one snapshot. The role is NULL in an archived workspace.
const companionOwnerSelect = `SELECT c.workspace_id, c.id, c.name, c.owner_user_id, c.token_salt, c.token_hash, c.webhook_secret_ciphertext,
c.webhook_url, c.capabilities, c.allowed_stages, c.subscribed_event_types, c.last_delivery_http_status, c.last_delivery_error_class,
c.last_delivery_at, c.last_delivery_id, c.revoked_at, c.created_at, c.updated_at, u.status, CASE WHEN w.archived=FALSE THEN b.role END
FROM companion_connections c
LEFT JOIN users u ON u.id=c.owner_user_id
LEFT JOIN workspace_role_bindings b ON b.user_id=c.owner_user_id AND b.workspace_id=c.workspace_id
LEFT JOIN workspaces w ON w.id=c.workspace_id`

// companionOwnedRecord is a connection read with its owner's live state in
// the same statement.
type companionOwnedRecord struct {
	store.CompanionConnectionRecord
	ownerEligible bool
}

func scanCompanionOwnedRecord(row interface{ Scan(...any) error }) (companionOwnedRecord, error) {
	var status, role sql.NullString
	record, err := scanCompanionRecord(row, &status, &role)
	if err != nil {
		return companionOwnedRecord{}, err
	}
	return companionOwnedRecord{record, status.Valid && store.CompanionOwnerEligible(status.String, core.WorkspaceRole(role.String), role.Valid)}, nil
}

func (s *Store) companionOwnedRecords(ctx context.Context, query string, args ...any) ([]companionOwnedRecord, error) {
	rows, err := backendRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	return collectCompanionOwnedRecords(rows)
}

func companionOwnedRecordsTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]companionOwnedRecord, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return collectCompanionOwnedRecords(rows)
}

func collectCompanionOwnedRecords(rows companionRows) ([]companionOwnedRecord, error) {
	defer rows.Close()
	records := []companionOwnedRecord{}
	for rows.Next() {
		record, err := scanCompanionOwnedRecord(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

type companionRows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}

func collectCompanionRecords(rows companionRows) ([]store.CompanionConnectionRecord, error) {
	defer rows.Close()
	records := []store.CompanionConnectionRecord{}
	for rows.Next() {
		record, err := scanCompanionRecord(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *Store) companionRecords(ctx context.Context, query string, args ...any) ([]store.CompanionConnectionRecord, error) {
	rows, err := backendRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	return collectCompanionRecords(rows)
}

func collectCompanionHandles(rows companionRows) (map[string][]string, error) {
	defer rows.Close()
	handles := map[string][]string{}
	for rows.Next() {
		var holder, handle string
		if err := rows.Scan(&holder, &handle); err != nil {
			return nil, err
		}
		handles[holder] = append(handles[holder], handle)
	}
	return handles, rows.Err()
}

const (
	companionHandlesSQL    = `SELECT companion_id, handle FROM companion_active_handles WHERE workspace_id=? ORDER BY handle`
	companionHandlesForSQL = `SELECT companion_id, handle FROM companion_active_handles WHERE workspace_id=? AND companion_id=? ORDER BY handle`
)

// companionHandles reads the active handle claims of the workspace, or of
// one connection, keyed by connection ID.
func (s *Store) companionHandles(ctx context.Context, workspaceID, companionID string) (map[string][]string, error) {
	var rows *documentResultSet
	var err error
	if companionID == "" {
		rows, err = backendRows(ctx, s.db, companionHandlesSQL, workspaceID)
	} else {
		rows, err = backendRows(ctx, s.db, companionHandlesForSQL, workspaceID, companionID)
	}
	if err != nil {
		return nil, err
	}
	return collectCompanionHandles(rows)
}

func companionHandlesTx(ctx context.Context, tx *sql.Tx, workspaceID, companionID string) (map[string][]string, error) {
	rows, err := tx.QueryContext(ctx, companionHandlesForSQL, workspaceID, companionID)
	if err != nil {
		return nil, err
	}
	return collectCompanionHandles(rows)
}

func companionSummary(record store.CompanionConnectionRecord, handles map[string][]string) store.CompanionConnection {
	summary := store.CloneCompanionConnection(record.CompanionConnection)
	summary.RosterHandles = []string{}
	if summary.Active() {
		summary.RosterHandles = slices.Clone(handles[record.ID])
		if summary.RosterHandles == nil {
			summary.RosterHandles = []string{}
		}
	}
	return summary
}

func companionSummaryTx(ctx context.Context, tx *sql.Tx, record store.CompanionConnectionRecord) (store.CompanionConnection, error) {
	handles, err := companionHandlesTx(ctx, tx, record.WorkspaceID, record.ID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	return companionSummary(record, handles), nil
}

func lockedCompanionRecordTx(ctx context.Context, tx *sql.Tx, workspaceID, companionID string) (store.CompanionConnectionRecord, error) {
	record, err := scanCompanionRecord(tx.QueryRowContext(ctx, `SELECT `+companionConnectionColumns+` FROM companion_connections WHERE workspace_id=? AND id=? FOR UPDATE`, workspaceID, companionID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.CompanionConnectionRecord{}, fmt.Errorf("%w: companion connection", store.ErrNotFound)
	}
	return record, err
}

func companionNameTakenTx(ctx context.Context, tx *sql.Tx, workspaceID, name string) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM companion_connections WHERE workspace_id=? AND name=?`, workspaceID, name).Scan(&count)
	return count > 0, err
}

func insertCompanionAudit(ctx context.Context, tx *sql.Tx, kind string, at time.Time, audit store.CompanionEventAudit) error {
	workspaceID, err := workspace(ctx)
	if err != nil {
		return err
	}
	return insertWorkspaceEvent(ctx, tx, store.CompanionAuditEvent(kind, workspaceID, at, audit))
}

func companionNameConflict(err error) error {
	if isDuplicateKey(err, companionNameKey) {
		return store.ErrCompanionNameConflict
	}
	return err
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func (s *Store) companionKey() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.key)
}

// CreateCompanionConnection implements store.CompanionStore.
func (s *Store) CreateCompanionConnection(ctx context.Context, workspaceID string, input store.CompanionConnectionInput) (store.IssuedCompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateCompanionConnection")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	workspaceID, err := store.NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	record, issued, err := store.PrepareCompanionConnection(workspaceID, input, s.companionKey(), time.Now())
	if err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		eligible, err := companionOwnerEligibleTx(ctx, tx, workspaceID, record.OwnerUserID)
		if err != nil {
			return err
		}
		if !eligible {
			return fmt.Errorf("%w: owner_user_id must name an active operator of the workspace", store.ErrCompanionValidation)
		}
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		taken, err := companionNameTakenTx(ctx, tx, workspaceID, record.Name)
		if err != nil {
			return err
		}
		if taken {
			return store.ErrCompanionNameConflict
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO companion_connections (workspace_id, id, name, owner_user_id, token_salt, token_hash,
webhook_secret_ciphertext, webhook_url, capabilities, allowed_stages, subscribed_event_types, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, workspaceID, record.ID, record.Name, record.OwnerUserID, record.TokenSalt, record.TokenHash,
			nullableBytes(record.WebhookSecretCiphertext), nullableText(record.WebhookURL), store.EncodeCompanionList(record.Capabilities),
			store.EncodeCompanionList(record.AllowedStages), store.EncodeCompanionList(record.SubscribedEventTypes), record.CreatedAt, record.UpdatedAt); err != nil {
			return companionNameConflict(err)
		}
		if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		return insertCompanionAudit(ctx, tx, store.CompanionCreatedEvent, record.CreatedAt, store.CompanionEventAudit{CompanionID: record.ID, OwnerUserID: record.OwnerUserID})
	})
	if err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	issued.CompanionConnection = companionSummary(record, nil)
	return issued, nil
}

// GetCompanionConnection implements store.CompanionStore.
func (s *Store) GetCompanionConnection(ctx context.Context, workspaceID, companionID string) (store.CompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetCompanionConnection")
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	record, err := s.companionRecord(ctx, workspaceID, companionID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	handles, err := s.companionHandles(ctx, workspaceID, companionID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	return companionSummary(record, handles), nil
}

func (s *Store) companionRecord(ctx context.Context, workspaceID, companionID string) (store.CompanionConnectionRecord, error) {
	record, err := scanCompanionRecord(backendRow(ctx, s.db, `SELECT `+companionConnectionColumns+` FROM companion_connections WHERE workspace_id=? AND id=?`, workspaceID, companionID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.CompanionConnectionRecord{}, fmt.Errorf("%w: companion connection", store.ErrNotFound)
	}
	return record, err
}

const listCompanionConnectionsSQL = `SELECT ` + companionConnectionColumns + ` FROM companion_connections WHERE workspace_id=? ORDER BY created_at, id`

// ListCompanionConnections implements store.CompanionStore.
func (s *Store) ListCompanionConnections(ctx context.Context, workspaceID string) ([]store.CompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCompanionConnections")
	workspaceID, err := store.NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	records, err := s.companionRecords(ctx, listCompanionConnectionsSQL, workspaceID)
	if err != nil {
		return nil, err
	}
	handles, err := s.companionHandles(ctx, workspaceID, "")
	if err != nil {
		return nil, err
	}
	out := make([]store.CompanionConnection, 0, len(records))
	for _, record := range records {
		out = append(out, companionSummary(record, handles))
	}
	return out, nil
}

// UpdateCompanionConnection implements store.CompanionStore.
func (s *Store) UpdateCompanionConnection(ctx context.Context, workspaceID, companionID string, update store.CompanionConnectionUpdate) (store.IssuedCompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateCompanionConnection")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	var issued store.IssuedCompanionConnection
	cascade := store.CompanionUpdateMayDropClaimWork(update)
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		// Only an update whose capability list leaves out claim_work can
		// remove it, so only that update takes the cascade's candidate
		// locks before W. The set belongs to this attempt alone.
		var candidates []string
		if cascade {
			locked, err := s.lockCompanionCascadeCandidatesTx(ctx, tx, workspaceID, companionID)
			if err != nil {
				return err
			}
			candidates = locked
		}
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		current, err := lockedCompanionRecordTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		result, err := store.ApplyCompanionUpdate(current, update, s.companionKey(), time.Now())
		if err != nil {
			return err
		}
		next := result.Record
		if result.OwnerChanged {
			eligible, err := companionOwnerEligibleTx(ctx, tx, workspaceID, next.OwnerUserID)
			if err != nil {
				return err
			}
			if !eligible {
				return fmt.Errorf("%w: owner_user_id must name an active operator of the workspace", store.ErrCompanionValidation)
			}
		}
		if result.NameChanged {
			taken, err := companionNameTakenTx(ctx, tx, workspaceID, next.Name)
			if err != nil {
				return err
			}
			if taken {
				return store.ErrCompanionNameConflict
			}
		}
		lost := cascade && store.CompanionClaimWorkLost(current.Capabilities, next.Capabilities)
		if lost {
			if err := recheckCompanionCascadeTx(ctx, tx, workspaceID, companionID, candidates); err != nil {
				return err
			}
		}
		if len(result.Changed) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE companion_connections SET name=?, owner_user_id=?, capabilities=?, allowed_stages=?,
subscribed_event_types=?, webhook_url=?, webhook_secret_ciphertext=?, updated_at=? WHERE workspace_id=? AND id=?`,
				next.Name, next.OwnerUserID, store.EncodeCompanionList(next.Capabilities), store.EncodeCompanionList(next.AllowedStages),
				store.EncodeCompanionList(next.SubscribedEventTypes), nullableText(next.WebhookURL), nullableBytes(next.WebhookSecretCiphertext), next.UpdatedAt,
				workspaceID, companionID); err != nil {
				return companionNameConflict(err)
			}
			if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
				return err
			}
			if err := insertCompanionAudit(ctx, tx, store.CompanionUpdatedEvent, next.UpdatedAt, store.CompanionEventAudit{CompanionID: companionID, OwnerUserID: next.OwnerUserID, ChangedFields: result.Changed}); err != nil {
				return err
			}
		}
		if lost {
			// The name is the locked row's effective name after this update.
			if err := clearCompanionAssignmentsTx(ctx, tx, workspaceID, companionID, next.Name, candidates); err != nil {
				return err
			}
		}
		summary, err := companionSummaryTx(ctx, tx, next)
		issued = store.IssuedCompanionConnection{CompanionConnection: summary, WebhookSecret: result.WebhookSecret}
		return err
	})
	if err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	return issued, nil
}

// companionRotation replaces credential material on the locked record and
// names the statement, its arguments before the workspace and ID, and the
// audit kind.
type companionRotation func(*store.CompanionConnectionRecord) (store.IssuedCompanionConnection, string, []any, string, error)

// RotateCompanionToken implements store.CompanionStore.
func (s *Store) RotateCompanionToken(ctx context.Context, workspaceID, companionID string) (store.IssuedCompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RotateCompanionToken")
	return s.rotateCompanion(ctx, workspaceID, companionID, func(record *store.CompanionConnectionRecord) (store.IssuedCompanionConnection, string, []any, string, error) {
		token, salt, hash, err := store.MintCompanionToken(record.ID)
		if err != nil {
			return store.IssuedCompanionConnection{}, "", nil, "", err
		}
		record.TokenSalt, record.TokenHash = salt, hash
		return store.IssuedCompanionConnection{BearerToken: token}, `UPDATE companion_connections SET token_salt=?, token_hash=?, updated_at=? WHERE workspace_id=? AND id=?`, []any{salt, hash, record.UpdatedAt}, store.CompanionTokenRotatedEvent, nil
	})
}

// RotateCompanionWebhookSecret implements store.CompanionStore.
func (s *Store) RotateCompanionWebhookSecret(ctx context.Context, workspaceID, companionID string) (store.IssuedCompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RotateCompanionWebhookSecret")
	return s.rotateCompanion(ctx, workspaceID, companionID, func(record *store.CompanionConnectionRecord) (store.IssuedCompanionConnection, string, []any, string, error) {
		if !record.WebhookConfigured {
			return store.IssuedCompanionConnection{}, "", nil, "", fmt.Errorf("%w: the connection has no webhook URL", store.ErrCompanionValidation)
		}
		secret, envelope, err := store.MintCompanionWebhookSecret(s.companionKey(), record.WorkspaceID, record.ID)
		if err != nil {
			return store.IssuedCompanionConnection{}, "", nil, "", err
		}
		record.WebhookSecretCiphertext = envelope
		return store.IssuedCompanionConnection{WebhookSecret: secret}, `UPDATE companion_connections SET webhook_secret_ciphertext=?, updated_at=? WHERE workspace_id=? AND id=?`, []any{envelope, record.UpdatedAt}, store.CompanionWebhookSecretRotatedEvent, nil
	})
}

func (s *Store) rotateCompanion(ctx context.Context, workspaceID, companionID string, mint companionRotation) (store.IssuedCompanionConnection, error) {
	if _, err := store.RequireActor(ctx); err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	var issued store.IssuedCompanionConnection
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		record, err := lockedCompanionRecordTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		if !record.Active() {
			return fmt.Errorf("%w: a revoked connection takes no rotation", store.ErrCompanionValidation)
		}
		record.UpdatedAt = store.CompanionTime(time.Now())
		minted, statement, args, kind, err := mint(&record)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, statement, append(args, workspaceID, companionID)...); err != nil {
			return err
		}
		if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		if err := insertCompanionAudit(ctx, tx, kind, record.UpdatedAt, store.CompanionEventAudit{CompanionID: companionID}); err != nil {
			return err
		}
		summary, err := companionSummaryTx(ctx, tx, record)
		minted.CompanionConnection = summary
		issued = minted
		return err
	})
	if err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	return issued, nil
}

// RevokeCompanionConnection implements store.CompanionStore.
func (s *Store) RevokeCompanionConnection(ctx context.Context, workspaceID, companionID string) (store.CompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeCompanionConnection")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.CompanionConnection{}, err
	}
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	var summary store.CompanionConnection
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		// The cascade's candidate locks come before W, and the set belongs
		// to this attempt alone.
		candidates, err := s.lockCompanionCascadeCandidatesTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		record, err := lockedCompanionRecordTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		if record.Active() {
			if err := recheckCompanionCascadeTx(ctx, tx, workspaceID, companionID, candidates); err != nil {
				return err
			}
			now := store.CompanionTime(time.Now())
			record.RevokedAt, record.UpdatedAt = &now, now
			if _, err := tx.ExecContext(ctx, `UPDATE companion_connections SET revoked_at=?, updated_at=? WHERE workspace_id=? AND id=?`, now, now, workspaceID, companionID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM companion_active_handles WHERE workspace_id=? AND companion_id=?`, workspaceID, companionID); err != nil {
				return err
			}
			if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
				return err
			}
			if err := insertCompanionAudit(ctx, tx, store.CompanionRevokedEvent, now, store.CompanionEventAudit{CompanionID: companionID}); err != nil {
				return err
			}
			if err := clearCompanionAssignmentsTx(ctx, tx, workspaceID, companionID, record.Name, candidates); err != nil {
				return err
			}
		}
		summary = companionSummary(record, nil)
		return nil
	})
	if err != nil {
		return store.CompanionConnection{}, err
	}
	return summary, nil
}

// VerifyCompanionToken implements store.CompanionStore. The connection is
// found by its server-generated ID in any workspace, and more than one row
// is refused; the workspace comes from the row. No positive result is cached.
func (s *Store) VerifyCompanionToken(ctx context.Context, token string) (store.CompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "VerifyCompanionToken")
	companionID, ok := store.ParseCompanionToken(token)
	if !ok {
		return store.CompanionConnection{}, store.ErrCompanionUnauthorized
	}
	// The first read only locates the connection's workspace. The checks
	// then run under that workspace's Companion lock, which revocation and
	// roster writes also take, so the revocation state, the owner check, and
	// the handles describe one state (SingleStore READ COMMITTED gives no
	// statement snapshot).
	located, err := s.companionOwnedRecords(ctx, companionOwnerSelect+` WHERE c.id=? LIMIT 2`, companionID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	if len(located) != 1 || !store.VerifyCompanionTokenHash(located[0].TokenSalt, located[0].TokenHash, token) {
		return store.CompanionConnection{}, store.ErrCompanionUnauthorized
	}
	workspaceID := located[0].WorkspaceID
	var summary store.CompanionConnection
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		records, err := companionOwnedRecordsTx(ctx, tx, companionOwnerSelect+` WHERE c.workspace_id=? AND c.id=?`, workspaceID, companionID)
		if err != nil {
			return err
		}
		if len(records) != 1 {
			return store.ErrCompanionUnauthorized
		}
		record := records[0]
		if !store.VerifyCompanionTokenHash(record.TokenSalt, record.TokenHash, token) || !record.Active() || !record.ownerEligible {
			return store.ErrCompanionUnauthorized
		}
		handles, err := companionHandlesTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		summary = companionSummary(record.CompanionConnectionRecord, handles)
		return nil
	})
	if err != nil {
		return store.CompanionConnection{}, err
	}
	return summary, nil
}

// ListCompanionWebhookTargets implements store.CompanionStore.
func (s *Store) ListCompanionWebhookTargets(ctx context.Context, workspaceID, eventType string) ([]store.CompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCompanionWebhookTargets")
	workspaceID, err := store.NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	if !store.IsCompanionEventType(eventType) {
		return nil, fmt.Errorf("%w: event_type is not a companion event type", store.ErrCompanionValidation)
	}
	// The selection runs under the workspace's Companion lock, which
	// revocation and roster writes also take, so no candidate's revocation
	// state and owner state come from different moments.
	out := []store.CompanionConnection{}
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		records, err := companionOwnedRecordsTx(ctx, tx, companionOwnerSelect+` WHERE c.workspace_id=? ORDER BY c.created_at, c.id`, workspaceID)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, companionHandlesSQL, workspaceID)
		if err != nil {
			return err
		}
		handles, err := collectCompanionHandles(rows)
		if err != nil {
			return err
		}
		out = []store.CompanionConnection{}
		for _, record := range records {
			if record.ownerEligible && store.CompanionWebhookTarget(record.CompanionConnection, eventType) {
				out = append(out, companionSummary(record.CompanionConnectionRecord, handles))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetCompanionWebhookSecretForUse implements store.CompanionStore.
func (s *Store) GetCompanionWebhookSecretForUse(ctx context.Context, workspaceID, companionID string) (string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetCompanionWebhookSecretForUse")
	if err := store.CheckSecretReaderWorkspace(ctx, strings.TrimSpace(workspaceID), store.ErrWorkspaceRequired); err != nil {
		return "", err
	}
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return "", err
	}
	// The read takes the workspace lock that revocation and owner changes
	// take, so the revocation state, the owner check, and the envelope
	// describe one state.
	var envelope []byte
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		record, err := lockedCompanionRecordTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		if !record.Active() {
			return store.ErrCompanionUnauthorized
		}
		eligible, err := companionOwnerEligibleTx(ctx, tx, workspaceID, record.OwnerUserID)
		if err != nil {
			return err
		}
		if !eligible {
			return store.ErrCompanionUnauthorized
		}
		if len(record.WebhookSecretCiphertext) == 0 {
			return fmt.Errorf("%w: companion webhook signing secret", store.ErrNotFound)
		}
		envelope = record.WebhookSecretCiphertext
		return nil
	})
	if err != nil {
		return "", err
	}
	return store.OpenCompanionWebhookSecret(s.companionKey(), workspaceID, companionID, envelope)
}

// RecordCompanionWebhookDelivery implements store.CompanionStore. It writes
// only the delivery summary columns.
func (s *Store) RecordCompanionWebhookDelivery(ctx context.Context, workspaceID, companionID string, status store.CompanionDeliveryStatus) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordCompanionWebhookDelivery")
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return err
	}
	status, err = store.NormalizeCompanionDelivery(status)
	if err != nil {
		return err
	}
	var httpStatus any
	if status.HTTPStatus != 0 {
		httpStatus = status.HTTPStatus
	}
	return s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		record, err := lockedCompanionRecordTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		if !store.CompanionDeliveryNewer(record.LastDelivery, status) {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE companion_connections SET last_delivery_http_status=?, last_delivery_error_class=?, last_delivery_at=?, last_delivery_id=? WHERE workspace_id=? AND id=?`,
			httpStatus, nullableText(status.ErrorClass), status.At, status.DeliveryID, workspaceID, companionID)
		return err
	})
}
