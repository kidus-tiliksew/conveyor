-- A task saves the confirmed version of each document it holds and the
-- decision in effect for each decision it cites, so a later confirmation,
-- retirement, or replacement marks it stale until its first implementation,
-- verification, or review claim. A read compares these rows with the committed
-- authority, so no confirmation writes to every task. Go fills the rows of
-- every open task after this file runs, by replaying its recorded events.
CREATE TABLE IF NOT EXISTS task_stale_context_pins (
  workspace_id text NOT NULL,
  task_id text NOT NULL,
  kind text NOT NULL CHECK (kind IN ('requirement','system_design','decision')),
  subject_id text NOT NULL CHECK (subject_id <> ''),
  version integer NOT NULL DEFAULT 0 CHECK (version >= 0),
  retired boolean NOT NULL DEFAULT false,
  resolved_id text NOT NULL DEFAULT '',
  -- sources names why a decision pin exists, comma-separated: text, plan,
  -- scope, or design:<id>. A document pin has none.
  sources text NOT NULL DEFAULT '',
  pinned_at timestamptz NOT NULL,
  PRIMARY KEY (workspace_id, task_id, kind, subject_id)
);
CREATE INDEX IF NOT EXISTS task_stale_context_pins_subject_idx ON task_stale_context_pins (workspace_id, kind, subject_id);

-- The first implementation, verification, or review claim of a task ends
-- detection. claim_json keeps the difference that claim saw under the warn
-- policy, so its work order shows it after a restart.
CREATE TABLE IF NOT EXISTS task_stale_context (
  workspace_id text NOT NULL,
  task_id text NOT NULL,
  delivery_claimed_at timestamptz NOT NULL,
  claim_json jsonb,
  PRIMARY KEY (workspace_id, task_id)
);

-- A workspace without a row uses the warn policy.
CREATE TABLE IF NOT EXISTS workspace_stale_context_policies (
  workspace_id text PRIMARY KEY,
  policy text NOT NULL CHECK (policy IN ('warn','block')),
  updated_by text NOT NULL,
  updated_at timestamptz NOT NULL
);

-- A policy change records one task-less event. The event rule keeps every
-- kind that migration 225 admits and adds that one. NOT VALID keeps the table
-- lock from scanning stored rows.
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
    'decision.adopted','decision.scope_updated','decision.activated','decision.lapsed','decision.confirmation_required',
    'decision.supersession_sweep_opened','decision.supersession_sweep_reopened','decision.supersession_sweep_auto_cleared','decision.supersession_sweep_dismissed',
    'migration.feature_node_dropped','migration.requirement_reference_repaired','lineage.vocabulary_repaired',
    'lineage.historical_fabrication_recorded','lineage.pull_request_identity_repaired','lineage.rebuilt',
    'crate.created','crate.updated','crate.closed','crate.reopened',
    'environment.created','environment.updated','environment.archived','environment.restored',
    'environment.key_issued','environment.key_revoked','environment.suggestion_ignored',
    'feedback_report.opened','feedback_report.reopened','feedback_report.linked','feedback_report.link_confirmed',
    'feedback_report.link_removed','feedback_report.closed','feedback_report.fix_task_set',
    'feedback_report.came_back',
    'feedback_report.auto_fix_queued','feedback_report.auto_fix_failed','feedback_report.auto_fix_paused',
    'crate.reply_link_created','crate.reply_link_revoked',
    'companion.created','companion.updated','companion.token_rotated','companion.webhook_secret_rotated',
    'companion.revoked','companion.roster_synced',
    'forum.subforum_created','forum.subforum_updated','forum.subforum_archived',
    'forum.thread_created','forum.thread_updated','forum.comment_created',
    'forum.link_added','forum.link_removed','forum.thread_graduated',
    'decision_mode.changed',
    'interview.created','interview.saved','interview.built',
    'verification_kit.proposed','verification_kit.approved','verification_kit.rejected',
    'environment.proposed','environment.proposal_approved','environment.proposal_rejected',
    'workspace.stale_context_policy_changed'
  ) AND job_id IS NULL)
) NOT VALID;
