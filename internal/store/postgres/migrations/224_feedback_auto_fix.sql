-- What a report keeps about its automatic fixes. auto_fix_occurrence counts the
-- sightings that asked for one, and the other columns describe the latest request
-- and the failures since a person last took the report over. A report stored
-- before this file asked for none and is not asked about later. No column holds
-- report text or a key.
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS auto_fix_occurrence bigint NOT NULL DEFAULT 0 CHECK (auto_fix_occurrence >= 0);
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS auto_fix_status text NOT NULL DEFAULT '' CHECK (auto_fix_status IN ('', 'pending', 'filed', 'unmapped', 'suppressed', 'discarded'));
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS auto_fix_repository text NOT NULL DEFAULT '';
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS auto_fix_queued_at timestamptz NULL;
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS auto_fix_next_at timestamptz NULL;
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS auto_fix_failures integer NOT NULL DEFAULT 0 CHECK (auto_fix_failures >= 0);
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS auto_fix_paused_at timestamptz NULL;
ALTER TABLE feedback_reports ADD COLUMN IF NOT EXISTS auto_fix_pause_reason text NOT NULL DEFAULT '';

-- Migration 190 generated the activity capture function of this table from the
-- columns that existed then. This regenerates it the same way, so a write that
-- changes only these columns advances the workspace's activity revision and an open
-- page shows the pause.
DO $generate$
DECLARE
    spec record;
    projection text;
    changed text;
    capture text;
BEGIN
    FOR spec IN
        SELECT * FROM (VALUES
            ('feedback_reports', ARRAY['linking_last_attempt_at', 'line_progress', 'timing_result', 'fix_check_answers', 'fix_check_next_attempt_at', 'revision']::text[])
        ) AS declared(table_name, excluded)
    LOOP
        SELECT string_agg('"' || replace(a.attname, '"', '""') || '"', ', ' ORDER BY a.attnum)
        INTO projection
        FROM pg_attribute a
        WHERE a.attrelid = to_regclass(spec.table_name)
          AND a.attnum > 0
          AND NOT a.attisdropped
          AND a.attname <> ALL (spec.excluded);
        IF projection IS NULL THEN
            RAISE EXCEPTION 'activity revisions: covered table % has no covered column', spec.table_name;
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
        %4$s;
    END IF;
    RETURN NULL;
END
$body$$fn$,
            'conveyor_activity_capture_' || spec.table_name,
            format(capture, 'n'),
            format(capture, 'o'),
            format(capture, changed));
    END LOOP;
END
$generate$;

-- The background intake reads the requests that are due.
CREATE INDEX IF NOT EXISTS feedback_reports_auto_fix_idx ON feedback_reports (workspace_id, auto_fix_next_at) WHERE auto_fix_status = 'pending';

-- One automatic fix task for each occurrence of a report. The primary key and the
-- unique task keep two workers from filing the same occurrence. An empty outcome
-- is not settled, and each attempt is settled once.
CREATE TABLE IF NOT EXISTS feedback_report_auto_fix_attempts (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    report_id text NOT NULL,
    occurrence bigint NOT NULL CHECK (occurrence > 0),
    task_id text NOT NULL CHECK (task_id <> ''),
    outcome text NOT NULL DEFAULT '' CHECK (outcome IN ('', 'closed', 'returned', 'unproven', 'superseded')),
    created_at timestamptz NOT NULL,
    settled_at timestamptz NULL,
    PRIMARY KEY (workspace_id, report_id, occurrence),
    UNIQUE (workspace_id, task_id),
    FOREIGN KEY (workspace_id, report_id) REFERENCES feedback_reports(workspace_id, id) ON DELETE CASCADE,
    CHECK ((outcome = '') = (settled_at IS NULL))
);

CREATE INDEX IF NOT EXISTS feedback_report_auto_fix_attempts_open_idx
    ON feedback_report_auto_fix_attempts (workspace_id, created_at) WHERE outcome = '';

-- The event rule keeps every kind that migration 223 admits and adds the three
-- events of automatic fixes. NOT VALID keeps the table lock from scanning stored
-- rows.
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
    'environment.proposed','environment.proposal_approved','environment.proposal_rejected'
  ) AND job_id IS NULL)
) NOT VALID;
