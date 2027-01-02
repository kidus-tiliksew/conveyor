package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// publishedChecksums lists, oldest first, every checksum a published file had
// before its sanctioned edit (DEC-139(1)). The 0011 to 0015 and second 0001
// entries predate the edit that creates the large verification tables and
// artifacts as columnstore with no unique key on a new database (DEC-139(2)).
var publishedChecksums = map[int][]string{
	1:  {"1a9c85919365f9352515e0a069a587ebd953f87587cb31f3cf2fc2e9c0f1ee35", "5379206129045b931fe6ac43b6c5d8ac9f7bc60263f9f17bc704b0a00e6629ff"},
	9:  {"2235143c675191ee33b9f85936be2aabc4b07143b52dba6d59ee17be604095c7"},
	11: {"84b44a7d596372041445c967f847ed245a0f014efc959bd2d8ec4e67a67af978"},
	12: {"c4d4ace68cd3851adfb0b350e54d338b27057d4c5a5e06147606fe91153bab2b"},
	13: {"58fb61353f2df04d39c8ff84c692d756d413d0e95cf7d117fb66a2a3d7f76c1d"},
	14: {"d9d4715e683f74b5bfd9e2379b725377c649342105f5958059f5fc3f068d042b"},
	15: {"29260a61a47487304518fe92cb7ed1b30c0c4e9ea29b46d7e96215130d162d01"},
	23: {"017d008eaa42648d1dad93876ef7512aa8612122bb351c7e0699b7e81b2902ac"},
	24: {"ee062c65e202b7d6cb3bd0193c792b3286dda80ddec095832cf39d17f1916b81"},
	29: {"4cabbd3ca03f66a0ce798afaaac677a7824ebf52f684b4c837272b29e80c8536"},
	37: {"ba16c2cb61b72c697e683faa7568744d8bc52b46382b2df705a5e3fa50bd048e"},
	40: {"c15d529ff645ccac79ae4e9a504adb042d3f7dda8cabb4c3352b4247a9577043"},
}

type migration struct {
	version             int
	name, checksum, sql string
}

func migrations() ([]migration, error) {
	return migrationsFrom(migrationFiles)
}

func migrationsFrom(files fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(files, "migrations")
	if err != nil {
		return nil, err
	}
	var result []migration
	seen := map[int]bool{}
	for _, entry := range entries {
		name := entry.Name()
		parts := strings.SplitN(name, "_", 2)
		version, err := strconv.Atoi(parts[0])
		if err != nil || version < 1 || len(parts) != 2 || seen[version] {
			return nil, fmt.Errorf("invalid or duplicate migration %s", name)
		}
		seen[version] = true
		data, err := fs.ReadFile(files, path.Join("migrations", name))
		if err != nil {
			return nil, err
		}
		result = append(result, migration{version, name, fmt.Sprintf("%x", sha256.Sum256(data)), string(data)})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].version < result[j].version })
	return result, nil
}
func checkLedger(record migration, embedded map[int]migration, latest int) error {
	if record.version > latest {
		return fmt.Errorf("SingleStore migration %d is newer than binary; install a release at least as new as the database", record.version)
	}
	expected, ok := embedded[record.version]
	if !ok {
		return fmt.Errorf("unknown SingleStore migration %d", record.version)
	}
	if record.name != expected.name {
		return fmt.Errorf("SingleStore migration %d name mismatch", record.version)
	}
	if record.checksum != expected.checksum && !slices.Contains(publishedChecksums[record.version], record.checksum) {
		return fmt.Errorf("SingleStore migration %d checksum mismatch", record.version)
	}
	return nil
}

// migrate holds its startup row lock on a dedicated connection: SingleStore
// DDL on the separate executor commits implicitly and cannot share that tx.
// Files must be restart-safe. The ledger advances only after every statement
// succeeds. A partial DDL failure is retried on the next start.
func (s *Store) migrate(ctx context.Context) error {
	files, err := migrations()
	if err != nil {
		return err
	}
	return s.migrateFiles(ctx, files)
}

func (s *Store) migrateFiles(ctx context.Context, files []migration) error {
	var err error
	if len(files) == 0 {
		return fmt.Errorf("no SingleStore migrations embedded")
	}
	if _, err = s.db.ExecContext(ctx, lockSchema); err != nil {
		return err
	}
	release, err := s.sessionLock(ctx, "conveyor:startup-migrations")
	if err != nil {
		return err
	}
	defer release()
	if _, err = s.db.ExecContext(ctx, `CREATE ROWSTORE TABLE IF NOT EXISTS conveyor_singlestore_migrations (version INT NOT NULL,name VARCHAR(255) NOT NULL,checksum CHAR(64) NOT NULL,applied_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),PRIMARY KEY(version),SHARD KEY(version))`); err != nil {
		return err
	}
	embedded := map[int]migration{}
	for _, file := range files {
		embedded[file.version] = file
	}
	rows, err := s.db.QueryContext(ctx, `SELECT version,name,checksum FROM conveyor_singlestore_migrations ORDER BY version`)
	if err != nil {
		return err
	}
	applied := map[int]bool{}
	for rows.Next() {
		var record migration
		if err = rows.Scan(&record.version, &record.name, &record.checksum); err != nil {
			rows.Close()
			return err
		}
		if err = checkLedger(record, embedded, files[len(files)-1].version); err != nil {
			rows.Close()
			return err
		}
		applied[record.version] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	freshTables, err := s.hotReadBootstrapOrigin(ctx, len(applied) == 0)
	if err != nil {
		return err
	}
	if err = s2log.EnsureSchema(ctx, s.db); err != nil {
		return err
	}
	for _, file := range files {
		if applied[file.version] {
			continue
		}
		if file.version == 2 {
			if err := s.migrateRepositoryInstallColumn(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 6 {
			if err := s.migrateTaskStartOver(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 8 {
			if err := s.migrateOpenTaskBranchUnique(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 12 {
			if err := s.migrateHistoricalVerificationSealing(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 13 {
			if err := s.migrateHistoricalVerificationReads(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 16 {
			if err := s.migrateDocumentDismissalArchival(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 4 {
			if err := s.migrateDocumentDismissalNotes(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 17 {
			if err := s.migrateVerificationChunkExpiryIndex(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 18 {
			if err := s.migrateFeatureRetirement(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 19 {
			if err := s.migrateTaskGateKind(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 20 {
			if err := s.migrateAutomaticRecoveryLedger(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 21 {
			if err := s.addNullableColumns(ctx, nullableColumn{"work_orders", "base_conflict_checked_at", "DATETIME(6) NULL"}); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 22 {
			if err := s.migrateLockClaims(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 24 {
			if err := s.migrateReviewRoundSeatColumns(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 28 {
			if err := s.migrateLauncherRetirement(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		// Preserve migration 27's published checksum without executing its
		// retired staging DDL or automatic events cutover.
		if file.version != 27 {
			for _, statement := range strings.Split(file.sql, ";") {
				if strings.TrimSpace(statement) == "" {
					continue
				}
				if _, err = s.db.ExecContext(ctx, statement); err != nil {
					return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
				}
			}
		}
		if file.version == 30 {
			// Fold every existing job stream once; record the version only after the fill.
			if _, err := s2log.FillJobIndex(ctx, s.db); err != nil {
				return fmt.Errorf("SingleStore migration %s: fill the job index: %w", file.name, err)
			}
		}
		if file.version == 31 {
			if err := s.migrateGovernanceSnapshots(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 32 {
			if err := s.addNullableColumns(ctx,
				nullableColumn{"tasks", "check_status_deadline", "DATETIME(6) NULL"},
				nullableColumn{"tasks", "check_status_deadline_head", "VARCHAR(255) NULL"},
			); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == planStateMigrationVersion {
			if err := s.migrateTaskPlanState(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == stagePreferenceRiskMigrationVersion {
			if err := s.addNullableColumns(ctx, stagePreferenceRiskColumn); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == hotReadIndexesMigrationVersion {
			if err := s.migrateHotReadIndexes(ctx, freshTables); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == feedbackReportLinkingAttemptMigrationVersion {
			if err := s.addNullableColumns(ctx, feedbackReportLinkingAttemptColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == feedbackReportFixCheckMigrationVersion {
			if err := s.migrateFeedbackReportFixCheck(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == crateMigrationVersion {
			if err := s.addNullableColumns(ctx, crateTaskColumn); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == crateBranchMigrationVersion {
			if err := s.addNullableColumns(ctx, crateBranchColumn); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 59 {
			if err := s.migrateActivityEventCounters(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == 60 {
			if err := s.migrateTaskActivityMarkerColumns(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == replyLinkMigrationVersion {
			if err := s.migrateReplyLinks(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == crateMemberKeyMigrationVersion {
			if err := s.migrateCrateMemberKey(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == taskSubscriptionsMigrationVersion {
			// After every 0062 statement and before the ledger row, so a stop
			// in between replays both the SQL and this hook.
			if err := s.migrateTaskSubscriptionScopes(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == companionMigrationVersion {
			// After every 0063 statement and before the ledger row: the
			// nullable claim attribution columns of a Companion claim, each
			// added only when missing (component-companions).
			if err := s.addNullableColumns(ctx, companionClaimColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == taskCompanionAssigneeMigrationVersion {
			// After the 0066 marker and before the ledger row: the nullable
			// Companion assignee column, added only when missing
			// (component-task-lifecycle invariant 26).
			if err := s.addNullableColumns(ctx, taskCompanionAssigneeColumn); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == crateConsolidationMigrationVersion {
			if err := s.addNullableColumns(ctx, crateConsolidationColumn); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == usageTelemetryMigrationVersion {
			if err := s.addNullableColumns(ctx, usageTelemetryColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == advisoryPolishMigrationVersion {
			if err := s.addNullableColumns(ctx, advisoryPolishColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == reviewSeatCoverageMigrationVersion {
			if err := s.addNullableColumns(ctx, reviewRoundSeatsCarriedColumn); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == githubInstallationEventsMigrationVersion {
			if err := s.addNullableColumns(ctx, githubInstallationEventsColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == failedPolishReviewMigrationVersion {
			if err := s.addNullableColumns(ctx, failedPolishReviewColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == workspaceArchiveMigrationVersion {
			if err := s.addNullableColumns(ctx, workspaceArchiveColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == webhookDeliveryConnectionMigrationVersion {
			if err := s.migrateWebhookDeliveryConnection(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == decisionMetadataMigrationVersion {
			if err := s.migrateDecisionMetadata(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == requirementParentMigrationVersion {
			if err := s.addNullableColumns(ctx, requirementParentColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == requirementMetadataMigrationVersion {
			if err := s.addNullableColumns(ctx, requirementMetadataColumn); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == environmentProposalsMigrationVersion {
			if err := s.addNullableColumns(ctx, environmentPreviewColumns...); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == staleContextMigrationVersion {
			if err := s.migrateStaleContext(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == crateArtifactLinksMigrationVersion {
			// After the 0090 marker and before the ledger row: the nullable
			// crate owner of a planning file link, added only when missing.
			if err := s.addNullableColumns(ctx, crateArtifactLinkColumn); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == feedbackAutoFixMigrationVersion {
			if err := s.migrateFeedbackAutoFix(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if file.version == forumMigrationVersion {
			// After every 0064 statement and before the ledger row, so a stop
			// in between replays both the DDL and this seed step.
			if err := s.migrateForumSeeds(ctx); err != nil {
				return fmt.Errorf("SingleStore migration %s: %w", file.name, err)
			}
		}
		if _, err = s.db.ExecContext(ctx, `INSERT INTO conveyor_singlestore_migrations(version,name,checksum) VALUES (?,?,?)`, file.version, file.name, file.checksum); err != nil {
			return err
		}
	}
	return nil
}

// The startup migration lock serializes this check with other migrators.
// A retry after implicit DDL commit must preserve any explicit on values.
func (s *Store) migrateRepositoryInstallColumn(ctx context.Context) error {
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='repos' AND column_name='install_conveyor'`).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE repos ADD COLUMN install_conveyor BOOLEAN NOT NULL DEFAULT false`)
	return err
}

// conveyor_locks exists before the ledger, so its claim column arrives here.
func (s *Store) migrateLockClaims(ctx context.Context) error {
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='conveyor_locks' AND column_name='holder'`).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE conveyor_locks ADD COLUMN holder VARCHAR(255) NOT NULL DEFAULT ''`)
	return err
}

// DDL commits implicitly. Check each column under the startup lock so a retry
// after adding only one column preserves both historical rows and later notes.
func (s *Store) migrateDocumentDismissalNotes(ctx context.Context) error {
	for _, table := range []string{"requirement_versions", "system_design_versions"} {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name='dismissal_note'`, table).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := s.db.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN dismissal_note TEXT"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) migrateTaskStartOver(ctx context.Context) error {
	for _, column := range []struct{ name, definition string }{
		{"supersedes", "VARCHAR(255) NULL"}, {"superseded_by", "VARCHAR(255) NULL"}, {"intake_operator_direction", "LONGTEXT NOT NULL DEFAULT ''"},
	} {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='tasks' AND column_name=?`, column.name).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := s.db.ExecContext(ctx, "ALTER TABLE tasks ADD COLUMN "+column.name+" "+column.definition); err != nil {
				return err
			}
		}
	}
	return nil
}

// migrateTaskGateKind adds tasks.gate_kind before the version 19 backfill.
// SingleStore DDL commits implicitly and has no ADD COLUMN IF NOT EXISTS.
func (s *Store) migrateTaskGateKind(ctx context.Context) error {
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='tasks' AND column_name='gate_kind'`).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN gate_kind VARCHAR(32) NULL`)
	return err
}

// migrateAutomaticRecoveryLedger adds the AR-2 nullable columns before the
// version 20 file. Replay is a no-op once each column exists. There is no
// backfill; counts are read as COALESCE(..., 0).
func (s *Store) migrateAutomaticRecoveryLedger(ctx context.Context) error {
	return s.addNullableColumns(ctx,
		nullableColumn{"work_orders", "automatic_recovery_count", "INT NULL"},
		nullableColumn{"work_orders", "automatic_recovery_window_started_at", "DATETIME(6) NULL"},
		nullableColumn{"work_orders", "next_automatic_recovery_at", "DATETIME(6) NULL"},
		nullableColumn{"github_lifecycles", "automatic_reenqueue_at", "DATETIME(6) NULL"},
		nullableColumn{"review_publications", "automatic_reenqueue_at", "DATETIME(6) NULL"},
	)
}

// migrateReviewRoundSeatColumns adds the feature-review-seat-minimum RS-2
// nullable columns before the version 24 file creates its tables. Each column
// is checked separately, so a restart after a partial DDL step adds only what
// is missing. There is no backfill.
func (s *Store) migrateReviewRoundSeatColumns(ctx context.Context) error {
	return s.addNullableColumns(ctx,
		nullableColumn{"work_orders", "declared_review_seats", "INT NULL"},
		nullableColumn{"task_specs", "review_seats", "INT NULL"},
	)
}

// migrateLauncherRetirement drops the work_orders continuation columns before
// file 0028 drops the retired launcher tables (task 261101-699ace; DEC-94;
// component-persistence, Launcher-record retirement). SingleStore has no
// DROP COLUMN IF EXISTS and commits DDL implicitly, so each drop runs behind
// an information_schema check and a retry after any committed drop converges.
func (s *Store) migrateLauncherRetirement(ctx context.Context) error {
	for _, column := range []string{"continuation_session_id", "continuation_attempt_id", "continuation_harness", "continuation_launch_environment"} {
		exists, err := s.columnExists(ctx, "work_orders", column)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, "ALTER TABLE work_orders DROP COLUMN "+column); err != nil {
			return err
		}
	}
	return nil
}

// migrateGovernanceSnapshots stores inline work-order snapshots once, keyed by
// EncodeGovernanceSnapshot, then drops the duplicated column. Replay is a
// no-op once the inline column is gone.
func (s *Store) migrateGovernanceSnapshots(ctx context.Context) error {
	if err := s.addNullableColumns(ctx, nullableColumn{"work_orders", "governance_snapshot_digest", "CHAR(64) NULL"}); err != nil {
		return err
	}
	exists, err := s.columnExists(ctx, "work_orders", "governance_snapshot")
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	for {
		rows, err := s.db.QueryContext(ctx, `SELECT id, workspace_id, governance_snapshot
FROM work_orders
WHERE governance_snapshot IS NOT NULL AND governance_snapshot_digest IS NULL
LIMIT ?`, 8)
		if err != nil {
			return err
		}
		type item struct {
			id, workspace string
			raw           []byte
		}
		var batch []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.id, &it.workspace, &it.raw); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, it := range batch {
			var snapshot core.GovernanceSnapshot
			if err := json.Unmarshal(it.raw, &snapshot); err != nil {
				return fmt.Errorf("unmarshal work order %s snapshot: %w", it.id, err)
			}
			digest, content := store.EncodeGovernanceSnapshot(&snapshot)
			if digest == "" {
				continue
			}
			if _, err := s.db.ExecContext(ctx, `INSERT IGNORE INTO governance_snapshots (workspace_id, digest, content) VALUES (?, ?, ?)`, it.workspace, digest, content); err != nil {
				return err
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE work_orders SET governance_snapshot_digest = ? WHERE workspace_id = ? AND id = ?`, digest, it.workspace, it.id); err != nil {
				return err
			}
		}
	}
	_, err = s.db.ExecContext(ctx, `ALTER TABLE work_orders DROP COLUMN governance_snapshot`)
	return err
}

// migrateFeedbackReportFixCheck adds the fix check's columns and the index
// of reports by fix task in one ALTER TABLE, as migrateHotReadTable adds
// missing columns and keys, so startup runs one DDL statement. Each column
// and the index are checked in information_schema first, because SingleStore
// DDL commits implicitly and has no IF NOT EXISTS for either: an interrupted
// startup runs it again and adds only what is missing.
func (s *Store) migrateFeedbackReportFixCheck(ctx context.Context) error {
	clauses := []string{}
	for _, column := range feedbackReportFixCheckColumns {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=?`, column.table, column.name).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			clauses = append(clauses, "ADD COLUMN "+column.name+" "+column.definition)
		}
	}
	var indexed int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='feedback_reports' AND index_name='feedback_reports_fix_task_idx'`).Scan(&indexed); err != nil {
		return err
	}
	if indexed == 0 {
		clauses = append(clauses, "ADD KEY feedback_reports_fix_task_idx (workspace_id, fix_task_id)")
	}
	if len(clauses) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, "ALTER TABLE feedback_reports "+strings.Join(clauses, ", "))
	return err
}

// feedbackAutoFixMigrationVersion adds the columns that the comment of migration
// 0088_feedback_auto_fix.sql names.
const feedbackAutoFixMigrationVersion = 88

var feedbackAutoFixColumns = []nullableColumn{
	{"feedback_reports", "auto_fix_occurrence", "BIGINT NOT NULL DEFAULT 0"},
	{"feedback_reports", "auto_fix_status", "VARCHAR(16) NOT NULL DEFAULT ''"},
	{"feedback_reports", "auto_fix_repository", "VARCHAR(255) NOT NULL DEFAULT ''"},
	{"feedback_reports", "auto_fix_queued_at", "DATETIME(6) NULL"},
	{"feedback_reports", "auto_fix_next_at", "DATETIME(6) NULL"},
	{"feedback_reports", "auto_fix_failures", "INT NOT NULL DEFAULT 0"},
	{"feedback_reports", "auto_fix_paused_at", "DATETIME(6) NULL"},
	{"feedback_reports", "auto_fix_pause_reason", "VARCHAR(64) NOT NULL DEFAULT ''"},
}

// migrateFeedbackAutoFix adds what is missing of the columns and their index, so
// an interrupted start can run it again.
func (s *Store) migrateFeedbackAutoFix(ctx context.Context) error {
	if err := s.addNullableColumns(ctx, feedbackAutoFixColumns...); err != nil {
		return err
	}
	var indexed int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='feedback_reports' AND index_name='feedback_reports_auto_fix_idx'`).Scan(&indexed); err != nil || indexed != 0 {
		return err
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE feedback_reports ADD KEY feedback_reports_auto_fix_idx (workspace_id, auto_fix_status, auto_fix_next_at)`)
	return err
}

type nullableColumn struct{ table, name, definition string }

// crateArtifactLinksMigrationVersion adds artifact_links.crate_id, the crate
// that owns a planning file link.
const crateArtifactLinksMigrationVersion = 90

// crateArtifactLinkColumn matches the other owner columns of artifact_links.
var crateArtifactLinkColumn = nullableColumn{"artifact_links", "crate_id", "LONGTEXT NULL"}

// taskCompanionAssigneeMigrationVersion adds tasks.assignee_companion_id, the
// Companion connection arm of a task's assignee (component-task-lifecycle
// invariant 26; DEC-173(4)).
const taskCompanionAssigneeMigrationVersion = 66

var taskCompanionAssigneeColumn = nullableColumn{"tasks", "assignee_companion_id", "VARCHAR(128) NULL"}

// usageTelemetryMigrationVersion adds the cache token counts of a usage report
// to work_orders and jobs, and its cost marker and resolved model to
// work_orders (req-usage-telemetry AC-2.4).
const usageTelemetryMigrationVersion = 68

// usageTelemetryColumns hold a safe default or NULL on every row stored before
// them, so there is no backfill. resolved_model is nullable, and a read
// returns NULL as empty.
var usageTelemetryColumns = []nullableColumn{
	{"work_orders", "cost_reported", "BOOLEAN NOT NULL DEFAULT false"},
	{"work_orders", "cache_read_tokens", "BIGINT NOT NULL DEFAULT 0"},
	{"work_orders", "cache_write_tokens", "BIGINT NOT NULL DEFAULT 0"},
	{"work_orders", "resolved_model", "VARCHAR(256) NULL"},
	{"jobs", "cache_read_tokens", "BIGINT NOT NULL DEFAULT 0"},
	{"jobs", "cache_write_tokens", "BIGINT NOT NULL DEFAULT 0"},
}

const advisoryPolishMigrationVersion = 70

var advisoryPolishColumns = []nullableColumn{
	{"tasks", "polish_pending", "TINYINT(1) NOT NULL DEFAULT 0"},
	{"tasks", "polish_fast_close_active", "TINYINT(1) NOT NULL DEFAULT 0"},
	{"tasks", "polish_fallback_delta", "TINYINT(1) NOT NULL DEFAULT 0"},
	{"tasks", "polish_baseline_sha", "LONGTEXT NOT NULL DEFAULT ''"},
	{"tasks", "polish_head_sha", "LONGTEXT NOT NULL DEFAULT ''"},
	{"tasks", "polish_round", "INT NOT NULL DEFAULT 0"},
	{"tasks", "polish_cited_paths", "LONGTEXT NOT NULL DEFAULT '[]'"},
}

// reviewSeatCoverageMigrationVersion adds review_round_seats.carried_seats
// alongside migration 0071_review_seat_coverage.sql (AC-16.1, AC-16.2).
const reviewSeatCoverageMigrationVersion = 71

var reviewRoundSeatsCarriedColumn = nullableColumn{"review_round_seats", "carried_seats", "JSON"}

// failedPolishReviewMigrationVersion adds the columns that tie a review round to
// the polish pass that failed verification.
const failedPolishReviewMigrationVersion = 75

// failedPolishReviewColumns stay NULL on every order stored before them. A read
// returns NULL as false or empty, so such an order keeps its old route.
var failedPolishReviewColumns = []nullableColumn{
	{"work_orders", "polish_failure_review_enabled", "TINYINT(1) NULL"},
	{"work_orders", "failed_polish_context_id", "VARCHAR(256) NULL"},
	{"work_orders", "failed_polish_feedback", "LONGTEXT NULL"},
}

// migrateWebhookDeliveryConnection adds the connection column and marks the
// deliveries that the current App has received. An older delivery stays NULL,
// because nothing shows which App sent it. Both steps are safe to repeat, so an
// interrupted startup runs them again.
func (s *Store) migrateWebhookDeliveryConnection(ctx context.Context) error {
	if err := s.addNullableColumns(ctx, webhookDeliveryConnectionColumn); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE github_webhook_deliveries d JOIN workspace_github_apps a ON a.workspace_id=d.workspace_id SET d.verified_connected_at=a.connected_at WHERE d.verified_connected_at IS NULL AND d.received_at>=a.connected_at`)
	return err
}

// decisionMetadataMigrationVersion adds the decision columns of migration
// 0079_decision_metadata.sql.
const decisionMetadataMigrationVersion = 79

var decisionMetadataColumns = []nullableColumn{
	{"decisions", "kind", "VARCHAR(32) NOT NULL DEFAULT 'standard'"},
	{"decisions", "summary", "LONGTEXT NOT NULL DEFAULT ''"},
	{"decisions", "requirement_ids", "LONGTEXT NOT NULL DEFAULT '[]'"},
	{"decisions", "governs", "LONGTEXT NOT NULL DEFAULT '[]'"},
	{"decisions", "target_state", "LONGTEXT NOT NULL DEFAULT ''"},
	{"decisions", "transition_rules", "LONGTEXT NOT NULL DEFAULT ''"},
	{"decisions", "rollback_plan", "LONGTEXT NOT NULL DEFAULT ''"},
	{"decisions", "author_kind", "VARCHAR(32) NOT NULL DEFAULT 'human'"},
	{"decisions", "owner_kind", "VARCHAR(32) NOT NULL DEFAULT 'human'"},
	{"decisions", "adopted_by", "LONGTEXT NULL"},
	{"decisions", "adopted_at", "DATETIME(6) NULL"},
	{"decisions", "lifecycle", "AS (CASE status WHEN 'proposed' THEN 'pending' WHEN 'confirmed' THEN 'active' ELSE 'lapsed' END) PERSISTED VARCHAR(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"},
	{"decisions", "origin_task_key", "AS (LEFT(COALESCE(origin_task_id,''),191)) PERSISTED VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"},
}

// migrateDecisionMetadata adds the columns and then the index that the end of a
// task uses to find its pending decisions. Each step looks first, so an
// interrupted startup continues where it stopped.
func (s *Store) migrateDecisionMetadata(ctx context.Context) error {
	if err := s.addNullableColumns(ctx, decisionMetadataColumns...); err != nil {
		return err
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='decisions' AND index_name='decisions_origin_task_lifecycle_idx'`).Scan(&exists); err != nil || exists != 0 {
		return err
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE decisions ADD INDEX decisions_origin_task_lifecycle_idx (workspace_id,origin_task_key,lifecycle)`)
	return err
}

// requirementParentMigrationVersion adds the parent columns of migration
// 0080_requirement_parent.sql.
const requirementParentMigrationVersion = 80

// requirementParentColumns stay NULL on every row stored before them, which
// reads as a root.
var requirementParentColumns = []nullableColumn{
	{"requirements", "parent_id", "VARCHAR(255) NULL"},
	{"requirement_versions", "parent_id", "VARCHAR(255) NULL"},
}

// requirementMetadataMigrationVersion adds the column of migration
// 0081_requirement_metadata.sql.
const requirementMetadataMigrationVersion = 81

// requirementMetadataColumn stays NULL on every row stored before it, which
// reads as a legacy version without links.
var requirementMetadataColumn = nullableColumn{"requirement_versions", "requirement_metadata", "LONGTEXT NULL"}

// addNullableColumns adds each missing column behind an information_schema
// check, because SingleStore DDL commits implicitly and has no ADD COLUMN IF
// NOT EXISTS. Replay is a no-op once each column exists.
func (s *Store) addNullableColumns(ctx context.Context, columns ...nullableColumn) error {
	for _, column := range columns {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=?`, column.table, column.name).Scan(&exists); err != nil {
			return err
		}
		if exists != 0 {
			continue
		}
		if _, err := s.db.ExecContext(ctx, "ALTER TABLE "+column.table+" ADD COLUMN "+column.name+" "+column.definition); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) migrateOpenTaskBranchUnique(ctx context.Context) error {
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='tasks' AND index_name='tasks_branch_key'`).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE tasks DROP INDEX tasks_branch_key`)
	return err
}

// migrateFeatureRetirement retires the features entity before file 0018 drops
// its table (task 261007-9d50e0; component-persistence, component-artifacts).
// DDL and autocommitted DML cannot roll back together, so every step is
// guarded by information_schema and restart-safe under the startup lock: a
// retry after any committed step converges without a duplicate link. A
// residual feature-owned attachment link becomes one workspace-unattached link
// per workspace, artifact, and role, matching PostgreSQL migration 142, and
// artifact rows, bytes, and every other link stay untouched.
func (s *Store) migrateFeatureRetirement(ctx context.Context) error {
	for _, step := range s.featureRetirementSteps() {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

// featureRetirementSteps lists the committed steps in order. Each one checks
// information_schema first, so a start that stopped after any of them
// resumes with the next.
func (s *Store) featureRetirementSteps() []func(context.Context) error {
	whileColumn := func(table string, step func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			exists, err := s.columnExists(ctx, table, "feature_id")
			if err != nil || !exists {
				return err
			}
			return step(ctx)
		}
	}
	return []func(context.Context) error{
		whileColumn("artifact_links", s.insertDetachedFeatureLinks),
		whileColumn("artifact_links", func(ctx context.Context) error {
			_, err := s.db.ExecContext(ctx, `DELETE FROM artifact_links WHERE feature_id IS NOT NULL`)
			return err
		}),
		whileColumn("artifact_links", func(ctx context.Context) error {
			_, err := s.db.ExecContext(ctx, `ALTER TABLE artifact_links DROP COLUMN feature_id`)
			return err
		}),
		whileColumn("tasks", func(ctx context.Context) error {
			_, err := s.db.ExecContext(ctx, `ALTER TABLE tasks DROP COLUMN feature_id`)
			return err
		}),
	}
}

func (s *Store) columnExists(ctx context.Context, table, column string) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=?`, table, column).Scan(&count); err != nil {
		return false, err
	}
	return count != 0, nil
}

// insertDetachedFeatureLinks inserts one unattached link per distinct
// workspace, artifact, and role that a feature owns and that lacks one. A
// retry finds each unattached link already present and inserts nothing twice.
func (s *Store) insertDetachedFeatureLinks(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT workspace_id,artifact_id,role FROM artifact_links WHERE feature_id IS NOT NULL`)
	if err != nil {
		return err
	}
	type residualLink struct{ workspace, artifact, role string }
	var residual []residualLink
	for rows.Next() {
		var link residualLink
		if err = rows.Scan(&link.workspace, &link.artifact, &link.role); err != nil {
			rows.Close()
			return err
		}
		residual = append(residual, link)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, link := range residual {
		var unattached int
		if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifact_links WHERE workspace_id=? AND artifact_id=? AND role=? AND task_id IS NULL AND feature_id IS NULL AND requirement_id IS NULL AND planning_session_id IS NULL`, link.workspace, link.artifact, link.role).Scan(&unattached); err != nil {
			return err
		}
		if unattached != 0 {
			continue
		}
		if _, err = s.db.ExecContext(ctx, `INSERT INTO artifact_links(workspace_id,artifact_id,role) VALUES(?,?,?)`, link.workspace, link.artifact, link.role); err != nil {
			return err
		}
	}
	return nil
}

// migrateActivityEventCounters adds event_count and event_max_id to
// workspace_activity_revisions and backfills each workspace individually so
// ReadActivityValidation never scans events_columnstore. Assumes single-writer
// deployment during migration (an older binary still writing events would not
// increment event_count).
func (s *Store) migrateActivityEventCounters(ctx context.Context) error {
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{name: "event_count", ddl: "ALTER TABLE workspace_activity_revisions ADD COLUMN event_count BIGINT NOT NULL DEFAULT 0"},
		{name: "event_max_id", ddl: "ALTER TABLE workspace_activity_revisions ADD COLUMN event_max_id BIGINT NOT NULL DEFAULT 0"},
	} {
		exists, err := s.columnExists(ctx, "workspace_activity_revisions", col.name)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.ExecContext(ctx, col.ddl); err != nil {
				return err
			}
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM workspaces`)
	if err != nil {
		return err
	}
	var workspaces []string
	for rows.Next() {
		var ws string
		if err := rows.Scan(&ws); err != nil {
			rows.Close()
			return err
		}
		workspaces = append(workspaces, ws)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, ws := range workspaces {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO workspace_activity_revisions (workspace_id, revision, event_count, event_max_id)
SELECT ?, 0, COUNT(*), COALESCE(MAX(id), 0) FROM events_columnstore WHERE workspace_id = ?
ON DUPLICATE KEY UPDATE event_count = VALUES(event_count), event_max_id = VALUES(event_max_id)`, ws, ws); err != nil {
			return err
		}
	}
	return nil
}

// migrateTaskActivityMarkerColumns adds the four activity-marker summary
// columns on tasks and backfills each workspace individually. SingleStore
// commits DDL immediately and has no ADD COLUMN IF NOT EXISTS, so each
// column is checked first. The backfill writes only tasks.
func (s *Store) migrateTaskActivityMarkerColumns(ctx context.Context) error {
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{name: "last_event_at", ddl: "ALTER TABLE tasks ADD COLUMN last_event_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)"},
		{name: "last_event_id", ddl: "ALTER TABLE tasks ADD COLUMN last_event_id BIGINT NOT NULL DEFAULT 0"},
		{name: "latest_job_stage", ddl: "ALTER TABLE tasks ADD COLUMN latest_job_stage LONGTEXT NOT NULL DEFAULT ''"},
		{name: "latest_claim_stage", ddl: "ALTER TABLE tasks ADD COLUMN latest_claim_stage LONGTEXT NOT NULL DEFAULT ''"},
	} {
		exists, err := s.columnExists(ctx, "tasks", col.name)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.ExecContext(ctx, col.ddl); err != nil {
				return err
			}
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM workspaces`)
	if err != nil {
		return err
	}
	var workspaces []string
	for rows.Next() {
		var ws string
		if err := rows.Scan(&ws); err != nil {
			rows.Close()
			return err
		}
		workspaces = append(workspaces, ws)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, ws := range workspaces {
		if _, err := s.db.ExecContext(ctx, `UPDATE tasks t
LEFT JOIN (
	SELECT e.task_id, e.at, MAX(e.id) AS id FROM events_columnstore e JOIN (
		SELECT task_id, MAX(at) AS at FROM events_columnstore WHERE workspace_id=? GROUP BY task_id
	) newest_at ON newest_at.task_id=e.task_id AND newest_at.at=e.at
	WHERE e.workspace_id=? GROUP BY e.task_id, e.at
) newest_event ON newest_event.task_id=t.id
LEFT JOIN (
	SELECT task_id, stage FROM (
		SELECT task_id, stage, ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY started_at DESC, id DESC) AS position
		FROM jobs WHERE workspace_id=?
	) ranked_jobs WHERE position=1
) newest_job ON newest_job.task_id=t.id
LEFT JOIN (
	SELECT task_id, stage FROM (
		SELECT task_id, stage, ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY execution_started_at DESC, created_at DESC, id DESC) AS position
		FROM work_orders WHERE workspace_id=? AND state='claimed'
	) ranked_claims WHERE position=1
) newest_claim ON newest_claim.task_id=t.id
SET t.last_event_at=COALESCE(newest_event.at, t.created_at),
	t.last_event_id=COALESCE(newest_event.id, 0),
	t.latest_job_stage=COALESCE(newest_job.stage, ''),
	t.latest_claim_stage=COALESCE(newest_claim.stage, '')
WHERE t.workspace_id=?`, ws, ws, ws, ws, ws); err != nil {
			return err
		}
	}
	return nil
}

// taskSubscriptionsMigrationVersion is migration 0062, which adds
// task_subscriptions and retires the assigned_to_me task scope.
const taskSubscriptionsMigrationVersion = 62

// retiredTaskScope is the task scope that subscribed replaces
// (req-operator-notifications AC-1.1; DEC-163(2)).
const retiredTaskScope = "assigned_to_me"

// taskSubscriptionScopeRetries bounds how often the hook reads a preference
// row again after another writer changed it between the read and the
// conditional update.
const taskSubscriptionScopeRetries = 5

// taskSubscriptionScopeBeforeUpdate, when set, runs between the hook's read
// of a preference row and its conditional update of that row. Only tests set
// it, to change the row concurrently.
var taskSubscriptionScopeBeforeUpdate func(ctx context.Context, userID string)

// taskSubscriptionScopeRow is one user_notification_preferences row exactly
// as stored, the fields the conditional update compares byte for byte.
type taskSubscriptionScopeRow struct {
	userID, categories, defaultScope, cadence, overrides string
	version                                              int64
	hour                                                 int
	updatedAt                                            time.Time
}

const (
	taskSubscriptionScopeColumns = `user_id, version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at`
	// taskSubscriptionScopeUpdate changes only workspace_task_scopes_json,
	// and only while every other field and the original JSON are still the
	// bytes the hook read. BINARY compares exactly, without the trailing
	// space padding of the column collation.
	taskSubscriptionScopeUpdate = `UPDATE user_notification_preferences SET workspace_task_scopes_json=? WHERE user_id=? AND version=? AND BINARY categories_json=BINARY ? AND BINARY default_task_scope=BINARY ? AND BINARY digest_cadence=BINARY ? AND digest_utc_hour=? AND BINARY workspace_task_scopes_json=BINARY ? AND updated_at=?`
)

// migrateTaskSubscriptionScopes rewrites every workspace task scope override
// value that decodes to exactly assigned_to_me into subscribed
// (req-operator-notifications AC-1.1; component-operator-notifications
// invariant 2; DEC-163(2), (5)). The SingleStore JSON functions cannot do
// this for every key: JSON_KEYS returns a non-ASCII key with each UTF-8 byte
// as its own character, so a lookup with that key finds nothing. The hook
// therefore decodes each row with encoding/json.
//
// Each changed row is written by one conditional update that also requires
// the row to hold exactly the bytes the hook read, so a concurrent write is
// never overwritten. A row that changed in between is read again and
// rewritten from its new content. A row that keeps changing is an error, so
// the ledger does not record version 62 and the next startup runs the SQL
// and this hook again. Rows with no retired value are not written, and a
// rerun finds nothing left to change. The version and update time stay.
func (s *Store) migrateTaskSubscriptionScopes(ctx context.Context) error {
	rows, err := s.readTaskSubscriptionScopeRows(ctx, "")
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := s.rewriteTaskSubscriptionScopeRow(ctx, row); err != nil {
			return err
		}
	}
	return nil
}

// rewriteTaskSubscriptionScopeRow rewrites one row, reading it again after a
// conflict, at most taskSubscriptionScopeRetries times.
func (s *Store) rewriteTaskSubscriptionScopeRow(ctx context.Context, row taskSubscriptionScopeRow) error {
	for attempt := 0; ; attempt++ {
		rewritten, changed, err := rewriteRetiredTaskScopes(row.overrides)
		if err != nil {
			return fmt.Errorf("rewrite the task scope overrides of user %s: %w", row.userID, err)
		}
		if !changed {
			return nil
		}
		if taskSubscriptionScopeBeforeUpdate != nil {
			taskSubscriptionScopeBeforeUpdate(ctx, row.userID)
		}
		result, err := s.db.ExecContext(ctx, taskSubscriptionScopeUpdate, rewritten, row.userID, row.version, row.categories, row.defaultScope, row.cadence, row.hour, row.overrides, row.updatedAt)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 1 {
			return nil
		}
		if attempt+1 >= taskSubscriptionScopeRetries {
			return fmt.Errorf("the task scope overrides of user %s changed during each of %d rewrites", row.userID, taskSubscriptionScopeRetries)
		}
		current, err := s.readTaskSubscriptionScopeRows(ctx, row.userID)
		if err != nil {
			return err
		}
		if len(current) == 0 {
			return nil
		}
		row = current[0]
	}
}

// readTaskSubscriptionScopeRows reads every preference row, or the one row of
// userID when it is not empty, exactly as stored.
func (s *Store) readTaskSubscriptionScopeRows(ctx context.Context, userID string) ([]taskSubscriptionScopeRow, error) {
	query := `SELECT ` + taskSubscriptionScopeColumns + ` FROM user_notification_preferences`
	var args []any
	if userID != "" {
		query += ` WHERE user_id=?`
		args = append(args, userID)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []taskSubscriptionScopeRow
	for rows.Next() {
		var row taskSubscriptionScopeRow
		if err := rows.Scan(&row.userID, &row.version, &row.categories, &row.defaultScope, &row.cadence, &row.hour, &row.overrides, &row.updatedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// rewriteRetiredTaskScopes decodes a workspace task scope override object
// and replaces each value that decodes to a string exactly equal to
// assigned_to_me with subscribed, whatever its whitespace or escape
// spelling. Every key, a key named assigned_to_me included, and every other
// value stay as they are. changed is false when no value matched, and the
// caller then leaves the stored text untouched.
func rewriteRetiredTaskScopes(stored string) (string, bool, error) {
	var overrides map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stored), &overrides); err != nil {
		return "", false, errors.New("the stored value is not a JSON object")
	}
	changed := false
	for key, raw := range overrides {
		var value string
		if json.Unmarshal(raw, &value) != nil || value != retiredTaskScope {
			continue
		}
		overrides[key] = json.RawMessage(`"subscribed"`)
		changed = true
	}
	if !changed {
		return stored, false, nil
	}
	encoded, err := json.Marshal(overrides)
	if err != nil {
		return "", false, err
	}
	return string(encoded), true, nil
}

// forumSeedBatch bounds each workspace ID scan of the forum seed step.
const forumSeedBatch = 500

// migrateForumSeeds seeds the four default sub-forums of every existing
// workspace (req-forum AC-2.1; component-forum invariant 2). The startup
// migration lock serializes it with other migrators, and it takes the
// workspace-registry lock that CreateWorkspace and BootstrapWorkspaceConfig
// take, so no workspace commits during the scan. It reads workspace IDs in
// bounded key order, closes each scan before it writes, inserts only missing
// slugs, and rechecks that no workspace lacks one before commit. A fault
// rolls the whole step back; the ledger row is written only after it, so a
// later start replays it.
func (s *Store) migrateForumSeeds(ctx context.Context) error {
	ctx = store.WithActor(ctx, store.SystemActor())
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := lockKey(ctx, tx, "workspace-registry"); err != nil {
			return err
		}
		now := time.Now()
		after := ""
		for {
			rows, err := tx.QueryContext(ctx, `SELECT id FROM workspaces WHERE id > ? ORDER BY id LIMIT ?`, after, forumSeedBatch)
			if err != nil {
				return err
			}
			var ids []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				ids = append(ids, id)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for _, id := range ids {
				if err := seedForumSubforumsTx(ctx, tx, id, now); err != nil {
					return err
				}
			}
			if len(ids) < forumSeedBatch {
				break
			}
			after = ids[len(ids)-1]
		}
		missing, err := forumSeedsMissingTx(ctx, tx)
		if err != nil {
			return err
		}
		if missing != 0 {
			return fmt.Errorf("forum seed left %d workspaces without every default sub-forum", missing)
		}
		return nil
	})
}
