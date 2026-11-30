-- component-reply-links v1 invariants 2 to 4 and 16, Storage,
-- feature-production-feedback-people PE-2, req-production-feedback AC-9.1,
-- AC-9.3, and AC-9.6, req-security-boundaries AC-2.8, and
-- component-persistence invariants 8 and 35. Every schema change of
-- production feedback step 4, so no later task of the step adds a migration.
--
-- One row for each reply link of a crate. digest is the SHA-256 of the
-- link's whole value, and the value itself is never stored. A revoked row
-- stays, so a later reply message can name the link it came through. The
-- table shares the workspace as shard key with the crates table, so every
-- link of a workspace is on one partition. SingleStore has no partial unique
-- key and no foreign key, so the Go writers keep one unrevoked link for a
-- crate under the crate row lock and the per-crate reply-link claim, and
-- check the crate's workspace in the write. revision counts the writes of a
-- row, and the claim holder names the last changed row and its revision as
-- the claim's witness (component-persistence invariant 8). Rows are updated
-- in place and read FOR UPDATE, so the table is rowstore.
--
-- migrate.go runs the Go step of this version after this file: SingleStore
-- DDL commits implicitly and has no ADD COLUMN IF NOT EXISTS, so each column
-- added to feedback_reports lives in Go behind an information_schema check of
-- its definition, and an interrupted startup can run it again. The step adds
-- message_type VARCHAR(16) NULL, problem or request, which the store write
-- keeps, and revision BIGINT NOT NULL DEFAULT 0, the witness of a later reply
-- write's claim. environment_id stays as migration 0053 created it, NOT NULL
-- in feedback_reports_key_idx, because the pinned service refuses to make it
-- nullable (error 1749). This backend stores a report with no environment as
-- the empty string in that column. A watcher report always names its
-- environment, and each reply message keys by its own report ID, so the two
-- never collide in that key. The table, its shard key, and its keys stay as
-- they are. The existing source column has no check and already holds
-- reply_link. SingleStore has no events scope check, so the two
-- crate.reply_link kinds need no change here. No backfill: every stored
-- report keeps its environment, source, and keys, and starts at revision 0.
CREATE ROWSTORE TABLE IF NOT EXISTS crate_reply_links (
 workspace_id VARCHAR(255) NOT NULL,
 id VARCHAR(64) NOT NULL,
 crate_id VARCHAR(64) NOT NULL,
 digest VARBINARY(32) NOT NULL,
 created_by VARCHAR(255) NOT NULL,
 created_at DATETIME(6) NOT NULL,
 revoked_by VARCHAR(255) NULL,
 revoked_at DATETIME(6) NULL,
 revision BIGINT NOT NULL,
 PRIMARY KEY (workspace_id, id),
 KEY crate_reply_links_digest_idx (digest),
 KEY crate_reply_links_crate_idx (workspace_id, crate_id),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
