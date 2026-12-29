-- A person who narrows a decision mode must confirm each pending factory decision
-- that the new mode no longer permits. The row stays when the mode widens again,
-- because only an adoption or a dismissal answers it.
CREATE TABLE IF NOT EXISTS decision_confirmations (
    workspace_id text NOT NULL,
    task_id text NOT NULL,
    decision_id text NOT NULL,
    required_by text NOT NULL,
    required_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, task_id, decision_id),
    FOREIGN KEY (workspace_id, decision_id) REFERENCES decisions(workspace_id, id) ON DELETE CASCADE
);

-- The decisions that one review verdict judged, bound to its round, seat and
-- head. A merge puts a decision into effect only when an approving row names it.
CREATE TABLE IF NOT EXISTS decision_reviews (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    task_id text NOT NULL,
    review_round integer NOT NULL,
    review_seat integer NOT NULL,
    head_sha text NOT NULL,
    work_order_id text NOT NULL,
    approved boolean NOT NULL,
    decision_ids jsonb NOT NULL,
    recorded_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, task_id, review_round, review_seat, head_sha)
);

-- The event rule keeps every kind that migration 218 admits and adds the demand
-- for a confirmation. NOT VALID keeps the table lock from scanning stored rows.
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
    'decision_mode.changed'
  ) AND job_id IS NULL)
) NOT VALID;
