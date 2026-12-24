-- An operator can archive a workspace and restore it. archived says whether
-- the workspace is archived now, and archived_at and archived_by say when and
-- by which user ID. Both are set exactly while the workspace is archived, so a
-- restore clears them. Every existing workspace stays live. The workspace's
-- roles, credentials, and content keep their rows.
ALTER TABLE workspaces
    ADD COLUMN IF NOT EXISTS archived boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS archived_at timestamptz,
    ADD COLUMN IF NOT EXISTS archived_by text;

ALTER TABLE workspaces DROP CONSTRAINT IF EXISTS workspaces_archive_state_check;
ALTER TABLE workspaces ADD CONSTRAINT workspaces_archive_state_check
    CHECK (archived = (archived_at IS NOT NULL) AND archived = (archived_by IS NOT NULL));
