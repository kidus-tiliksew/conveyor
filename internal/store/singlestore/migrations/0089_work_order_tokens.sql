-- Work-order tokens let a person hand one work order to a worker sandbox
-- without their own credential. A token is stored only as the 32-byte SHA-256
-- of its wire value, with its non-secret scope. The digest is the primary key
-- and the shard key, so the lookup on every request reads one partition and
-- the one unique key holds the shard key. A revocation and a claim find the
-- order's tokens through the order key, and an account deactivation through
-- the issuer key. Rowstore: the claim locks its token row with FOR UPDATE.
-- attempt_id stays NULL until the claim of a queued order binds the token to
-- its attempt. Restart-safe: the statement is IF NOT EXISTS. No backfill.
CREATE ROWSTORE TABLE IF NOT EXISTS work_order_tokens (
 token_hash VARBINARY(32) NOT NULL,
 token_id VARCHAR(255) NOT NULL,
 workspace_id VARCHAR(255) NOT NULL,
 work_order_id VARCHAR(255) NOT NULL,
 issuer_user_id VARCHAR(255) NOT NULL,
 issued_at DATETIME(6) NOT NULL,
 expires_at DATETIME(6) NOT NULL,
 revoked_at DATETIME(6),
 attempt_id VARCHAR(255),
 PRIMARY KEY (token_hash),
 KEY work_order_tokens_order_idx (workspace_id, work_order_id),
 KEY work_order_tokens_issuer_idx (issuer_user_id),
 SHARD KEY (token_hash)
) COLLATE utf8mb4_bin;
