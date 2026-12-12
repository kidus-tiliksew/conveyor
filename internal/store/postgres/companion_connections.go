package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
// companion_workspace_state row first, so name, roster, revocation, and
// cursor writes of a workspace serialize, and a refusal rolls the whole
// transaction back (component-companions; component-persistence).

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
	err = s.companionTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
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
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		record, err := lockedCompanionRecordTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		if record.Active() {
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
