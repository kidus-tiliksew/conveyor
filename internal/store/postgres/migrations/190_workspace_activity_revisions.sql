-- Board validation counters (component-web-task-surfaces v76 invariant 18).
--
-- workspace_activity_revisions holds, per workspace, a revision that every
-- write changing a covered column of store.ActivityValidationTables advances,
-- and the count and maximum ID of the workspace's events. The literal key
-- __global_users__ holds the revision every covered users write advances,
-- because users carries no workspace. SingleStore already has this table
-- (its migrations 0057 and 0059), so this file is PostgreSQL-only
-- (component-persistence v118 invariant 35).
--
-- Statement triggers with transition tables capture every write to the 16
-- covered tables and every new events row, whatever SQL or binary wrote it.
-- They stage one row per transaction and counter key in
-- workspace_activity_revision_pending, which exists only to hold what a
-- trigger recorded until its transaction commits (invariant 35). A deferred
-- constraint trigger flushes the staged keys into the counters at commit, in
-- one bytewise key order, so no capture trigger takes a counter row lock and
-- concurrent commits lock counter rows in one order. A rolled back
-- transaction or savepoint takes its staged rows with it. Nothing reads the
-- staging table at request time.
--
-- The upgrade pauses writes. This file locks the covered tables and events
-- against writers before it installs the triggers and holds those locks
-- until the migration transaction commits. The lock on events waits for
-- every transaction that is still adding events to finish, so the backfill
-- below counts each committed event once and every later event goes through
-- the installed trigger. The backfill is one grouped count and maximum over
-- all of events. It reads no payload and writes nothing to events
-- (component-persistence v118 invariant 37), but on a large ledger it reads
-- the whole heap or index and can spill, and writers wait for it. A lock
-- that cannot be taken, a deadlock, or any other failure aborts the whole
-- migration transaction, so nothing partial commits (invariant 36).

CREATE TABLE IF NOT EXISTS workspace_activity_revisions (
    workspace_id text PRIMARY KEY,
    revision bigint NOT NULL DEFAULT 0,
    event_count bigint NOT NULL DEFAULT 0,
    event_max_id bigint NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS workspace_activity_revision_pending (
    txid xid8 NOT NULL,
    counter_key text NOT NULL,
    revision bigint NOT NULL,
    event_count bigint NOT NULL,
    event_max_id bigint NOT NULL,
    PRIMARY KEY (txid, counter_key)
);

-- The writer fence. SHARE ROW EXCLUSIVE conflicts with every INSERT, UPDATE,
-- and DELETE, and CREATE TRIGGER needs it anyway. events comes last, as a
-- command writes its rows before its audit event (invariant 5).
LOCK TABLE tasks, task_dependencies, task_dependency_additions, jobs, work_orders,
    task_specs, requirements, requirement_versions, system_designs,
    system_design_versions, decisions, task_context_proposals,
    monitor_observations, workspace_role_bindings, users, feedback_reports,
    events
    IN SHARE ROW EXCLUSIVE MODE;

-- The commit flush. Its first run in a transaction moves every staged key of
-- that transaction into the counters, one upsert per key in bytewise order,
-- and deletes the staged rows. Later runs in the same commit find none.
CREATE OR REPLACE FUNCTION conveyor_activity_flush() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $flush$
DECLARE
    staged record;
BEGIN
    FOR staged IN
        SELECT counter_key, revision, event_count, event_max_id
        FROM workspace_activity_revision_pending
        WHERE txid = pg_current_xact_id()
        ORDER BY counter_key COLLATE "C"
    LOOP
        INSERT INTO workspace_activity_revisions AS w (workspace_id, revision, event_count, event_max_id)
        VALUES (staged.counter_key, staged.revision, staged.event_count, staged.event_max_id)
        ON CONFLICT (workspace_id) DO UPDATE SET
            revision = w.revision + EXCLUDED.revision,
            event_count = w.event_count + EXCLUDED.event_count,
            event_max_id = GREATEST(w.event_max_id, EXCLUDED.event_max_id);
    END LOOP;
    DELETE FROM workspace_activity_revision_pending WHERE txid = pg_current_xact_id();
    RETURN NULL;
END
$flush$;

DROP TRIGGER IF EXISTS conveyor_activity_flush ON workspace_activity_revision_pending;
CREATE CONSTRAINT TRIGGER conveyor_activity_flush
    AFTER INSERT ON workspace_activity_revision_pending
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION conveyor_activity_flush();

-- Every new events row adds to its workspace's count, and the greatest new
-- ID raises the maximum. A row that commits after a higher ID still adds to
-- the count. A conflict-skipped or failed row is not in the transition table.
CREATE OR REPLACE FUNCTION conveyor_activity_capture_events() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $capture$
BEGIN
    INSERT INTO workspace_activity_revision_pending AS p (txid, counter_key, revision, event_count, event_max_id)
    SELECT pg_current_xact_id(), n.workspace_id, 0, count(*), max(n.id)
    FROM n
    GROUP BY n.workspace_id
    ON CONFLICT (txid, counter_key) DO UPDATE SET
        event_count = p.event_count + EXCLUDED.event_count,
        event_max_id = GREATEST(p.event_max_id, EXCLUDED.event_max_id);
    RETURN NULL;
END
$capture$;

CREATE OR REPLACE TRIGGER conveyor_activity_events_insert
    AFTER INSERT ON events
    REFERENCING NEW TABLE AS n
    FOR EACH STATEMENT EXECUTE FUNCTION conveyor_activity_capture_events();

-- A jobs or task_specs row belongs to its task's workspace. The foreign keys
-- to tasks do not cascade, so the task of a changed row still exists when
-- the statement trigger runs. A task that does not resolve stops the write
-- rather than drop its scope. The read takes no lock: a child write keeps
-- the task locks its own code takes, in the order that code takes them.
-- A move of a task to another workspace is ordered against child writes on
-- the move's side, in the tasks capture below.
CREATE OR REPLACE FUNCTION conveyor_activity_task_workspaces(row_task_ids text[]) RETURNS SETOF text
LANGUAGE plpgsql SET search_path FROM CURRENT AS $resolve$
DECLARE
    unresolved text;
BEGIN
    SELECT x INTO unresolved FROM unnest(row_task_ids) AS x
    WHERE NOT EXISTS (SELECT 1 FROM tasks t WHERE t.id = x)
    LIMIT 1;
    IF unresolved IS NOT NULL THEN
        RAISE EXCEPTION 'activity revisions: task % of a covered row does not exist', unresolved;
    END IF;
    RETURN QUERY SELECT DISTINCT t.workspace_id FROM tasks t WHERE t.id = ANY (row_task_ids);
END
$resolve$;

-- One capture function and three statement triggers per covered table. The
-- declarations below are store.ActivityValidationTables: table, scope, and
-- excluded columns (TestActivityRevisionMigrationCoverage keeps them equal).
-- The projection is every column the catalog holds now minus the excluded
-- ones. An INSERT or DELETE changes the row set. An UPDATE changes it only
-- when the multisets of projected old and new rows differ, compared in both
-- directions with null-safe set equality, and then both the old and the new
-- scopes advance. A table that later gains a covered column needs a new
-- migration that extends its projection.
--
-- A move of a task to another workspace must not pass an open write to the
-- task's jobs and task_specs rows, and it must not wait for one either. The
-- move's UPDATE already holds the task row FOR UPDATE, because it changes the
-- task's (workspace_id, id) key. Its statement trigger then takes FOR SHARE
-- NOWAIT on those child rows. If one of them has an open UPDATE or DELETE,
-- the move fails at once with lock_not_available and its whole statement
-- rolls back, so nothing of it commits and it waits for no child row. A
-- store transaction that wrote the child row and then asks for the task row
-- (an activity refresh, a FOR UPDATE, or the foreign-key check of a task
-- event) waits only until the failed move ends, which is at once for a move
-- in its own statement and at the client's rollback inside an explicit
-- transaction. A move that takes the child locks first commits before any
-- later child write, which then resolves the new workspace, and the move
-- advances the old and the new workspace. An INSERT of a child row already
-- waits for the move through its foreign-key check, and the move does not
-- lock an uncommitted new row. So a child write never leaves the new
-- workspace with an unchanged revision over a changed row. Only a tasks
-- UPDATE that changes workspace_id takes these locks, and no store code
-- moves a task.
DO $generate$
DECLARE
    spec record;
    projection text;
    changed text;
    scoped text;
    capture text;
    move_locks text;
BEGIN
    FOR spec IN
        SELECT * FROM (VALUES
            ('tasks', 'workspace', ARRAY['body']::text[]),
            ('task_dependencies', 'workspace', ARRAY[]::text[]),
            ('task_dependency_additions', 'workspace', ARRAY[]::text[]),
            ('jobs', 'task', ARRAY[]::text[]),
            ('work_orders', 'workspace', ARRAY['served_requirement_snapshot', 'governance_snapshot']::text[]),
            ('task_specs', 'task', ARRAY['content', 'acceptance', 'decomposition']::text[]),
            ('requirements', 'workspace', ARRAY[]::text[]),
            ('requirement_versions', 'workspace', ARRAY['content', 'statements_json', 'derived_from']::text[]),
            ('system_designs', 'workspace', ARRAY[]::text[]),
            ('system_design_versions', 'workspace', ARRAY['content', 'governs']::text[]),
            ('decisions', 'workspace', ARRAY['context', 'alternatives_rejected']::text[]),
            ('task_context_proposals', 'workspace', ARRAY[]::text[]),
            ('monitor_observations', 'workspace', ARRAY[]::text[]),
            ('workspace_role_bindings', 'workspace', ARRAY[]::text[]),
            ('users', 'member', ARRAY['password_hash']::text[]),
            ('feedback_reports', 'workspace', ARRAY['linking_last_attempt_at', 'line_progress', 'timing_result', 'fix_check_answers', 'fix_check_next_attempt_at', 'revision']::text[])
        ) AS declared(table_name, scope, excluded)
    LOOP
        IF to_regclass(spec.table_name) IS NULL THEN
            RAISE EXCEPTION 'activity revisions: covered table % does not exist', spec.table_name;
        END IF;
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
        -- scoped(%s) turns a row source into the counter keys it advances.
        scoped := CASE spec.scope
            WHEN 'workspace' THEN 'SELECT DISTINCT r.workspace_id FROM %s r'
            WHEN 'task' THEN 'SELECT r.scope FROM conveyor_activity_task_workspaces(ARRAY(SELECT DISTINCT s.task_id FROM %s s)) AS r(scope)'
            WHEN 'member' THEN 'SELECT ''__global_users__''::text FROM %s r LIMIT 1'
        END;
        IF scoped IS NULL THEN
            RAISE EXCEPTION 'activity revisions: table % has unknown scope %', spec.table_name, spec.scope;
        END IF;
        move_locks := '';
        IF spec.table_name = 'tasks' THEN
            move_locks := 'BEGIN '
                || 'PERFORM 1 FROM jobs j WHERE j.task_id IN (SELECT n.id FROM n JOIN o ON o.id = n.id WHERE o.workspace_id IS DISTINCT FROM n.workspace_id) ORDER BY j.id COLLATE "C" FOR SHARE OF j NOWAIT; '
                || 'PERFORM 1 FROM task_specs s WHERE s.task_id IN (SELECT n.id FROM n JOIN o ON o.id = n.id WHERE o.workspace_id IS DISTINCT FROM n.workspace_id) ORDER BY s.task_id COLLATE "C", s.version FOR SHARE OF s NOWAIT; '
                || 'EXCEPTION WHEN lock_not_available THEN '
                || 'RAISE EXCEPTION ''activity revisions: a moved task has an open write to its jobs or task_specs rows'' '
                || 'USING ERRCODE = ''lock_not_available'', HINT = ''Retry the move after that write ends.''; '
                || 'END;';
        END IF;
        capture := 'INSERT INTO workspace_activity_revision_pending AS p (txid, counter_key, revision, event_count, event_max_id) '
            || 'SELECT pg_current_xact_id(), k.counter_key, 1, 0, 0 FROM (' || scoped || ') AS k(counter_key) '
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
            'conveyor_activity_capture_' || spec.table_name,
            format(capture, 'n'),
            format(capture, 'o'),
            format(capture, changed),
            move_locks);
        EXECUTE format('CREATE OR REPLACE TRIGGER %I AFTER INSERT ON %I REFERENCING NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION %I()',
            'conveyor_activity_' || spec.table_name || '_insert', spec.table_name, 'conveyor_activity_capture_' || spec.table_name);
        EXECUTE format('CREATE OR REPLACE TRIGGER %I AFTER UPDATE ON %I REFERENCING OLD TABLE AS o NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION %I()',
            'conveyor_activity_' || spec.table_name || '_update', spec.table_name, 'conveyor_activity_capture_' || spec.table_name);
        EXECUTE format('CREATE OR REPLACE TRIGGER %I AFTER DELETE ON %I REFERENCING OLD TABLE AS o FOR EACH STATEMENT EXECUTE FUNCTION %I()',
            'conveyor_activity_' || spec.table_name || '_delete', spec.table_name, 'conveyor_activity_capture_' || spec.table_name);
    END LOOP;
END
$generate$;

-- The baseline, read under the fence above: one grouped pass over events,
-- then a zero row for each workspace without events. The shared users row is
-- seeded when the database already holds a workspace or a user. A fresh
-- database stays empty, and the read takes a missing row as zero. Every
-- statement in this file can run again on a database that already has it:
-- the event counts are set to the exact aggregate, not added to, and the
-- revisions keep their values.
INSERT INTO workspace_activity_revisions (workspace_id, event_count, event_max_id)
SELECT workspace_id, count(*), max(id) FROM events GROUP BY workspace_id
ON CONFLICT (workspace_id) DO UPDATE SET
    event_count = EXCLUDED.event_count,
    event_max_id = EXCLUDED.event_max_id;

INSERT INTO workspace_activity_revisions (workspace_id)
SELECT id FROM workspaces
ON CONFLICT (workspace_id) DO NOTHING;

INSERT INTO workspace_activity_revisions (workspace_id)
SELECT '__global_users__'
WHERE EXISTS (SELECT 1 FROM workspaces) OR EXISTS (SELECT 1 FROM users)
ON CONFLICT (workspace_id) DO NOTHING;
