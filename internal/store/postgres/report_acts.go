package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.ReportReadStore = (*Store)(nil)

// feedbackServedLink is a predicate on the report r: it has a served link
// meeting cond, a possible or confirmed link to a task or a crate the
// workspace holds. tc is the crate a linked task is a member of at the read,
// and lc the crate a link names. It states the rule of
// store.FeedbackReportServed and store.FeedbackReportInCrate
// (component-feedback-reports invariant 21). It is correlated on the report,
// so each candidate report probes its own links through the report link
// indexes and the predicate keeps no set of report IDs.
func feedbackServedLink(cond string) string {
	return `EXISTS (SELECT 1 FROM feedback_report_links l
LEFT JOIN tasks t ON t.workspace_id=l.workspace_id AND t.id=l.task_id
LEFT JOIN crates lc ON lc.workspace_id=l.workspace_id AND lc.id=l.crate_id
LEFT JOIN crates tc ON tc.workspace_id=t.workspace_id AND tc.id=t.crate_id
WHERE l.workspace_id=r.workspace_id AND l.report_id=r.id AND l.state IN ('possible', 'confirmed')
AND ((l.task_id IS NOT NULL AND l.crate_id IS NULL AND t.id IS NOT NULL) OR (l.crate_id IS NOT NULL AND l.task_id IS NULL AND lc.id IS NOT NULL))
AND ` + cond + `)`
}

// feedbackReportFilter renders the WHERE clause of a list and its
// arguments. Every filter is a predicate of the one statement, so it runs
// before the page and the count, and EXISTS keeps a report that matches
// twice to one row.
func feedbackReportFilter(workspaceID string, query store.FeedbackReportQuery) (string, []any) {
	args := []any{workspaceID, query.State}
	clauses := []string{"r.workspace_id=$1", "r.state=$2"}
	next := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	if query.EnvironmentID != "" {
		clauses = append(clauses, "r.environment_id="+next(query.EnvironmentID))
	}
	// A reply message holds SQL NULL as its environment
	// (component-feedback-reports invariant 21).
	if query.NoEnvironment != nil {
		if *query.NoEnvironment {
			clauses = append(clauses, "r.environment_id IS NULL")
		} else {
			clauses = append(clauses, "r.environment_id IS NOT NULL")
		}
	}
	if query.TaskID != "" {
		clauses = append(clauses, feedbackServedLink("l.task_id="+next(query.TaskID)))
	}
	if query.CrateID != "" {
		crate := next(query.CrateID)
		clauses = append(clauses, feedbackServedLink("(lc.id="+crate+" OR tc.id="+crate+")"))
	}
	if query.NoCrate {
		clauses = append(clauses, "NOT "+feedbackServedLink("(lc.id IS NOT NULL OR tc.id IS NOT NULL)"))
	}
	return strings.Join(clauses, " AND "), args
}

// ListFeedbackReports implements store.ReportReadStore. The count, the
// page, and the details are read in one read-only REPEATABLE READ snapshot,
// so every input of the read (the records, the links, the tasks and their
// crates, the crates, the fix task, and the environments with their signals)
// is one state. The count is an aggregate that keeps one number. A query over
// its RefuseAbove stops there. The page is ORDER BY ... LIMIT, which the
// server answers with a top-N sort that keeps Offset+Limit rows, and only the
// page's rows, their links, notes, tasks, crates, and environments cross the
// connection. The snapshot gives the records, links, notes, fix tasks, and
// crate membership one state, and the task titles, crate names, environment
// names, and signals are read once in it; the read clock, at which the
// listening state is decided, is read once after the first statement
// (component-feedback-reports v4 invariants 21 and 24).
func (s *Store) ListFeedbackReports(ctx context.Context, query store.FeedbackReportQuery) (store.FeedbackReportPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListFeedbackReports")
	query, err := store.NormalizeFeedbackReportQuery(query)
	if err != nil {
		return store.FeedbackReportPage{}, err
	}
	workspaceID := workspace(ctx)
	where, args := feedbackReportFilter(workspaceID, query)
	limit, offset := len(args)+1, len(args)+2
	sql := `SELECT ` + prefixFeedbackReportColumns("r") + ` FROM feedback_reports r WHERE ` + where +
		` ORDER BY r.last_seen DESC, r.id LIMIT $` + strconv.Itoa(limit) + ` OFFSET $` + strconv.Itoa(offset)
	tx, err := s.beginWith(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return store.FeedbackReportPage{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	page := store.FeedbackReportPage{Reports: []store.FeedbackReport{}, Details: store.NewFeedbackReportDetails()}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM feedback_reports r WHERE `+where, args...).Scan(&page.Total); err != nil {
		return store.FeedbackReportPage{}, err
	}
	readAt := store.FeedbackReadClock(ctx)
	page.Details.ReadAt = readAt
	if page.Refused(query) || page.Total <= query.Offset {
		return page, nil
	}
	if page.Reports, err = queryFeedbackReports(ctx, tx, sql, append(append([]any{}, args...), query.Limit, query.Offset)...); err != nil {
		return store.FeedbackReportPage{}, err
	}
	if page.Details, err = readFeedbackReportDetailsTx(ctx, tx, workspaceID, page.Reports); err != nil {
		return store.FeedbackReportPage{}, err
	}
	page.Details.ReadAt = readAt
	return page, nil
}

// ListInboxFeedbackReports implements store.ReportReadStore. The count, the
// records, and their details are read in one read-only REPEATABLE READ
// snapshot, as ListFeedbackReports reads a page, with no LIMIT: every open
// report with in_inbox true. The count-only form is one aggregate statement
// with the same predicate and loads no report.
func (s *Store) ListInboxFeedbackReports(ctx context.Context, countOnly bool) (store.FeedbackReportPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListInboxFeedbackReports")
	workspaceID := workspace(ctx)
	const where = `r.workspace_id=$1 AND r.state=$2 AND r.in_inbox`
	args := []any{workspaceID, store.FeedbackReportOpen}
	page := store.FeedbackReportPage{Reports: []store.FeedbackReport{}, Details: store.NewFeedbackReportDetails()}
	if countOnly {
		if err := s.boundary.QueryRow(ctx, `SELECT count(*) FROM feedback_reports r WHERE `+where, args...).Scan(&page.Total); err != nil {
			return store.FeedbackReportPage{}, err
		}
		page.Details.ReadAt = store.FeedbackReadClock(ctx)
		return page, nil
	}
	tx, err := s.beginWith(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return store.FeedbackReportPage{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM feedback_reports r WHERE `+where, args...).Scan(&page.Total); err != nil {
		return store.FeedbackReportPage{}, err
	}
	readAt := store.FeedbackReadClock(ctx)
	if page.Total > 0 {
		if page.Reports, err = queryFeedbackReports(ctx, tx, `SELECT `+prefixFeedbackReportColumns("r")+` FROM feedback_reports r WHERE `+where+` ORDER BY r.id`, args...); err != nil {
			return store.FeedbackReportPage{}, err
		}
		if page.Details, err = readFeedbackReportDetailsTx(ctx, tx, workspaceID, page.Reports); err != nil {
			return store.FeedbackReportPage{}, err
		}
	}
	page.Details.ReadAt = readAt
	return page, nil
}

// ReadFeedbackReport implements store.ReportReadStore with the view of
// ReadFeedbackReports.
func (s *Store) ReadFeedbackReport(ctx context.Context, reportID string) (store.FeedbackReport, store.FeedbackReportDetails, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadFeedbackReport")
	reports, details, err := s.ReadFeedbackReports(ctx, []string{reportID})
	if err != nil {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, err
	}
	if len(reports) != 1 {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, fmt.Errorf("%w: feedback report %s", store.ErrNotFound, reportID)
	}
	return reports[0], details, nil
}

// prefixFeedbackReportColumns qualifies every report column with a table
// alias.
func prefixFeedbackReportColumns(alias string) string {
	columns := strings.Split(strings.ReplaceAll(feedbackReportColumns, "\n", " "), ",")
	for i, column := range columns {
		columns[i] = alias + "." + strings.TrimSpace(column)
	}
	return strings.Join(columns, ", ")
}

// GetFeedbackReport implements store.ReportReadStore.
func (s *Store) GetFeedbackReport(ctx context.Context, reportID string) (store.FeedbackReport, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetFeedbackReport")
	reports, err := queryFeedbackReports(ctx, s.boundary, `SELECT `+feedbackReportColumns+` FROM feedback_reports WHERE workspace_id=$1 AND id=$2`, workspace(ctx), reportID)
	if err != nil {
		return store.FeedbackReport{}, err
	}
	if len(reports) != 1 {
		return store.FeedbackReport{}, fmt.Errorf("%w: feedback report %s", store.ErrNotFound, reportID)
	}
	return reports[0], nil
}

// ReadFeedbackReports implements store.ReportReadStore: the records and
// their details in one REPEATABLE READ snapshot, as ListFeedbackReports
// reads them.
func (s *Store) ReadFeedbackReports(ctx context.Context, reportIDs []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadFeedbackReports")
	workspaceID := workspace(ctx)
	tx, err := s.beginWith(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, store.FeedbackReportDetails{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stored, err := queryFeedbackReports(ctx, tx, `SELECT `+feedbackReportColumns+` FROM feedback_reports WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspaceID, reportIDs)
	if err != nil {
		return nil, store.FeedbackReportDetails{}, err
	}
	readAt := store.FeedbackReadClock(ctx)
	byID := make(map[string]store.FeedbackReport, len(stored))
	for _, report := range stored {
		byID[report.ID] = report
	}
	reports := []store.FeedbackReport{}
	for _, id := range reportIDs {
		if report, ok := byID[id]; ok {
			reports = append(reports, report)
			delete(byID, id)
		}
	}
	details, err := readFeedbackReportDetailsTx(ctx, tx, workspaceID, reports)
	if err != nil {
		return nil, store.FeedbackReportDetails{}, err
	}
	details.ReadAt = readAt
	return reports, details, nil
}

// readFeedbackReportDetailsTx reads the links, notes, tasks, and crates of
// reports in the caller's transaction.
func readFeedbackReportDetailsTx(ctx context.Context, tx pgx.Tx, workspaceID string, reports []store.FeedbackReport) (store.FeedbackReportDetails, error) {
	details := store.NewFeedbackReportDetails()
	if len(reports) == 0 {
		return details, nil
	}
	ids := make([]string, len(reports))
	taskIDs, crateIDs, environmentIDs := []string{}, []string{}, []string{}
	replyLinkIDs := []string{}
	for i, report := range reports {
		ids[i] = report.ID
		if report.EnvironmentID != "" {
			environmentIDs = append(environmentIDs, report.EnvironmentID)
		}
		if linkID := report.ReplyLinkID(); linkID != "" {
			replyLinkIDs = append(replyLinkIDs, linkID)
		}
		details.Links[report.ID], details.Notes[report.ID] = []store.FeedbackReportLink{}, []store.FeedbackReportNote{}
		if report.FixTaskID != "" {
			taskIDs = append(taskIDs, report.FixTaskID)
		}
	}
	links, err := scanFeedbackReportLinkRows(ctx, tx, `SELECT id, report_id, task_id, crate_id, state, evidence::text, created_at, created_by, confirmed_by, confirmed_at, removed_by, removed_at
FROM feedback_report_links WHERE workspace_id=$1 AND report_id=ANY($2::text[]) ORDER BY report_id, id`, workspaceID, ids)
	if err != nil {
		return store.FeedbackReportDetails{}, err
	}
	for _, link := range links {
		details.Links[link.ReportID] = append(details.Links[link.ReportID], link)
		if link.TaskID != "" {
			taskIDs = append(taskIDs, link.TaskID)
		}
		if link.CrateID != "" {
			crateIDs = append(crateIDs, link.CrateID)
		}
	}
	rows, err := tx.Query(ctx, `SELECT report_id, detail::text FROM feedback_report_notes WHERE workspace_id=$1 AND report_id=ANY($2::text[]) ORDER BY report_id, id`, workspaceID, ids)
	if err != nil {
		return store.FeedbackReportDetails{}, err
	}
	for rows.Next() {
		var reportID, detail string
		if err := rows.Scan(&reportID, &detail); err != nil {
			rows.Close()
			return store.FeedbackReportDetails{}, err
		}
		note, err := store.ParseFeedbackReportNote([]byte(detail))
		if err != nil {
			rows.Close()
			return store.FeedbackReportDetails{}, err
		}
		details.Notes[reportID] = append(details.Notes[reportID], note)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return store.FeedbackReportDetails{}, err
	}
	if details.Tasks, details.Crates, err = queryFeedbackReportRefs(ctx, tx, workspaceID, taskIDs, crateIDs); err != nil {
		return store.FeedbackReportDetails{}, err
	}
	if details.Environments, err = queryFeedbackReportEnvironments(ctx, tx, workspaceID, environmentIDs); err != nil {
		return store.FeedbackReportDetails{}, err
	}
	if details.Replies, err = queryFeedbackReportReplies(ctx, tx, workspaceID, replyLinkIDs); err != nil {
		return store.FeedbackReportDetails{}, err
	}
	return details, nil
}

// queryFeedbackReportReplies reads, in the caller's transaction, the reply
// links that the given IDs name, revoked ones included, each with its crate
// and the crate's name. It reads no digest (component-feedback-reports
// invariants 35 and 36).
func queryFeedbackReportReplies(ctx context.Context, tx pgx.Tx, workspaceID string, linkIDs []string) (map[string]store.FeedbackReportReply, error) {
	replies := map[string]store.FeedbackReportReply{}
	if len(linkIDs) == 0 {
		return replies, nil
	}
	rows, err := tx.Query(ctx, `SELECT l.id, l.revoked_at IS NOT NULL, c.id, c.name FROM crate_reply_links l
JOIN crates c ON c.workspace_id=l.workspace_id AND c.id=l.crate_id
WHERE l.workspace_id=$1 AND l.id=ANY($2::text[])`, workspaceID, linkIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var reply store.FeedbackReportReply
		if err := rows.Scan(&reply.LinkID, &reply.Revoked, &reply.CrateID, &reply.CrateName); err != nil {
			return nil, err
		}
		replies[reply.LinkID] = reply
	}
	return replies, rows.Err()
}

// queryFeedbackReportEnvironments reads, in the caller's snapshot, the
// environments the given IDs name with the newest signal of each, and no
// other environment.
func queryFeedbackReportEnvironments(ctx context.Context, tx pgx.Tx, workspaceID string, environmentIDs []string) (map[string]store.FeedbackReportEnvironment, error) {
	environments := map[string]store.FeedbackReportEnvironment{}
	rows, err := tx.Query(ctx, `SELECT e.id, e.name, s.last_signal_at, s.next_signal_seconds, s.source, s.source_label, s.actor_id
FROM environments e LEFT JOIN feedback_signals s ON s.workspace_id=e.workspace_id AND s.environment_id=e.id
WHERE e.workspace_id=$1 AND e.id=ANY($2::text[])`, workspaceID, environmentIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref store.FeedbackReportEnvironment
		var at *time.Time
		var seconds *int
		var source, label, actor *string
		if err := rows.Scan(&ref.ID, &ref.Name, &at, &seconds, &source, &label, &actor); err != nil {
			return nil, err
		}
		if at != nil && seconds != nil && source != nil && label != nil && actor != nil {
			ref.Signal = &store.FeedbackSignalState{EnvironmentID: ref.ID, LastSignalAt: store.EnvironmentTime(*at), NextSignalSeconds: *seconds,
				Origin: store.FeedbackOrigin{Source: *source, Label: *label, Actor: *actor}}
		}
		environments[ref.ID] = ref
	}
	return environments, rows.Err()
}

// queryFeedbackReportRefs reads the tasks and crates the given IDs name,
// with the crate each task is a member of.
func queryFeedbackReportRefs(ctx context.Context, q environmentQuerier, workspaceID string, taskIDs, crateIDs []string) (map[string]store.FeedbackReportTaskRef, map[string]store.FeedbackReportCrateRef, error) {
	tasks := map[string]store.FeedbackReportTaskRef{}
	crates := map[string]store.FeedbackReportCrateRef{}
	if len(taskIDs) > 0 {
		rows, err := q.Query(ctx, `SELECT t.id, t.title, c.id, c.name FROM tasks t LEFT JOIN crates c ON c.workspace_id=t.workspace_id AND c.id=t.crate_id
WHERE t.workspace_id=$1 AND t.id=ANY($2::text[])`, workspaceID, taskIDs)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var ref store.FeedbackReportTaskRef
			var crateID, crateName *string
			if err := rows.Scan(&ref.ID, &ref.Title, &crateID, &crateName); err != nil {
				rows.Close()
				return nil, nil, err
			}
			if crateID != nil && crateName != nil {
				ref.CrateID, ref.CrateName = *crateID, *crateName
				crates[ref.CrateID] = store.FeedbackReportCrateRef{ID: ref.CrateID, Name: ref.CrateName}
			}
			tasks[ref.ID] = ref
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	if len(crateIDs) > 0 {
		rows, err := q.Query(ctx, `SELECT id, name FROM crates WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspaceID, crateIDs)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var ref store.FeedbackReportCrateRef
			if err := rows.Scan(&ref.ID, &ref.Name); err != nil {
				rows.Close()
				return nil, nil, err
			}
			crates[ref.ID] = ref
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	// An act's transaction reads these in two statements without a
	// snapshot, so a rename in between could give a crate two names. Each
	// task takes its crate's name from the crate map, and one answer holds
	// one name for each crate (component-feedback-reports v4 invariant 21).
	for id, ref := range tasks {
		if crate, ok := crates[ref.CrateID]; ok && ref.CrateID != "" {
			ref.CrateName = crate.Name
			tasks[id] = ref
		}
	}
	return tasks, crates, nil
}

// CountCrateOpenFeedbackReports implements store.ReportReadStore with the
// crate filter of the list, so the count and the list agree on what belongs
// to a crate (component-feedback-reports invariants 21 and 23).
func (s *Store) CountCrateOpenFeedbackReports(ctx context.Context, crateID string) (map[string]int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CountCrateOpenFeedbackReports")
	counts := map[string]int{}
	if crateID == "" {
		return counts, nil
	}
	// A reply message counts on no environment line
	// (component-feedback-reports invariant 36).
	rows, err := s.boundary.Query(ctx, `SELECT r.environment_id, count(*) FROM feedback_reports r WHERE r.workspace_id=$1 AND r.state='open' AND r.environment_id IS NOT NULL AND `+
		feedbackServedLink("(lc.id=$2 OR tc.id=$2)")+` GROUP BY r.environment_id`, workspace(ctx), crateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var environmentID string
		var count int
		if err := rows.Scan(&environmentID, &count); err != nil {
			return nil, err
		}
		counts[environmentID] = count
	}
	return counts, rows.Err()
}

// RecordFeedbackReportAct implements store.ReportReadStore. It takes the
// environment row lock that a report request takes first, then the report
// row lock that the linking work takes, so an act, a report entry of the
// environment, and the end of linking run one at a time, and no two writers
// wait on each other in a cycle (component-feedback-reports invariants 6, 15,
// and 17).
func (s *Store) RecordFeedbackReportAct(ctx context.Context, act store.FeedbackReportAct) (store.FeedbackReportActResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordFeedbackReportAct")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.FeedbackReportActResult{}, err
	}
	act, err = store.PrepareFeedbackReportAct(ctx, s, act)
	if err != nil {
		return store.FeedbackReportActResult{}, err
	}
	workspaceID := workspace(ctx)
	result := store.FeedbackReportActResult{}
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		result = store.FeedbackReportActResult{}
		var environmentID *string
		err := tx.QueryRow(ctx, `SELECT environment_id FROM feedback_reports WHERE workspace_id=$1 AND id=$2`, workspaceID, act.ReportID).Scan(&environmentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: feedback report %s", store.ErrNotFound, act.ReportID)
		}
		if err != nil {
			return err
		}
		// A report keeps its environment, so the lock taken here is the one
		// its report entries take. A reply message has no environment and no
		// report entries, so its act locks the report row alone
		// (component-persistence; component-feedback-reports invariant 36).
		if environmentID != nil {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM environments WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, workspaceID, *environmentID); err != nil {
				return err
			}
		}
		report, err := lockFeedbackReport(ctx, tx, workspaceID, act.ReportID)
		if err != nil {
			return err
		}
		stored, err := queryFeedbackReportLinks(ctx, tx, workspaceID, report.ID)
		if err != nil {
			return err
		}
		targets := store.FeedbackReportActTargets{Tasks: map[string]store.FeedbackReportActTask{}, Crates: map[string]bool{}}
		if ids := act.TaskIDs(); len(ids) > 0 {
			rows, err := tx.Query(ctx, `SELECT id, state FROM tasks WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspaceID, ids)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id, state string
				if err := rows.Scan(&id, &state); err != nil {
					rows.Close()
					return err
				}
				targets.Tasks[id] = store.FeedbackReportActTask{Exists: true, Merged: core.TaskState(state) == core.TaskMerged}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		if act.CrateID != "" {
			var held bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crates WHERE workspace_id=$1 AND id=$2)`, workspaceID, act.CrateID).Scan(&held); err != nil {
				return err
			}
			targets.Crates[act.CrateID] = held
		}
		if act.Kind == store.FeedbackReportActFixTask && report.AutoFix.Occurrence > 0 {
			rows := &autoFixRows{s: s, ctx: ctx, tx: tx, q: q, workspace: workspaceID, report: report}
			if targets.AutoFixTaskID, err = store.ActiveAutoFixTask(rows); err != nil {
				return err
			}
		}
		write, err := store.PlanFeedbackReportAct(report, stored, act, targets, actor)
		if err != nil {
			return err
		}
		if write.Changed {
			for _, link := range write.NewLinks {
				if _, err := tx.Exec(ctx, `INSERT INTO feedback_report_links (workspace_id, id, report_id, task_id, crate_id, state, evidence, created_at, created_by, confirmed_by, confirmed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7::text::jsonb, $8, $9, $10, $11)`,
					workspaceID, link.ID, link.ReportID, feedbackOptionalText(link.TaskID), feedbackOptionalText(link.CrateID), link.State, store.FeedbackReportEvidenceJSON(link.Evidence),
					link.CreatedAt, link.CreatedBy, feedbackOptionalText(link.ConfirmedBy), link.ConfirmedAt); err != nil {
					return err
				}
			}
			for _, link := range write.UpdatedLinks {
				var confirmedBy, removedBy *string
				if link.ConfirmedAt != nil {
					confirmedBy = &link.ConfirmedBy
				}
				if link.RemovedAt != nil {
					removedBy = &link.RemovedBy
				}
				tag, err := tx.Exec(ctx, `UPDATE feedback_report_links SET state=$3, confirmed_by=$4, confirmed_at=$5, removed_by=$6, removed_at=$7 WHERE workspace_id=$1 AND id=$2`,
					workspaceID, link.ID, link.State, confirmedBy, link.ConfirmedAt, removedBy, link.RemovedAt)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return fmt.Errorf("update link %s: %d rows changed", link.ID, tag.RowsAffected())
				}
			}
			r := write.Report
			var closedBy, closeReason, reopenSource, reopenLabel, reopenActor, fixTaskID, fixTaskSetBy *string
			if r.ClosedAt != nil {
				closedBy, closeReason = &r.ClosedBy, &r.CloseReason
			}
			if r.ReopenedAt != nil && r.ReopenOrigin != nil {
				reopenSource, reopenLabel, reopenActor = &r.ReopenOrigin.Source, &r.ReopenOrigin.Label, &r.ReopenOrigin.Actor
			}
			if r.FixTaskSetAt != nil {
				fixTaskID, fixTaskSetBy = &r.FixTaskID, &r.FixTaskSetBy
			}
			tag, err := tx.Exec(ctx, `UPDATE feedback_reports SET state=$3, in_inbox=$4, closed_at=$5, closed_by=$6, close_reason=$7,
reopened_at=$8, reopen_source=$9, reopen_source_label=$10, reopen_actor_id=$11, fix_task_id=$12, fix_task_set_by=$13, fix_task_set_at=$14
WHERE workspace_id=$1 AND id=$2`,
				workspaceID, r.ID, r.State, r.InInbox, r.ClosedAt, closedBy, closeReason, r.ReopenedAt, reopenSource, reopenLabel, reopenActor, fixTaskID, fixTaskSetBy, r.FixTaskSetAt)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return fmt.Errorf("update feedback report %s: %d rows changed", r.ID, tag.RowsAffected())
			}
			// Another fix task discards the fix check's answers and the
			// return (component-feedback-reports invariants 31 and 32).
			if write.ResetFixCheck {
				if _, err := tx.Exec(ctx, `UPDATE feedback_reports SET fix_check_answers=NULL, came_back_at=NULL WHERE workspace_id=$1 AND id=$2`, workspaceID, r.ID); err != nil {
					return err
				}
			}
			if r.AutoFix.Occurrence > 0 {
				if err := writeFeedbackAutoFix(ctx, tx, workspaceID, r); err != nil {
					return err
				}
			}
			if write.ResetAutoFix {
				if _, err := tx.Exec(ctx, `UPDATE feedback_report_auto_fix_attempts SET outcome=$3, settled_at=$4 WHERE workspace_id=$1 AND report_id=$2 AND outcome=''`, workspaceID, r.ID, store.AutoFixAttemptSuperseded, r.FixTaskSetAt); err != nil {
					return err
				}
			}
			if err := insertWorkspaceEvent(ctx, q, write.Event); err != nil {
				return err
			}
			result.Changed = true
		}
		// The answer is read in the same transaction, before it commits, so
		// no read after the commit can fail the act.
		result.Report, result.Details, err = readFeedbackReportActAnswer(ctx, tx, workspaceID, act.ReportID)
		return err
	})
	if err != nil {
		return store.FeedbackReportActResult{}, err
	}
	return result, nil
}

// scanFeedbackReportLinkRows reads link rows in the column order of
// queryFeedbackReportLinks.
func scanFeedbackReportLinkRows(ctx context.Context, q environmentQuerier, sql string, args ...any) ([]store.FeedbackReportLink, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return collectPostgresFeedbackReportLinks(rows)
}

func feedbackOptionalText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// readFeedbackReportActAnswer reads, in the act's transaction, the report as
// it stands after the act with its details and the read clock. A report
// whose environment the workspace does not hold refuses the act, which then
// rolls back with nothing written.
func readFeedbackReportActAnswer(ctx context.Context, tx pgx.Tx, workspaceID, reportID string) (store.FeedbackReport, store.FeedbackReportDetails, error) {
	reports, err := queryFeedbackReports(ctx, tx, `SELECT `+feedbackReportColumns+` FROM feedback_reports WHERE workspace_id=$1 AND id=$2`, workspaceID, reportID)
	if err != nil {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, err
	}
	if len(reports) != 1 {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, fmt.Errorf("%w: feedback report %s", store.ErrNotFound, reportID)
	}
	details, err := readFeedbackReportDetailsTx(ctx, tx, workspaceID, reports)
	if err != nil {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, err
	}
	if err := store.CheckFeedbackReportActAnswer(reports[0], details); err != nil {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, err
	}
	details.ReadAt = store.FeedbackReadClock(ctx)
	return reports[0], details, nil
}

// ReadFixTaskFeedbackReports implements store.ReportStore in one REPEATABLE
// READ, read-only snapshot: the reports whose fix task is taskID through
// feedback_reports_fix_task_idx, ordered by ID with LIMIT, their links, the
// tasks and crates the links name, and the names of their environments. It
// reads no count, note, or signal (component-feedback-reports invariant 34;
// feature-production-feedback-fixes FX-4).
func (s *Store) ReadFixTaskFeedbackReports(ctx context.Context, taskID string) (store.FixTaskFeedbackReports, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadFixTaskFeedbackReports")
	if taskID == "" {
		return store.FixTaskFeedbackReports{}, fmt.Errorf("a fix task report read needs a task ID")
	}
	workspaceID := workspace(ctx)
	tx, err := s.beginWith(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return store.FixTaskFeedbackReports{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result := store.NewFixTaskFeedbackReports()
	rows, err := tx.Query(ctx, `SELECT id, environment_id, kind, summary, service, occurrence_count, first_seen, last_seen, state, fix_task_id, source, message_type
FROM feedback_reports WHERE workspace_id=$1 AND fix_task_id=$2 ORDER BY id LIMIT $3`, workspaceID, taskID, store.MaxFixTaskFeedbackReportsRead)
	if err != nil {
		return store.FixTaskFeedbackReports{}, err
	}
	for rows.Next() {
		var report store.FeedbackReport
		var environmentID, messageType *string
		if err := rows.Scan(&report.ID, &environmentID, &report.Kind, &report.Summary, &report.Service, &report.Count,
			&report.FirstSeen, &report.LastSeen, &report.State, &report.FixTaskID, &report.Origin.Source, &messageType); err != nil {
			rows.Close()
			return store.FixTaskFeedbackReports{}, err
		}
		if environmentID != nil {
			report.EnvironmentID = *environmentID
		}
		if messageType != nil {
			report.MessageType = *messageType
		}
		report.FirstSeen, report.LastSeen = store.EnvironmentTime(report.FirstSeen), store.EnvironmentTime(report.LastSeen)
		result.Reports = append(result.Reports, report)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return store.FixTaskFeedbackReports{}, err
	}
	if len(result.Reports) == 0 {
		return result, nil
	}
	ids, environmentIDs := make([]string, len(result.Reports)), []string{}
	for i, report := range result.Reports {
		ids[i] = report.ID
		// A reply message has no environment to look up
		// (component-feedback-reports invariant 34).
		if report.EnvironmentID != "" {
			environmentIDs = append(environmentIDs, report.EnvironmentID)
		}
	}
	links, err := scanFeedbackReportLinkRows(ctx, tx, `SELECT id, report_id, task_id, crate_id, state, evidence::text, created_at, created_by, confirmed_by, confirmed_at, removed_by, removed_at
FROM feedback_report_links WHERE workspace_id=$1 AND report_id=ANY($2::text[]) AND state IN ('possible', 'confirmed') ORDER BY report_id, id`, workspaceID, ids)
	if err != nil {
		return store.FixTaskFeedbackReports{}, err
	}
	stored := map[string][]store.FeedbackReportLink{}
	taskIDs, crateIDs := []string{}, []string{}
	for _, link := range links {
		stored[link.ReportID] = append(stored[link.ReportID], link)
		if link.TaskID != "" {
			taskIDs = append(taskIDs, link.TaskID)
		}
		if link.CrateID != "" {
			crateIDs = append(crateIDs, link.CrateID)
		}
	}
	if result.Tasks, result.Crates, err = queryFeedbackReportRefs(ctx, tx, workspaceID, taskIDs, crateIDs); err != nil {
		return store.FixTaskFeedbackReports{}, err
	}
	environments, err := tx.Query(ctx, `SELECT id, name FROM environments WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspaceID, environmentIDs)
	if err != nil {
		return store.FixTaskFeedbackReports{}, err
	}
	for environments.Next() {
		var id, name string
		if err := environments.Scan(&id, &name); err != nil {
			environments.Close()
			return store.FixTaskFeedbackReports{}, err
		}
		result.EnvironmentNames[id] = name
	}
	environments.Close()
	if err := environments.Err(); err != nil {
		return store.FixTaskFeedbackReports{}, err
	}
	if err := store.FinishFixTaskFeedbackReports(&result, stored); err != nil {
		return store.FixTaskFeedbackReports{}, err
	}
	return result, nil
}
