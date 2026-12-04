-- =============================================================================
-- 01-hybrid-columnstore-migration.sql
-- Purpose: Move the 9 large blob and verification tables (~2.49 GB RAM) from
--          RowStore to ColumnStore with no PRIMARY or UNIQUE key, using
--          Rename-Swap. Each new table has only a SORT KEY and
--          SHARD KEY (`workspace_id`), so no unique hash index grows with it.
--          Small hot OLTP tables, and `task_specs`, `system_design_versions`,
--          and `requirement_versions` (43 MB), stay in INMEMORY_ROWSTORE.
--
-- IMPORTANT:
--   1. Run this script only after the Conveyor release that writes these
--      tables without a unique key is deployed. That release inserts
--      artifacts with a locked check-then-insert, and writes verification
--      contexts, attempts, and publication deliveries with an explicit UPDATE
--      or INSERT under the held task or pull-request lock. Earlier releases
--      use INSERT IGNORE or ON DUPLICATE KEY UPDATE, which need a unique key.
--   2. Stop Conveyor writers during the copy and rename-swap.
--   3. Run `SHOW CREATE TABLE <table>;` first if a migration after 0015 added
--      columns to any of these tables.
--   4. Generated `read_at` columns (verification_contexts,
--      verification_evidence, verification_publications,
--      verification_attempts) are EXCLUDED from INSERT INTO ... SELECT ... so
--      SingleStore computes them again.
--   5. With no unique key, the copy checks compare row counts and look for
--      ids that are missing, extra, or duplicated.
-- =============================================================================

-- -----------------------------------------------------------------------------
-- 1. verification_contexts (918 MB) — has PERSISTED generated `read_at`
-- -----------------------------------------------------------------------------
CREATE TABLE `verification_contexts_cs` (
  `workspace_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `id` VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `task_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `context_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `run_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
  `logical_key` TEXT NOT NULL,
  `key_hash` VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `state` VARCHAR(32) NOT NULL DEFAULT '',
  `body` JSON NOT NULL,
  `expires_at` DATETIME(6),
  `read_at` AS (CASE WHEN COALESCE(JSON_EXTRACT_STRING(body,'CreatedAt'),'')='' THEN '1970-01-01T00:00:00.000000000Z' ELSE CONCAT(LEFT(JSON_EXTRACT_STRING(body,'CreatedAt'),19),'.',RPAD(REPLACE(REPLACE(SUBSTRING(JSON_EXTRACT_STRING(body,'CreatedAt'),20),'Z',''),'.',''),9,'0'),'Z') END) PERSISTED VARCHAR(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin,
  SORT KEY (`workspace_id`, `task_id`, `id`),
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_contexts_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_contexts`;

SELECT (SELECT COUNT(*) FROM `verification_contexts`) AS src_count, (SELECT COUNT(*) FROM `verification_contexts_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_contexts` s LEFT JOIN `verification_contexts_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_contexts_cs` d LEFT JOIN `verification_contexts` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `verification_contexts_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `verification_contexts` RENAME TO `verification_contexts_rowstore_bak`;
ALTER TABLE `verification_contexts_cs` RENAME TO `verification_contexts`;
-- Rollback (before DROP): ALTER TABLE `verification_contexts` RENAME TO `verification_contexts_cs_rollback`; ALTER TABLE `verification_contexts_rowstore_bak` RENAME TO `verification_contexts`;
DROP TABLE `verification_contexts_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- 2. verification_evidence (521 MB) — has PERSISTED generated `read_at`
-- -----------------------------------------------------------------------------
CREATE TABLE `verification_evidence_cs` (
  `workspace_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `id` VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `task_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `context_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `run_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
  `logical_key` TEXT NOT NULL,
  `key_hash` VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `state` VARCHAR(32) NOT NULL DEFAULT '',
  `body` JSON NOT NULL,
  `expires_at` DATETIME(6),
  `read_at` AS (CASE WHEN COALESCE(JSON_EXTRACT_STRING(body,'Envelope','received_at'),'')='' THEN '1970-01-01T00:00:00.000000000Z' ELSE CONCAT(LEFT(JSON_EXTRACT_STRING(body,'Envelope','received_at'),19),'.',RPAD(REPLACE(REPLACE(SUBSTRING(JSON_EXTRACT_STRING(body,'Envelope','received_at'),20),'Z',''),'.',''),9,'0'),'Z') END) PERSISTED VARCHAR(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin,
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `id`),
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_evidence_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_evidence`;

SELECT (SELECT COUNT(*) FROM `verification_evidence`) AS src_count, (SELECT COUNT(*) FROM `verification_evidence_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_evidence` s LEFT JOIN `verification_evidence_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_evidence_cs` d LEFT JOIN `verification_evidence` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `verification_evidence_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `verification_evidence` RENAME TO `verification_evidence_rowstore_bak`;
ALTER TABLE `verification_evidence_cs` RENAME TO `verification_evidence`;
-- Rollback (before DROP): ALTER TABLE `verification_evidence` RENAME TO `verification_evidence_cs_rollback`; ALTER TABLE `verification_evidence_rowstore_bak` RENAME TO `verification_evidence`;
DROP TABLE `verification_evidence_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- 3. artifacts (507 MB)
-- -----------------------------------------------------------------------------
CREATE TABLE `artifacts_cs` (
  `id` VARCHAR(255) NOT NULL,
  `workspace_id` VARCHAR(255) NOT NULL,
  `name` LONGTEXT NOT NULL,
  `content_type` LONGTEXT NOT NULL DEFAULT 'application/octet-stream',
  `size_bytes` BIGINT NOT NULL,
  `content` LONGBLOB NOT NULL,
  `created_at` DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  SORT KEY (`workspace_id`, `created_at`, `id`),
  SHARD KEY (`workspace_id`)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;

INSERT INTO `artifacts_cs` (`id`, `workspace_id`, `name`, `content_type`, `size_bytes`, `content`, `created_at`)
SELECT `id`, `workspace_id`, `name`, `content_type`, `size_bytes`, `content`, `created_at`
FROM `artifacts`;

SELECT (SELECT COUNT(*) FROM `artifacts`) AS src_count, (SELECT COUNT(*) FROM `artifacts_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `artifacts` s LEFT JOIN `artifacts_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `artifacts_cs` d LEFT JOIN `artifacts` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `artifacts_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `artifacts` RENAME TO `artifacts_rowstore_bak`;
ALTER TABLE `artifacts_cs` RENAME TO `artifacts`;
-- Rollback (before DROP): ALTER TABLE `artifacts` RENAME TO `artifacts_cs_rollback`; ALTER TABLE `artifacts_rowstore_bak` RENAME TO `artifacts`;
DROP TABLE `artifacts_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- 4. verification_publication_deliveries (321 MB)
-- -----------------------------------------------------------------------------
CREATE TABLE `verification_publication_deliveries_cs` (
  `workspace_id` VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
  `id` VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
  `task_id` VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
  `context_id` VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
  `source_publication_id` VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
  `pr_key` VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
  `generation` BIGINT NOT NULL,
  `state` VARCHAR(32) COLLATE utf8mb4_bin NOT NULL,
  `body` JSON NOT NULL,
  `next_attempt_at` DATETIME(6),
  SORT KEY (`workspace_id`, `pr_key`, `generation`),
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_publication_deliveries_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `source_publication_id`, `pr_key`, `generation`, `state`, `body`, `next_attempt_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `source_publication_id`, `pr_key`, `generation`, `state`, `body`, `next_attempt_at`
FROM `verification_publication_deliveries`;

SELECT (SELECT COUNT(*) FROM `verification_publication_deliveries`) AS src_count, (SELECT COUNT(*) FROM `verification_publication_deliveries_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_publication_deliveries` s LEFT JOIN `verification_publication_deliveries_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_publication_deliveries_cs` d LEFT JOIN `verification_publication_deliveries` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `verification_publication_deliveries_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `verification_publication_deliveries` RENAME TO `verification_publication_deliveries_rowstore_bak`;
ALTER TABLE `verification_publication_deliveries_cs` RENAME TO `verification_publication_deliveries`;
-- Rollback (before DROP): ALTER TABLE `verification_publication_deliveries` RENAME TO `verification_publication_deliveries_cs_rollback`; ALTER TABLE `verification_publication_deliveries_rowstore_bak` RENAME TO `verification_publication_deliveries`;
DROP TABLE `verification_publication_deliveries_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- 5. verification_publications (70 MB) — has PERSISTED generated `read_at`
-- -----------------------------------------------------------------------------
CREATE TABLE `verification_publications_cs` (
  `workspace_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `id` VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `task_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `context_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `run_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
  `logical_key` TEXT NOT NULL,
  `key_hash` VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `state` VARCHAR(32) NOT NULL DEFAULT '',
  `body` JSON NOT NULL,
  `expires_at` DATETIME(6),
  `read_at` AS (CASE WHEN COALESCE(JSON_EXTRACT_STRING(body,'CreatedAt'),'')='' THEN '1970-01-01T00:00:00.000000000Z' ELSE CONCAT(LEFT(JSON_EXTRACT_STRING(body,'CreatedAt'),19),'.',RPAD(REPLACE(REPLACE(SUBSTRING(JSON_EXTRACT_STRING(body,'CreatedAt'),20),'Z',''),'.',''),9,'0'),'Z') END) PERSISTED VARCHAR(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin,
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `id`),
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_publications_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_publications`;

SELECT (SELECT COUNT(*) FROM `verification_publications`) AS src_count, (SELECT COUNT(*) FROM `verification_publications_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_publications` s LEFT JOIN `verification_publications_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_publications_cs` d LEFT JOIN `verification_publications` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `verification_publications_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `verification_publications` RENAME TO `verification_publications_rowstore_bak`;
ALTER TABLE `verification_publications_cs` RENAME TO `verification_publications`;
-- Rollback (before DROP): ALTER TABLE `verification_publications` RENAME TO `verification_publications_cs_rollback`; ALTER TABLE `verification_publications_rowstore_bak` RENAME TO `verification_publications`;
DROP TABLE `verification_publications_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- 6. verification_attempts (59 MB) — has PERSISTED generated `read_at`
-- -----------------------------------------------------------------------------
CREATE TABLE `verification_attempts_cs` (
  `workspace_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `id` VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `task_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `context_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `run_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
  `logical_key` TEXT NOT NULL,
  `key_hash` VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `state` VARCHAR(32) NOT NULL DEFAULT '',
  `body` JSON NOT NULL,
  `expires_at` DATETIME(6),
  `read_at` AS (CASE WHEN COALESCE(JSON_EXTRACT_STRING(body,'StartedAt'),'')='' THEN '1970-01-01T00:00:00.000000000Z' ELSE CONCAT(LEFT(JSON_EXTRACT_STRING(body,'StartedAt'),19),'.',RPAD(REPLACE(REPLACE(SUBSTRING(JSON_EXTRACT_STRING(body,'StartedAt'),20),'Z',''),'.',''),9,'0'),'Z') END) PERSISTED VARCHAR(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin,
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `id`),
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_attempts_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_attempts`;

SELECT (SELECT COUNT(*) FROM `verification_attempts`) AS src_count, (SELECT COUNT(*) FROM `verification_attempts_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_attempts` s LEFT JOIN `verification_attempts_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_attempts_cs` d LEFT JOIN `verification_attempts` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `verification_attempts_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `verification_attempts` RENAME TO `verification_attempts_rowstore_bak`;
ALTER TABLE `verification_attempts_cs` RENAME TO `verification_attempts`;
-- Rollback (before DROP): ALTER TABLE `verification_attempts` RENAME TO `verification_attempts_cs_rollback`; ALTER TABLE `verification_attempts_rowstore_bak` RENAME TO `verification_attempts`;
DROP TABLE `verification_attempts_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- 7. verification_selections (49 MB)
-- -----------------------------------------------------------------------------
CREATE TABLE `verification_selections_cs` (
  `workspace_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `id` VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `task_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `context_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `run_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
  `logical_key` TEXT NOT NULL,
  `key_hash` VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `state` VARCHAR(32) NOT NULL DEFAULT '',
  `body` JSON NOT NULL,
  `expires_at` DATETIME(6),
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `id`),
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_selections_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_selections`;

SELECT (SELECT COUNT(*) FROM `verification_selections`) AS src_count, (SELECT COUNT(*) FROM `verification_selections_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_selections` s LEFT JOIN `verification_selections_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_selections_cs` d LEFT JOIN `verification_selections` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `verification_selections_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `verification_selections` RENAME TO `verification_selections_rowstore_bak`;
ALTER TABLE `verification_selections_cs` RENAME TO `verification_selections`;
-- Rollback (before DROP): ALTER TABLE `verification_selections` RENAME TO `verification_selections_cs_rollback`; ALTER TABLE `verification_selections_rowstore_bak` RENAME TO `verification_selections`;
DROP TABLE `verification_selections_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- 8. verification_evidence_links (27 MB)
-- -----------------------------------------------------------------------------
CREATE TABLE `verification_evidence_links_cs` (
  `workspace_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `id` VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `task_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `context_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `run_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
  `logical_key` TEXT NOT NULL,
  `key_hash` VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `state` VARCHAR(32) NOT NULL DEFAULT '',
  `body` JSON NOT NULL,
  `expires_at` DATETIME(6),
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `id`),
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_evidence_links_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_evidence_links`;

SELECT (SELECT COUNT(*) FROM `verification_evidence_links`) AS src_count, (SELECT COUNT(*) FROM `verification_evidence_links_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_evidence_links` s LEFT JOIN `verification_evidence_links_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_evidence_links_cs` d LEFT JOIN `verification_evidence_links` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `verification_evidence_links_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `verification_evidence_links` RENAME TO `verification_evidence_links_rowstore_bak`;
ALTER TABLE `verification_evidence_links_cs` RENAME TO `verification_evidence_links`;
-- Rollback (before DROP): ALTER TABLE `verification_evidence_links` RENAME TO `verification_evidence_links_cs_rollback`; ALTER TABLE `verification_evidence_links_rowstore_bak` RENAME TO `verification_evidence_links`;
DROP TABLE `verification_evidence_links_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- 9. verification_permission_grants (20 MB)
-- -----------------------------------------------------------------------------
CREATE TABLE `verification_permission_grants_cs` (
  `workspace_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `id` VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `task_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `context_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `run_id` VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
  `logical_key` TEXT NOT NULL,
  `key_hash` VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  `state` VARCHAR(32) NOT NULL DEFAULT '',
  `body` JSON NOT NULL,
  `expires_at` DATETIME(6),
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `id`),
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_permission_grants_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_permission_grants`;

SELECT (SELECT COUNT(*) FROM `verification_permission_grants`) AS src_count, (SELECT COUNT(*) FROM `verification_permission_grants_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_permission_grants` s LEFT JOIN `verification_permission_grants_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_permission_grants_cs` d LEFT JOIN `verification_permission_grants` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;
SELECT COUNT(*) AS duplicate_ids FROM (SELECT `workspace_id`, `id` FROM `verification_permission_grants_cs` GROUP BY `workspace_id`, `id` HAVING COUNT(*) > 1) dup;

ALTER TABLE `verification_permission_grants` RENAME TO `verification_permission_grants_rowstore_bak`;
ALTER TABLE `verification_permission_grants_cs` RENAME TO `verification_permission_grants`;
-- Rollback (before DROP): ALTER TABLE `verification_permission_grants` RENAME TO `verification_permission_grants_cs_rollback`; ALTER TABLE `verification_permission_grants_rowstore_bak` RENAME TO `verification_permission_grants`;
DROP TABLE `verification_permission_grants_rowstore_bak`;
