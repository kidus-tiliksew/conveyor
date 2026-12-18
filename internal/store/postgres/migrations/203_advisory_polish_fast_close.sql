-- Opt-in advisory-polish fast-close state on tasks (DEC-180, REQ-15).
ALTER TABLE tasks
    ADD COLUMN IF NOT EXISTS polish_pending BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS polish_fast_close_active BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS polish_fallback_delta BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS polish_baseline_sha TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS polish_head_sha TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS polish_round INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS polish_cited_paths TEXT NOT NULL DEFAULT '[]';

-- Regenerate conveyor_activity_capture_tasks so the new polish columns are
-- covered like every other tasks column except body (matching migration 196).
DO $generate$
DECLARE
    projection text;
    changed text;
    capture text;
    move_locks text;
BEGIN
    SELECT string_agg('"' || replace(a.attname, '"', '""') || '"', ', ' ORDER BY a.attnum)
    INTO projection
    FROM pg_attribute a
    WHERE a.attrelid = to_regclass('tasks')
      AND a.attnum > 0
      AND NOT a.attisdropped
      AND a.attname <> ALL (ARRAY['body']::text[]);
    IF projection IS NULL THEN
        RAISE EXCEPTION 'activity revisions: covered table tasks has no covered column';
    END IF;
    changed := format('((SELECT %1$s FROM o EXCEPT ALL SELECT %1$s FROM n) UNION ALL (SELECT %1$s FROM n EXCEPT ALL SELECT %1$s FROM o))', projection);
    move_locks := 'BEGIN '
        || 'PERFORM 1 FROM jobs j WHERE j.task_id IN (SELECT n.id FROM n JOIN o ON o.id = n.id WHERE o.workspace_id IS DISTINCT FROM n.workspace_id) ORDER BY j.id COLLATE "C" FOR SHARE OF j NOWAIT; '
        || 'PERFORM 1 FROM task_specs s WHERE s.task_id IN (SELECT n.id FROM n JOIN o ON o.id = n.id WHERE o.workspace_id IS DISTINCT FROM n.workspace_id) ORDER BY s.task_id COLLATE "C", s.version FOR SHARE OF s NOWAIT; '
        || 'EXCEPTION WHEN lock_not_available THEN '
        || 'RAISE EXCEPTION ''activity revisions: a moved task has an open write to its jobs or task_specs rows'' '
        || 'USING ERRCODE = ''lock_not_available'', HINT = ''Retry the move after that write ends.''; '
        || 'END;';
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
        %5$s
        %4$s;
    END IF;
    RETURN NULL;
END
$body$$fn$,
        'conveyor_activity_capture_tasks',
        format(capture, 'n'),
        format(capture, 'o'),
        format(capture, changed),
        move_locks);
END
$generate$;
