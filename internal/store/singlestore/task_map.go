package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// taskMapColumns is taskColumns with the body replaced by an empty string,
// so the map read never transfers task bodies (req-board-map AC-3.1).
var taskMapColumns = strings.Replace(taskColumns, ",body,", ",'' AS body,", 1)

// taskListColumns is taskColumns with the LONGTEXT body replaced by an empty
// string, so a list or page read never transfers task bodies. The frozen policy
// snapshot stays: the next-action projection over these rows reads
// SetupContract.Risk (record-mode risk waits, plan-risk orders, risk approvals),
// so a list view that dropped it would name a different next action than the
// task detail (req-operator-next-action AC-1.7; DEC-61;
// component-web-task-surfaces invariant 15).
var taskListColumns = strings.Replace(taskColumns, ",body,", ",'' AS body,", 1)

func taskMapMarks(n int) string {
	return paddedPlaceholders(n)
}

func taskMapArgs(values []string) []any {
	padded := padStrings(values)
	out := make([]any, len(padded))
	for i, value := range padded {
		out[i] = value
	}
	return out
}

func (s *Store) scanTaskMapRows(ctx context.Context, query string, args ...any) ([]core.Task, error) {
	rows, err := documentRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// A task assigned to a Companion connection reads the connection's
	// current name and live read facts. The read runs only when a scanned
	// task has a connection assignee, one set-based read per hydrationChunk
	// connections (component-task-lifecycle invariant 26).
	assigned := make([]*core.Task, 0)
	for i := range out {
		if out[i].Assignee.IsCompanion() {
			assigned = append(assigned, &out[i])
		}
	}
	if err = hydrateCompanionAssignees(ctx, s.db, assigned); err != nil {
		return nil, err
	}
	return out, nil
}

// taskMapRepositoriesSQL narrows column to the repository selection, and to
// nothing for an empty one. Its marks bind taskMapArgs(repositories).
func taskMapRepositoriesSQL(column string, repositories []string) string {
	if len(repositories) == 0 {
		return ""
	}
	return " AND " + column + " IN (" + taskMapMarks(len(repositories)) + ")"
}

// taskMapSelectionSQL reads the map's task rows without a correlated
// subquery. The selected keys are a distinct union: every open workspace task,
// because the next-action dependency view needs dependents outside the
// repository selection; the finished tasks of the selection that selected open
// tasks depend on; and, for a read with finished tasks, the newest finished
// tasks of the selection. The newest are filtered before they are ranked, so
// the limit counts tasks of the selection only. The union itself has no limit.
func taskMapSelectionSQL(ws string, query store.TaskMapQuery) (string, []any) {
	repositories := taskMapArgs(query.Repositories)
	args := append([]any{ws, ws}, repositories...)
	args = append(args, repositories...)
	newest := ""
	if query.IncludeFinished {
		newest = `
	UNION
	SELECT newest.id FROM (
		SELECT task.id FROM tasks task
		WHERE task.workspace_id=? AND task.state IN ('merged','closed')` + taskMapRepositoriesSQL("task.repo_name", query.Repositories) + `
		ORDER BY task.updated_at DESC, task.id ASC
		LIMIT ?
	) newest`
		args = append(args, ws)
		args = append(args, repositories...)
		args = append(args, store.DefaultHistoryPageLimit)
	}
	return `SELECT ` + taskMapColumns + ` FROM tasks
JOIN (
	SELECT task.id AS selected_id FROM tasks task
	WHERE task.workspace_id=? AND task.state NOT IN ('merged','closed')
	UNION
	SELECT target.id
	FROM tasks source
	JOIN task_dependencies edge ON edge.workspace_id=source.workspace_id AND edge.task_id=source.id
	JOIN tasks target ON target.workspace_id=edge.workspace_id AND target.id=edge.depends_on_task_id
	WHERE source.workspace_id=? AND source.state NOT IN ('merged','closed')` + taskMapRepositoriesSQL("source.repo_name", query.Repositories) + `
	  AND target.state IN ('merged','closed')` + taskMapRepositoriesSQL("target.repo_name", query.Repositories) + newest + `
) selected ON selected.selected_id=tasks.id
WHERE tasks.workspace_id=?
ORDER BY tasks.id`, append(args, ws)
}

// ListTaskMap reads the workspace task map in four set-based queries without
// correlated subqueries: the selected task rows, their dependency edges with
// the targets' heads, the workspace's requirement counts, and the returned
// nodes' requirements. A read with finished tasks adds a fifth, the count of
// finished tasks in the repository selection, and an assigned Companion
// connection adds its hydration (component-persistence). No loaded task skips
// the edges, and no node skips its requirements.
func (s *Store) ListTaskMap(ctx context.Context, query store.TaskMapQuery) (store.TaskMap, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskMap")
	ws, err := workspace(ctx)
	if err != nil {
		return store.TaskMap{}, err
	}
	statement, args := taskMapSelectionSQL(ws, query)
	loaded, err := s.scanTaskMapRows(ctx, statement, args...)
	if err != nil {
		return store.TaskMap{}, err
	}
	ids := make([]string, len(loaded))
	for i, task := range loaded {
		ids[i] = task.ID
	}
	var edges map[string][]string
	var targets map[string]store.TaskHead
	if len(ids) > 0 {
		edgeRows, queryErr := documentRows(ctx, s.db, fmt.Sprintf(taskMapEdgesSQL, taskMapMarks(len(ids))), append([]any{ws}, taskMapArgs(ids)...)...)
		if edges, targets, err = readTaskMapEdges(edgeRows, queryErr); err != nil {
			return store.TaskMap{}, err
		}
	}
	requirements, err := s.listTaskMapRequirements(ctx, ws)
	if err != nil {
		return store.TaskMap{}, err
	}
	served, err := s.listTaskMapReferences(ctx, ws, store.TaskMapNodeIDs(query, loaded))
	if err != nil {
		return store.TaskMap{}, err
	}
	result, err := store.AssembleTaskMap(query, loaded, edges, targets, served, requirements)
	if err != nil || !query.IncludeFinished {
		return result, err
	}
	finished, err := s.countTaskMapFinished(ctx, ws, query.Repositories)
	if err != nil {
		return store.TaskMap{}, err
	}
	return store.CountTaskMapFinished(result, finished), nil
}

// countTaskMapFinished counts every finished task of the repository selection.
func (s *Store) countTaskMapFinished(ctx context.Context, ws string, repositories []string) (int, error) {
	rows, err := documentRows(ctx, s.db, `SELECT COUNT(*) FROM tasks
WHERE workspace_id=? AND state IN ('merged','closed')`+taskMapRepositoriesSQL("repo_name", repositories), append([]any{ws}, taskMapArgs(repositories)...)...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var count int
	for rows.Next() {
		if err = rows.Scan(&count); err != nil {
			return 0, err
		}
	}
	return count, rows.Err()
}

// taskMapEdgeRows is the part of a result set the edge read uses.
type taskMapEdgeRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

// taskMapEdgesSQL reads each edge of the named tasks with its target's head;
// its verb takes their marks. The join matches
// the workspace and the task ID together, so a task of another workspace is
// never a target. An edge without a target keeps its row with an empty head,
// and store.AssembleTaskMap decides whether the read can stand without it.
const taskMapEdgesSQL = `SELECT edge.task_id, edge.depends_on_task_id, target.id, target.title, target.state
FROM task_dependencies edge
LEFT JOIN tasks target ON target.workspace_id=edge.workspace_id AND target.id=edge.depends_on_task_id
WHERE edge.workspace_id=? AND edge.task_id IN (%s)
ORDER BY edge.task_id, edge.depends_on_task_id`

// readTaskMapEdges folds the edge query's result into each task's dependency
// IDs and the heads of the dependencies found. Any error returns neither.
func readTaskMapEdges(rows taskMapEdgeRows, queryErr error) (edges map[string][]string, targets map[string]store.TaskHead, err error) {
	if queryErr != nil {
		return nil, nil, queryErr
	}
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
		if err != nil {
			edges, targets = nil, nil
		}
	}()
	edges, targets = map[string][]string{}, map[string]store.TaskHead{}
	for rows.Next() {
		var taskID, dependencyID string
		var targetID, title, state sql.NullString
		if err = rows.Scan(&taskID, &dependencyID, &targetID, &title, &state); err != nil {
			return nil, nil, fmt.Errorf("scan task map edge: %w", err)
		}
		edges[taskID] = append(edges[taskID], dependencyID)
		if targetID.Valid && title.Valid && state.Valid {
			targets[targetID.String] = store.TaskHead{ID: targetID.String, Title: title.String, State: core.TaskState(state.String)}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	return edges, targets, nil
}

// taskMapAttachmentsSQL selects the active task and requirement pairs: the
// latest requirement add/remove event per pair in (at, id) order, the order
// store.ActiveTaskContextReferences folds, kept when it is an add and the
// requirement has a confirmed version, the documents
// store.TaskContextFromEvents resolves. tasks narrows the ranked events to
// some tasks, or is empty. The statement binds the workspace, the two event
// kinds, the arguments of tasks, the workspace, and the add kind.
func taskMapAttachmentsSQL(tasks string) string {
	return `SELECT latest.task_id, latest.state, r.id AS requirement_id, r.title AS requirement_title
FROM (
	SELECT e.task_id, t.state, e.kind, JSON_EXTRACT_STRING(e.payload_json,'id') AS requirement_id,
		ROW_NUMBER() OVER (PARTITION BY e.task_id, JSON_EXTRACT_STRING(e.payload_json,'id') ORDER BY e.at DESC, e.id DESC) AS position
	FROM events_columnstore e
	JOIN tasks t ON t.workspace_id=e.workspace_id AND t.id=e.task_id
	WHERE e.workspace_id=? AND e.task_id IS NOT NULL AND e.kind IN (?,?)` + tasks + `
) latest
JOIN requirements r ON r.workspace_id=? AND r.id=latest.requirement_id AND COALESCE(r.current_version,0)>0
WHERE latest.position=1 AND latest.kind=?`
}

func taskMapAttachmentArgs(ws string, tasks []any) []any {
	args := append([]any{ws, store.TaskContextRequirementAdded, store.TaskContextRequirementRemoved}, tasks...)
	return append(args, ws, store.TaskContextRequirementAdded)
}

// listTaskMapRequirements reads the workspace's served-requirement counts. A
// closed task adds to neither count and keeps its requirement listed.
func (s *Store) listTaskMapRequirements(ctx context.Context, ws string) ([]store.TaskMapRequirement, error) {
	rows, err := documentRows(ctx, s.db, `SELECT active.requirement_id, active.requirement_title,
	SUM(CASE WHEN active.state NOT IN ('merged','closed') THEN 1 ELSE 0 END),
	SUM(CASE WHEN active.state='merged' THEN 1 ELSE 0 END)
FROM (`+taskMapAttachmentsSQL("")+`) active
GROUP BY active.requirement_id, active.requirement_title`, taskMapAttachmentArgs(ws, nil)...)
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
func (s *Store) listTaskMapReferences(ctx context.Context, ws string, taskIDs []string) (map[string][]store.TaskMapRequirementRef, error) {
	if len(taskIDs) == 0 {
		return nil, nil
	}
	raw, err := documentRows(ctx, s.db, `SELECT active.task_id, active.requirement_id, active.requirement_title
FROM (`+taskMapAttachmentsSQL(" AND e.task_id IN ("+taskMapMarks(len(taskIDs))+")")+`) active`, taskMapAttachmentArgs(ws, taskMapArgs(taskIDs))...)
	if err != nil {
		return nil, err
	}
	rows := ssBatchFailureRows(ctx, "listTaskMapReferences", "references", raw)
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,`+compactEventPayloadColumn+`,at FROM events_columnstore
WHERE workspace_id=? AND event_shard_key IN (`+taskMapMarks(len(taskIDs))+`) AND task_id=event_shard_key AND kind='work_order.claimed'
ORDER BY task_id,at,id`, append([]any{ws}, taskMapArgs(taskIDs)...)...)
	if err != nil {
		return nil, err
	}
	events, err := scanDocumentEvents(rows)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		out[event.TaskID] = append(out[event.TaskID], event)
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	args := append([]any{ws}, taskMapArgs(taskIDs)...)
	args = append(args, taskMapArgs(store.NextActionEventKinds)...)
	rows, err := documentRows(ctx, s.db, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,payload_json,at FROM events_columnstore
WHERE workspace_id=? AND event_shard_key IN (`+taskMapMarks(len(taskIDs))+`) AND task_id=event_shard_key AND kind IN (`+taskMapMarks(len(store.NextActionEventKinds))+`)
ORDER BY task_id,at,id`, args...)
	if err != nil {
		return nil, err
	}
	events, err := scanDocumentEvents(rows)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		out[event.TaskID] = append(out[event.TaskID], event)
	}
	return out, nil
}

// ssBatchRows is the part of a row set the batch reads use. The translating
// document rows and the plain rows of a transaction both have it.
type ssBatchRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

// ssBatchRowsHook replaces one named row set of a batch read, and
// ssBatchRowsHookKey carries it in the context of one call.
type ssBatchRowsHook func(read, set string, rows ssBatchRows) ssBatchRows

type ssBatchRowsHookKey struct{}

// ssBatchFailureRows returns rows unchanged unless the call's context carries
// a hook. Only tests set one: a real database cannot be told to fail after a
// chosen row, so the hook is how a test shows that a batch read returns
// nothing with a late error. It reads no row itself.
func ssBatchFailureRows(ctx context.Context, read, set string, rows ssBatchRows) ssBatchRows {
	if hook, ok := ctx.Value(ssBatchRowsHookKey{}).(ssBatchRowsHook); ok {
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := documentRows(ctx, s.db, `SELECT task_id, MAX(version) FROM task_specs
WHERE workspace_id=? AND task_id IN (`+taskMapMarks(len(taskIDs))+`) GROUP BY task_id`, append([]any{ws}, taskMapArgs(taskIDs)...)...)
	if err != nil {
		return nil, err
	}
	rows := ssBatchFailureRows(ctx, "ListLatestSpecVersionNumbers", "specs", raw)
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := documentRows(ctx, s.db, `SELECT id,title,state FROM tasks WHERE workspace_id=? AND id IN (`+taskMapMarks(len(taskIDs))+`)`, append([]any{ws}, taskMapArgs(taskIDs)...)...)
	if err != nil {
		return nil, err
	}
	rows := ssBatchFailureRows(ctx, "ListTaskHeads", "tasks", raw)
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

func scanNextActionRows(rows ssBatchRows) ([]core.Event, error) {
	defer rows.Close()
	var out []core.Event
	for rows.Next() {
		var event core.Event
		if err := rows.Scan(&event.ID, &event.TaskID, &event.Kind, &event.Payload, &event.At); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// positiveInt64SQL accepts a JSON number token that Go decodes into a
// positive int: digits alone, without fraction or exponent, at most
// 9223372036854775807.
func positiveInt64SQL(text string) string {
	return `(` + text + ` RLIKE '^[1-9][0-9]*$' AND (LENGTH(` + text + `) < 19 OR (LENGTH(` + text + `) = 19 AND ` + text + ` <= '9223372036854775807')))`
}

// int64SQL accepts a JSON number token that Go decodes into an int.
func int64SQL(text string) string {
	return `((` + text + ` RLIKE '^[0-9]+$' AND (LENGTH(` + text + `) < 19 OR (LENGTH(` + text + `) = 19 AND ` + text + ` <= '9223372036854775807')))` +
		` OR (` + text + ` RLIKE '^-[0-9]+$' AND (LENGTH(` + text + `) < 20 OR (LENGTH(` + text + `) = 20 AND ` + text + ` <= '-9223372036854775808'))))`
}

// jsonStringOrNullSQL reports a missing, null, or string JSON field.
func jsonStringOrNullSQL(field string) string {
	return `(` + field + ` IS NULL OR ` + field + ` = 'null' OR LEFT(` + field + `,1) = '"')`
}

// retryTimePattern is the shape time.Time's JSON decoder accepts in Go 1.24,
// as the PostgreSQL backend states it.
const retryTimePattern = `^"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{1,2}:[0-9]{2}:[0-9]{2}([.,][0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})"$`

// retryNumberSQL reads the digits at a fixed position of an accepted value.
func retryNumberSQL(start, length string) string {
	return `CAST(SUBSTRING(raw, ` + start + `, ` + length + `) AS SIGNED)`
}

// retryAcceptedSQL reports whether the JSON text raw of a failure's
// next_retry_at decodes, with the PostgreSQL backend's range checks; hp is
// the hour's digit count.
var retryAcceptedSQL = `(raw IS NULL OR raw = 'null' OR (CASE WHEN hp IS NULL THEN 0 ELSE
	` + retryNumberSQL("7", "2") + ` BETWEEN 1 AND 12
	AND ` + retryNumberSQL("10", "2") + ` BETWEEN 1 AND (CASE ` + retryNumberSQL("7", "2") + `
		WHEN 2 THEN CASE WHEN MOD(` + retryNumberSQL("2", "4") + `, 4) = 0 AND (MOD(` + retryNumberSQL("2", "4") + `, 100) <> 0 OR MOD(` + retryNumberSQL("2", "4") + `, 400) = 0) THEN 29 ELSE 28 END
		WHEN 4 THEN 30 WHEN 6 THEN 30 WHEN 9 THEN 30 WHEN 11 THEN 30 ELSE 31 END)
	AND ` + retryNumberSQL("13", "hp") + ` < 24
	AND ` + retryNumberSQL("14 + hp", "2") + ` < 60
	AND ` + retryNumberSQL("17 + hp", "2") + ` < 60
	AND (RIGHT(raw, 2) = 'Z"' OR (` + retryNumberSQL("LENGTH(raw) - 5", "2") + ` <= 24 AND ` + retryNumberSQL("LENGTH(raw) - 2", "2") + ` <= 60))
END))`

// retryNormalizedSQL keeps at most nine fraction digits of an accepted retry
// time, so the transferred value is at most 37 bytes.
const retryNormalizedSQL = `CONCAT(LEFT(raw, 18 + hp), LEFT(SUBSTRING(raw, 19 + hp, LENGTH(raw) - 18 - hp - CASE WHEN RIGHT(raw, 2) = 'Z"' THEN 2 ELSE 7 END), 10), CASE WHEN RIGHT(raw, 2) = 'Z"' THEN 'Z"' ELSE RIGHT(raw, 7) END)`

// mergeConflictSummarySQL computes store.MergeConflictHistory per task, as
// the PostgreSQL backend does, without correlated subqueries.
var mergeConflictSummarySQL = `WITH m AS (
	SELECT task_id, kind, payload_json AS p,
		ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY at, id) AS rn,
		((LEFT(payload_json :> TEXT, 1) = '{' OR (payload_json :> TEXT) = 'null')
			AND ` + jsonStringOrNullSQL(`JSON_EXTRACT_JSON(payload_json,'approved_head')`) + `
			AND ` + jsonStringOrNullSQL(`JSON_EXTRACT_JSON(payload_json,'new_head')`) + `) AS decodes,
		COALESCE(JSON_EXTRACT_STRING(payload_json,'approved_head'),'') AS approved_head,
		COALESCE(JSON_EXTRACT_STRING(payload_json,'new_head'),'') AS new_head
	FROM events_columnstore
	WHERE workspace_id = ? AND event_shard_key IN (%s) AND task_id = event_shard_key AND kind IN (%s)
), r AS (
	SELECT task_id, kind, p, rn, decodes, approved_head, new_head,
		MAX(CASE WHEN kind IN ('merge.blocked','merge.conflict_cleared') THEN rn END)
			OVER (PARTITION BY task_id ORDER BY rn ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS reset_rn
	FROM m
), lb AS (
	SELECT task_id, MAX(rn) AS rn FROM m WHERE kind = 'merge.blocked' GROUP BY task_id
), cl AS (
	SELECT task_id, MAX(rn) AS rn FROM m WHERE kind = 'merge.conflict_cleared' GROUP BY task_id
), s AS (
	SELECT m.task_id, m.rn, m.approved_head, m.new_head, (cl.rn IS NOT NULL AND cl.rn > m.rn) AS cleared
	FROM m JOIN lb ON lb.task_id = m.task_id AND lb.rn = m.rn
	LEFT JOIN cl ON cl.task_id = m.task_id
	WHERE m.decodes
), same AS (
	SELECT s.task_id, s.cleared, x.kind, x.rn, x.p, x.reset_rn, s.rn AS latest_rn
	FROM s JOIN r x ON x.task_id = s.task_id AND x.decodes AND x.approved_head = s.approved_head AND x.new_head = s.new_head
), ex AS (
	SELECT DISTINCT task_id FROM same WHERE kind = 'merge.conflict_dispatch_exhausted' AND rn > latest_rn
), episode AS (
	SELECT task_id, rn, kind, CASE WHEN kind = 'merge.conflict_dispatch_failed' THEN JSON_EXTRACT_JSON(p,'next_retry_at') END AS raw
	FROM same
	WHERE NOT cleared AND rn > latest_rn AND kind IN ('merge.conflict_fix_dispatched','merge.conflict_dispatch_failed')
), steps AS (
	SELECT task_id, rn, kind, raw, CASE WHEN raw RLIKE '` + retryTimePattern + `' THEN LOCATE(':', SUBSTRING(raw, 13)) - 1 END AS hp
	FROM episode
), effective AS (
	SELECT task_id, rn, kind, raw, hp,
		ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY rn DESC) AS position
	FROM steps
	WHERE kind = 'merge.conflict_fix_dispatched' OR ` + retryAcceptedSQL + `
), failures AS (
	SELECT task_id, COUNT(*) AS n FROM effective WHERE kind = 'merge.conflict_dispatch_failed' GROUP BY task_id
), lst AS (
	SELECT task_id,
		CASE WHEN kind = 'merge.conflict_dispatch_failed' AND hp IS NOT NULL THEN ` + retryNormalizedSQL + ` END AS retry
	FROM effective WHERE position = 1
)
SELECT 0 AS row_kind, s.task_id, s.cleared, (NOT s.cleared AND ex.task_id IS NOT NULL) AS exhausted,
	COALESCE(failures.n, 0) AS failures, lst.retry, '' AS value
FROM s
LEFT JOIN ex ON ex.task_id = s.task_id
LEFT JOIN failures ON failures.task_id = s.task_id
LEFT JOIN lst ON lst.task_id = s.task_id
UNION ALL
SELECT DISTINCT 2, x.task_id, 0, 0, 0, NULL, JSON_EXTRACT_STRING(x.p,'work_order_id')
FROM same x
JOIN same b ON b.task_id = x.task_id AND b.rn = x.reset_rn AND b.kind = 'merge.blocked'
JOIN work_orders wo ON wo.workspace_id = ? AND wo.task_id = x.task_id AND wo.id = JSON_EXTRACT_STRING(x.p,'work_order_id')
WHERE x.kind = 'merge.conflict_fix_dispatched' AND LEFT(JSON_EXTRACT_JSON(x.p,'work_order_id'),1) = '"'`

// ListNextActionHistory computes store.NextActionHistory from one scan of
// the batch's events and, only for the tasks that hold a merge-conflict
// event, the fixed-size merge-conflict summary (component-persistence).
//
// The scan ranks each event three ways with ROW_NUMBER: within its task and
// kind among the events its fold accepts, within its task among the
// gate-source kinds, and within its task among the merge-conflict kinds. It
// returns only the events that rank first in one of them, with every typed
// value such an event can carry, and the caller applies the values of the
// ranks each event won. One scan replaces one scan per fold, because each
// scan reads the same workspace and shard-key partitions.
func (s *Store) ListNextActionHistory(ctx context.Context, taskIDs []string) (map[string]store.NextActionHistory, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListNextActionHistory")
	out := map[string]store.NextActionHistory{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	marks := taskMapMarks(len(taskIDs))
	window := `JSON_EXTRACT_JSON(payload_json,'window')`
	gateMarks := taskMapMarks(len(store.GateSourceEventKinds))
	conflictMarks := taskMapMarks(len(store.MergeConflictEventKinds))
	// Each event carries only typed values: the command's first 64
	// characters, the number's digits, or the window's digits when the fold
	// accepts it and 0 otherwise; the first 64 characters of a gate-source
	// event's string source, or an empty value when it records none; and the
	// bounded bounce feedback, frozen review policy, and finding-dispute
	// summary of the events that record them.
	query := `SELECT task_id, kind, in_fold AND fold_position=1, in_gate AND gate_position=1, in_conflict AND conflict_position=1,
	value, gate_value, feedback, review_policy, dispute
FROM (
	SELECT task_id, kind, in_fold, in_gate, in_conflict, value, gate_value, feedback, review_policy, dispute,
		ROW_NUMBER() OVER (PARTITION BY task_id, kind, in_fold ORDER BY at DESC, id DESC) AS fold_position,
		ROW_NUMBER() OVER (PARTITION BY task_id, in_gate ORDER BY at DESC, id DESC) AS gate_position,
		ROW_NUMBER() OVER (PARTITION BY task_id, in_conflict ORDER BY at DESC, id DESC) AS conflict_position
	FROM (
		SELECT task_id, kind, at, id,
			COALESCE(
				(kind='task.state_changed' AND LEFT(JSON_EXTRACT_JSON(payload_json,'command'),1)='"' AND JSON_EXTRACT_STRING(payload_json,'command')<>'')
				OR (kind='pull_request.opened' AND ` + positiveInt64SQL(`JSON_EXTRACT_JSON(payload_json,'number')`) + `)
				OR kind IN ('pipeline.bounce_limit','work_order.finding_dispute_escalated'), 0) AS in_fold,
			kind IN (` + gateMarks + `) AS in_gate,
			kind IN (` + conflictMarks + `) AS in_conflict,
			CASE
				WHEN kind='task.state_changed' THEN LEFT(JSON_EXTRACT_STRING(payload_json,'command'), 64)
				WHEN kind='pull_request.opened' THEN JSON_EXTRACT_JSON(payload_json,'number')
				WHEN kind='pipeline.bounce_limit' AND (LEFT(payload_json :> TEXT, 1) = '{' OR (payload_json :> TEXT) = 'null') AND ` + positiveInt64SQL(window) + ` THEN ` + window + `
				ELSE '0'
			END AS value,
			CASE
				WHEN LEFT(JSON_EXTRACT_JSON(payload_json,'source'),1)='"' THEN LEFT(JSON_EXTRACT_STRING(payload_json,'source'), 64)
				ELSE ''
			END AS gate_value,
			CASE
				WHEN kind='pipeline.bounce_limit' AND LEFT(JSON_EXTRACT_JSON(payload_json,'feedback'),1)='"' THEN LEFT(JSON_EXTRACT_STRING(payload_json,'feedback'), 512)
				ELSE ''
			END AS feedback,
			CASE
				WHEN kind='pipeline.bounce_limit' AND LEFT(JSON_EXTRACT_JSON(payload_json,'review_policy'),1)='{' THEN JSON_EXTRACT_JSON(payload_json,'review_policy') :> TEXT
				ELSE ''
			END AS review_policy,
			CASE
				WHEN kind='work_order.finding_dispute_escalated' AND LEFT(payload_json :> TEXT, 1)='{' THEN JSON_BUILD_OBJECT(
					'head_sha', CASE WHEN LEFT(JSON_EXTRACT_JSON(payload_json,'head_sha'),1)='"' THEN JSON_EXTRACT_STRING(payload_json,'head_sha') ELSE '' END,
					'rationale', CASE WHEN LEFT(JSON_EXTRACT_JSON(payload_json,'rationale'),1)='"' THEN LEFT(JSON_EXTRACT_STRING(payload_json,'rationale'), 512) ELSE '' END,
					'review_round', CASE WHEN ` + positiveInt64SQL(`JSON_EXTRACT_JSON(payload_json,'review_round')`) + ` THEN JSON_EXTRACT_BIGINT(payload_json,'review_round') ELSE 0 END
				) :> TEXT
				ELSE ''
			END AS dispute
		FROM events_columnstore
		WHERE workspace_id=? AND event_shard_key IN (` + marks + `) AND task_id=event_shard_key
			AND kind IN ('task.state_changed','pull_request.opened','pipeline.bounce_limit','work_order.finding_dispute_escalated',` + gateMarks + `,` + conflictMarks + `)
	) scanned
) ranked
WHERE (in_fold AND fold_position=1) OR (in_gate AND gate_position=1) OR (in_conflict AND conflict_position=1)`
	args := append([]any{}, taskMapArgs(store.GateSourceEventKinds)...)
	args = append(args, taskMapArgs(store.MergeConflictEventKinds)...)
	args = append(args, ws)
	args = append(args, taskMapArgs(taskIDs)...)
	args = append(args, taskMapArgs(store.GateSourceEventKinds)...)
	args = append(args, taskMapArgs(store.MergeConflictEventKinds)...)
	rows, err := documentRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	var conflicted []string
	for rows.Next() {
		var taskID, kind string
		var fold, gate, conflict bool
		var value, gateValue, feedback, reviewPolicy, dispute sql.NullString
		if err = rows.Scan(&taskID, &kind, &fold, &gate, &conflict, &value, &gateValue, &feedback, &reviewPolicy, &dispute); err != nil {
			rows.Close()
			return nil, err
		}
		history := out[taskID]
		var values [][2]string
		if fold {
			switch kind {
			case "task.state_changed", "pull_request.opened":
				values = append(values, [2]string{kind, value.String})
			case "pipeline.bounce_limit":
				values = append(values, [2]string{kind, value.String})
				if feedback.String != "" {
					values = append(values, [2]string{store.BounceFeedbackHistoryKind, feedback.String})
				}
				if reviewPolicy.String != "" {
					values = append(values, [2]string{store.BounceReviewPolicyHistoryKind, reviewPolicy.String})
				}
			case store.FindingDisputeHistoryKind:
				if dispute.String != "" {
					values = append(values, [2]string{store.FindingDisputeHistoryKind, dispute.String})
				}
			}
		}
		if gate {
			values = append(values, [2]string{store.GateSourceHistoryKind, gateValue.String})
		}
		for _, latest := range values {
			if err = store.ApplyLatestHistoryValue(&history, latest[0], latest[1]); err != nil {
				rows.Close()
				return nil, err
			}
		}
		if conflict {
			conflicted = append(conflicted, taskID)
		}
		out[taskID] = history
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	// The merge-conflict summary reads only merge-conflict events, so a task
	// without one has no summary row, and a batch without one needs no read.
	if len(conflicted) == 0 {
		return store.CompactNextActionHistories(out), nil
	}
	slices.Sort(conflicted)
	args = append([]any{ws}, taskMapArgs(conflicted)...)
	args = append(args, taskMapArgs(store.MergeConflictEventKinds)...)
	args = append(args, ws)
	summary, err := documentRows(ctx, s.db, fmt.Sprintf(mergeConflictSummarySQL, taskMapMarks(len(conflicted)), conflictMarks), args...)
	if err != nil {
		return nil, err
	}
	defer summary.Close()
	for summary.Next() {
		var rowKind int
		var taskID, value string
		var cleared, exhausted bool
		var failures int64
		var retry sql.NullString
		if err = summary.Scan(&rowKind, &taskID, &cleared, &exhausted, &failures, &retry, &value); err != nil {
			return nil, err
		}
		history := out[taskID]
		if rowKind == 0 {
			history.MergeConflict = store.MergeConflictHistory{Open: true, Cleared: cleared, Exhausted: exhausted, Failures: int(failures), DispatchedOrderIDs: history.MergeConflict.DispatchedOrderIDs}
			if retry.Valid {
				history.MergeConflict.NextRetryAt = json.RawMessage(retry.String)
			}
		} else {
			history.MergeConflict.DispatchedOrderIDs = append(history.MergeConflict.DispatchedOrderIDs, value)
		}
		out[taskID] = history
	}
	if err = summary.Err(); err != nil {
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := documentRows(ctx, s.db, `SELECT DISTINCT t.id,t.title,t.state FROM tasks t
JOIN task_dependencies edge ON edge.workspace_id=t.workspace_id AND edge.task_id=t.id
WHERE t.workspace_id=? AND t.state NOT IN ('merged','closed') AND edge.depends_on_task_id IN (`+taskMapMarks(len(taskIDs))+`)
ORDER BY t.id`, append([]any{ws}, taskMapArgs(taskIDs)...)...)
	if err != nil {
		return nil, err
	}
	rows := ssBatchFailureRows(ctx, "ListOpenDependents", "dependents", raw)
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

// ListTaskContextDesignPins selects, in one query, the latest decodable
// design add or remove per task and design ID and keeps the adds, so only
// current pins cross the boundary (component-persistence).
func (s *Store) ListTaskContextDesignPins(ctx context.Context, taskIDs, documentIDs []string) (map[string]map[string]int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskContextDesignPins")
	out := map[string]map[string]int{}
	if len(taskIDs) == 0 || len(documentIDs) == 0 {
		return out, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	version := `JSON_EXTRACT_JSON(payload_json,'version')`
	args := append([]any{ws}, taskMapArgs(taskIDs)...)
	args = append(args, store.TaskContextDesignAdded, store.TaskContextDesignRemoved)
	args = append(args, taskMapArgs(documentIDs)...)
	args = append(args, store.TaskContextDesignAdded)
	raw, err := documentRows(ctx, s.db, `SELECT task_id, design_id, version FROM (
	SELECT task_id, kind, COALESCE(JSON_EXTRACT_STRING(payload_json,'id'),'') AS design_id,
		CASE WHEN `+version+` IS NULL OR `+version+` = 'null' THEN 0 ELSE CAST(`+version+` AS SIGNED) END AS version,
		ROW_NUMBER() OVER (PARTITION BY task_id, COALESCE(JSON_EXTRACT_STRING(payload_json,'id'),'') ORDER BY at DESC, id DESC) AS position
	FROM events_columnstore
	WHERE workspace_id=? AND event_shard_key IN (`+taskMapMarks(len(taskIDs))+`) AND task_id=event_shard_key AND kind IN (?,?)
		AND COALESCE(JSON_EXTRACT_STRING(payload_json,'id'),'') IN (`+taskMapMarks(len(documentIDs))+`)
		AND (LEFT(payload_json :> TEXT, 1) = '{' OR (payload_json :> TEXT) = 'null')
		AND `+jsonStringOrNullSQL(`JSON_EXTRACT_JSON(payload_json,'id')`)+`
		AND (`+version+` IS NULL OR `+version+` = 'null' OR `+int64SQL(version)+`)
) latest
WHERE position=1 AND kind=?`, args...)
	if err != nil {
		return nil, err
	}
	rows := ssBatchFailureRows(ctx, "ListTaskContextDesignPins", "pins", raw)
	defer rows.Close()
	for rows.Next() {
		var taskID, designID string
		var pinned int64
		if err = rows.Scan(&taskID, &designID, &pinned); err != nil {
			return nil, err
		}
		if out[taskID] == nil {
			out[taskID] = map[string]int{}
		}
		out[taskID][designID] = int(pinned)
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	marks := taskMapMarks(len(ids))
	args := append([]any{ws}, taskMapArgs(ids)...)
	args = append(args, ws)
	args = append(args, taskMapArgs(ids)...)
	raw, err := documentRows(ctx, s.db, `SELECT id,'requirement' AS tier,COALESCE(current_version,0),archived_at IS NOT NULL FROM requirements
WHERE workspace_id=? AND id IN (`+marks+`)
UNION ALL SELECT id,'system_design',COALESCE(current_version,0),archived_at IS NOT NULL FROM system_designs
WHERE workspace_id=? AND id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	rows := ssBatchFailureRows(ctx, "ListDocumentHeads", "documents", raw)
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
	var taskIDs, orderIDs []string
	for _, ref := range refs {
		if !slices.Contains(taskIDs, ref.TaskID) {
			taskIDs = append(taskIDs, ref.TaskID)
		}
		orderIDs = append(orderIDs, ref.OrderID)
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		ws := documentWorkspace(ctx)
		byTask := map[string][]store.VerificationRow{}
		// The batch reads the table set and rows ReadVerificationReview reads
		// for one task: each requested task's own rows, in ID order per table,
		// and no row of another task (component-verification-service
		// invariant 55).
		for _, table := range store.VerificationSnapshotTables {
			raw, err := tx.QueryContext(ctx, "SELECT id,task_id,context_id,run_id,logical_key,state,body,expires_at FROM "+table+" WHERE workspace_id=? AND task_id IN ("+taskMapMarks(len(taskIDs))+") ORDER BY id", append([]any{ws}, taskMapArgs(taskIDs)...)...)
			if err != nil {
				return err
			}
			rows := ssBatchFailureRows(ctx, "ReadVerificationReviews", table, raw)
			for rows.Next() {
				v := store.VerificationRow{Table: table}
				if err = rows.Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.State, &v.Body, &v.ExpiresAt); err != nil {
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
		raw, err := documentRows(ctx, tx, `SELECT `+workOrderColumns+` FROM work_orders WHERE workspace_id=? AND id IN (`+taskMapMarks(len(orderIDs))+`)`, append([]any{ws}, taskMapArgs(orderIDs)...)...)
		if err != nil {
			return err
		}
		rows := ssBatchFailureRows(ctx, "ReadVerificationReviews", "work_orders", raw)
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
		deciding, err := scannedOrdersTx(ctx, tx, `SELECT `+activityWorkOrderColumns+` FROM work_orders JOIN (SELECT workspace_id AS polish_ws, id AS polish_task, polish_head_sha AS polish_head FROM tasks WHERE workspace_id=? AND id IN (`+taskMapMarks(len(taskIDs))+`) AND polish_fallback_delta=1 AND polish_head_sha<>'') polished ON polished.polish_ws=work_orders.workspace_id AND polished.polish_task=work_orders.task_id WHERE (stage='verify' AND state='completed' AND head_sha=polished.polish_head) OR (stage='implement' AND state IN ('submitted','completed')) ORDER BY task_id, created_at DESC, id DESC`, append([]any{ws}, taskMapArgs(taskIDs)...)...)
		if err != nil {
			return err
		}
		verifyOrders := map[string][]core.WorkOrder{}
		for _, order := range deciding {
			if len(verifyOrders[order.TaskID]) == 0 {
				verifyOrders[order.TaskID] = []core.WorkOrder{order}
			}
		}
		failures, err := scannedOrdersTx(ctx, tx, `SELECT `+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=? AND task_id IN (`+taskMapMarks(len(taskIDs))+`) AND stage='verify' AND failed_polish_context_id<>'' ORDER BY id`, append([]any{ws}, taskMapArgs(taskIDs)...)...)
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
			state := store.VerificationReviewState{Rows: byTask[ref.TaskID], Order: order, VerifyOrders: slices.Clone(verifyOrders[ref.TaskID])}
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
