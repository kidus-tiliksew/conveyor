-- Work-order tokens let a person hand one work order to a worker sandbox
-- without their own credential. A token is stored only as the 32-byte SHA-256
-- of its wire value, with its non-secret scope. attempt_id stays NULL until
-- the claim of a queued order binds the token to its attempt. Whether a token
-- still works is decided from this row and the live order, so no order
-- transition writes here except the claim. The order index serves the claim's
-- binding and revocation, and the issuer index serves the revocation at
-- account deactivation. Restart-safe: every statement is IF NOT EXISTS. No
-- backfill.
CREATE TABLE IF NOT EXISTS work_order_tokens (
 token_id text PRIMARY KEY,
 token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
 workspace_id text NOT NULL,
 work_order_id text NOT NULL,
 issuer_user_id text NOT NULL REFERENCES users(id),
 issued_at timestamptz NOT NULL,
 expires_at timestamptz NOT NULL,
 revoked_at timestamptz,
 attempt_id text,
 CHECK (expires_at > issued_at)
);
CREATE INDEX IF NOT EXISTS work_order_tokens_order_idx ON work_order_tokens (workspace_id, work_order_id);
CREATE INDEX IF NOT EXISTS work_order_tokens_issuer_idx ON work_order_tokens (issuer_user_id) WHERE revoked_at IS NULL;
