-- What a report keeps about its automatic fixes, in the auto_fix_* columns of
-- feedback_reports. SingleStore DDL commits implicitly and has no ADD COLUMN IF NOT
-- EXISTS, so migrate.go adds the columns and their index behind an
-- information_schema check. A report stored before them asked for no fix. No column
-- holds report text or a key.
--
-- One automatic fix task for each occurrence of a report. SingleStore has no CHECK
-- or foreign key, so the Go writers keep the values under the workspace environment
-- claim, which also keeps a task from being the attempt of two occurrences. An
-- empty outcome is not settled, and each attempt is settled once.
CREATE ROWSTORE TABLE IF NOT EXISTS feedback_report_auto_fix_attempts (
 workspace_id VARCHAR(255) NOT NULL,
 report_id VARCHAR(64) NOT NULL,
 occurrence BIGINT NOT NULL,
 task_id VARCHAR(255) NOT NULL,
 outcome VARCHAR(16) NOT NULL DEFAULT '',
 created_at DATETIME(6) NOT NULL,
 settled_at DATETIME(6) NULL,
 PRIMARY KEY (workspace_id, report_id, occurrence),
 UNIQUE KEY feedback_report_auto_fix_attempts_task (workspace_id, task_id),
 KEY feedback_report_auto_fix_attempts_open (workspace_id, outcome, created_at),
 SHARD KEY (workspace_id)
) COLLATE utf8mb4_bin;
