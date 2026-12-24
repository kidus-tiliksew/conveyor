-- Columns that tie a review round to the polish pass that failed verification.
-- A new verify order for a polished commit stores that a failure opens a
-- review round. The verify order that failed and every seat of its round store
-- the failed context and the text of the failure. NULL reads as false or
-- empty, so an order stored before this migration keeps its old route and no
-- row is rewritten.
ALTER TABLE work_orders
    ADD COLUMN IF NOT EXISTS polish_failure_review_enabled BOOLEAN,
    ADD COLUMN IF NOT EXISTS failed_polish_context_id TEXT,
    ADD COLUMN IF NOT EXISTS failed_polish_feedback TEXT;

-- Migration 199 generated the activity capture function of work_orders from
-- the columns that existed then. This regenerates it the same way, so a write
-- of only the new columns advances the workspace's activity revision like any
-- other covered write.
DO $generate$
DECLARE
    spec record;
    projection text;
    changed text;
    capture text;
BEGIN
    FOR spec IN
        SELECT * FROM (VALUES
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
