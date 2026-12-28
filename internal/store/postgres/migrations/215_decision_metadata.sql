-- A decision records its kind, a plain summary, the requirements and code paths
-- that it governs, who wrote it, who owns it now, and whether it is in effect.
--
-- Every row stored before this file, and every row that an older server still
-- inserts, takes the defaults: a standard decision that a person wrote and owns.
-- An empty summary reads as the statement. No stored text, status, actor, time,
-- origin or replacement changes.
ALTER TABLE decisions
  ADD COLUMN kind text NOT NULL DEFAULT 'standard',
  ADD COLUMN summary text NOT NULL DEFAULT '',
  ADD COLUMN requirement_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN governs jsonb NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN target_state text NOT NULL DEFAULT '',
  ADD COLUMN transition_rules text NOT NULL DEFAULT '',
  ADD COLUMN rollback_plan text NOT NULL DEFAULT '',
  ADD COLUMN author_kind text NOT NULL DEFAULT 'human',
  ADD COLUMN owner_kind text NOT NULL DEFAULT 'human',
  ADD COLUMN adopted_by text,
  ADD COLUMN adopted_at timestamptz;

-- The database derives the effect from the status, so a status that an older
-- server writes during an upgrade can never leave the two apart.
ALTER TABLE decisions ADD COLUMN lifecycle text NOT NULL GENERATED ALWAYS AS (
  CASE status WHEN 'proposed' THEN 'pending' WHEN 'confirmed' THEN 'active' ELSE 'lapsed' END
) STORED;

ALTER TABLE decisions ADD CONSTRAINT decisions_kind_check CHECK (kind IN ('standard','architecture'));
ALTER TABLE decisions ADD CONSTRAINT decisions_links_check CHECK (
  jsonb_typeof(requirement_ids)='array' AND jsonb_typeof(governs)='array');
-- Only a factory decision changes owner, and only an adoption changes it.
ALTER TABLE decisions ADD CONSTRAINT decisions_ownership_check CHECK (
  (author_kind='human' AND owner_kind='human' AND adopted_by IS NULL AND adopted_at IS NULL)
  OR (author_kind='factory' AND owner_kind='factory' AND adopted_by IS NULL AND adopted_at IS NULL)
  OR (author_kind='factory' AND owner_kind='human' AND adopted_by IS NOT NULL AND adopted_at IS NOT NULL)
);

-- The end of a task finds its pending decisions here.
CREATE INDEX decisions_origin_task_lifecycle_idx
  ON decisions(workspace_id,origin_task_id,lifecycle) WHERE origin_task_id IS NOT NULL;

-- The event rule keeps every kind that migration 213 admits and adds the three
-- decision kinds. NOT VALID keeps the table lock from scanning stored rows.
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
    'forum.link_added','forum.link_removed','forum.thread_graduated'
  ) AND job_id IS NULL)
) NOT VALID;
