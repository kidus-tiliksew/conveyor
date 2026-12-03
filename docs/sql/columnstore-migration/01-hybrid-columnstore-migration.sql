-- =============================================================================
-- 01-hybrid-columnstore-migration.sql
-- Purpose: Migrate the 12 large blob/verification/version tables (~2.5+ GB RAM)
--          from RowStore to ColumnStore using Rename-Swap, while keeping small
--          hot OLTP tables (<80 MB) in INMEMORY_ROWSTORE.
--
-- IMPORTANT:
--   1. Stop Conveyor writers during copy + rename-swap for each wave.
--   2. Run `SHOW CREATE TABLE <table>;` first if any columns were added by
--      migrations after 0015.
--   3. Generated columns (`read_at` on verification_contexts,
--      verification_evidence, verification_publications, verification_attempts)
--      are EXCLUDED from INSERT INTO ... SELECT ... so SingleStore recomputes
--      them automatically.
--   4. Wave B (`artifacts`, 507 MB) MUST NOT run until the release that makes
--      `insertArtifactTx` (internal/store/singlestore/activity.go) write with
--      `INSERT IGNORE` instead of `ON DUPLICATE KEY UPDATE id=VALUES(id)` is
--      deployed.
-- =============================================================================

-- =============================================================================
-- WAVE A (11 tables, ~2.0+ GB RAM) — Safe BEFORE Go code PR
-- =============================================================================

-- -----------------------------------------------------------------------------
-- A1. verification_contexts (918 MB) — has PERSISTED generated `read_at`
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
  SORT KEY (`workspace_id`, `task_id`, `read_at`, `id`),
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  KEY `key_hash_idx` (`workspace_id`, `key_hash`) USING HASH,
  KEY `task_context` (`workspace_id`, `task_id`, `context_id`) USING HASH,
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_contexts_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_contexts`;

SELECT (SELECT COUNT(*) FROM `verification_contexts`) AS src_count, (SELECT COUNT(*) FROM `verification_contexts_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_contexts` s LEFT JOIN `verification_contexts_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_contexts_cs` d LEFT JOIN `verification_contexts` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `verification_contexts` RENAME TO `verification_contexts_rowstore_bak`;
ALTER TABLE `verification_contexts_cs` RENAME TO `verification_contexts`;
-- Rollback (before DROP): ALTER TABLE `verification_contexts` RENAME TO `verification_contexts_cs_rollback`; ALTER TABLE `verification_contexts_rowstore_bak` RENAME TO `verification_contexts`;
DROP TABLE `verification_contexts_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A2. verification_evidence (521 MB) — has PERSISTED generated `read_at`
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
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `read_at`, `id`),
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  KEY `key_hash_idx` (`workspace_id`, `key_hash`) USING HASH,
  KEY `task_context` (`workspace_id`, `task_id`, `context_id`) USING HASH,
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_evidence_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_evidence`;

SELECT (SELECT COUNT(*) FROM `verification_evidence`) AS src_count, (SELECT COUNT(*) FROM `verification_evidence_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_evidence` s LEFT JOIN `verification_evidence_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_evidence_cs` d LEFT JOIN `verification_evidence` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `verification_evidence` RENAME TO `verification_evidence_rowstore_bak`;
ALTER TABLE `verification_evidence_cs` RENAME TO `verification_evidence`;
-- Rollback (before DROP): ALTER TABLE `verification_evidence` RENAME TO `verification_evidence_cs_rollback`; ALTER TABLE `verification_evidence_rowstore_bak` RENAME TO `verification_evidence`;
DROP TABLE `verification_evidence_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A3. verification_publication_deliveries (321 MB)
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
  SORT KEY (`workspace_id`, `state`, `next_attempt_at`, `pr_key`, `generation`),
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  KEY `verification_delivery_generation` (`workspace_id`, `pr_key`, `generation`) USING HASH,
  KEY `verification_delivery_source_pr` (`workspace_id`, `source_publication_id`, `pr_key`) USING HASH,
  KEY `verification_delivery_source` (`workspace_id`, `task_id`, `context_id`, `source_publication_id`) USING HASH,
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_publication_deliveries_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `source_publication_id`, `pr_key`, `generation`, `state`, `body`, `next_attempt_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `source_publication_id`, `pr_key`, `generation`, `state`, `body`, `next_attempt_at`
FROM `verification_publication_deliveries`;

SELECT (SELECT COUNT(*) FROM `verification_publication_deliveries`) AS src_count, (SELECT COUNT(*) FROM `verification_publication_deliveries_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_publication_deliveries` s LEFT JOIN `verification_publication_deliveries_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_publication_deliveries_cs` d LEFT JOIN `verification_publication_deliveries` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `verification_publication_deliveries` RENAME TO `verification_publication_deliveries_rowstore_bak`;
ALTER TABLE `verification_publication_deliveries_cs` RENAME TO `verification_publication_deliveries`;
-- Rollback (before DROP): ALTER TABLE `verification_publication_deliveries` RENAME TO `verification_publication_deliveries_cs_rollback`; ALTER TABLE `verification_publication_deliveries_rowstore_bak` RENAME TO `verification_publication_deliveries`;
DROP TABLE `verification_publication_deliveries_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A4. verification_publications (70 MB) — has PERSISTED generated `read_at`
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
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `read_at`, `id`),
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  KEY `key_hash_idx` (`workspace_id`, `key_hash`) USING HASH,
  KEY `task_context` (`workspace_id`, `task_id`, `context_id`) USING HASH,
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_publications_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_publications`;

SELECT (SELECT COUNT(*) FROM `verification_publications`) AS src_count, (SELECT COUNT(*) FROM `verification_publications_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_publications` s LEFT JOIN `verification_publications_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_publications_cs` d LEFT JOIN `verification_publications` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `verification_publications` RENAME TO `verification_publications_rowstore_bak`;
ALTER TABLE `verification_publications_cs` RENAME TO `verification_publications`;
-- Rollback (before DROP): ALTER TABLE `verification_publications` RENAME TO `verification_publications_cs_rollback`; ALTER TABLE `verification_publications_rowstore_bak` RENAME TO `verification_publications`;
DROP TABLE `verification_publications_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A5. verification_attempts (59 MB) — has PERSISTED generated `read_at`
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
  SORT KEY (`workspace_id`, `task_id`, `context_id`, `read_at`, `id`),
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  KEY `key_hash_idx` (`workspace_id`, `key_hash`) USING HASH,
  KEY `task_context` (`workspace_id`, `task_id`, `context_id`) USING HASH,
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_attempts_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_attempts`;

SELECT (SELECT COUNT(*) FROM `verification_attempts`) AS src_count, (SELECT COUNT(*) FROM `verification_attempts_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_attempts` s LEFT JOIN `verification_attempts_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_attempts_cs` d LEFT JOIN `verification_attempts` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `verification_attempts` RENAME TO `verification_attempts_rowstore_bak`;
ALTER TABLE `verification_attempts_cs` RENAME TO `verification_attempts`;
-- Rollback (before DROP): ALTER TABLE `verification_attempts` RENAME TO `verification_attempts_cs_rollback`; ALTER TABLE `verification_attempts_rowstore_bak` RENAME TO `verification_attempts`;
DROP TABLE `verification_attempts_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A6. verification_selections (49 MB)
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
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  KEY `key_hash_idx` (`workspace_id`, `key_hash`) USING HASH,
  KEY `task_context` (`workspace_id`, `task_id`, `context_id`) USING HASH,
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_selections_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_selections`;

SELECT (SELECT COUNT(*) FROM `verification_selections`) AS src_count, (SELECT COUNT(*) FROM `verification_selections_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_selections` s LEFT JOIN `verification_selections_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_selections_cs` d LEFT JOIN `verification_selections` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `verification_selections` RENAME TO `verification_selections_rowstore_bak`;
ALTER TABLE `verification_selections_cs` RENAME TO `verification_selections`;
-- Rollback (before DROP): ALTER TABLE `verification_selections` RENAME TO `verification_selections_cs_rollback`; ALTER TABLE `verification_selections_rowstore_bak` RENAME TO `verification_selections`;
DROP TABLE `verification_selections_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A7. verification_evidence_links (27 MB)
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
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  KEY `key_hash_idx` (`workspace_id`, `key_hash`) USING HASH,
  KEY `task_context` (`workspace_id`, `task_id`, `context_id`) USING HASH,
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_evidence_links_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_evidence_links`;

SELECT (SELECT COUNT(*) FROM `verification_evidence_links`) AS src_count, (SELECT COUNT(*) FROM `verification_evidence_links_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_evidence_links` s LEFT JOIN `verification_evidence_links_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_evidence_links_cs` d LEFT JOIN `verification_evidence_links` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `verification_evidence_links` RENAME TO `verification_evidence_links_rowstore_bak`;
ALTER TABLE `verification_evidence_links_cs` RENAME TO `verification_evidence_links`;
-- Rollback (before DROP): ALTER TABLE `verification_evidence_links` RENAME TO `verification_evidence_links_cs_rollback`; ALTER TABLE `verification_evidence_links_rowstore_bak` RENAME TO `verification_evidence_links`;
DROP TABLE `verification_evidence_links_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A8. task_specs (23 MB)
-- -----------------------------------------------------------------------------
CREATE TABLE `task_specs_cs` (
  `workspace_id` VARCHAR(255) NOT NULL,
  `task_id` VARCHAR(255) NOT NULL,
  `version` INT NOT NULL,
  `content` LONGTEXT NOT NULL,
  `acceptance_count` INT NOT NULL,
  `acceptance` JSON NOT NULL DEFAULT '[]',
  `decomposition` JSON NOT NULL DEFAULT '[]',
  `approved` BOOLEAN NOT NULL DEFAULT false,
  `created_at` DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  `approved_at` DATETIME(6),
  `agent` LONGTEXT NOT NULL DEFAULT '',
  `model` LONGTEXT NOT NULL DEFAULT '',
  SORT KEY (`workspace_id`, `task_id`, `version`),
  PRIMARY KEY (`workspace_id`, `task_id`, `version`) USING HASH,
  SHARD KEY (`workspace_id`)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;

INSERT INTO `task_specs_cs` (`workspace_id`, `task_id`, `version`, `content`, `acceptance_count`, `acceptance`, `decomposition`, `approved`, `created_at`, `approved_at`, `agent`, `model`)
SELECT `workspace_id`, `task_id`, `version`, `content`, `acceptance_count`, `acceptance`, `decomposition`, `approved`, `created_at`, `approved_at`, `agent`, `model`
FROM `task_specs`;

SELECT (SELECT COUNT(*) FROM `task_specs`) AS src_count, (SELECT COUNT(*) FROM `task_specs_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `task_specs` s LEFT JOIN `task_specs_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`task_id`=s.`task_id` AND d.`version`=s.`version` WHERE d.`task_id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `task_specs_cs` d LEFT JOIN `task_specs` s ON s.`workspace_id`=d.`workspace_id` AND s.`task_id`=d.`task_id` AND s.`version`=d.`version` WHERE s.`task_id` IS NULL;

ALTER TABLE `task_specs` RENAME TO `task_specs_rowstore_bak`;
ALTER TABLE `task_specs_cs` RENAME TO `task_specs`;
-- Rollback (before DROP): ALTER TABLE `task_specs` RENAME TO `task_specs_cs_rollback`; ALTER TABLE `task_specs_rowstore_bak` RENAME TO `task_specs`;
DROP TABLE `task_specs_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A9. verification_permission_grants (20 MB)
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
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  KEY `key_hash_idx` (`workspace_id`, `key_hash`) USING HASH,
  KEY `task_context` (`workspace_id`, `task_id`, `context_id`) USING HASH,
  SHARD KEY (`workspace_id`)
);

INSERT INTO `verification_permission_grants_cs` (`workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`)
SELECT `workspace_id`, `id`, `task_id`, `context_id`, `run_id`, `logical_key`, `key_hash`, `state`, `body`, `expires_at`
FROM `verification_permission_grants`;

SELECT (SELECT COUNT(*) FROM `verification_permission_grants`) AS src_count, (SELECT COUNT(*) FROM `verification_permission_grants_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `verification_permission_grants` s LEFT JOIN `verification_permission_grants_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `verification_permission_grants_cs` d LEFT JOIN `verification_permission_grants` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `verification_permission_grants` RENAME TO `verification_permission_grants_rowstore_bak`;
ALTER TABLE `verification_permission_grants_cs` RENAME TO `verification_permission_grants`;
-- Rollback (before DROP): ALTER TABLE `verification_permission_grants` RENAME TO `verification_permission_grants_cs_rollback`; ALTER TABLE `verification_permission_grants_rowstore_bak` RENAME TO `verification_permission_grants`;
DROP TABLE `verification_permission_grants_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A10. system_design_versions (13 MB)
-- -----------------------------------------------------------------------------
CREATE TABLE `system_design_versions_cs` (
  `workspace_id` VARCHAR(255) NOT NULL,
  `document_id` VARCHAR(255) NOT NULL,
  `version` INT NOT NULL,
  `content` LONGTEXT NOT NULL,
  `governs` JSON NOT NULL,
  `origin` LONGTEXT NOT NULL,
  `origin_session_id` LONGTEXT,
  `origin_task_id` LONGTEXT,
  `confirmed` BOOLEAN NOT NULL DEFAULT false,
  `confirmed_by` LONGTEXT,
  `confirmed_at` DATETIME(6),
  `created_at` DATETIME(6) NOT NULL,
  `dismissed` BOOLEAN NOT NULL DEFAULT false,
  `dismissed_by` LONGTEXT,
  `dismissed_at` DATETIME(6),
  SORT KEY (`workspace_id`, `document_id`, `version`),
  PRIMARY KEY (`workspace_id`, `document_id`, `version`) USING HASH,
  SHARD KEY (`workspace_id`)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;

INSERT INTO `system_design_versions_cs` (`workspace_id`, `document_id`, `version`, `content`, `governs`, `origin`, `origin_session_id`, `origin_task_id`, `confirmed`, `confirmed_by`, `confirmed_at`, `created_at`, `dismissed`, `dismissed_by`, `dismissed_at`)
SELECT `workspace_id`, `document_id`, `version`, `content`, `governs`, `origin`, `origin_session_id`, `origin_task_id`, `confirmed`, `confirmed_by`, `confirmed_at`, `created_at`, `dismissed`, `dismissed_by`, `dismissed_at`
FROM `system_design_versions`;

SELECT (SELECT COUNT(*) FROM `system_design_versions`) AS src_count, (SELECT COUNT(*) FROM `system_design_versions_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `system_design_versions` s LEFT JOIN `system_design_versions_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`document_id`=s.`document_id` AND d.`version`=s.`version` WHERE d.`document_id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `system_design_versions_cs` d LEFT JOIN `system_design_versions` s ON s.`workspace_id`=d.`workspace_id` AND s.`document_id`=d.`document_id` AND s.`version`=d.`version` WHERE s.`document_id` IS NULL;

ALTER TABLE `system_design_versions` RENAME TO `system_design_versions_rowstore_bak`;
ALTER TABLE `system_design_versions_cs` RENAME TO `system_design_versions`;
-- Rollback (before DROP): ALTER TABLE `system_design_versions` RENAME TO `system_design_versions_cs_rollback`; ALTER TABLE `system_design_versions_rowstore_bak` RENAME TO `system_design_versions`;
DROP TABLE `system_design_versions_rowstore_bak`;

-- -----------------------------------------------------------------------------
-- A11. requirement_versions (7 MB)
-- -----------------------------------------------------------------------------
CREATE TABLE `requirement_versions_cs` (
  `workspace_id` VARCHAR(255) NOT NULL,
  `requirement_id` VARCHAR(255) NOT NULL,
  `version` INT NOT NULL,
  `content` LONGTEXT NOT NULL,
  `statements_json` JSON NOT NULL DEFAULT '[]',
  `origin` LONGTEXT NOT NULL,
  `origin_session_id` LONGTEXT NOT NULL DEFAULT '',
  `origin_drift_id` LONGTEXT NOT NULL DEFAULT '',
  `confirmed` BOOLEAN NOT NULL DEFAULT false,
  `confirmed_by` LONGTEXT NOT NULL DEFAULT '',
  `confirmed_at` DATETIME(6),
  `created_at` DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  `derived_from` JSON,
  `retired` BOOLEAN NOT NULL DEFAULT false,
  `retired_by` LONGTEXT NOT NULL DEFAULT '',
  `retired_at` DATETIME(6),
  `retired_by_version` INT,
  `origin_task_id` LONGTEXT NOT NULL DEFAULT '',
  SORT KEY (`workspace_id`, `requirement_id`, `version`),
  PRIMARY KEY (`workspace_id`, `requirement_id`, `version`) USING HASH,
  SHARD KEY (`workspace_id`)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;

INSERT INTO `requirement_versions_cs` (`workspace_id`, `requirement_id`, `version`, `content`, `statements_json`, `origin`, `origin_session_id`, `origin_drift_id`, `confirmed`, `confirmed_by`, `confirmed_at`, `created_at`, `derived_from`, `retired`, `retired_by`, `retired_at`, `retired_by_version`, `origin_task_id`)
SELECT `workspace_id`, `requirement_id`, `version`, `content`, `statements_json`, `origin`, `origin_session_id`, `origin_drift_id`, `confirmed`, `confirmed_by`, `confirmed_at`, `created_at`, `derived_from`, `retired`, `retired_by`, `retired_at`, `retired_by_version`, `origin_task_id`
FROM `requirement_versions`;

SELECT (SELECT COUNT(*) FROM `requirement_versions`) AS src_count, (SELECT COUNT(*) FROM `requirement_versions_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `requirement_versions` s LEFT JOIN `requirement_versions_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`requirement_id`=s.`requirement_id` AND d.`version`=s.`version` WHERE d.`requirement_id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `requirement_versions_cs` d LEFT JOIN `requirement_versions` s ON s.`workspace_id`=d.`workspace_id` AND s.`requirement_id`=d.`requirement_id` AND s.`version`=d.`version` WHERE s.`requirement_id` IS NULL;

ALTER TABLE `requirement_versions` RENAME TO `requirement_versions_rowstore_bak`;
ALTER TABLE `requirement_versions_cs` RENAME TO `requirement_versions`;
-- Rollback (before DROP): ALTER TABLE `requirement_versions` RENAME TO `requirement_versions_cs_rollback`; ALTER TABLE `requirement_versions_rowstore_bak` RENAME TO `requirement_versions`;
DROP TABLE `requirement_versions_rowstore_bak`;


-- =============================================================================
-- WAVE B (1 table, 507 MB) — ONLY AFTER the INSERT IGNORE artifact fix deploys!
-- Earlier releases ran `INSERT INTO artifacts ... ON DUPLICATE KEY UPDATE
-- id=VALUES(id)`. SingleStore forbids updating a PRIMARY KEY / SHARD KEY column
-- on ColumnStore, so confirm the running release writes artifacts with
-- `INSERT IGNORE INTO artifacts ...` before running Wave B.
-- =============================================================================

-- -----------------------------------------------------------------------------
-- B1. artifacts (507 MB)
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
  PRIMARY KEY (`workspace_id`, `id`) USING HASH,
  SHARD KEY (`workspace_id`)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;

INSERT INTO `artifacts_cs` (`id`, `workspace_id`, `name`, `content_type`, `size_bytes`, `content`, `created_at`)
SELECT `id`, `workspace_id`, `name`, `content_type`, `size_bytes`, `content`, `created_at`
FROM `artifacts`;

SELECT (SELECT COUNT(*) FROM `artifacts`) AS src_count, (SELECT COUNT(*) FROM `artifacts_cs`) AS dst_count;
SELECT COUNT(*) AS missing_rows FROM `artifacts` s LEFT JOIN `artifacts_cs` d ON d.`workspace_id`=s.`workspace_id` AND d.`id`=s.`id` WHERE d.`id` IS NULL;
SELECT COUNT(*) AS extra_rows FROM `artifacts_cs` d LEFT JOIN `artifacts` s ON s.`workspace_id`=d.`workspace_id` AND s.`id`=d.`id` WHERE s.`id` IS NULL;

ALTER TABLE `artifacts` RENAME TO `artifacts_rowstore_bak`;
ALTER TABLE `artifacts_cs` RENAME TO `artifacts`;
-- Rollback (before DROP): ALTER TABLE `artifacts` RENAME TO `artifacts_cs_rollback`; ALTER TABLE `artifacts_rowstore_bak` RENAME TO `artifacts`;
DROP TABLE `artifacts_rowstore_bak`;
