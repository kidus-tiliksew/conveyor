-- req-usage-telemetry AC-2.1 and AC-2.4; component-persistence; DEC-1. A usage
-- report can carry cumulative cache token counts, a cost, and the model the
-- harness resolved. All of it is telemetry that no lifecycle decision reads.
--
-- cost_reported tells a reported zero cost from an unknown one, because
-- work_orders.cost_usd is NOT NULL DEFAULT 0. resolved_model stays apart from
-- work_orders.model, the claim's model. No backfill: an existing row reads as
-- zero counts, no reported cost, and no resolved model, and a nonzero
-- historical cost_usd stays known by its value.
ALTER TABLE work_orders
    ADD COLUMN IF NOT EXISTS cost_reported boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS cache_read_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    ADD COLUMN IF NOT EXISTS cache_write_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    ADD COLUMN IF NOT EXISTS resolved_model text NOT NULL DEFAULT '';

ALTER TABLE jobs
    ADD COLUMN IF NOT EXISTS cache_read_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    ADD COLUMN IF NOT EXISTS cache_write_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0);

-- Migrations 190 and 193 generated the activity capture functions of jobs and
-- work_orders from the columns that existed then. This regenerates both the
-- same way, so a report that changes only the new columns advances the
-- workspace's activity revision like any other covered write. The triggers
-- keep naming the functions, and the generator is unchanged for every other
-- table.
DO $generate$
DECLARE
    spec record;
    projection text;
    changed text;
    capture text;
BEGIN
    FOR spec IN
        SELECT * FROM (VALUES
            ('jobs', ARRAY[]::text[],
             'SELECT r.scope FROM conveyor_activity_task_workspaces(ARRAY(SELECT DISTINCT s.task_id FROM %s s)) AS r(scope)'),
            ('work_orders', ARRAY['served_requirement_snapshot', 'governance_snapshot']::text[],
             'SELECT DISTINCT r.workspace_id FROM %s r')
        ) AS declared(table_name, excluded, scoped)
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
            || 'SELECT pg_current_xact_id(), k.counter_key, 1, 0, 0 FROM (' || spec.scoped || ') AS k(counter_key) '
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
