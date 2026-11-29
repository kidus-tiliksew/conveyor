-- component-feedback-reports invariants 30 to 32 and Storage,
-- feature-production-feedback-fixes FX-1, and component-persistence. Every
-- schema change of production feedback step 3, so no later task of the step
-- adds a migration. No backfill: no exact arrival time can be recovered for a
-- stored report, so latest_arrived_at stays NULL until its next entry, and
-- every other new column starts NULL.
--
-- latest_arrived_at is the arrival time of the request whose entry set
-- latest. Every entry sets it, also one that states no commit and no version.
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS latest_arrived_at timestamptz NULL;
-- fix_check_answers holds the fix check's answers and reasons: for each
-- stated repository, commit, and version, by their digest, the answer
-- (contains or does_not_contain) or the reason, with the fix task and the
-- merge commit it was worked out for and the time it was stored. At most 10
-- entries; the writer drops the oldest and every reason no longer kept. It
-- holds no report text, and no route or served read exposes it.
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS fix_check_answers jsonb NULL;
-- fix_check_next_attempt_at is the earliest time of the next fix check of
-- the report: a claim stores the claim time plus one minute. No read serves
-- it.
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS fix_check_next_attempt_at timestamptz NULL;
-- came_back_at is the time of a return to the Inbox for the current fix task
-- (invariant 32). Recording another fix task clears it.
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS came_back_at timestamptz NULL;

-- The reports whose fix task a task is, read by workspace and fix task.
CREATE INDEX IF NOT EXISTS feedback_reports_fix_task_idx ON feedback_reports (workspace_id, fix_task_id);

-- A return to the Inbox appends feedback_report.came_back, a taskless
-- workspace event (invariants 20 and 32). This keeps every kind migration 182
-- admits, which keeps every kind migration 177 admits, and adds that kind.
-- It is added NOT VALID, as migration 182 adds it, so adding it scans no
-- stored row under the table lock.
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
    'feedback_report.came_back'
  ) AND job_id IS NULL)
) NOT VALID;
