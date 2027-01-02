-- A person who may create tasks can attach planning files, such as test
-- suites, HTML mockups, Markdown notes, and images, to an open task or an open
-- crate before work starts. A crate link names the crate in the new nullable
-- crate_id column, and the planning_context role marks every such link. The
-- column is additive: no existing link changes, and the owner check still
-- allows at most one owner.
ALTER TABLE artifact_links ADD COLUMN IF NOT EXISTS crate_id text NULL;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'artifact_links_crate_fk' AND conrelid = 'artifact_links'::regclass) THEN
        -- Every existing row has a NULL crate_id, because this migration adds
        -- the column, so NOT VALID skips a scan that could find nothing.
        ALTER TABLE artifact_links ADD CONSTRAINT artifact_links_crate_fk
            FOREIGN KEY (workspace_id, crate_id) REFERENCES crates(workspace_id, id) ON DELETE CASCADE NOT VALID;
    END IF;
END $$;

ALTER TABLE artifact_links DROP CONSTRAINT IF EXISTS artifact_links_role_check;
ALTER TABLE artifact_links ADD CONSTRAINT artifact_links_role_check CHECK (role IN ('task_context','generated_audit','generated_output','verification_evidence','typed_verification_evidence','planning_context'));

ALTER TABLE artifact_links DROP CONSTRAINT IF EXISTS artifact_links_check;
ALTER TABLE artifact_links ADD CONSTRAINT artifact_links_check CHECK (
    (task_id IS NOT NULL)::int
    + (requirement_id IS NOT NULL)::int
    + (planning_session_id IS NOT NULL)::int
    + (crate_id IS NOT NULL)::int <= 1
);

-- An unattached artifact is one with no owner, so the unattached uniqueness
-- index now also requires no crate.
DROP INDEX IF EXISTS artifact_links_workspace_unique;
CREATE UNIQUE INDEX artifact_links_workspace_unique
    ON artifact_links (workspace_id, artifact_id, role)
    WHERE task_id IS NULL AND requirement_id IS NULL
      AND planning_session_id IS NULL AND crate_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS artifact_links_crate_unique
    ON artifact_links (workspace_id, artifact_id, crate_id, role)
    WHERE crate_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS artifact_links_crate_lookup_idx
    ON artifact_links (workspace_id, crate_id) WHERE crate_id IS NOT NULL;
