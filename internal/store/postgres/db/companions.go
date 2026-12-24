package db

// Hand-maintained SQL of the Companion tables (migration 193;
// component-companions; component-persistence). sqlc does not generate this
// file. PostgreSQL integration tests are its validation boundary.

// CompanionConnectionColumns is the column list every connection read scans,
// in the order the store's scanner reads it.
const CompanionConnectionColumns = `workspace_id, id, name, owner_user_id, token_salt, token_hash, webhook_secret_ciphertext,
webhook_url, capabilities, allowed_stages, subscribed_event_types, last_delivery_http_status, last_delivery_error_class,
last_delivery_at, last_delivery_id, revoked_at, created_at, updated_at`

// CompanionConnectionOwnerSelect reads each connection with its owner's live
// account status and workspace role in the same statement, so the active
// check and the owner check see one snapshot. status and role are NULL for
// a missing account or binding, and role is NULL in an archived workspace,
// where a role grants nothing.
const CompanionConnectionOwnerSelect = `SELECT c.workspace_id, c.id, c.name, c.owner_user_id, c.token_salt, c.token_hash, c.webhook_secret_ciphertext,
c.webhook_url, c.capabilities, c.allowed_stages, c.subscribed_event_types, c.last_delivery_http_status, c.last_delivery_error_class,
c.last_delivery_at, c.last_delivery_id, c.revoked_at, c.created_at, c.updated_at, u.status, CASE WHEN NOT w.archived THEN b.role END
FROM companion_connections c
LEFT JOIN users u ON u.id=c.owner_user_id
LEFT JOIN workspace_role_bindings b ON b.user_id=c.owner_user_id AND b.workspace_id=c.workspace_id
LEFT JOIN workspaces w ON w.id=c.workspace_id`

// CompanionConnectionNameKey is the unique constraint of a workspace's
// connection names.
const CompanionConnectionNameKey = "companion_connections_workspace_name_key"

// CompanionActiveHandlesKey is the primary key of the active handle claims.
const CompanionActiveHandlesKey = "companion_active_handles_pkey"

// CompanionEventIDKey is the unique constraint of a workspace's event IDs.
const CompanionEventIDKey = "companion_events_workspace_event_id_key"

const (
	// EnsureCompanionWorkspaceState creates the workspace's serialization row.
	EnsureCompanionWorkspaceState = `INSERT INTO companion_workspace_state (workspace_id) VALUES ($1) ON CONFLICT (workspace_id) DO NOTHING`
	// LockCompanionWorkspaceState locks it and returns the event high-water mark.
	LockCompanionWorkspaceState = `SELECT event_seq FROM companion_workspace_state WHERE workspace_id=$1 FOR UPDATE`
	// BumpCompanionMutationRevision counts one connection or roster write.
	BumpCompanionMutationRevision = `UPDATE companion_workspace_state SET mutation_revision=mutation_revision+1 WHERE workspace_id=$1`
	// SetCompanionEventSeq advances the event high-water mark.
	SetCompanionEventSeq = `UPDATE companion_workspace_state SET event_seq=$2 WHERE workspace_id=$1`
	// ReadCompanionEventSeq reads the high-water mark without a lock.
	ReadCompanionEventSeq = `SELECT event_seq FROM companion_workspace_state WHERE workspace_id=$1`

	// CompanionOwnerState reads an account's status and its role in the
	// workspace; role is NULL without a binding and in an archived workspace.
	CompanionOwnerState = `SELECT u.status, CASE WHEN NOT w.archived THEN b.role END FROM users u
LEFT JOIN workspace_role_bindings b ON b.user_id=u.id AND b.workspace_id=$1
LEFT JOIN workspaces w ON w.id=b.workspace_id
WHERE u.id=$2`

	CompanionNameTaken = `SELECT EXISTS (SELECT 1 FROM companion_connections WHERE workspace_id=$1 AND name=$2)`

	InsertCompanionConnection = `INSERT INTO companion_connections (workspace_id, id, name, owner_user_id, token_salt, token_hash,
webhook_secret_ciphertext, webhook_url, capabilities, allowed_stages, subscribed_event_types, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, $10, $11, $12, $13)`

	GetCompanionConnection          = `SELECT ` + CompanionConnectionColumns + ` FROM companion_connections WHERE workspace_id=$1 AND id=$2`
	GetCompanionConnectionForUpdate = GetCompanionConnection + ` FOR UPDATE`
	ListCompanionConnections        = `SELECT ` + CompanionConnectionColumns + ` FROM companion_connections WHERE workspace_id=$1 ORDER BY created_at, id`
	// FindCompanionConnectionByID locates a connection with its owner state
	// by its ID in any workspace; the caller refuses more than one row.
	FindCompanionConnectionByID = CompanionConnectionOwnerSelect + ` WHERE c.id=$1 LIMIT 2`
	// GetCompanionConnectionWithOwner and ListCompanionConnectionsWithOwner
	// read connections with their owner state.
	GetCompanionConnectionWithOwner   = CompanionConnectionOwnerSelect + ` WHERE c.workspace_id=$1 AND c.id=$2`
	ListCompanionConnectionsWithOwner = CompanionConnectionOwnerSelect + ` WHERE c.workspace_id=$1 ORDER BY c.created_at, c.id`

	UpdateCompanionConnection = `UPDATE companion_connections SET name=$3, owner_user_id=$4, capabilities=$5, allowed_stages=$6,
subscribed_event_types=$7, webhook_url=NULLIF($8, ''), webhook_secret_ciphertext=$9, updated_at=$10 WHERE workspace_id=$1 AND id=$2`
	RotateCompanionToken         = `UPDATE companion_connections SET token_salt=$3, token_hash=$4, updated_at=$5 WHERE workspace_id=$1 AND id=$2`
	RotateCompanionWebhookSecret = `UPDATE companion_connections SET webhook_secret_ciphertext=$3, updated_at=$4 WHERE workspace_id=$1 AND id=$2`
	RevokeCompanionConnection    = `UPDATE companion_connections SET revoked_at=$3, updated_at=$3 WHERE workspace_id=$1 AND id=$2`
	// RecordCompanionDelivery writes a summary that is not older than the
	// stored one.
	RecordCompanionDelivery = `UPDATE companion_connections SET last_delivery_http_status=$3, last_delivery_error_class=NULLIF($4, ''),
last_delivery_at=$5, last_delivery_id=$6 WHERE workspace_id=$1 AND id=$2 AND (last_delivery_at IS NULL OR last_delivery_at<=$5)`
	CompanionConnectionExists = `SELECT EXISTS (SELECT 1 FROM companion_connections WHERE workspace_id=$1 AND id=$2)`

	// ListCompanionActiveHandles and ListCompanionActiveHandlesFor read the
	// active handle claims, ordered by handle.
	ListCompanionActiveHandles    = `SELECT companion_id, handle FROM companion_active_handles WHERE workspace_id=$1 ORDER BY handle`
	ListCompanionActiveHandlesFor = `SELECT companion_id, handle FROM companion_active_handles WHERE workspace_id=$1 AND companion_id=$2 ORDER BY handle`
	// CompanionHandleHolders names the other connections holding any of the
	// handles.
	CompanionHandleHolders       = `SELECT handle FROM companion_active_handles WHERE workspace_id=$1 AND handle=ANY($2::text[]) AND companion_id<>$3 LIMIT 1`
	DeleteCompanionActiveHandles = `DELETE FROM companion_active_handles WHERE workspace_id=$1 AND companion_id=$2`
	DeleteCompanionRoster        = `DELETE FROM companion_agent_roster WHERE workspace_id=$1 AND companion_id=$2`
	InsertCompanionActiveHandles = `INSERT INTO companion_active_handles (workspace_id, handle, companion_id)
SELECT $1, handle, $2 FROM unnest($3::text[]) AS handle`
	InsertCompanionRoster = `INSERT INTO companion_agent_roster (workspace_id, companion_id, handle, display_name, role_summary, is_admin)
SELECT $1, $2, r.handle, r.display_name, r.role_summary, r.is_admin
FROM unnest($3::text[], $4::text[], $5::text[], $6::boolean[]) AS r(handle, display_name, role_summary, is_admin)`

	// ListCompanionAgents reads the roster entries of active connections.
	ListCompanionAgents = `SELECT r.companion_id, c.name, r.handle, r.display_name, r.role_summary, r.is_admin
FROM companion_agent_roster r JOIN companion_connections c ON c.workspace_id=r.workspace_id AND c.id=r.companion_id
WHERE r.workspace_id=$1 AND c.revoked_at IS NULL ORDER BY r.handle, r.companion_id`
	GetCompanionAgent = `SELECT r.companion_id, c.name, r.handle, r.display_name, r.role_summary, r.is_admin
FROM companion_agent_roster r JOIN companion_connections c ON c.workspace_id=r.workspace_id AND c.id=r.companion_id
WHERE r.workspace_id=$1 AND r.companion_id=$2 AND r.handle=$3 AND c.revoked_at IS NULL`

	CompanionEventColumns    = `workspace_id, seq, event_id, event_type, occurred_at, payload`
	GetCompanionEventByID    = `SELECT ` + CompanionEventColumns + ` FROM companion_events WHERE workspace_id=$1 AND event_id=$2`
	InsertCompanionEvent     = `INSERT INTO companion_events (workspace_id, seq, event_id, event_type, occurred_at, payload) VALUES ($1, $2, $3, $4, $5, $6)`
	ListCompanionEventsAfter = `SELECT ` + CompanionEventColumns + ` FROM companion_events
WHERE workspace_id=$1 AND seq>$2 AND seq<=$3 AND event_type=ANY($4::text[]) ORDER BY seq LIMIT $5`
)
