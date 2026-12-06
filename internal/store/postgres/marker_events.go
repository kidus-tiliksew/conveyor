package postgres

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// markerFoldPass names one statement of the activity-marker fold read. The
// read runs each pass only when its guard holds (markerFoldPasses).
type markerFoldPass string

const (
	// markerPassNarrow reads the forge kinds and bounces of the page and the
	// review kinds of its review tasks (markerFoldQuery).
	markerPassNarrow markerFoldPass = "narrow"
	// markerPassLifecycle reads the reduced claims and renewals of the open
	// review orders' jobs (markerLifecycleQuery).
	markerPassLifecycle markerFoldPass = "lifecycle"
	// markerPassLifecycleReadBack reads the same claims and renewals again
	// with every claim (store.MarkerClaimBackfill).
	markerPassLifecycleReadBack markerFoldPass = "lifecycle read-back"
	// markerPassSubmissions reads the updates of tasks with a merge failure
	// (markerSubmissionQuery).
	markerPassSubmissions markerFoldPass = "submissions"
	// markerPassRequestClaims reads the claims of tasks with a user change
	// request from that request's instant on (markerRequestClaimQuery).
	markerPassRequestClaims markerFoldPass = "request claims"
)

// markerFoldScanner runs one pass of the fold read and returns all of its
// rows, or an error and no rows.
type markerFoldScanner func(ctx context.Context, pass markerFoldPass, query string, args []any) ([]store.MarkerFoldRow, error)

// markerFoldTx is the read-only snapshot every pass of one fold read shares.
type markerFoldTx interface {
	scan(ctx context.Context, query string, args []any) ([]store.MarkerFoldRow, error)
	commit(ctx context.Context) error
	rollback(ctx context.Context)
}

// pgMarkerFoldTx is a markerFoldTx over a PostgreSQL transaction from
// Store.beginWith, whose query, scan, iteration, and commit errors are
// translated.
type pgMarkerFoldTx struct{ tx pgx.Tx }

func (t pgMarkerFoldTx) scan(ctx context.Context, query string, args []any) ([]store.MarkerFoldRow, error) {
	return markerFoldScan(ctx, t.tx, query, args)
}
func (t pgMarkerFoldTx) commit(ctx context.Context) error { return t.tx.Commit(ctx) }
func (t pgMarkerFoldTx) rollback(ctx context.Context)     { _ = t.tx.Rollback(ctx) }

// markerFoldRows reads the fold inputs of one concrete page of tasks. Every
// pass runs in one read-only repeatable-read transaction, so a commit between
// two passes cannot change part of a fold: the read sees it whole, or not at
// all until the next read (component-web-task-surfaces invariant 19).
func (s *Store) markerFoldRows(ctx context.Context, in store.MarkerFoldInput) ([]core.Event, error) {
	return markerFoldRead(ctx, in, func(ctx context.Context) (markerFoldTx, error) {
		tx, err := s.beginWith(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, err
		}
		return pgMarkerFoldTx{tx: tx}, nil
	})
}

// markerFoldRead runs the passes in one snapshot from begin. An empty page
// begins no transaction and issues no statement. A begin, query, scan,
// iteration, read-back, or commit error fails the whole read, and the read
// then returns no events.
func markerFoldRead(ctx context.Context, in store.MarkerFoldInput, begin func(context.Context) (markerFoldTx, error)) ([]core.Event, error) {
	if len(in.Page) == 0 {
		return []core.Event{}, nil
	}
	tx, err := begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.rollback(ctx)
	events, err := markerFoldPasses(ctx, in, func(ctx context.Context, _ markerFoldPass, query string, args []any) ([]store.MarkerFoldRow, error) {
		return tx.scan(ctx, query, args)
	})
	if err != nil {
		return nil, err
	}
	if err = tx.commit(ctx); err != nil {
		return nil, err
	}
	return events, nil
}

// markerFoldPasses reads the fold inputs of the page with up to four
// passes, as the SingleStore read does:
//
//   - The narrow pass (markerFoldQuery) selects, by workspace, task, and kind
//     alone, the forge kinds and bounces of the page and the review kinds of
//     its review tasks. It tests no payload.
//   - The lifecycle pass (markerLifecycleRows) runs only when the page has a
//     task with an open review order and an open review order has a job. It
//     reads only the claims and renewals recorded on the jobs of the open
//     review orders, paired with their tasks, and reduces both. When a kept
//     claim does not supersede the claims the reduction left out
//     (store.MarkerClaimBackfill), it reads the same selection again with
//     every claim and uses only that result.
//   - The submission pass reads work_order.updated only for the tasks with a
//     merge.failed row, and the request claim pass reads work_order.claimed
//     only for the tasks with a user change request, each from the instant
//     of its own last request on (markerWideNeedsOf).
//
// Go then leaves out each bounce and update the folds cannot act on
// (store.MarkerEventFoldable), keeps one copy of each event, and orders the
// events by (at, id) (markerFoldEvents). A pass error fails the whole read
// with no events.
func markerFoldPasses(ctx context.Context, in store.MarkerFoldInput, scan markerFoldScanner) ([]core.Event, error) {
	query, args := markerFoldQuery(in)
	narrow, err := scan(ctx, markerPassNarrow, query, args)
	if err != nil {
		return nil, err
	}
	rows := append([]store.MarkerFoldRow(nil), narrow...)
	if pairs := markerReviewPairsOf(in); len(in.LiveReviewTasks) > 0 && len(pairs.tasks) > 0 {
		lifecycle, err := markerLifecycleRows(ctx, in, pairs, scan)
		if err != nil {
			return nil, err
		}
		rows = append(rows, lifecycle...)
	}
	needs := markerWideNeedsOf(in, narrow)
	if len(needs.submissionTasks) > 0 {
		query, args := markerSubmissionQuery(in.Workspace, needs.submissionTasks)
		wide, err := scan(ctx, markerPassSubmissions, query, args)
		if err != nil {
			return nil, err
		}
		rows = append(rows, wide...)
	}
	if len(needs.claims) > 0 {
		query, args := markerRequestClaimQuery(in.Workspace, needs.claims)
		wide, err := scan(ctx, markerPassRequestClaims, query, args)
		if err != nil {
			return nil, err
		}
		rows = append(rows, wide...)
	}
	return markerFoldEvents(rows), nil
}

// markerLifecycleRows runs the lifecycle pass. When the reduced rows do not
// supersede the claims they left out, it reads the same selection again
// with every claim and returns only that result, so the review folds never
// mix reduced and read-back rows.
func markerLifecycleRows(ctx context.Context, in store.MarkerFoldInput, pairs markerReviewPairs, scan markerFoldScanner) ([]store.MarkerFoldRow, error) {
	query, args := markerLifecycleQuery(in, pairs)
	rows, err := scan(ctx, markerPassLifecycle, query, args)
	if err != nil {
		return nil, err
	}
	if in.KeepAllClaims || len(store.MarkerClaimBackfill(rows, in.OpenReviewOrders)) == 0 {
		return rows, nil
	}
	full := in
	full.KeepAllClaims = true
	query, args = markerLifecycleQuery(full, pairs)
	return scan(ctx, markerPassLifecycleReadBack, query, args)
}

// markerReviewPairs are the distinct task and job pairs of the open review
// orders, as two parallel lists in order. An order without a job gives no
// pair: it matches no claim and no renewal (store.MarkerReviewJobs).
type markerReviewPairs struct {
	tasks []string
	jobs  []string
}

func markerReviewPairsOf(in store.MarkerFoldInput) markerReviewPairs {
	live := make(map[string]bool, len(in.LiveReviewTasks))
	for _, id := range in.LiveReviewTasks {
		live[id] = true
	}
	type pair struct{ task, job string }
	seen := map[pair]bool{}
	var out markerReviewPairs
	for _, order := range in.OpenReviewOrders {
		key := pair{order.TaskID, order.JobID}
		if order.JobID == "" || !live[order.TaskID] || seen[key] {
			continue
		}
		seen[key] = true
		out.tasks = append(out.tasks, order.TaskID)
		out.jobs = append(out.jobs, order.JobID)
	}
	return out
}

// markerWideNeeds says which wide rows the folds can act on, given the
// narrow rows of the page.
//
// Submissions: store.LatestForgeFailure reads a work_order.updated event only
// to learn which head a merge failure belongs to and whether a later
// submission replaced that head. Both need a merge.failed event, so a task
// without one reads no update. A merge.failed row counts whatever its
// payload holds.
//
// Claims: store.UserRequestChangesPending is true exactly when no implement
// claim follows the task's last user change request. A claim before that
// request cannot change the answer, so each task reads its claims from the
// instant of its own last user change request on, and a task without one
// reads none. A claim at that same instant is read too; the fold orders it by
// (at, id). The request is tested with the fold's own decoder
// (store.MarkerEventFoldable), so a bounce that only resembles one never
// sets or moves the instant.
type markerWideNeeds struct {
	submissionTasks []string
	claims          []markerClaimNeed
}

// markerClaimNeed is one task whose claims at or after since the request
// fold can act on.
type markerClaimNeed struct {
	taskID string
	since  time.Time
}

func markerWideNeedsOf(in store.MarkerFoldInput, rows []store.MarkerFoldRow) markerWideNeeds {
	failed := map[string]bool{}
	requested := map[string]time.Time{}
	for _, row := range rows {
		switch row.Event.Kind {
		case "merge.failed":
			failed[row.Event.TaskID] = true
		case "pipeline.bounced":
			if at, ok := requested[row.Event.TaskID]; store.MarkerEventFoldable(row.Event) && (!ok || row.Event.At.After(at)) {
				requested[row.Event.TaskID] = row.Event.At
			}
		}
	}
	var needs markerWideNeeds
	seen := map[string]bool{}
	// The page order keeps the bound lists stable.
	for _, id := range in.Page {
		if seen[id] {
			continue
		}
		seen[id] = true
		if failed[id] {
			needs.submissionTasks = append(needs.submissionTasks, id)
		}
		if at, ok := requested[id]; ok {
			needs.claims = append(needs.claims, markerClaimNeed{taskID: id, since: at})
		}
	}
	return needs
}

// markerFoldEvents turns the rows of every pass into fold inputs: it leaves
// out each bounce and update the folds cannot act on, using the folds' own
// decoders (store.MarkerEventFoldable), keeps the first row of each task and
// event ID, and orders the events by (at, id), the ledger order the folds
// require. The lifecycle pass and the request claim pass can both select one
// claim; the folds read it once.
func markerFoldEvents(rows []store.MarkerFoldRow) []core.Event {
	type key struct {
		taskID string
		id     int64
	}
	seen := make(map[key]bool, len(rows))
	out := make([]core.Event, 0, len(rows))
	for _, row := range rows {
		k := key{taskID: row.Event.TaskID, id: row.Event.ID}
		if seen[k] || !store.MarkerEventFoldable(row.Event) {
			continue
		}
		seen[k] = true
		out = append(out, row.Event)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].At.Equal(out[j].At) {
			return out[i].ID < out[j].ID
		}
		return out[i].At.Before(out[j].At)
	})
	return out
}

// markerFoldQuerier is the query method of a pool or a transaction.
type markerFoldQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func markerFoldScan(ctx context.Context, q markerFoldQuerier, query string, args []any) ([]store.MarkerFoldRow, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.MarkerFoldRow{}
	for rows.Next() {
		var row store.MarkerFoldRow
		if err = rows.Scan(&row.Event.ID, &row.Event.TaskID, &row.Event.JobID, &row.Event.Kind, &row.Event.Payload, &row.Event.At, &row.Dropped, &row.DroppedImplement, &row.FutureDropped); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// The rest of this file is the PostgreSQL activity-marker fold read. The backend owns all of
// its SQL (component-persistence invariant 2); the shared store package holds
// only the pure Go facts the folds read and the claim read-back decision
// (store.MarkerPayloadProjections, store.MarkerClaimBackfill).

func markerPlaceholder(n int) string { return fmt.Sprintf("$%d", n) }

// markerScope is the FROM and WHERE clause of a pass: the events of the
// listed tasks of the workspace. The page is concrete, so the task list
// lets PostgreSQL seek the (task_id, kind, at, id) index of migration 097.
func markerScope(b *markerBinder, ws string, tasks []string) string {
	return `FROM events e JOIN tasks t ON t.id=e.task_id
		WHERE t.workspace_id=` + b.bind(ws) + ` AND e.task_id=ANY(` + b.bind(emptyIfNil(tasks)) + `::text[])`
}

// markerFoldColumns are the result columns of the narrow and wide passes:
// the compact event and no claim left out.
const markerFoldColumns = `e.id,e.task_id,COALESCE(e.job_id,'') AS job_id,e.kind,` + markerCompact + ` AS event_payload,e.at AS event_at,0 AS dropped,0 AS dropped_implement,0 AS future_dropped`

// markerCompact is the compact payload column: snapshot bodies are not
// marker inputs and never cross the connection.
const markerCompact = compactEventPayloadColumn

func markerInt(placeholder string) string { return placeholder + "::bigint" }
func markerText(json string) string       { return "(" + json + ")::text" }

// markerKeys is the JSON array text of an object's top-level keys, NULL for
// any other value.
func markerKeys(json string) string {
	return "(CASE WHEN jsonb_typeof(" + json + ")='object' THEN (SELECT COALESCE(jsonb_agg(k),'[]'::jsonb) FROM jsonb_object_keys(" + json + ") AS k)::text END)"
}
func markerField(json, key string) string     { return "(" + json + ")->'" + key + "'" }
func markerFieldText(json, key string) string { return "(" + json + ")->>'" + key + "'" }
func markerIsString(value string) string {
	return "(COALESCE(jsonb_typeof(" + value + "),'')='string')"
}
func markerObject(pairs []string) string {
	return "jsonb_build_object(" + strings.Join(pairs, ",") + ")"
}
func markerContains(text, literal string) string {
	return "(strpos(" + text + "," + literal + ")>0)"
}
func markerLower(text string) string { return "lower(" + text + ")" }

// markerStripped is the byte length of text with every case-sensitive
// occurrence of literal removed.
func markerStripped(text, literal string) string {
	return "octet_length(replace(" + text + "," + literal + ",''))"
}

// markerASCII reports whether text holds only ASCII characters, tested by
// character range so a single-byte server encoding, where octet and
// character lengths always agree, cannot pass a non-ASCII character.
func markerASCII(text string) string { return "(" + text + ` ~ '^[\x01-\x7f]*$')` }

// markerBinder collects the bound arguments of one statement. Bind
// returns a token; finish numbers the tokens in the statement's text order,
// so a placeholder always meets its own argument.
type markerBinder struct {
	values []any
}

const markerArgToken = "\x00"

// Bind records one argument and returns its token.
func (b *markerBinder) bind(value any) string {
	b.values = append(b.values, value)
	return markerArgToken + strconv.Itoa(len(b.values)-1) + markerArgToken
}

func (b *markerBinder) finish(query string) (string, []any) {
	parts := strings.Split(query, markerArgToken)
	var out strings.Builder
	args := make([]any, 0, len(parts)/2)
	for i, part := range parts {
		if i%2 == 0 {
			out.WriteString(part)
			continue
		}
		index, err := strconv.Atoi(part)
		if err != nil || index < 0 || index >= len(b.values) {
			panic("marker SQL holds a malformed argument token")
		}
		args = append(args, b.values[index])
		out.WriteString(markerPlaceholder(len(args)))
	}
	return out.String(), args
}

func markerQuotedSQL(kinds []string) string {
	quoted := make([]string, len(kinds))
	for i, kind := range kinds {
		quoted[i] = "'" + kind + "'"
	}
	return strings.Join(quoted, ",")
}

// keyUnambiguous is true when the row's payload is an object whose top-level
// keys (k_text, and k_lower lowered) are ASCII and none of them matches key
// case-insensitively without being key itself. Go's json decoder matches a
// struct field by any key that folds to its name, so only then is the value
// at the exact key the value Go decodes. Both backends store JSON
// normalized: escapes decoded and a duplicated key collapsed to its last
// value, as Go keeps the last value.
func markerKeyUnambiguous(key string) string {
	quoted := `'"` + key + `"'`
	// Both the key list and its lowered form must be ASCII: lower() under a
	// single-byte encoding and locale can map an ASCII letter outside ASCII.
	return fmt.Sprintf("(k_text IS NOT NULL AND %s AND %s AND %s=%s)", markerASCII("k_text"), markerASCII("k_lower"), markerStripped("k_text", quoted), markerStripped("k_lower", quoted))
}

// mayEqual is false only when Go cannot decode the string value at key as
// value: the payload holds no JSON string equal to value, or the key is
// unambiguous and its value differs. It never excludes a row Go would read
// as value.
func markerMayEqual(key, value string) string {
	return fmt.Sprintf("(%s AND (NOT %s OR COALESCE(%s,'')='%s'))",
		markerContains(markerText("event_payload"), `'"`+value+`"'`), markerKeyUnambiguous(key), markerFieldText("event_payload", key), value)
}

// projectedPayload returns the payload the folds read: the kind's keys when
// every one of them is unambiguous, and the compact payload otherwise.
func markerProjectedPayload() string {
	branches := make([]string, 0, len(store.MarkerPayloadProjections))
	for _, projection := range store.MarkerPayloadProjections {
		checks := make([]string, len(projection.Keys))
		pairs := make([]string, 0, 2*len(projection.Keys))
		for i, key := range projection.Keys {
			checks[i] = markerKeyUnambiguous(key)
			pairs = append(pairs, "'"+key+"'", markerField("event_payload", key))
		}
		branches = append(branches, fmt.Sprintf("WHEN kind IN (%s) AND %s THEN %s", markerQuotedSQL(projection.Kinds), strings.Join(checks, " AND "), markerObject(pairs)))
	}
	return "CASE " + strings.Join(branches, " ") + " ELSE event_payload END"
}

// markerFoldQuery is the narrow pass of the activity-marker fold read:
// every forge kind and every bounce of the page's tasks, and the review
// lifecycle and review-round kinds of its review tasks. It selects by
// workspace, task, and kind alone and tests no payload, so no candidate is
// decompressed or decoded in the database. Go keeps of the bounces only a
// user change request (store.MarkerEventFoldable). It selects no
// work_order.updated event, no claim, and no renewal: the lifecycle pass and
// the wide passes own those. The review kinds stay for a task whose review
// orders are all closed: the review folds still read its releases,
// completed and accepted reviews, setup changes, and review rounds
// (component-web-task-surfaces invariant 19).
//
// The result columns of every pass are id, task_id, job_id, kind,
// event_payload, event_at, dropped, dropped_implement, and future_dropped.
// The narrow and wide passes send the compact payload whole, so a payload
// with unusual JSON decodes in Go exactly as the full ledger's does.
func markerFoldQuery(in store.MarkerFoldInput) (string, []any) {
	b := &markerBinder{}
	forge := store.MarkerForgePageKinds()
	review := append([]string{"work_order.released", "review.completed", "review.accepted", "task.setup.changed"}, store.MarkerReviewRoundKinds...)
	page := append([]string{"pipeline.bounced"}, forge...)
	kinds := `e.kind IN (` + markerQuotedSQL(page) + `)`
	if len(in.ReviewTasks) > 0 {
		kinds = `(` + kinds + ` OR (e.kind IN (` + markerQuotedSQL(review) + `) AND e.task_id=ANY(` + b.bind(in.ReviewTasks) + `::text[])))`
	}
	return b.finish(`SELECT ` + markerFoldColumns + `
		` + markerScope(b, in.Workspace, in.Page) + `
		AND ` + kinds)
}

// markerSubmissionQuery reads every work_order.updated event of the listed
// tasks, which have a merge failure (markerWideNeeds). It tests no payload;
// Go keeps only an implement order submitted with a head
// (store.MarkerEventFoldable). tasks must not be empty.
func markerSubmissionQuery(ws string, tasks []string) (string, []any) {
	b := &markerBinder{}
	return b.finish(`SELECT ` + markerFoldColumns + `
		` + markerScope(b, ws, tasks) + `
		AND e.kind='work_order.updated'`)
}

// markerRequestClaimQuery reads the claims of the listed tasks, each at or
// after its own instant (markerWideNeeds). The tasks and instants bind as
// two parallel typed lists. It tests no payload: the fold itself tells an
// implement claim from any other. It leaves no claim of that span out, so
// the claim read-back never applies to these rows. needs must not be empty.
func markerRequestClaimQuery(ws string, needs []markerClaimNeed) (string, []any) {
	b := &markerBinder{}
	tasks := make([]string, len(needs))
	since := make([]time.Time, len(needs))
	for i, need := range needs {
		tasks[i], since[i] = need.taskID, need.since.UTC()
	}
	return b.finish(`SELECT ` + markerFoldColumns + `
		FROM events e JOIN tasks t ON t.id=e.task_id
		JOIN unnest(` + b.bind(tasks) + `::text[],` + b.bind(since) + `::timestamptz[]) AS f(task_id,fence) ON f.task_id=e.task_id
		WHERE t.workspace_id=` + b.bind(ws) + ` AND e.kind='work_order.claimed' AND e.at>=f.fence`)
}

// markerLifecycleQuery is the lifecycle pass: the claims and renewals that
// the page's tasks recorded on the jobs of their open review orders, bound
// as task and job pairs (markerReviewPairsOf). pairs must not be empty. It
// keeps one claim per job where the folds read only the newest, and the
// renewals the review folds read (component-web-task-surfaces invariant 19).
//
// A claim or a renewal of any other job, or of none, is not selected: each
// belongs to an order only through its job (store.MarkerReviewJobs), so the
// review folds over the selected rows equal the review folds over every
// claim and renewal of the task. The request fold reads the task's claims
// from the request claim pass (markerWideNeeds).
//
// scoped_rows is materialized after the column predicates (workspace, task
// and job pair, and kind) and before any payload test, so the tests below
// meet only those rows.
//
// Renewals: of each job, the last valid renewal for diagnostics and the
// earliest future renewal for the horizon; only the simple renewal payload
// the store writes is eligible, and other shapes keep their complete
// history.
//
// Claims: an older claim of a job is left out only when its lease key is
// unambiguous and it holds no lease after now or is not the job's earliest
// claim with a lease after now. The newest claim carries dropped, the number
// left out, and dropped_implement, how many of those may name the implement
// stage; the earliest future claim carries future_dropped, how many claims
// with a later future lease were left out. The caller decodes those claims
// and reads the selection again with KeepAllClaims when they do not
// supersede them (store.MarkerClaimBackfill).
//
// Each payload whose fold keys the database proves Go decodes the same is
// sent as those keys (markerProjectedPayload); a claim keeps its compact
// payload.
func markerLifecycleQuery(in store.MarkerFoldInput, pairs markerReviewPairs) (string, []any) {
	b := &markerBinder{}
	const carry = "id,task_id,job_id,kind,event_payload,event_at,k_text,k_lower"
	rows := `review_jobs AS (SELECT task_id,job_id FROM unnest(` + b.bind(pairs.tasks) + `::text[],` + b.bind(pairs.jobs) + `::text[]) AS j(task_id,job_id)),
		scoped_rows AS MATERIALIZED (
			SELECT e.id,e.task_id,e.job_id,e.kind,` + markerCompact + ` AS event_payload,e.at AS event_at
			FROM events e JOIN tasks t ON t.id=e.task_id
			JOIN review_jobs j ON j.task_id=e.task_id AND j.job_id=e.job_id
			WHERE t.workspace_id=` + b.bind(in.Workspace) + `
			AND e.kind IN ('work_order.claimed','work_order.lease_renewed')
		),
		keyed_rows AS (SELECT id,task_id,job_id,kind,event_payload,event_at,` + markerKeys("event_payload") + ` AS k_text FROM scoped_rows),
		marker_rows AS (SELECT id,task_id,job_id,kind,event_payload,event_at,k_text,` + markerLower("k_text") + ` AS k_lower FROM keyed_rows)`
	// One lease decoder serves renewals and claims. Only the simple renewal
	// payload the store writes is eligible for the renewal reduction; other
	// renewal shapes keep their complete history. Go decodes a claim's lease
	// only when the whole work order decodes, so an invalid lease, a missing
	// one, or the zero time never lowers the horizon, and lease_ok=1 is
	// exactly Go's non-zero decode.
	const attemptField = `"attempt_id"[[:space:]]*:[[:space:]]*"[^"]*"`
	const leaseField = `"lease_expires_at"[[:space:]]*:[[:space:]]*"[0-9T:Z+.,-]+"`
	const comma = `[[:space:]]*,[[:space:]]*`
	const renewalShape = `^[[:space:]]*[{][[:space:]]*(` + attemptField + comma + leaseField + `|` + leaseField + `(` + comma + attemptField + `){0,1})[[:space:]]*[}][[:space:]]*$`
	leaseString := markerIsString(markerField("event_payload", "lease_expires_at"))
	instants := markerLeaseInstantSQL(`SELECT `+carry+`,
			`+markerFieldText("event_payload", "lease_expires_at")+` AS lease_text,
			CASE WHEN kind='work_order.claimed' AND `+leaseString+` THEN 1
				WHEN kind='work_order.lease_renewed' AND `+markerText("event_payload")+` `+markerRegexOp+` '`+renewalShape+`' AND `+leaseString+` THEN 1
				ELSE 0 END AS lease_string
			FROM marker_rows`, carry)
	const future = `(lease_sec>now_sec OR (lease_sec=now_sec AND lease_nanos>now_nanos))`
	reducible := "0"
	if !in.KeepAllClaims {
		reducible = `CASE WHEN job_id<>'' AND lease_key=1 AND (future_lease=0 OR claim_horizon_rank>1) THEN 1 ELSE 0 END`
	}
	query := `WITH ` + rows + `,
		marker_clock AS (SELECT ` + markerInt(b.bind(in.Now.Unix())) + ` AS now_sec,` + markerInt(b.bind(int64(in.Now.Nanosecond()))) + ` AS now_nanos),
		lease_instants AS (SELECT ` + carry + `,lease_ok,lease_sec,lease_nanos,now_sec,now_nanos FROM (` + instants + `) decoded CROSS JOIN marker_clock),
		ranked_renewals AS (
			SELECT ` + carry + `,lease_ok,lease_sec,lease_nanos,now_sec,now_nanos,
				ROW_NUMBER() OVER (PARTITION BY task_id,job_id ORDER BY lease_ok DESC,event_at DESC,id DESC) AS latest_rank,
				ROW_NUMBER() OVER (PARTITION BY task_id,job_id ORDER BY
					CASE WHEN lease_ok=1 AND ` + future + ` THEN 0 ELSE 1 END,
					lease_sec,lease_nanos,event_at,id) AS horizon_rank
			FROM lease_instants WHERE kind='work_order.lease_renewed'
		),
		claim_facts AS (
			SELECT ` + carry + `,lease_ok,lease_sec,lease_nanos,
				CASE WHEN lease_ok=1 AND ` + future + ` THEN 1 ELSE 0 END AS future_lease,
				CASE WHEN COALESCE(` + markerKeyUnambiguous("lease_expires_at") + `,1=0) THEN 1 ELSE 0 END AS lease_key
			FROM lease_instants WHERE kind='work_order.claimed'
		),
		ordered_claims AS (
			SELECT ` + carry + `,lease_ok,future_lease,lease_key,
				ROW_NUMBER() OVER (PARTITION BY task_id,job_id ORDER BY event_at DESC,id DESC) AS claim_rank,
				ROW_NUMBER() OVER (PARTITION BY task_id,job_id ORDER BY
					CASE WHEN future_lease=1 AND lease_key=1 THEN 0 ELSE 1 END,
					lease_sec,lease_nanos,event_at,id) AS claim_horizon_rank
			FROM claim_facts
		),
		ranked_claims AS (
			SELECT ` + carry + `,claim_rank,future_lease,
				` + reducible + ` AS reducible,
				CASE WHEN ` + markerMayEqual("stage", string(core.StageImplement)) + ` THEN 1 ELSE 0 END AS maybe_implement,
				CASE WHEN claim_horizon_rank=1 AND future_lease=1 AND lease_key=1 THEN 1 ELSE 0 END AS horizon_claim
			FROM ordered_claims
		),
		counted_claims AS (
			SELECT ` + carry + `,claim_rank,reducible,horizon_claim,
				SUM(CASE WHEN claim_rank>1 AND reducible=1 THEN 1 ELSE 0 END) OVER (PARTITION BY task_id,job_id) AS dropped,
				SUM(CASE WHEN claim_rank>1 AND reducible=1 AND maybe_implement=1 THEN 1 ELSE 0 END) OVER (PARTITION BY task_id,job_id) AS dropped_implement,
				SUM(CASE WHEN claim_rank>1 AND reducible=1 AND future_lease=1 THEN 1 ELSE 0 END) OVER (PARTITION BY task_id,job_id) AS future_dropped
			FROM ranked_claims
		),
		kept AS (
			SELECT ` + carry + `,0 AS dropped,0 AS dropped_implement,0 AS future_dropped FROM ranked_renewals
			WHERE lease_ok=0 OR latest_rank=1 OR (horizon_rank=1 AND ` + future + `)
			UNION ALL
			SELECT ` + carry + `,
				CASE WHEN claim_rank=1 THEN dropped ELSE 0 END,CASE WHEN claim_rank=1 THEN dropped_implement ELSE 0 END,
				CASE WHEN horizon_claim=1 THEN future_dropped ELSE 0 END
			FROM counted_claims WHERE claim_rank=1 OR reducible=0
		)
		SELECT id,task_id,job_id,kind,` + markerProjectedPayload() + ` AS event_payload,event_at,dropped,dropped_implement,future_dropped
		FROM kept`
	return b.finish(query)
}
