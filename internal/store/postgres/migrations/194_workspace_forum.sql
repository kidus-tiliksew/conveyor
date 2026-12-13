-- component-forum v2 invariants 1 to 5 and 9 to 15, Public surfaces, State
-- and failure; req-forum v2 REQ-1, AC-2.1; DEC-170; and component-persistence.
-- The Workspace Forum tables, the seeding of the four default sub-forums for
-- every workspace, and the nine Forum audit kinds. The whole file runs in the
-- one migration transaction, so a fault rolls every statement back and the
-- ledger keeps no row for it; a later start replays it from the beginning.
-- Every statement is replay-safe.

-- Sub-forums. A slug is unique in its workspace, archived rows included, and
-- never changes. The four defaults hold the reserved IDs default-<slug>;
-- created sub-forums hold minted fsf_ IDs, so the two never collide.
CREATE TABLE IF NOT EXISTS forum_subforums (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (octet_length(id) BETWEEN 1 AND 128),
    slug text NOT NULL CHECK (slug ~ '^[a-z0-9][a-z0-9-]{0,39}$'),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 120),
    description text NOT NULL DEFAULT '' CHECK (char_length(description) <= 2000),
    humans_only boolean NOT NULL DEFAULT false,
    max_agent_rounds integer NOT NULL DEFAULT 3 CHECK (max_agent_rounds BETWEEN 0 AND 100),
    archived_at timestamptz NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, id),
    CONSTRAINT forum_subforums_workspace_slug_key UNIQUE (workspace_id, slug)
);
CREATE INDEX IF NOT EXISTS forum_subforums_order_idx ON forum_subforums (workspace_id, created_at, id COLLATE "C");

-- Threads. Text columns are unbounded: the size caps apply to submitted text
-- before redaction, so redaction never creates another limit. The author is
-- the typed actor that wrote the post; companion_id, owner_user_id, and
-- agent_handle are set only for a Companion connection. Mentions are JSON
-- arrays of the resolved user IDs and handles.
CREATE TABLE IF NOT EXISTS forum_threads (
    workspace_id text NOT NULL,
    id text NOT NULL CHECK (octet_length(id) BETWEEN 1 AND 128),
    subforum_id text NOT NULL,
    title text NOT NULL CHECK (title <> ''),
    body text NOT NULL CHECK (body <> ''),
    state text NOT NULL CHECK (state IN ('open', 'resolved', 'archived')),
    humans_only boolean NOT NULL,
    author_id text NOT NULL CHECK (author_id <> ''),
    author_role text NOT NULL CHECK (author_role IN ('human', 'companion')),
    companion_id text NULL,
    owner_user_id text NULL,
    agent_handle text NULL CHECK (agent_handle IS NULL OR agent_handle ~ '^[a-z0-9][a-z0-9-]{0,39}$'),
    mentioned_user_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
    mentioned_handles jsonb NOT NULL DEFAULT '[]'::jsonb,
    origin_work_order_id text NULL,
    last_activity_at timestamptz NOT NULL,
    comment_count integer NOT NULL DEFAULT 0 CHECK (comment_count >= 0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, subforum_id) REFERENCES forum_subforums (workspace_id, id) ON DELETE CASCADE,
    CHECK ((author_role = 'companion') = (companion_id IS NOT NULL AND owner_user_id IS NOT NULL)),
    CHECK (author_role = 'companion' OR agent_handle IS NULL)
);
CREATE INDEX IF NOT EXISTS forum_threads_activity_idx ON forum_threads (workspace_id, last_activity_at DESC, id COLLATE "C");
CREATE INDEX IF NOT EXISTS forum_threads_subforum_activity_idx ON forum_threads (workspace_id, subforum_id, last_activity_at DESC, id COLLATE "C");
CREATE INDEX IF NOT EXISTS forum_threads_origin_idx ON forum_threads (workspace_id, origin_work_order_id) WHERE origin_work_order_id IS NOT NULL;

-- Comments. A parent is a comment of the same workspace and thread: the
-- composite foreign key on (workspace_id, thread_id, parent_comment_id)
-- refuses a parent from another thread or workspace, and a NULL parent is a
-- top-level comment.
CREATE TABLE IF NOT EXISTS forum_comments (
    workspace_id text NOT NULL,
    id text NOT NULL CHECK (octet_length(id) BETWEEN 1 AND 128),
    thread_id text NOT NULL,
    parent_comment_id text NULL,
    body text NOT NULL CHECK (body <> ''),
    author_id text NOT NULL CHECK (author_id <> ''),
    author_role text NOT NULL CHECK (author_role IN ('human', 'companion')),
    companion_id text NULL,
    owner_user_id text NULL,
    agent_handle text NULL CHECK (agent_handle IS NULL OR agent_handle ~ '^[a-z0-9][a-z0-9-]{0,39}$'),
    mentioned_user_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
    mentioned_handles jsonb NOT NULL DEFAULT '[]'::jsonb,
    origin_work_order_id text NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, id),
    CONSTRAINT forum_comments_thread_id_key UNIQUE (workspace_id, thread_id, id),
    FOREIGN KEY (workspace_id, thread_id) REFERENCES forum_threads (workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, thread_id, parent_comment_id) REFERENCES forum_comments (workspace_id, thread_id, id) ON DELETE CASCADE,
    CHECK ((author_role = 'companion') = (companion_id IS NOT NULL AND owner_user_id IS NOT NULL)),
    CHECK (author_role = 'companion' OR agent_handle IS NULL)
);
CREATE INDEX IF NOT EXISTS forum_comments_thread_order_idx ON forum_comments (workspace_id, thread_id, created_at, id COLLATE "C");
CREATE INDEX IF NOT EXISTS forum_comments_origin_idx ON forum_comments (workspace_id, origin_work_order_id) WHERE origin_work_order_id IS NOT NULL;

-- Thread links. No unique key holds the logical tuple: a writer compares the
-- whole (target_kind, target_ref, relation) tuple byte for byte under the
-- thread lock. idempotency_key is set only on a graduated_task link and is
-- found by an exact lookup. These rows are never lineage links.
CREATE TABLE IF NOT EXISTS forum_thread_links (
    workspace_id text NOT NULL,
    id text NOT NULL CHECK (octet_length(id) BETWEEN 1 AND 128),
    thread_id text NOT NULL,
    target_kind text NOT NULL CHECK (target_kind IN ('task', 'requirement', 'system_design', 'decision', 'feedback_report', 'repo_path')),
    target_ref text NOT NULL CHECK (octet_length(target_ref) BETWEEN 1 AND 1024),
    relation text NOT NULL CHECK (relation IN ('related', 'origin', 'graduated_task')),
    created_by text NOT NULL,
    idempotency_key text NULL CHECK (idempotency_key IS NULL OR octet_length(idempotency_key) BETWEEN 1 AND 200),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, thread_id) REFERENCES forum_threads (workspace_id, id) ON DELETE CASCADE,
    CHECK ((relation = 'graduated_task') = (idempotency_key IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS forum_thread_links_order_idx ON forum_thread_links (workspace_id, thread_id, created_at, id COLLATE "C");
CREATE INDEX IF NOT EXISTS forum_thread_links_key_idx ON forum_thread_links (workspace_id, thread_id, idempotency_key) WHERE idempotency_key IS NOT NULL;

-- Each person's private read mark on a thread.
CREATE TABLE IF NOT EXISTS forum_read_cursors (
    workspace_id text NOT NULL,
    thread_id text NOT NULL,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    last_read_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, thread_id, user_id),
    FOREIGN KEY (workspace_id, thread_id) REFERENCES forum_threads (workspace_id, id) ON DELETE CASCADE
);

-- conveyor_seed_forum_subforums inserts each default slug a workspace does
-- not hold yet (req-forum AC-2.1): Product, Architecture, Observations, and
-- General with empty descriptions, humans_only false, and max_agent_rounds
-- 3, 3, 1, and 3. It never changes an existing row, so a renamed,
-- reconfigured, or archived default is never reset. A reserved ID held by
-- another slug raises a primary key error, which rolls the creation back.
CREATE OR REPLACE FUNCTION conveyor_seed_forum_subforums(seed_workspace text, seed_at timestamptz) RETURNS void
LANGUAGE sql SET search_path FROM CURRENT AS $seed$
INSERT INTO forum_subforums (workspace_id, id, slug, name, description, humans_only, max_agent_rounds, archived_at, created_at, updated_at)
VALUES
    (seed_workspace, 'default-product', 'product', 'Product', '', false, 3, NULL, seed_at, seed_at),
    (seed_workspace, 'default-architecture', 'architecture', 'Architecture', '', false, 3, NULL, seed_at, seed_at),
    (seed_workspace, 'default-observations', 'observations', 'Observations', '', false, 1, NULL, seed_at, seed_at),
    (seed_workspace, 'default-general', 'general', 'General', '', false, 3, NULL, seed_at, seed_at)
ON CONFLICT (workspace_id, slug) DO NOTHING
$seed$;

-- Every workspace insert seeds its defaults in the inserting transaction, on
-- every creation path (CreateWorkspace and BootstrapWorkspaceConfig), so a
-- failed creation leaves no sub-forum.
CREATE OR REPLACE FUNCTION conveyor_seed_forum_subforums_trigger() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $body$
BEGIN
    PERFORM conveyor_seed_forum_subforums(NEW.id, date_trunc('microseconds', clock_timestamp()));
    RETURN NULL;
END
$body$;
DROP TRIGGER IF EXISTS workspaces_seed_forum_subforums ON workspaces;
CREATE TRIGGER workspaces_seed_forum_subforums AFTER INSERT ON workspaces
    FOR EACH ROW EXECUTE FUNCTION conveyor_seed_forum_subforums_trigger();

-- The backfill holds workspaces against concurrent inserts first, so every
-- committed workspace enters the scan and an insert waiting on the lock
-- seeds through the trigger after this commit.
LOCK TABLE workspaces IN SHARE MODE;
SELECT conveyor_seed_forum_subforums(id, date_trunc('microseconds', clock_timestamp())) FROM workspaces ORDER BY id;

-- Each Forum write appends one task-less workspace audit event
-- (component-forum invariant 15). This keeps every kind that migration 193
-- admits, keeps its task and job rules, and adds the nine Forum kinds. It is
-- added NOT VALID, as migration 193 adds it, so adding it scans no stored
-- row under the table lock.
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
    'companion.revoked','companion.roster_synced',
    'forum.subforum_created','forum.subforum_updated','forum.subforum_archived',
    'forum.thread_created','forum.thread_updated','forum.comment_created',
    'forum.link_added','forum.link_removed','forum.thread_graduated'
  ) AND job_id IS NULL)
) NOT VALID;
