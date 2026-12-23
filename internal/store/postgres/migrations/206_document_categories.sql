-- Editable document categories. Requirements gain the category label that
-- System Designs already carry; an empty string means no category, so every
-- existing requirement starts with none. The category lives on the document
-- row, and changing it writes one task-less audit event. The constraint below
-- keeps every kind, task rule, and job rule that migration 194 admits and
-- adds the two category kinds. It is added NOT VALID, as migration 194 adds
-- it, so adding it scans no stored row under the table lock. Every statement
-- is replay-safe.
ALTER TABLE requirements ADD COLUMN IF NOT EXISTS category text NOT NULL DEFAULT '';

ALTER TABLE events DROP CONSTRAINT IF EXISTS events_scope_check;
ALTER TABLE events ADD CONSTRAINT events_scope_check CHECK (
  task_id IS NOT NULL OR (kind IN ('artifact.metadata_repaired',
    'workspace.github_app_connected','workspace.github_app_replaced','workspace.github_app_disconnected','workspace.github_app_installation_recorded',
    'workspace.github_webhook_secret_set',
    'config.updated','workspace.created','workspace.membership_granted','workspace.membership_revoked','workspace.invitation_resent','identity.legacy_token_rotated',
    'worker.pairing_issued','worker.enrolled','worker.revoked','worker.heartbeat',
    'requirement.created','requirement.version_proposed','requirement.version_confirmed','requirement.version_retired','requirement.version_dismissed','requirement.staleness_acknowledged',
    'requirement.archived','requirement.restored','requirement.title_changed','requirement.category_changed',
    'planning_session.created','planning_session.message_appended','planning_session.finalized','planning_session.abandoned','planning_session.repo_pinned',
    'planning_bundle.finalized','planning_bundle.revised','planning_bundle.approved','planning_bundle.rejected',
    'reference_document.created','reference_document.superseded','reference_document.deleted','reference_document.consulted',
    'system_design.created','system_design.version_proposed','system_design.version_confirmed','system_design.version_dismissed','system_design.consulted','system_design.drift_detected','system_design.drift_resolved',
    'system_design.archived','system_design.restored','system_design.title_changed','system_design.category_changed',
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

-- Migration 190 generated the activity capture function of requirements from
-- the columns that existed then. This regenerates it the same way, so a
-- category change advances the workspace's activity revision, as it does for
-- a System Design. The triggers keep naming the function.
DO $generate$
DECLARE
    projection text;
    changed text;
    capture text;
BEGIN
    SELECT string_agg('"' || replace(a.attname, '"', '""') || '"', ', ' ORDER BY a.attnum)
    INTO projection
    FROM pg_attribute a
    WHERE a.attrelid = to_regclass('requirements')
      AND a.attnum > 0
      AND NOT a.attisdropped;
    IF projection IS NULL THEN
        RAISE EXCEPTION 'activity revisions: covered table requirements has no covered column';
    END IF;
    changed := format('((SELECT %1$s FROM o EXCEPT ALL SELECT %1$s FROM n) UNION ALL (SELECT %1$s FROM n EXCEPT ALL SELECT %1$s FROM o))', projection);
    capture := 'INSERT INTO workspace_activity_revision_pending AS p (txid, counter_key, revision, event_count, event_max_id) '
        || 'SELECT pg_current_xact_id(), k.counter_key, 1, 0, 0 FROM (SELECT DISTINCT r.workspace_id FROM %s r) AS k(counter_key) '
        || 'ON CONFLICT (txid, counter_key) DO UPDATE SET revision = 1';
    EXECUTE format($fn$
CREATE OR REPLACE FUNCTION conveyor_activity_capture_requirements() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $body$
BEGIN
    IF TG_OP = 'INSERT' THEN
        %1$s;
    ELSIF TG_OP = 'DELETE' THEN
        %2$s;
    ELSE
        %3$s;
    END IF;
    RETURN NULL;
END
$body$$fn$,
        format(capture, 'n'),
        format(capture, 'o'),
        format(capture, changed));
END
$generate$;
