package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.NextActionInputStore = (*Store)(nil)

// taskMapColumns is db.Task's column set with the body replaced by an empty
// string, so the map read never transfers task bodies (req-board-map AC-3.1).
const taskMapColumns = `t.supersedes, t.superseded_by, t.intake_operator_direction, t.id, t.workspace_id,
	t.source, t.title, ''::text AS body, t.class, t.escalation_level, t.repo_name, t.base_branch, t.branch,
	t.state, t.parent_task_id, t.created_at, t.updated_at, t.next_stage, t.recovery_stage, t.intake_key,
	t.mode, t.spec_approval, t.merge_approval, t.policy_version, t.setup_name, t.setup_contract, t.hold,
	t.reviewed_head_sha, t.approved_head_sha, t.approval_stale, t.refresh_baseline_sha, t.refresh_head_sha,
	t.refresh_review_scope, t.origin_spec_version, t.origin_sub_id, t.assignee_user_id, t.gate_kind, t.check_status_deadline, t.check_status_deadline_head, t.plan_state, t.crate_id, t.assignee_companion_id,
	t.polish_pending, t.polish_fast_close_active, t.polish_fallback_delta, t.polish_baseline_sha, t.polish_head_sha, t.polish_round, t.polish_cited_paths`

// taskMapSelectionSQL reads the map's task rows. The selected keys are a
// distinct union: every open workspace task, because the next-action
// dependency view needs dependents outside the repository selection; the
// finished tasks of the selection that selected open tasks depend on; and, for
// a read with finished tasks, taskMapNewestSQL. The union itself has no limit.
const taskMapSelectionSQL = `SELECT ` + taskMapColumns + `
FROM (
	SELECT task.id FROM tasks task
	WHERE task.workspace_id=$1 AND task.state NOT IN ('merged','closed')
	UNION
	SELECT target.id
	FROM tasks source
	JOIN task_dependencies edge ON edge.workspace_id=source.workspace_id AND edge.task_id=source.id
	JOIN tasks target ON target.workspace_id=edge.workspace_id AND target.id=edge.depends_on_task_id
	WHERE source.workspace_id=$1 AND source.state NOT IN ('merged','closed')
	  AND (cardinality($2::text[])=0 OR source.repo_name=ANY($2::text[]))
	  AND target.state IN ('merged','closed')
	  AND (cardinality($2::text[])=0 OR target.repo_name=ANY($2::text[]))`

// taskMapNewestSQL adds the newest finished tasks of the repository selection.
// It filters before it ranks, so the limit counts tasks of the selection only.
const taskMapNewestSQL = `
	UNION
	SELECT newest.id FROM (
		SELECT task.id FROM tasks task
		WHERE task.workspace_id=$1 AND task.state IN ('merged','closed')
		  AND (cardinality($2::text[])=0 OR task.repo_name=ANY($2::text[]))
		ORDER BY task.updated_at DESC, task.id COLLATE "C" ASC
		LIMIT $3
	) newest`

const taskMapSelectedRowsSQL = `
) selected
JOIN tasks t ON t.workspace_id=$1 AND t.id=selected.id
ORDER BY t.id`

// taskMapFinishedCountSQL counts every finished task of the repository
// selection.
const taskMapFinishedCountSQL = `SELECT COUNT(*) FROM tasks
WHERE workspace_id=$1 AND state IN ('merged','closed')
  AND (cardinality($2::text[])=0 OR repo_name=ANY($2::text[]))`

// ListTaskMap reads the workspace task map in five set-based queries: the
// selected task rows, their assignees, their dependency edges with the
// targets' heads, the workspace's requirement counts, and the returned nodes'
// requirements. A read with finished tasks adds a sixth, the count of finished
// tasks in the repository selection (component-persistence). No loaded task
// skips the assignees and edges, and no node skips its requirements.
func (s *Store) ListTaskMap(ctx context.Context, query store.TaskMapQuery) (store.TaskMap, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskMap")
	workspaceID := workspace(ctx)
	repositories := emptyIfNil(query.Repositories)
	statement, args := taskMapSelectionSQL, []any{workspaceID, repositories}
	if query.IncludeFinished {
		statement, args = statement+taskMapNewestSQL, append(args, store.DefaultHistoryPageLimit)
	}
	rows, err := s.boundary.Query(ctx, statement+taskMapSelectedRowsSQL, args...)
	if err != nil {
		return store.TaskMap{}, err
	}
	persisted, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Task])
	if err != nil {
		return store.TaskMap{}, err
	}
	loaded := make([]core.Task, len(persisted))
	ids := make([]string, len(persisted))
	for i := range persisted {
		loaded[i] = taskFromDB(persisted[i])
		ids[i] = loaded[i].ID
	}
	var edges map[string][]string
	var targets map[string]store.TaskHead
	if len(ids) > 0 {
		if err = s.hydrateTaskAssignees(ctx, loaded); err != nil {
			return store.TaskMap{}, err
		}
		edgeRows, queryErr := s.boundary.Query(ctx, taskMapEdgesSQL, workspaceID, ids)
		if edges, targets, err = readTaskMapEdges(edgeRows, queryErr); err != nil {
			return store.TaskMap{}, err
		}
	}
	requirements, err := s.listTaskMapRequirements(ctx, workspaceID)
	if err != nil {
		return store.TaskMap{}, err
	}
	served, err := s.listTaskMapReferences(ctx, workspaceID, store.TaskMapNodeIDs(query, loaded))
	if err != nil {
		return store.TaskMap{}, err
	}
	result, err := store.AssembleTaskMap(query, loaded, edges, targets, served, requirements)
	if err != nil || !query.IncludeFinished {
		return result, err
	}
	var finished int
	if err = s.boundary.QueryRow(ctx, taskMapFinishedCountSQL, workspaceID, repositories).Scan(&finished); err != nil {
		return store.TaskMap{}, err
	}
	return store.CountTaskMapFinished(result, finished), nil
}

// taskMapEdgeRows is the part of a result set the edge read uses.
type taskMapEdgeRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}

// taskMapEdgesSQL reads each edge with its target's head. The join matches
// the workspace and the task ID together, so a task of another workspace is
// never a target. An edge without a target keeps its row with an empty head,
// and store.AssembleTaskMap decides whether the read can stand without it.
const taskMapEdgesSQL = `SELECT edge.task_id, edge.depends_on_task_id, target.id, target.title, target.state
FROM task_dependencies edge
LEFT JOIN tasks target ON target.workspace_id=edge.workspace_id AND target.id=edge.depends_on_task_id
WHERE edge.workspace_id=$1 AND edge.task_id=ANY($2::text[])
ORDER BY edge.task_id, edge.depends_on_task_id`

// readTaskMapEdges folds the edge query's result into each task's dependency
// IDs and the heads of the dependencies found. Any error returns neither.
func readTaskMapEdges(rows taskMapEdgeRows, queryErr error) (map[string][]string, map[string]store.TaskHead, error) {
	if queryErr != nil {
		return nil, nil, queryErr
	}
	defer rows.Close()
	edges, targets := map[string][]string{}, map[string]store.TaskHead{}
	for rows.Next() {
		var taskID, dependencyID string
		var targetID, title, state *string
		if err := rows.Scan(&taskID, &dependencyID, &targetID, &title, &state); err != nil {
			return nil, nil, fmt.Errorf("scan task map edge: %w", err)
		}
		edges[taskID] = append(edges[taskID], dependencyID)
		if targetID != nil && title != nil && state != nil {
			targets[*targetID] = store.TaskHead{ID: *targetID, Title: *title, State: core.TaskState(*state)}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return edges, targets, nil
}

// taskMapAttachmentsSQL selects the active task and requirement pairs: the
// latest requirement add/remove event per pair in (at, id) order, the order
// store.ActiveTaskContextReferences folds, kept when it is an add and the
// requirement has a confirmed version, the documents
// store.TaskContextFromEvents resolves. A task-context proposal writes no add
// event until it is confirmed, so a pending proposal is not an attachment.
// tasks narrows the ranked events to some tasks, or is empty.
func taskMapAttachmentsSQL(tasks string) string {
	return `SELECT latest.task_id, latest.state, r.id AS requirement_id, r.title AS requirement_title
FROM (
	SELECT DISTINCT ON (e.task_id, e.payload_json->>'id')
		e.task_id, t.state, e.payload_json->>'id' AS requirement_id, e.kind
	FROM tasks t
	JOIN events e ON e.workspace_id=t.workspace_id AND e.task_id=t.id
	WHERE t.workspace_id=$1` + tasks + `
	  AND e.kind IN ('task.context_requirement_added','task.context_requirement_removed')
	ORDER BY e.task_id, e.payload_json->>'id', e.at DESC, e.id DESC
) latest
JOIN requirements r ON r.workspace_id=$1 AND r.id=latest.requirement_id AND COALESCE(r.current_version,0)>0
WHERE latest.kind='task.context_requirement_added'`
}

// taskMapRequirementsSQL counts the active pairs of the whole workspace per
// requirement. A closed task adds to neither count and keeps its requirement
// listed.
var taskMapRequirementsSQL = `SELECT active.requirement_id, active.requirement_title,
	COUNT(*) FILTER (WHERE active.state NOT IN ('merged','closed')),
	COUNT(*) FILTER (WHERE active.state='merged')
FROM (` + taskMapAttachmentsSQL("") + `) active
GROUP BY active.requirement_id, active.requirement_title`

// taskMapReferencesSQL reads the active pairs of the named tasks.
var taskMapReferencesSQL = `SELECT active.task_id, active.requirement_id, active.requirement_title
FROM (` + taskMapAttachmentsSQL(" AND t.id=ANY($2::text[])") + `) active`

// listTaskMapRequirements reads the workspace's served-requirement counts.
func (s *Store) listTaskMapRequirements(ctx context.Context, workspaceID string) ([]store.TaskMapRequirement, error) {
	rows, err := s.boundary.Query(ctx, taskMapRequirementsSQL, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.TaskMapRequirement
	for rows.Next() {
		var requirement store.TaskMapRequirement
		if err = rows.Scan(&requirement.ID, &requirement.Title, &requirement.OpenTaskCount, &requirement.MergedTaskCount); err != nil {
			return nil, err
		}
		out = append(out, requirement)
	}
	return out, rows.Err()
}

// listTaskMapReferences reads the requirements the named tasks serve.
func (s *Store) listTaskMapReferences(ctx context.Context, workspaceID string, taskIDs []string) (map[string][]store.TaskMapRequirementRef, error) {
	if len(taskIDs) == 0 {
		return nil, nil
	}
	rows, err := s.boundary.Query(ctx, taskMapReferencesSQL, workspaceID, taskIDs)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "listTaskMapReferences", "references", rows)
	defer rows.Close()
	var attachments []store.TaskMapAttachment
	for rows.Next() {
		var attachment store.TaskMapAttachment
		if err = rows.Scan(&attachment.TaskID, &attachment.RequirementID, &attachment.RequirementTitle); err != nil {
			return nil, err
		}
		attachments = append(attachments, attachment)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return store.TaskMapReferences(attachments), nil
}

func (s *Store) ListClaimEventsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListClaimEventsForTasks")
	out := map[string][]core.Event{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	events, err := s.queries.ListClaimEventsForTasks(ctx, workspace(ctx), taskIDs)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		converted := eventFromDB(event)
		out[converted.TaskID] = append(out[converted.TaskID], converted)
	}
	return out, nil
}

// ListNextActionEvents reads only the assembler's event kinds for the
// requested tasks in one query, in the (at, id) order ListEvents returns.
func (s *Store) ListNextActionEvents(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListNextActionEvents")
	out := map[string][]core.Event{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = ANY($3::text[])
ORDER BY e.task_id, e.at, e.id`, workspace(ctx), taskIDs, store.NextActionEventKinds)
	if err != nil {
		return nil, err
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Event])
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		converted := eventFromDB(event)
		out[converted.TaskID] = append(out[converted.TaskID], converted)
	}
	return out, nil
}

// pgBatchRowsHook replaces one named row set of a batch read, and
// pgBatchRowsHookKey carries it in the context of one call.
type pgBatchRowsHook func(read, set string, rows pgx.Rows) pgx.Rows

type pgBatchRowsHookKey struct{}

// pgBatchFailureRows returns rows unchanged unless the call's context carries
// a hook. Only tests set one: a real database cannot be told to fail after a
// chosen row, so the hook is how a test shows that a batch read returns
// nothing with a late error. It reads no row itself.
func pgBatchFailureRows(ctx context.Context, read, set string, rows pgx.Rows) pgx.Rows {
	if hook, ok := ctx.Value(pgBatchRowsHookKey{}).(pgBatchRowsHook); ok {
		return hook(read, set, rows)
	}
	return rows
}

// ListLatestSpecVersionNumbers reads each requested task's latest plan
// version in one query, the version GetLatestSpecVersion returns.
func (s *Store) ListLatestSpecVersionNumbers(ctx context.Context, taskIDs []string) (map[string]int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListLatestSpecVersionNumbers")
	out := map[string]int{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT s.task_id, max(s.version)::int
FROM task_specs s
JOIN tasks t ON t.id = s.task_id
WHERE t.workspace_id = $1 AND s.task_id = ANY($2::text[])
GROUP BY s.task_id`, workspace(ctx), taskIDs)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListLatestSpecVersionNumbers", "specs", rows)
	defer rows.Close()
	for rows.Next() {
		var taskID string
		var version int
		if err = rows.Scan(&taskID, &version); err != nil {
			return nil, err
		}
		out[taskID] = version
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListTaskHeads reads the requested tasks' identity, title, and state in one
// query.
func (s *Store) ListTaskHeads(ctx context.Context, taskIDs []string) (map[string]store.TaskHead, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskHeads")
	out := map[string]store.TaskHead{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT id, title, state FROM tasks WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspace(ctx), taskIDs)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListTaskHeads", "tasks", rows)
	defer rows.Close()
	for rows.Next() {
		var head store.TaskHead
		var state string
		if err = rows.Scan(&head.ID, &head.Title, &state); err != nil {
			return nil, fmt.Errorf("scan task head: %w", err)
		}
		head.State = core.TaskState(state)
		out[head.ID] = head
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// positiveInt64SQL accepts a JSON number token that Go decodes into a
// positive int: digits alone, without fraction or exponent, at most
// 9223372036854775807.
func positiveInt64SQL(text string) string {
	return `(` + text + ` ~ '^[1-9][0-9]*$' AND (length(` + text + `) < 19 OR (length(` + text + `) = 19 AND ` + text + ` COLLATE "C" <= '9223372036854775807')))`
}

// int64SQL accepts a JSON number token that Go decodes into an int.
func int64SQL(text string) string {
	return `((` + text + ` ~ '^[0-9]+$' AND (length(` + text + `) < 19 OR (length(` + text + `) = 19 AND ` + text + ` COLLATE "C" <= '9223372036854775807')))` +
		` OR (` + text + ` ~ '^-[0-9]+$' AND (length(` + text + `) < 20 OR (length(` + text + `) = 20 AND ` + text + ` COLLATE "C" <= '-9223372036854775808'))))`
}

// retryTimePattern is the shape time.Time's JSON decoder accepts in Go 1.24,
// whose RFC 3339 parse falls back to the lenient time.Parse: a quoted
// four-digit year, two-digit month and day, a one- or two-digit hour, two-digit
// minute and second, an optional '.' or ',' fraction, and Z or a +hh:mm or
// -hh:mm offset. retryAcceptedSQL adds the decoder's range checks.
const retryTimePattern = `^"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{1,2}:[0-9]{2}:[0-9]{2}([.,][0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})"$`

// retryAcceptedSQL reports whether the JSON text raw of a failure's
// next_retry_at decodes: missing, null, or a string of retryTimePattern whose
// month is 1-12, day 1 to the month's length (Gregorian leap years), hour
// below 24, minute and second below 60, and offset hour and minute at most 24
// and 60. hp is the hour's digit count.
const retryAcceptedSQL = `(raw IS NULL OR raw = 'null' OR (CASE WHEN hp IS NULL THEN false ELSE
	substr(raw, 7, 2)::int BETWEEN 1 AND 12
	AND substr(raw, 10, 2)::int BETWEEN 1 AND (CASE substr(raw, 7, 2)::int
		WHEN 2 THEN CASE WHEN substr(raw, 2, 4)::int % 4 = 0 AND (substr(raw, 2, 4)::int % 100 <> 0 OR substr(raw, 2, 4)::int % 400 = 0) THEN 29 ELSE 28 END
		WHEN 4 THEN 30 WHEN 6 THEN 30 WHEN 9 THEN 30 WHEN 11 THEN 30 ELSE 31 END)
	AND substr(raw, 13, hp)::int < 24
	AND substr(raw, 14 + hp, 2)::int < 60
	AND substr(raw, 17 + hp, 2)::int < 60
	AND (right(raw, 2) = 'Z"' OR (substr(raw, length(raw) - 5, 2)::int <= 24 AND substr(raw, length(raw) - 2, 2)::int <= 60))
END))`

// retryNormalizedSQL keeps at most nine fraction digits of an accepted retry
// time, so the transferred value is at most 37 bytes.
const retryNormalizedSQL = `left(raw, 18 + hp) || left(substr(raw, 19 + hp, length(raw) - 18 - hp - CASE WHEN right(raw, 2) = 'Z"' THEN 2 ELSE 7 END), 10) || CASE WHEN right(raw, 2) = 'Z"' THEN 'Z"' ELSE right(raw, 7) END`

// mergeConflictSummarySQL computes store.MergeConflictHistory per task in
// SQL: one fixed-size summary row for a decodable latest merge.blocked (clear
// and exhaustion flags, the accepted-failure count, and the normalized retry
// time of the last effective step) and one row per task order a same-heads
// dispatch named inside an open episode.
var mergeConflictSummarySQL = `WITH m AS (
	SELECT e.task_id, e.kind, e.payload_json AS p,
		row_number() OVER (PARTITION BY e.task_id ORDER BY e.at, e.id) AS rn,
		(jsonb_typeof(e.payload_json) IN ('object','null')
			AND COALESCE(jsonb_typeof(e.payload_json->'approved_head'),'null') IN ('string','null')
			AND COALESCE(jsonb_typeof(e.payload_json->'new_head'),'null') IN ('string','null')) AS decodes,
		COALESCE(e.payload_json->>'approved_head','') AS approved_head,
		COALESCE(e.payload_json->>'new_head','') AS new_head
	FROM events e
	JOIN tasks t ON t.id = e.task_id
	WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = ANY($3::text[])
), r AS (
	SELECT m.*, max(CASE WHEN kind IN ('merge.blocked','merge.conflict_cleared') THEN rn END)
		OVER (PARTITION BY task_id ORDER BY rn ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS reset_rn
	FROM m
), l AS (
	SELECT DISTINCT ON (task_id) task_id, rn, decodes, approved_head, new_head
	FROM m WHERE kind = 'merge.blocked' ORDER BY task_id, rn DESC
), cleared AS (
	SELECT task_id, max(rn) AS rn FROM m WHERE kind = 'merge.conflict_cleared' GROUP BY task_id
), s AS (
	SELECT l.task_id, l.rn, l.approved_head, l.new_head, COALESCE(cleared.rn > l.rn, false) AS cleared
	FROM l LEFT JOIN cleared ON cleared.task_id = l.task_id
	WHERE l.decodes
), same AS (
	SELECT s.task_id, s.cleared, x.kind, x.rn, x.p, x.reset_rn, s.rn AS latest_rn
	FROM s JOIN r x ON x.task_id = s.task_id AND x.decodes AND x.approved_head = s.approved_head AND x.new_head = s.new_head
), exhausted AS (
	SELECT DISTINCT task_id FROM same WHERE kind = 'merge.conflict_dispatch_exhausted' AND rn > latest_rn
), steps AS (
	SELECT task_id, rn, kind, raw, CASE WHEN raw ~ '` + retryTimePattern + `' THEN strpos(substr(raw, 13), ':') - 1 END AS hp
	FROM (
		SELECT task_id, rn, kind, CASE WHEN kind = 'merge.conflict_dispatch_failed' THEN (p->'next_retry_at')::text END AS raw
		FROM same
		WHERE NOT cleared AND rn > latest_rn AND kind IN ('merge.conflict_fix_dispatched','merge.conflict_dispatch_failed')
	) episode
), effective AS (
	SELECT task_id, rn, kind, raw, hp FROM steps
	WHERE kind = 'merge.conflict_fix_dispatched' OR ` + retryAcceptedSQL + `
), failures AS (
	SELECT task_id, count(*) AS n FROM effective WHERE kind = 'merge.conflict_dispatch_failed' GROUP BY task_id
), last AS (
	SELECT DISTINCT ON (task_id) task_id,
		CASE WHEN kind = 'merge.conflict_dispatch_failed' AND hp IS NOT NULL THEN ` + retryNormalizedSQL + ` END AS retry
	FROM effective ORDER BY task_id, rn DESC
)
SELECT 0 AS row_kind, s.task_id, s.cleared, (NOT s.cleared AND exhausted.task_id IS NOT NULL) AS exhausted,
	COALESCE(failures.n, 0)::bigint AS failures,
	last.retry,
	'' AS value
FROM s
LEFT JOIN exhausted ON exhausted.task_id = s.task_id
LEFT JOIN failures ON failures.task_id = s.task_id
LEFT JOIN last ON last.task_id = s.task_id
UNION ALL
SELECT DISTINCT 2, x.task_id, false, false, 0::bigint, NULL::text, x.p->>'work_order_id'
FROM same x
JOIN same b ON b.task_id = x.task_id AND b.rn = x.reset_rn AND b.kind = 'merge.blocked'
JOIN work_orders wo ON wo.workspace_id = $1 AND wo.task_id = x.task_id AND wo.id = x.p->>'work_order_id'
WHERE x.kind = 'merge.conflict_fix_dispatched' AND jsonb_typeof(x.p->'work_order_id') = 'string'`

// latestHistorySQL selects, per task and kind, the latest row each
// park-command, pull-request, and bounce fold accepts, and transfers only a
// typed value: the command's first 64 characters, the number's digits, or the
// window's digits when the fold accepts it and 0 otherwise. Its second branch
// selects the latest gate-source event per task under GateSourceHistoryKind
// and transfers the first 64 characters of its string source, or an empty
// value when it records none.
//
// The first branch names its three kinds in an outer predicate before any
// JSON test. No other kind can satisfy that branch, so the predicate changes
// no row, and it lets PostgreSQL seek the (task_id, kind, at, id) index of
// migration 097 instead of reading every event of the listed tasks
// (component-persistence). The planner still chooses the plan.
var latestHistorySQL = `(SELECT DISTINCT ON (e.task_id, e.kind) e.task_id, e.kind,
	CASE
		WHEN e.kind = 'task.state_changed' THEN left(e.payload_json->>'command', 64)
		WHEN e.kind = 'pull_request.opened' THEN (e.payload_json->'number')::text
		WHEN jsonb_typeof(e.payload_json) IN ('object','null') AND ` + positiveInt64SQL(`(e.payload_json->'window')::text`) + ` THEN (e.payload_json->'window')::text
		ELSE '0'
	END AS value
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[])
	AND e.kind IN ('task.state_changed', 'pull_request.opened', 'pipeline.bounce_limit') AND (
	(e.kind = 'task.state_changed' AND jsonb_typeof(e.payload_json->'command') = 'string' AND e.payload_json->>'command' <> '')
	OR (e.kind = 'pull_request.opened' AND ` + positiveInt64SQL(`(e.payload_json->'number')::text`) + `)
	OR e.kind = 'pipeline.bounce_limit')
ORDER BY e.task_id, e.kind, e.at DESC, e.id DESC)
UNION ALL
(SELECT DISTINCT ON (e.task_id) e.task_id, $3::text AS kind,
	CASE
		WHEN jsonb_typeof(e.payload_json) = 'object' AND jsonb_typeof(e.payload_json->'source') = 'string' THEN left(e.payload_json->>'source', 64)
		ELSE ''
	END AS value
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = ANY($4::text[])
ORDER BY e.task_id, e.at DESC, e.id DESC)
UNION ALL
(SELECT DISTINCT ON (e.task_id) e.task_id, 'pipeline.bounce_limit.feedback'::text AS kind,
	CASE
		WHEN jsonb_typeof(e.payload_json) = 'object' AND jsonb_typeof(e.payload_json->'feedback') = 'string' THEN left(e.payload_json->>'feedback', 512)
		ELSE ''
	END AS value
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = 'pipeline.bounce_limit'
ORDER BY e.task_id, e.at DESC, e.id DESC)
UNION ALL
(SELECT DISTINCT ON (e.task_id) e.task_id, 'pipeline.bounce_limit.review_policy'::text AS kind,
	CASE
		WHEN jsonb_typeof(e.payload_json) = 'object' AND jsonb_typeof(e.payload_json->'review_policy') = 'object' THEN (e.payload_json->'review_policy')::text
		ELSE ''
	END AS value
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = 'pipeline.bounce_limit'
ORDER BY e.task_id, e.at DESC, e.id DESC)
UNION ALL
(SELECT DISTINCT ON (e.task_id) e.task_id, 'work_order.finding_dispute_escalated'::text AS kind,
	CASE
		WHEN jsonb_typeof(e.payload_json) = 'object' THEN jsonb_build_object(
			'head_sha', COALESCE(CASE WHEN jsonb_typeof(e.payload_json->'head_sha') = 'string' THEN e.payload_json->>'head_sha' ELSE '' END, ''),
			'rationale', COALESCE(CASE WHEN jsonb_typeof(e.payload_json->'rationale') = 'string' THEN left(e.payload_json->>'rationale', 512) ELSE '' END, ''),
			'review_round', CASE WHEN ` + positiveInt64SQL(`(e.payload_json->'review_round')::text`) + ` THEN (e.payload_json->'review_round') ELSE '0'::jsonb END
		)::text
		ELSE ''
	END AS value
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = 'work_order.finding_dispute_escalated'
ORDER BY e.task_id, e.at DESC, e.id DESC)`

// ListNextActionHistory computes store.NextActionHistory in two queries:
// the typed latest values of the park-command, pull-request, bounce, and
// gate-source folds, and the fixed-size merge-conflict summary (component-persistence).
func (s *Store) ListNextActionHistory(ctx context.Context, taskIDs []string) (map[string]store.NextActionHistory, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListNextActionHistory")
	out := map[string]store.NextActionHistory{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, latestHistorySQL, workspace(ctx), taskIDs, store.GateSourceHistoryKind, store.GateSourceEventKinds)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var taskID, kind, value string
		if err = rows.Scan(&taskID, &kind, &value); err != nil {
			rows.Close()
			return nil, err
		}
		history := out[taskID]
		if err = store.ApplyLatestHistoryValue(&history, kind, value); err != nil {
			rows.Close()
			return nil, err
		}
		out[taskID] = history
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if rows, err = s.boundary.Query(ctx, mergeConflictSummarySQL, workspace(ctx), taskIDs, store.MergeConflictEventKinds); err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rowKind int
		var taskID, value string
		var cleared, exhausted bool
		var failures int64
		var retry *string
		if err = rows.Scan(&rowKind, &taskID, &cleared, &exhausted, &failures, &retry, &value); err != nil {
			return nil, err
		}
		history := out[taskID]
		if rowKind == 0 {
			history.MergeConflict = store.MergeConflictHistory{Open: true, Cleared: cleared, Exhausted: exhausted, Failures: int(failures), DispatchedOrderIDs: history.MergeConflict.DispatchedOrderIDs}
			if retry != nil {
				history.MergeConflict.NextRetryAt = json.RawMessage(*retry)
			}
		} else {
			history.MergeConflict.DispatchedOrderIDs = append(history.MergeConflict.DispatchedOrderIDs, value)
		}
		out[taskID] = history
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for taskID, history := range out {
		sort.Strings(history.MergeConflict.DispatchedOrderIDs)
		out[taskID] = history
	}
	return store.CompactNextActionHistories(out), nil
}

// ListOpenDependents reads, in one query, the heads of the workspace's open
// tasks with a dependency edge to any requested task.
func (s *Store) ListOpenDependents(ctx context.Context, taskIDs []string) ([]store.TaskHead, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListOpenDependents")
	out := []store.TaskHead{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT t.id, t.title, t.state FROM tasks t
WHERE t.workspace_id=$1 AND t.state NOT IN ('merged','closed') AND EXISTS (
	SELECT 1 FROM task_dependencies edge
	WHERE edge.workspace_id=t.workspace_id AND edge.task_id=t.id AND edge.depends_on_task_id=ANY($2::text[])
)
ORDER BY t.id`, workspace(ctx), taskIDs)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListOpenDependents", "dependents", rows)
	defer rows.Close()
	for rows.Next() {
		var head store.TaskHead
		var state string
		if err = rows.Scan(&head.ID, &head.Title, &state); err != nil {
			return nil, fmt.Errorf("scan dependent head: %w", err)
		}
		head.State = core.TaskState(state)
		out = append(out, head)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// designPinsSQL selects the latest decodable design add or remove per task
// and design ID and keeps the adds, with the shapes ActiveTaskContextReferences
// decodes: an object or null payload, a string, null, or missing id, and a
// null, missing, or int version.
var designPinsSQL = `SELECT task_id, design_id, version FROM (
	SELECT DISTINCT ON (e.task_id, COALESCE(e.payload_json->>'id',''))
		e.task_id, COALESCE(e.payload_json->>'id','') AS design_id, e.kind,
		CASE WHEN jsonb_typeof(e.payload_json->'version') = 'number' THEN (e.payload_json->>'version')::bigint ELSE 0 END AS version
	FROM events e
	JOIN tasks t ON t.id = e.task_id
	WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind IN ($3, $4)
		AND COALESCE(e.payload_json->>'id','') = ANY($5::text[])
		AND jsonb_typeof(e.payload_json) IN ('object','null')
		AND COALESCE(jsonb_typeof(e.payload_json->'id'),'null') IN ('string','null')
		AND (COALESCE(jsonb_typeof(e.payload_json->'version'),'null') = 'null' OR ` + int64SQL(`(e.payload_json->'version')::text`) + `)
	ORDER BY e.task_id, COALESCE(e.payload_json->>'id',''), e.at DESC, e.id DESC
) latest
WHERE kind = $3`

// ListTaskContextDesignPins selects, in one query, the latest decodable
// design add or remove per task and design ID and keeps the adds, so only
// current pins cross the boundary (component-persistence).
func (s *Store) ListTaskContextDesignPins(ctx context.Context, taskIDs, documentIDs []string) (map[string]map[string]int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskContextDesignPins")
	out := map[string]map[string]int{}
	if len(taskIDs) == 0 || len(documentIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, designPinsSQL, workspace(ctx), taskIDs, store.TaskContextDesignAdded, store.TaskContextDesignRemoved, documentIDs)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListTaskContextDesignPins", "pins", rows)
	defer rows.Close()
	for rows.Next() {
		var taskID, designID string
		var version int64
		if err = rows.Scan(&taskID, &designID, &version); err != nil {
			return nil, err
		}
		if out[taskID] == nil {
			out[taskID] = map[string]int{}
		}
		out[taskID][designID] = int(version)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListDocumentHeads reads requirement and System Design heads in one query;
// a requirement wins over a System Design with the same ID.
func (s *Store) ListDocumentHeads(ctx context.Context, ids []string) (map[string]store.DocumentHead, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDocumentHeads")
	out := map[string]store.DocumentHead{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT id, 'requirement'::text AS tier, COALESCE(current_version,0)::int, archived_at IS NOT NULL FROM requirements
WHERE workspace_id=$1 AND id=ANY($2::text[])
UNION ALL
SELECT id, 'system_design'::text, COALESCE(current_version,0)::int, archived_at IS NOT NULL FROM system_designs
WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspace(ctx), ids)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListDocumentHeads", "documents", rows)
	defer rows.Close()
	for rows.Next() {
		var head store.DocumentHead
		if err = rows.Scan(&head.ID, &head.Tier, &head.CurrentVersion, &head.Archived); err != nil {
			return nil, err
		}
		if existing, ok := out[head.ID]; ok && existing.Tier == store.DocumentHeadRequirement {
			continue
		}
		out[head.ID] = head
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ReadVerificationReviews reads ReadVerificationReview's verification tables
// once for all requested tasks and the requested orders in one query, inside
// one transaction, with ReadVerificationReview's per-pair result and errors.
func (s *Store) ReadVerificationReviews(ctx context.Context, refs []store.VerificationReviewRef) (map[string]store.VerificationReviewState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadVerificationReviews")
	out := make(map[string]store.VerificationReviewState, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	taskIDs := make([]string, 0, len(refs))
	orderIDs := make([]string, 0, len(refs))
	for _, ref := range refs {
		if !slices.Contains(taskIDs, ref.TaskID) {
			taskIDs = append(taskIDs, ref.TaskID)
		}
		orderIDs = append(orderIDs, ref.OrderID)
	}
	err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		ws := workspace(ctx)
		byTask := map[string][]db.VerificationRecord{}
		// The batch reads the table set and rows ReadVerificationReview reads
		// for one task: each requested task's own rows, in ID order per table,
		// and no row of another task (component-verification-service
		// invariant 55).
		for _, table := range store.VerificationSnapshotTables {
			rows, err := tx.Query(ctx, "SELECT id,task_id,context_id,run_id,logical_key,key_hash,state,body,expires_at FROM "+table+" WHERE workspace_id=$1 AND task_id=ANY($2::text[]) ORDER BY id", ws, taskIDs)
			if err != nil {
				return err
			}
			rows = pgBatchFailureRows(ctx, "ReadVerificationReviews", table, rows)
			for rows.Next() {
				v := db.VerificationRecord{Table: table, WorkspaceID: ws}
				if err = rows.Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.KeyHash, &v.State, &v.Body, &v.ExpiresAt); err != nil {
					rows.Close()
					return err
				}
				byTask[v.TaskID] = append(byTask[v.TaskID], v)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=ANY($2::text[])", ws, orderIDs)
		if err != nil {
			return err
		}
		rows = pgBatchFailureRows(ctx, "ReadVerificationReviews", "work_orders", rows)
		orders := map[string]core.WorkOrder{}
		for rows.Next() {
			order, err := scanWorkOrder(rows)
			if err != nil {
				rows.Close()
				return err
			}
			orders[order.ID] = order
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		// The same order failedPolishOrdersTx reads for one task, for each
		// requested task whose cleared polish pass names a commit.
		deciding, err := scannedOrdersTx(ctx, tx, "SELECT DISTINCT ON (task_id) "+activityWorkOrderColumns+` FROM work_orders
			JOIN (SELECT workspace_id AS polish_ws, id AS polish_task, polish_head_sha AS polish_head FROM tasks
				WHERE workspace_id=$1 AND id=ANY($2::text[]) AND polish_fallback_delta AND polish_head_sha<>'') polished
				ON polished.polish_ws=work_orders.workspace_id AND polished.polish_task=work_orders.task_id
			WHERE (stage='verify' AND state='completed' AND head_sha=polished.polish_head) OR (stage='implement' AND state IN ('submitted','completed'))
			ORDER BY task_id, created_at DESC, id DESC`, ws, taskIDs)
		if err != nil {
			return err
		}
		verifyOrders := map[string][]core.WorkOrder{}
		for _, order := range deciding {
			verifyOrders[order.TaskID] = []core.WorkOrder{order}
		}
		failures, err := scannedOrdersTx(ctx, tx, "SELECT "+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=ANY($2::text[]) AND stage='verify' AND failed_polish_context_id<>'' ORDER BY id`, ws, taskIDs)
		if err != nil {
			return err
		}
		for _, ref := range refs {
			order, ok := orders[ref.OrderID]
			if !ok {
				return fmt.Errorf("%w: work order %s", store.ErrNotFound, ref.OrderID)
			}
			if order.TaskID != ref.TaskID {
				return store.ErrVerificationAccess
			}
			state := store.VerificationReviewState{Rows: verificationRows(byTask[ref.TaskID]), Order: order, VerifyOrders: slices.Clone(verifyOrders[ref.TaskID])}
			for _, source := range failures {
				if order.FailedPolishContextID != "" && source.TaskID == ref.TaskID && source.FailedPolishContextID == order.FailedPolishContextID {
					state.VerifyOrders = append(state.VerifyOrders, source)
				}
			}
			out[ref.OrderID] = state
		}
		return nil
	})
	// The orders are checked one by one as they are added, so a refusal leaves
	// the earlier ones in the map.
	if err != nil {
		return nil, err
	}
	return out, nil
}
