-- A requirement can name one parent requirement of its workspace.
-- requirements.parent_id is the parent of the current confirmed version, and
-- requirement_versions.parent_id is the parent that each version gives. NULL
-- means a root, so every row stored before this file, and every row that an
-- older server still inserts, is a root.
--
-- The store checks that a parent exists and that no link makes a cycle, under
-- the workspace's document lock. The foreign keys are a second guard against a
-- link to a missing requirement or to one of another workspace. They are
-- checked at commit, so a workspace deletion can remove a tree in any order. NOT
-- VALID keeps the table lock from scanning stored rows, which all are roots.
ALTER TABLE requirements ADD COLUMN IF NOT EXISTS parent_id text;
ALTER TABLE requirement_versions ADD COLUMN IF NOT EXISTS parent_id text;

ALTER TABLE requirements DROP CONSTRAINT IF EXISTS requirements_parent_fkey;
ALTER TABLE requirements ADD CONSTRAINT requirements_parent_fkey
  FOREIGN KEY (workspace_id, parent_id) REFERENCES requirements(workspace_id, id)
  DEFERRABLE INITIALLY DEFERRED NOT VALID;
ALTER TABLE requirement_versions DROP CONSTRAINT IF EXISTS requirement_versions_parent_fkey;
ALTER TABLE requirement_versions ADD CONSTRAINT requirement_versions_parent_fkey
  FOREIGN KEY (workspace_id, parent_id) REFERENCES requirements(workspace_id, id)
  DEFERRABLE INITIALLY DEFERRED NOT VALID;

-- Migration 190 generated the activity capture functions of these tables from
-- the columns that existed then. This regenerates them the same way, so a write
-- that changes only a parent advances the workspace's activity revision.
DO $generate$
DECLARE
    spec record;
    projection text;
    changed text;
    capture text;
BEGIN
    FOR spec IN
        SELECT * FROM (VALUES
            ('requirements', ARRAY[]::text[]),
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
