package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// replyLinkMigrationVersion is the migration whose Go step adds the columns of
// feedback_reports for production feedback step 4
// (feature-production-feedback-people PE-2; component-persistence
// invariants 35 and 36).
const replyLinkMigrationVersion = 56

// replyLinkReportColumn is one column the step adds to feedback_reports: its
// type as information_schema states it, its nullability, its default as
// information_schema states it (an invalid NullString is SQL NULL, which
// SingleStore reports for a column with no default), and the clause that adds
// it.
type replyLinkReportColumn struct {
	name, columnType string
	nullable         bool
	defaultValue     sql.NullString
	clause           string
}

// replyLinkReportColumns are the columns of the step. message_type holds
// problem or request, which the store write keeps. revision is the witness of
// a later reply write's claim (component-persistence invariant 8), and every
// existing report starts at 0. environment_id is not changed: this backend
// stores no environment as the empty string in that NOT NULL column, because
// the pinned service refuses to make it nullable (error 1749).
var replyLinkReportColumns = []replyLinkReportColumn{
	{name: "message_type", columnType: "varchar(16)", nullable: true, clause: "ADD COLUMN message_type VARCHAR(16) NULL"},
	{name: "revision", columnType: "bigint", nullable: false, defaultValue: sql.NullString{String: "0", Valid: true}, clause: "ADD COLUMN revision BIGINT NOT NULL DEFAULT 0"},
}

// migrateReplyLinks adds each column the database still lacks, one DDL
// statement each. SingleStore DDL commits implicitly and has no ADD COLUMN IF
// NOT EXISTS, so each column's stored definition is read from
// information_schema first: a column already in its final form is skipped, a
// missing column is added, and a column with any other definition stops the
// start. An interrupted startup therefore resumes and never skips a step it
// did not finish.
func (s *Store) migrateReplyLinks(ctx context.Context) error {
	for _, column := range replyLinkReportColumns {
		var columnType, nullable string
		var defaultValue sql.NullString
		err := backendRow(ctx, s.db, `SELECT LOWER(COLUMN_TYPE), IS_NULLABLE, COLUMN_DEFAULT FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='feedback_reports' AND column_name=?`, column.name).Scan(&columnType, &nullable, &defaultValue)
		if err == nil {
			if err := column.check(columnType, nullable, defaultValue); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read feedback_reports.%s: %w", column.name, err)
		}
		if _, err := backendExec(ctx, s.db, "ALTER TABLE feedback_reports "+column.clause); err != nil {
			return fmt.Errorf("feedback_reports %s: %w", column.clause, err)
		}
	}
	return nil
}

// check accepts only the column's final definition: the exact type, the
// nullability, and the default, so a step whose column exists in any other
// form is never skipped (component-persistence invariant 36). For
// message_type that is VARCHAR(16), nullable, with no default: a non-NULL
// default would reach every watcher row, because the report write does not
// name the column. For revision that is a signed BIGINT, of any display width,
// NOT NULL with the default 0.
func (c replyLinkReportColumn) check(columnType, nullable string, defaultValue sql.NullString) error {
	typeMatches := columnType == c.columnType
	if c.columnType == "bigint" && !typeMatches {
		width := strings.TrimSuffix(strings.TrimPrefix(columnType, "bigint("), ")")
		typeMatches = width != columnType && width != "" && strings.Trim(width, "0123456789") == "" && columnType == "bigint("+width+")"
	}
	if typeMatches && (nullable == "YES") == c.nullable && defaultValue == c.defaultValue {
		return nil
	}
	return fmt.Errorf("feedback_reports.%s has the definition %s nullable=%s default=%v, not the one migration %d expects", c.name, columnType, nullable, defaultValue, replyLinkMigrationVersion)
}
