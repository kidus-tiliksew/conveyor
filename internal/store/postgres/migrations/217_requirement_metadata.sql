-- What a requirement version states beside its Markdown: its format, its related
-- requirements, and what replaced each statement and criterion of its legacy
-- versions. NULL means a legacy version without links, so every row stored before
-- this file, and every row that an older server still inserts, is one.
--
-- The store checks every requirement that the value names, under the workspace's
-- document lock. The value has no foreign key, because a link is a reference and
-- a confirmed one stays after its target is archived.
ALTER TABLE requirement_versions ADD COLUMN IF NOT EXISTS requirement_metadata jsonb;

-- Migration 216 generated the activity capture function of this table from the
-- columns that existed then. This regenerates it the same way, so a write that
-- changes only the metadata advances the workspace's activity revision.
DO $generate$
DECLARE
    spec record;
    projection text;
    changed text;
    capture text;
BEGIN
    FOR spec IN
        SELECT * FROM (VALUES
            ('requirement_versions', ARRAY['content', 'statements_json', 'derived_from']::text[])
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
