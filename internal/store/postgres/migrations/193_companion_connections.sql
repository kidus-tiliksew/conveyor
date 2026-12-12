-- component-companions v2 invariants 1 to 9, Public surfaces, State and
-- failure; req-companion-connections REQ-1 to REQ-4; req-security-boundaries
-- AC-1.7 and AC-2.9; req-accounts-and-membership AC-3.5; and
-- component-persistence. Every schema change of the Companion foundation, so
-- the later Companion route task adds no migration. No backfill: no stored
-- row changes, and every existing work order keeps NULL claim attribution.

-- One row for each Companion connection, kept after revocation. token_hash is
-- SHA-256 over token_salt and the whole bearer token, which is never stored.
-- webhook_secret_ciphertext is the AES-256-GCM envelope of the signing
-- secret under the process key, bound to the workspace, the connection, and
-- the signing purpose. Names are unique by exact comparison among all of a
-- workspace's connections, revoked ones included. Shared Go validation bounds
-- every user value in Unicode code points; text columns hold them unchanged.
CREATE TABLE IF NOT EXISTS companion_connections (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (char_length(id) BETWEEN 1 AND 128),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 120),
    owner_user_id text NOT NULL,
    token_salt bytea NOT NULL CHECK (octet_length(token_salt) = 32),
    token_hash bytea NOT NULL CHECK (octet_length(token_hash) = 32),
    webhook_secret_ciphertext bytea NULL,
    webhook_url text NULL CHECK (webhook_url IS NULL OR char_length(webhook_url) BETWEEN 1 AND 2048),
    capabilities jsonb NOT NULL DEFAULT '[]'::jsonb,
    allowed_stages jsonb NOT NULL DEFAULT '[]'::jsonb,
    subscribed_event_types jsonb NOT NULL DEFAULT '[]'::jsonb,
    last_delivery_http_status integer NULL,
    last_delivery_error_class text NULL CHECK (last_delivery_error_class IS NULL OR octet_length(last_delivery_error_class) BETWEEN 1 AND 64),
    last_delivery_at timestamptz NULL,
    last_delivery_id text NULL CHECK (last_delivery_id IS NULL OR octet_length(last_delivery_id) BETWEEN 1 AND 128),
    revoked_at timestamptz NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, id),
    CONSTRAINT companion_connections_workspace_name_key UNIQUE (workspace_id, name),
    CHECK ((webhook_url IS NULL) = (webhook_secret_ciphertext IS NULL))
);

-- Token verification finds a connection by its server-generated ID alone and
-- derives the workspace from the row.
CREATE INDEX IF NOT EXISTS companion_connections_id_idx ON companion_connections (id);

-- Each connection's last roster. Replacement rewrites it; revocation keeps it
-- as history.
CREATE TABLE IF NOT EXISTS companion_agent_roster (
    workspace_id text NOT NULL,
    companion_id text NOT NULL,
    handle text NOT NULL CHECK (handle ~ '^[a-z0-9][a-z0-9-]{0,39}$'),
    display_name text NOT NULL CHECK (char_length(display_name) BETWEEN 1 AND 120),
    role_summary text NOT NULL DEFAULT '' CHECK (char_length(role_summary) <= 1000),
    is_admin boolean NOT NULL DEFAULT false,
    PRIMARY KEY (workspace_id, companion_id, handle),
    FOREIGN KEY (workspace_id, companion_id) REFERENCES companion_connections(workspace_id, id) ON DELETE CASCADE
);

-- The handle claims of active connections. The primary key keeps a handle
-- unique among a workspace's active connections; revocation deletes the
-- connection's claims.
CREATE TABLE IF NOT EXISTS companion_active_handles (
    workspace_id text NOT NULL,
    handle text NOT NULL,
    companion_id text NOT NULL,
    PRIMARY KEY (workspace_id, handle),
    FOREIGN KEY (workspace_id, companion_id) REFERENCES companion_connections(workspace_id, id) ON DELETE CASCADE
);

-- IDs-only wakeup events under a monotonic workspace cursor. seq comes from
-- companion_workspace_state in the inserting transaction, which holds that
-- row's lock until commit, so cursors commit in ascending order.
CREATE TABLE IF NOT EXISTS companion_events (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    seq bigint NOT NULL CHECK (seq > 0),
    event_id text NOT NULL CHECK (char_length(event_id) BETWEEN 1 AND 128),
    event_type text NOT NULL CHECK (event_type IN ('forum.thread_created','forum.comment_created','work_order.claimable','gate.resolved')),
    occurred_at timestamptz NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (workspace_id, seq),
    CONSTRAINT companion_events_workspace_event_id_key UNIQUE (workspace_id, event_id)
);

-- The serialization row of a workspace's Companion writes: every connection,
-- roster, and event write locks it first. event_seq is the event high-water
-- mark; mutation_revision counts connection and roster writes.
CREATE TABLE IF NOT EXISTS companion_workspace_state (
    workspace_id text PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    event_seq bigint NOT NULL DEFAULT 0 CHECK (event_seq >= 0),
    mutation_revision bigint NOT NULL DEFAULT 0 CHECK (mutation_revision >= 0)
);

-- The claim attribution of a Companion claim. A claim by a person stores NULL
-- in all three. owner_user_id names the connection's owning operator; no
-- companion foreign key exists, so no connection change removes a claim.
ALTER TABLE work_orders ADD COLUMN IF NOT EXISTS companion_id text NULL;
ALTER TABLE work_orders ADD COLUMN IF NOT EXISTS owner_user_id text NULL REFERENCES users(id) ON DELETE SET NULL;
ALTER TABLE work_orders ADD COLUMN IF NOT EXISTS agent_handle text NULL;

-- Migration 190 generated the activity capture function of work_orders from
-- the columns that existed then. This regenerates that one function the same
-- way, so the three claim attribution columns are covered like every other
-- work_orders column except the two authority snapshots. The triggers keep
-- naming the function, and the generator is unchanged for every other table.
DO $generate$
DECLARE
    projection text;
    changed text;
    capture text;
BEGIN
    SELECT string_agg('"' || replace(a.attname, '"', '""') || '"', ', ' ORDER BY a.attnum)
    INTO projection
    FROM pg_attribute a
    WHERE a.attrelid = to_regclass('work_orders')
      AND a.attnum > 0
      AND NOT a.attisdropped
      AND a.attname <> ALL (ARRAY['served_requirement_snapshot', 'governance_snapshot']::text[]);
    IF projection IS NULL THEN
        RAISE EXCEPTION 'activity revisions: covered table work_orders has no covered column';
    END IF;
    changed := format('((SELECT %1$s FROM o EXCEPT ALL SELECT %1$s FROM n) UNION ALL (SELECT %1$s FROM n EXCEPT ALL SELECT %1$s FROM o))', projection);
    capture := 'INSERT INTO workspace_activity_revision_pending AS p (txid, counter_key, revision, event_count, event_max_id) '
        || 'SELECT pg_current_xact_id(), k.counter_key, 1, 0, 0 FROM (SELECT DISTINCT r.workspace_id FROM %s r) AS k(counter_key) '
        || 'ON CONFLICT (txid, counter_key) DO UPDATE SET revision = 1';
    EXECUTE format($fn$
CREATE OR REPLACE FUNCTION %1$I() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $body$
BEGIN
    IF TG_OP = 'INSERT' THEN
        %2$s;
    ELSIF TG_OP = 'DELETE' THEN
        %3$s;
    ELSE
        %5$s
        %4$s;
    END IF;
    RETURN NULL;
END
$body$$fn$,
        'conveyor_activity_capture_work_orders',
        format(capture, 'n'),
        format(capture, 'o'),
        format(capture, changed),
        '');
END
$generate$;

-- Each Companion connection write appends one task-less workspace audit
-- event (component-companions, Public surfaces). This keeps every kind that
-- migration 186 admits, keeps its task and job rules, and adds the six
-- Companion kinds. It is added NOT VALID, as migration 186 adds it, so adding
-- it scans no stored row under the table lock.
ALTER TABLE events DROP CONSTRAINT IF EXISTS events_scope_check;
ALTER TABLE events ADD CONSTRAINT events_scope_check CHECK (
  task_id IS NOT NULL OR (kind IN ('artifact.metadata_repaired',
    'workspace.github_app_connected','workspace.github_app_replaced','workspace.github_app_disconnected','workspace.github_app_installation_recorded',
    'workspace.github_webhook_secret_set',
    'config.updated','workspace.created','workspace.membership_granted','workspace.membership_revoked','workspace.invitation_resent','identity.legacy_token_rotated',
    'worker.pairing_issued','worker.enrolled','worker.revoked','worker.heartbeat',
    'requirement.created','requirement.version_proposed','requirement.version_confirmed','requirement.version_retired','requirement.version_dismissed','requirement.staleness_acknowledged',
    'requirement.archived','requirement.restored','requirement.title_changed',
    'planning_session.created','planning_session.message_appended','planning_session.finalized','planning_session.abandoned','planning_session.repo_pinned',
    'planning_bundle.finalized','planning_bundle.revised','planning_bundle.approved','planning_bundle.rejected',
    'reference_document.created','reference_document.superseded','reference_document.deleted','reference_document.consulted',
    'system_design.created','system_design.version_proposed','system_design.version_confirmed','system_design.version_dismissed','system_design.consulted','system_design.drift_detected','system_design.drift_resolved',
    'system_design.archived','system_design.restored','system_design.title_changed',
    'decision.proposed','decision.confirmed','decision.dismissed',
    'decision.supersession_sweep_opened','decision.supersession_sweep_reopened','decision.supersession_sweep_auto_cleared','decision.supersession_sweep_dismissed',
    'migration.feature_node_dropped','migration.requirement_reference_repaired','lineage.vocabulary_repaired',
    'lineage.historical_fabrication_recorded','lineage.pull_request_identity_repaired','lineage.rebuilt',
    'crate.created','crate.updated','crate.closed','crate.reopened',
    'environment.created','environment.updated','environment.archived','environment.restored',
    'environment.key_issued','environment.key_revoked','environment.suggestion_ignored',
    'feedback_report.opened','feedback_report.reopened','feedback_report.linked','feedback_report.link_confirmed',
    'feedback_report.link_removed','feedback_report.closed','feedback_report.fix_task_set',
    'feedback_report.came_back',
    'crate.reply_link_created','crate.reply_link_revoked',
    'companion.created','companion.updated','companion.token_rotated','companion.webhook_secret_rotated',
    'companion.revoked','companion.roster_synced'
  ) AND job_id IS NULL)
) NOT VALID;
