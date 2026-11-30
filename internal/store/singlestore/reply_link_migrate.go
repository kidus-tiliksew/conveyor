package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// replyLinkMigrationVersion is the migration whose Go step changes
// feedback_reports for production feedback step 4
// (feature-production-feedback-people PE-2; component-persistence
// invariants 35 and 36).
const replyLinkMigrationVersion = 56

// replyLinkReportColumn is one column of feedback_reports in the form the
// step leaves it: its type as information_schema states it, its nullability,
// and the clause that brings it there.
type replyLinkReportColumn struct {
	name, columnType string
	nullable         bool
	defaultValue     sql.NullString
	clause           string
}

// replyLinkReportColumns are the changes of the step. environment_id becomes
// nullable, so a reply message holds SQL NULL for no environment
// (component-feedback-reports invariant 35). message_type holds problem or
// request, which the store write keeps. revision is the witness of a reply
// write's claim (component-persistence invariant 8), and every existing
// report starts at 0.
var replyLinkReportColumns = []replyLinkReportColumn{
	{name: "environment_id", columnType: "varchar(64)", nullable: true, clause: "MODIFY COLUMN environment_id VARCHAR(64) NULL"},
	{name: "message_type", columnType: "varchar(16)", nullable: true, clause: "ADD COLUMN message_type VARCHAR(16) NULL"},
	{name: "revision", columnType: "bigint", nullable: false, defaultValue: sql.NullString{String: "0", Valid: true}, clause: "ADD COLUMN revision BIGINT NOT NULL DEFAULT 0"},
}

// migrateReplyLinks applies each change of feedback_reports that the
// database still lacks, one DDL statement each. SingleStore DDL commits
// implicitly and has no ADD COLUMN IF NOT EXISTS, so each column's stored
// definition is read from information_schema first: a column already in its
// final form is skipped, a column still in its earlier form is changed, and a
// column with any other definition stops the start, so an interrupted
// startup resumes and never skips a step it did not finish.
func (s *Store) migrateReplyLinks(ctx context.Context) error {
	for _, column := range replyLinkReportColumns {
		var columnType, nullable string
		var defaultValue sql.NullString
		err := backendRow(ctx, s.db, `SELECT LOWER(COLUMN_TYPE), IS_NULLABLE, COLUMN_DEFAULT FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='feedback_reports' AND column_name=?`, column.name).Scan(&columnType, &nullable, &defaultValue)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return fmt.Errorf("read feedback_reports.%s: %w", column.name, err)
		}
		if !missing {
			done, err := column.applied(columnType, nullable, defaultValue)
			if err != nil {
				return err
			}
			if done {
				continue
			}
		} else if column.name == "environment_id" {
			return fmt.Errorf("feedback_reports.environment_id is missing")
		}
		if _, err := backendExec(ctx, s.db, "ALTER TABLE feedback_reports "+column.clause); err != nil {
			return fmt.Errorf("feedback_reports %s: %w", column.clause, err)
		}
	}
	return nil
}

// applied reports whether the stored column is in its final form. The one
// earlier form it accepts is environment_id as migration 0053 created it,
// VARCHAR(64) NOT NULL. Any other definition is an error.
func (c replyLinkReportColumn) applied(columnType, nullable string, defaultValue sql.NullString) (bool, error) {
	typeMatches := columnType == c.columnType || (c.columnType == "bigint" && strings.HasPrefix(columnType, "bigint("))
	isNullable := nullable == "YES"
	if typeMatches && isNullable == c.nullable && (c.nullable || defaultValue == c.defaultValue) {
		return true, nil
	}
	if c.name == "environment_id" && typeMatches && !isNullable {
		return false, nil
	}
	return false, fmt.Errorf("feedback_reports.%s has the definition %s nullable=%s default=%v, not the one migration %d expects", c.name, columnType, nullable, defaultValue, replyLinkMigrationVersion)
}
