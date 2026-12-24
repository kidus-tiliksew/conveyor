package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.CompanionStore = (*Store)(nil)

// Every Companion write runs in one transaction that locks the workspace's
// companion_workspace_state row before any Companion row, so name, roster,
// revocation, and cursor writes of a workspace serialize, and a refusal rolls
// the whole transaction back (component-companions; component-persistence).
// A revoke, and an update that can remove claim_work, first take the
// task-operation locks and then the rows of the tasks assigned to the
// connection, as the assignment cascade below describes.

const companionTxAttempts = 3

// companionTx runs fn in one transaction and retries the whole transaction
// after a deadlock or lock-wait refusal.
func (s *Store) companionTx(ctx context.Context, fn func(pgx.Tx, *db.Queries) error) error {
	var err error
	for range companionTxAttempts {
		if err = s.inTx(ctx, fn); !errors.Is(err, store.ErrRetryable) {
			return err
		}
	}
	return err
}

// lockCompanionWorkspaceTx creates and locks the workspace's serialization
// row and returns the event high-water mark.
func lockCompanionWorkspaceTx(ctx context.Context, tx pgx.Tx, workspaceID string) (int64, error) {
	if _, err := tx.Exec(ctx, db.EnsureCompanionWorkspaceState, workspaceID); err != nil {
		return 0, err
	}
	var seq int64
	err := tx.QueryRow(ctx, db.LockCompanionWorkspaceState, workspaceID).Scan(&seq)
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
//  2. The task-operation lock O of every candidate in that order, then each
//     candidate task row T FOR UPDATE that still names the connection.
//  3. The Companion workspace row W and the connection row C, as every
//     Companion write takes them.
//
// This is the one Companion write that takes O and T before W. Assignment
// (O, T, C), the member claim (O, claim lock, order, C FOR SHARE, then a T
// write), the Companion claim (owner rows, O, order, T, C), and renewal
// (owner rows, O, order, T, C) all take O first, so a path on a candidate
// task waits for O before it holds T or C, and the cascade never waits for a
// task lock while it holds C. Under W and C a fresh READ COMMITTED read
// compares the matches with the locked set. A match that appeared after
// discovery, an assignment that committed before C was granted, rolls the
// attempt back with store.ErrRetryable, and companionTx discovers again
// within its three attempts. A later assignment waits for C and then sees
// the revocation or the lost capability. Only locked IDs are cleared, so a
// reassignment away from the connection keeps its new assignee
// (component-persistence invariant 7; component-task-lifecycle invariant 8).

// setCompanionCascadeReadCommittedTx makes the cascade attempt READ
// COMMITTED as its first statement, so each statement after a lock reads
// the rows committed before the lock was granted whatever
// default_transaction_isolation the server sets.
func setCompanionCascadeReadCommittedTx(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
	return err
}

// lockCompanionCascadeCandidatesTx discovers the tasks of workspaceID
// assigned to companionID, takes their task-operation locks and then their
// rows in child-first order, and returns the IDs whose locked row still
// names the connection, in lock order. It takes no Companion lock.
func lockCompanionCascadeCandidatesTx(ctx context.Context, tx pgx.Tx, workspaceID, companionID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT id, COALESCE(parent_task_id, '') FROM tasks WHERE workspace_id=$1 AND assignee_companion_id=$2`, workspaceID, companionID)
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
		if err := lockTaskOperationTx(ctx, tx, workspaceID, id); err != nil {
			return nil, err
		}
	}
	locked := make([]string, 0, len(order))
	for _, id := range order {
		var found string
		err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 AND assignee_companion_id=$3 FOR UPDATE`, workspaceID, id, companionID).Scan(&found)
		if errors.Is(err, pgx.ErrNoRows) {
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
func recheckCompanionCascadeTx(ctx context.Context, tx pgx.Tx, workspaceID, companionID string, locked []string) error {
	rows, err := tx.Query(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND assignee_companion_id=$2`, workspaceID, companionID)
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
// and appends one task.assignee.cleared per task with the connection's name
// at the clear. It updates no unlocked row.
func clearCompanionAssignmentsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, companionID, name string, locked []string) error {
	if len(locked) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `UPDATE tasks SET assignee_companion_id=NULL
		WHERE workspace_id=$1 AND assignee_companion_id=$2 AND id = ANY($3::text[])
		RETURNING id`, workspaceID, companionID, locked)
	if err != nil {
		return err
	}
	var cleared []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		cleared = append(cleared, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(cleared) != len(locked) {
		return fmt.Errorf("companion assignment cascade cleared %d of %d locked tasks", len(cleared), len(locked))
	}
	slices.Sort(cleared)
	ctx = store.WithWorkspace(ctx, workspaceID)
	for _, id := range cleared {
		if err := insertEvent(ctx, q, core.Event{TaskID: id, Kind: store.TaskAssigneeClearedEvent, Payload: core.JSONPayload(store.CompanionAssigneeClearedPayload(companionID, name))}); err != nil {
			return err
		}
	}
	return nil
}

func bumpCompanionRevisionTx(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := tx.Exec(ctx, db.BumpCompanionMutationRevision, workspaceID)
	return err
}

// companionOwnerEligible reads the live owner rule: an active account that
// holds the operator role in the workspace (component-companions invariant
// 3).
func companionOwnerEligible(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, workspaceID, userID string) (bool, error) {
	var status string
	var role pgtype.Text
	err := q.QueryRow(ctx, db.CompanionOwnerState, workspaceID, userID).Scan(&status, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return store.CompanionOwnerEligible(status, core.WorkspaceRole(role.String), role.Valid), nil
}

func scanCompanionRecord(row pgx.Row, extra ...any) (store.CompanionConnectionRecord, error) {
	var record store.CompanionConnectionRecord
	var webhookURL, errorClass, deliveryID pgtype.Text
	var httpStatus pgtype.Int4
	var deliveryAt, revokedAt pgtype.Timestamptz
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
		record.LastDelivery = &store.CompanionDeliveryStatus{HTTPStatus: int(httpStatus.Int32), ErrorClass: errorClass.String, At: deliveryAt.Time.UTC(), DeliveryID: deliveryID.String}
	}
	if revokedAt.Valid {
		at := revokedAt.Time.UTC()
		record.RevokedAt = &at
	}
	record.CreatedAt, record.UpdatedAt = record.CreatedAt.UTC(), record.UpdatedAt.UTC()
	record.RosterHandles = []string{}
	return record, nil
}

// companionOwnedRecord is a connection read with its owner's live state in
// the same statement.
type companionOwnedRecord struct {
	store.CompanionConnectionRecord
	ownerEligible bool
}

func scanCompanionOwnedRecord(row pgx.Row) (companionOwnedRecord, error) {
	var status, role pgtype.Text
	record, err := scanCompanionRecord(row, &status, &role)
	if err != nil {
		return companionOwnedRecord{}, err
	}
	return companionOwnedRecord{record, status.Valid && store.CompanionOwnerEligible(status.String, core.WorkspaceRole(role.String), role.Valid)}, nil
}

func (s *Store) companionOwnedRecords(ctx context.Context, query string, args ...any) ([]companionOwnedRecord, error) {
	rows, err := s.boundary.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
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

// companionHandles reads the active handle claims of the workspace, or of
// one connection, keyed by connection ID.
func companionHandles(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, workspaceID, companionID string) (map[string][]string, error) {
	var rows pgx.Rows
	var err error
	if companionID == "" {
		rows, err = q.Query(ctx, db.ListCompanionActiveHandles, workspaceID)
	} else {
		rows, err = q.Query(ctx, db.ListCompanionActiveHandlesFor, workspaceID, companionID)
	}
	if err != nil {
		return nil, err
	}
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

// companionSummary returns the secret-free summary with its active handles.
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

func lockedCompanionRecordTx(ctx context.Context, tx pgx.Tx, workspaceID, companionID string) (store.CompanionConnectionRecord, error) {
	record, err := scanCompanionRecord(tx.QueryRow(ctx, db.GetCompanionConnectionForUpdate, workspaceID, companionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.CompanionConnectionRecord{}, fmt.Errorf("%w: companion connection", store.ErrNotFound)
	}
	return record, err
}

func companionSummaryTx(ctx context.Context, tx pgx.Tx, record store.CompanionConnectionRecord) (store.CompanionConnection, error) {
	handles, err := companionHandles(ctx, tx, record.WorkspaceID, record.ID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	return companionSummary(record, handles), nil
}

func insertCompanionAudit(ctx context.Context, q *db.Queries, workspaceID, kind string, at time.Time, audit store.CompanionEventAudit) error {
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return err
	}
	event := store.CompanionAuditEvent(kind, workspaceID, at, audit)
	_, err = insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{
		WorkspaceID: workspaceID, Kind: event.Kind, ActorID: actor.ID, ActorRole: string(actor.Role),
		PayloadJson: event.Payload, At: timestamp(event.At),
	})
	return err
}

// companionNameConflict maps the name constraint to ErrCompanionNameConflict.
// The workspace lock and the name check before it make the constraint a
// backstop; a statement the pool or transaction already translated passes
// through unchanged.
func companionNameConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == db.CompanionConnectionNameKey {
		return store.ErrCompanionNameConflict
	}
	return err
}

func (s *Store) companionKey() []byte { return slices.Clone(s.gitHubAppEncryptionKey) }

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
	err = s.companionTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		eligible, err := companionOwnerEligible(ctx, tx, workspaceID, record.OwnerUserID)
		if err != nil {
			return err
		}
		if !eligible {
			return fmt.Errorf("%w: owner_user_id must name an active operator of the workspace", store.ErrCompanionValidation)
		}
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRow(ctx, db.CompanionNameTaken, workspaceID, record.Name).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return store.ErrCompanionNameConflict
		}
		if _, err := tx.Exec(ctx, db.InsertCompanionConnection, workspaceID, record.ID, record.Name, record.OwnerUserID, record.TokenSalt, record.TokenHash,
			nullableBytes(record.WebhookSecretCiphertext), record.WebhookURL, store.EncodeCompanionList(record.Capabilities), store.EncodeCompanionList(record.AllowedStages),
			store.EncodeCompanionList(record.SubscribedEventTypes), record.CreatedAt, record.UpdatedAt); err != nil {
			return companionNameConflict(err)
		}
		if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		return insertCompanionAudit(ctx, q, workspaceID, store.CompanionCreatedEvent, record.CreatedAt, store.CompanionEventAudit{CompanionID: record.ID, OwnerUserID: record.OwnerUserID})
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
	record, err := scanCompanionRecord(s.boundary.QueryRow(ctx, db.GetCompanionConnection, workspaceID, companionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.CompanionConnection{}, fmt.Errorf("%w: companion connection", store.ErrNotFound)
	}
	if err != nil {
		return store.CompanionConnection{}, err
	}
	handles, err := companionHandles(ctx, s.boundary, workspaceID, companionID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	return companionSummary(record, handles), nil
}

// ListCompanionConnections implements store.CompanionStore.
func (s *Store) ListCompanionConnections(ctx context.Context, workspaceID string) ([]store.CompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCompanionConnections")
	workspaceID, err := store.NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	records, err := s.companionRecords(ctx, db.ListCompanionConnections, workspaceID)
	if err != nil {
		return nil, err
	}
	handles, err := companionHandles(ctx, s.boundary, workspaceID, "")
	if err != nil {
		return nil, err
	}
	out := make([]store.CompanionConnection, 0, len(records))
	for _, record := range records {
		out = append(out, companionSummary(record, handles))
	}
	return out, nil
}

func (s *Store) companionRecords(ctx context.Context, query string, args ...any) ([]store.CompanionConnectionRecord, error) {
	rows, err := s.boundary.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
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
	err = s.companionTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// Only an update whose capability list leaves out claim_work can
		// remove it, so only that update takes the cascade's candidate
		// locks before W. The set belongs to this attempt alone.
		var candidates []string
		if cascade {
			if err := setCompanionCascadeReadCommittedTx(ctx, tx); err != nil {
				return err
			}
			locked, err := lockCompanionCascadeCandidatesTx(ctx, tx, workspaceID, companionID)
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
			eligible, err := companionOwnerEligible(ctx, tx, workspaceID, next.OwnerUserID)
			if err != nil {
				return err
			}
			if !eligible {
				return fmt.Errorf("%w: owner_user_id must name an active operator of the workspace", store.ErrCompanionValidation)
			}
		}
		if result.NameChanged {
			var taken bool
			if err := tx.QueryRow(ctx, db.CompanionNameTaken, workspaceID, next.Name).Scan(&taken); err != nil {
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
			if _, err := tx.Exec(ctx, db.UpdateCompanionConnection, workspaceID, companionID, next.Name, next.OwnerUserID,
				store.EncodeCompanionList(next.Capabilities), store.EncodeCompanionList(next.AllowedStages), store.EncodeCompanionList(next.SubscribedEventTypes),
				next.WebhookURL, nullableBytes(next.WebhookSecretCiphertext), next.UpdatedAt); err != nil {
				return companionNameConflict(err)
			}
			if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
				return err
			}
			if err := insertCompanionAudit(ctx, q, workspaceID, store.CompanionUpdatedEvent, next.UpdatedAt, store.CompanionEventAudit{CompanionID: companionID, OwnerUserID: next.OwnerUserID, ChangedFields: result.Changed}); err != nil {
				return err
			}
		}
		if lost {
			// The name is the locked row's effective name after this update.
			if err := clearCompanionAssignmentsTx(ctx, tx, q, workspaceID, companionID, next.Name, candidates); err != nil {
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

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

// RotateCompanionToken implements store.CompanionStore.
func (s *Store) RotateCompanionToken(ctx context.Context, workspaceID, companionID string) (store.IssuedCompanionConnection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RotateCompanionToken")
	return s.rotateCompanion(ctx, workspaceID, companionID, func(record *store.CompanionConnectionRecord) (store.IssuedCompanionConnection, string, []any, string, error) {
		token, salt, hash, err := store.MintCompanionToken(record.ID)
		if err != nil {
			return store.IssuedCompanionConnection{}, "", nil, "", err
		}
		record.TokenSalt, record.TokenHash = salt, hash
		return store.IssuedCompanionConnection{BearerToken: token}, db.RotateCompanionToken, []any{salt, hash, record.UpdatedAt}, store.CompanionTokenRotatedEvent, nil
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
		return store.IssuedCompanionConnection{WebhookSecret: secret}, db.RotateCompanionWebhookSecret, []any{envelope, record.UpdatedAt}, store.CompanionWebhookSecretRotatedEvent, nil
	})
}

// rotateCompanion runs one rotation: mint replaces the credential material
// on the locked record and names the statement, its arguments after the
// workspace and ID, and the audit kind.
func (s *Store) rotateCompanion(ctx context.Context, workspaceID, companionID string, mint func(*store.CompanionConnectionRecord) (store.IssuedCompanionConnection, string, []any, string, error)) (store.IssuedCompanionConnection, error) {
	if _, err := store.RequireActor(ctx); err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return store.IssuedCompanionConnection{}, err
	}
	var issued store.IssuedCompanionConnection
	err = s.companionTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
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
		if _, err := tx.Exec(ctx, statement, append([]any{workspaceID, companionID}, args...)...); err != nil {
			return err
		}
		if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		if err := insertCompanionAudit(ctx, q, workspaceID, kind, record.UpdatedAt, store.CompanionEventAudit{CompanionID: companionID}); err != nil {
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
	err = s.companionTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := setCompanionCascadeReadCommittedTx(ctx, tx); err != nil {
			return err
		}
		// The cascade's candidate locks come before W, and the set belongs
		// to this attempt alone.
		candidates, err := lockCompanionCascadeCandidatesTx(ctx, tx, workspaceID, companionID)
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
			if _, err := tx.Exec(ctx, db.RevokeCompanionConnection, workspaceID, companionID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, db.DeleteCompanionActiveHandles, workspaceID, companionID); err != nil {
				return err
			}
			if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
				return err
			}
			if err := insertCompanionAudit(ctx, q, workspaceID, store.CompanionRevokedEvent, now, store.CompanionEventAudit{CompanionID: companionID}); err != nil {
				return err
			}
			if err := clearCompanionAssignmentsTx(ctx, tx, q, workspaceID, companionID, record.Name, candidates); err != nil {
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
	// The connection and its owner's state come from one statement, so the
	// revocation and owner checks see one snapshot.
	records, err := s.companionOwnedRecords(ctx, db.FindCompanionConnectionByID, companionID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	if len(records) != 1 {
		return store.CompanionConnection{}, store.ErrCompanionUnauthorized
	}
	record := records[0]
	if !store.VerifyCompanionTokenHash(record.TokenSalt, record.TokenHash, token) || !record.Active() || !record.ownerEligible {
		return store.CompanionConnection{}, store.ErrCompanionUnauthorized
	}
	handles, err := companionHandles(ctx, s.boundary, record.WorkspaceID, record.ID)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	return companionSummary(record.CompanionConnectionRecord, handles), nil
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
	// Each connection and its owner's state come from one statement.
	records, err := s.companionOwnedRecords(ctx, db.ListCompanionConnectionsWithOwner, workspaceID)
	if err != nil {
		return nil, err
	}
	handles, err := companionHandles(ctx, s.boundary, workspaceID, "")
	if err != nil {
		return nil, err
	}
	out := []store.CompanionConnection{}
	for _, record := range records {
		if record.ownerEligible && store.CompanionWebhookTarget(record.CompanionConnection, eventType) {
			out = append(out, companionSummary(record.CompanionConnectionRecord, handles))
		}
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
	// The revocation state, the owner's state, and the envelope come from
	// one statement, so a revocation is never missed between them.
	record, err := scanCompanionOwnedRecord(s.boundary.QueryRow(ctx, db.GetCompanionConnectionWithOwner, workspaceID, companionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: companion connection", store.ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	if !record.Active() || !record.ownerEligible {
		return "", store.ErrCompanionUnauthorized
	}
	if len(record.WebhookSecretCiphertext) == 0 {
		return "", fmt.Errorf("%w: companion webhook signing secret", store.ErrNotFound)
	}
	return store.OpenCompanionWebhookSecret(s.companionKey(), workspaceID, companionID, record.WebhookSecretCiphertext)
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
	tag, err := s.boundary.Exec(ctx, db.RecordCompanionDelivery, workspaceID, companionID, httpStatus, status.ErrorClass, status.At, status.DeliveryID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// No row was written: either the connection is missing, or the stored
	// summary is newer and this older one changes nothing.
	var exists bool
	if err := s.boundary.QueryRow(ctx, db.CompanionConnectionExists, workspaceID, companionID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: companion connection", store.ErrNotFound)
	}
	return nil
}
