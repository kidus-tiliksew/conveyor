-- A task's assignee is one member or one Companion connection
-- (component-task-lifecycle invariant 26; component-companions invariants 2
-- and 10; DEC-173(4)). assignee_companion_id names the connection; at most
-- one of the two assignee columns is set, and NULL in both is an unassigned
-- task. The foreign key is scoped by workspace, so a task can name only a
-- connection of its own workspace. Revoking a connection keeps its row, so
-- the key removes no assignment; the clear on revoke belongs to the
-- assignment cascade. No row is backfilled and no event is written.
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS assignee_companion_id text NULL;

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS tasks_single_assignee_check;
ALTER TABLE tasks ADD CONSTRAINT tasks_single_assignee_check
    CHECK (assignee_user_id IS NULL OR assignee_companion_id IS NULL);

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS tasks_assignee_companion_fkey;
ALTER TABLE tasks ADD CONSTRAINT tasks_assignee_companion_fkey
    FOREIGN KEY (workspace_id, assignee_companion_id)
    REFERENCES companion_connections (workspace_id, id);

CREATE INDEX IF NOT EXISTS tasks_assignee_companion_idx
    ON tasks (workspace_id, assignee_companion_id)
    WHERE assignee_companion_id IS NOT NULL;

-- Migration 190 generated the activity capture function of tasks from the
-- columns that existed then. This regenerates that one function the same
-- way, as migration 193 does for work_orders, so assignee_companion_id is
-- covered like every other tasks column except body. The move locks of
-- migration 190 stay as they are. The triggers keep naming the function.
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
