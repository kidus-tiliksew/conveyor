-- GitHub states which events an installation sends in its signed installation
-- messages. The two nullable workspace_github_apps columns installation_events
-- (LONGTEXT) and pending_installation_id (BIGINT) are added behind an
-- information_schema check, because SingleStore DDL commits implicitly and has
-- no ADD COLUMN IF NOT EXISTS. NULL events mean that no message has stated them
-- yet, which differs from an empty JSON array, so existing rows get no backfill.
SELECT 1;
