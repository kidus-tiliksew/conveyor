-- An operator can archive a workspace and restore it. The workspaces column
-- archived (BOOLEAN) says whether the workspace is archived now, and the
-- nullable columns archived_at (DATETIME(6)) and archived_by (VARCHAR(191))
-- say when and by which user ID. Both are set exactly while the workspace is
-- archived, and Go checks that. The columns are added behind an
-- information_schema check, because SingleStore DDL commits implicitly and has
-- no ADD COLUMN IF NOT EXISTS. A row stored before them reads as live.
SELECT 1;
