-- component-reply-links v1 invariants 2 to 4 and 16, Storage;
-- feature-production-feedback-people PE-2; req-production-feedback AC-9.1,
-- AC-9.3, and AC-9.6; req-security-boundaries AC-2.8; and
-- component-persistence. Every schema change of production feedback step 4,
-- so no later task of the step adds a migration. No backfill: every stored
-- report keeps its environment, source, and keys.

-- One row for each reply link of a crate. digest is the SHA-256 of the
-- link's whole value, and the value itself is never stored. A revoked row
-- stays, so a later reply message can name the link it came through. At most
-- one row of a crate is unrevoked. The composite crate key keeps each link
-- in its crate's workspace.
CREATE TABLE IF NOT EXISTS crate_reply_links (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (char_length(id) BETWEEN 1 AND 64),
    crate_id text NOT NULL,
    digest bytea NOT NULL UNIQUE CHECK (octet_length(digest) = 32),
    created_by text NOT NULL,
    created_at timestamptz NOT NULL,
    revoked_by text NULL,
    revoked_at timestamptz NULL,
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, crate_id) REFERENCES crates(workspace_id, id) ON DELETE CASCADE,
    CHECK (num_nonnulls(revoked_by, revoked_at) IN (0, 2))
);

-- At most one unrevoked link for a crate (component-reply-links invariant 2).
CREATE UNIQUE INDEX IF NOT EXISTS crate_reply_links_active_idx
    ON crate_reply_links (workspace_id, crate_id) WHERE revoked_at IS NULL;

-- The links of a crate, in every state.
CREATE INDEX IF NOT EXISTS crate_reply_links_crate_idx
    ON crate_reply_links (workspace_id, crate_id);

-- A reply message is a report with no environment
-- (component-feedback-reports invariant 35). Only the NOT NULL rule of the
-- column changes. A report with no environment holds SQL NULL. The composite
-- environment foreign key of migration 182 keeps its MATCH SIMPLE rule and
-- its delete cascade, so it checks no row whose environment is NULL. The
-- unique key (workspace_id, environment_id, key_digest) stays as it is: two
-- NULL environments never collide, so a watcher report still deduplicates by
-- its environment and problem key, and each reply message keys by its own
-- report ID.
ALTER TABLE feedback_reports ALTER COLUMN environment_id DROP NOT NULL;

-- A report comes from a watcher's key (report) or from a crate's reply link
-- (reply_link). The reopen-source check of migration 184 stays as it is.
ALTER TABLE feedback_reports DROP CONSTRAINT IF EXISTS feedback_reports_source_check;
ALTER TABLE feedback_reports ADD CONSTRAINT feedback_reports_source_check CHECK (source IN ('report', 'reply_link')) NOT VALID;

-- The type a person chose for a reply message: problem or request. A
-- watcher report has none.
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS message_type text NULL;
ALTER TABLE feedback_reports DROP CONSTRAINT IF EXISTS feedback_reports_message_type_check;
ALTER TABLE feedback_reports ADD CONSTRAINT feedback_reports_message_type_check CHECK (message_type IN ('problem', 'request')) NOT VALID;

-- Creating and revoking a reply link each append one taskless workspace
-- event (component-reply-links invariant 16). This keeps every kind
-- migration 185 admits and adds the two kinds. It is added NOT VALID, as
-- migration 185 adds it, so adding it scans no stored row under the table
-- lock.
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
    'crate.reply_link_created','crate.reply_link_revoked'
  ) AND job_id IS NULL)
) NOT VALID;
