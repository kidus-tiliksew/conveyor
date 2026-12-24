-- The webhook delivery status counts only deliveries that the current GitHub
-- App connection received. github_webhook_deliveries gets the nullable DATETIME(6)
-- column verified_connected_at, the connection whose secret verified the
-- delivery. NULL means that the delivery does not count. SingleStore DDL commits
-- implicitly and has no ADD COLUMN IF NOT EXISTS, so migrate.go adds the column
-- behind an information_schema check. It then marks the stored deliveries that
-- arrived at or after the current connection, before this version is recorded.
SELECT 1;
