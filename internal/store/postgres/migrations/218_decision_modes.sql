-- The decision mode that a person sets on a workspace, a crate or a task. No row,
-- or a NULL mode, means that the level sets none, so every stored workspace
-- resolves to Ask with no backfill. scope_id is the ID of the workspace itself,
-- the crate or the task. It has no foreign key, because it names three tables.
-- The store checks the target in the write, and crates and tasks are not deleted.
CREATE TABLE IF NOT EXISTS decision_modes (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    scope_kind text NOT NULL CHECK (scope_kind IN ('workspace', 'crate', 'task')),
    scope_id text NOT NULL CHECK (scope_id <> ''),
    mode text NULL CHECK (mode IN ('ask', 'auto', 'product_only')),
    PRIMARY KEY (workspace_id, scope_kind, scope_id),
    CHECK (scope_kind <> 'workspace' OR scope_id = workspace_id)
);

-- The event rule keeps every kind that migration 215 admits and adds the change
-- of a workspace's or a crate's mode. A task's change is a task event. NOT VALID
-- keeps the table lock from scanning stored rows.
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
    'decision.adopted','decision.activated','decision.lapsed',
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
