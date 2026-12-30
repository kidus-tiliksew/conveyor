-- One proposed verification kit and the single decision of a person on it. The ID
-- is the digest of the proposal's repository, commit, kit, kit digest and text, so
-- an approval covers that content only. targets and kit are JSON kept as text, so
-- the reader gets the bytes that were stored. Only the decision columns change,
-- and only while state is pending. An existing kit gets no row here.
CREATE TABLE IF NOT EXISTS verification_kit_proposals (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (id <> ''),
    repository text NOT NULL CHECK (repository <> ''),
    source_sha text NOT NULL CHECK (source_sha <> ''),
    kit_id text NOT NULL CHECK (kit_id <> ''),
    kit_digest text NOT NULL CHECK (length(kit_digest) = 64),
    scenario text NOT NULL CHECK (btrim(scenario) <> ''),
    expected_result text NOT NULL CHECK (btrim(expected_result) <> ''),
    targets text NOT NULL,
    kit text NOT NULL,
    proposed_by text NOT NULL CHECK (proposed_by <> ''),
    created_at timestamptz NOT NULL,
    state text NOT NULL CHECK (state IN ('pending', 'approved', 'rejected')),
    decided_by text NOT NULL DEFAULT '',
    decided_at timestamptz,
    decision_reason text NOT NULL DEFAULT '',
    PRIMARY KEY (workspace_id, id),
    CHECK ((state = 'pending') = (decided_at IS NULL)),
    CHECK ((state = 'pending') = (decided_by = ''))
);

CREATE INDEX IF NOT EXISTS verification_kit_proposals_baseline_idx ON verification_kit_proposals (workspace_id, repository, kit_digest, kit_id);
CREATE INDEX IF NOT EXISTS verification_kit_proposals_state_idx ON verification_kit_proposals (workspace_id, state, created_at DESC, id);

-- The event rule keeps every kind that migration 221 admits and adds the three
-- writes of a kit proposal. NOT VALID keeps the table lock from scanning stored rows.
ALTER TABLE events DROP CONSTRAINT IF EXISTS events_scope_check;
ALTER TABLE events ADD CONSTRAINT events_scope_check CHECK (
  task_id IS NOT NULL OR (kind IN ('artifact.metadata_repaired',
    'workspace.github_app_connected','workspace.github_app_replaced','workspace.github_app_disconnected','workspace.github_app_installation_recorded',
    'workspace.github_webhook_secret_set',
    'config.updated','workspace.created','workspace.archived','workspace.restored','workspace.membership_granted','workspace.membership_revoked','workspace.invitation_resent','workspace.member_recovery_link_sent','identity.legacy_token_rotated',
    'worker.pairing_issued','worker.enrolled','worker.revoked','worker.heartbeat',
    'requirement.created','requirement.version_proposed','requirement.version_confirmed','requirement.version_retired','requirement.version_dismissed','requirement.staleness_acknowledged',
    'requirement.archived','requirement.restored','requirement.title_changed',
    'planning_session.created','planning_session.message_appended','planning_session.finalized','planning_session.abandoned','planning_session.repo_pinned',
    'planning_bundle.finalized','planning_bundle.revised','planning_bundle.approved','planning_bundle.rejected',
    'reference_document.created','reference_document.superseded','reference_document.deleted','reference_document.consulted',
    'system_design.created','system_design.version_proposed','system_design.version_confirmed','system_design.version_dismissed','system_design.consulted','system_design.merge_judged','system_design.drift_detected','system_design.drift_resolved',
    'system_design.archived','system_design.restored','system_design.title_changed',
    'decision.proposed','decision.confirmed','decision.dismissed',
    'decision.adopted','decision.activated','decision.lapsed','decision.confirmation_required',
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
    'forum.link_added','forum.link_removed','forum.thread_graduated',
    'decision_mode.changed',
    'interview.created','interview.saved','interview.built',
    'verification_kit.proposed','verification_kit.approved','verification_kit.rejected'
  ) AND job_id IS NULL)
) NOT VALID;
