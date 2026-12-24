-- The webhook delivery status counts only deliveries that the current GitHub
-- App connection received. verified_connected_at holds the connection whose
-- secret verified the delivery, and NULL means that the delivery does not count.
-- A stored delivery gets the current connection when it arrived at or after that
-- connection. Nothing shows which App sent an older one, so it stays NULL. A
-- server of the previous release that still runs also writes NULL. Every row
-- stays, because a repeated delivery ID is refused by its row.
ALTER TABLE github_webhook_deliveries
    ADD COLUMN IF NOT EXISTS verified_connected_at timestamptz;

UPDATE github_webhook_deliveries d
SET verified_connected_at = a.connected_at
FROM workspace_github_apps a
WHERE a.workspace_id = d.workspace_id
  AND d.received_at >= a.connected_at
  AND d.verified_connected_at IS NULL;
