-- GitHub states which events an installation sends in its signed installation
-- messages. NULL means that no message has stated them yet, which differs from
-- an empty JSON array, so existing rows get no backfill.
-- pending_installation_id names the installation that held values belong to
-- while setup has not recorded one, and it is NULL otherwise.
ALTER TABLE workspace_github_apps
    ADD COLUMN IF NOT EXISTS installation_events TEXT,
    ADD COLUMN IF NOT EXISTS pending_installation_id BIGINT;
