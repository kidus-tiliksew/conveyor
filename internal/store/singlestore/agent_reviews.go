package singlestore

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// projectedSeatsSQL is the value of a round's JSON array field: the seats that
// projectedSeatRowsSQL aggregated, or a fixed stand-in for a value the Go fold
// cannot decode.
func projectedSeatsSQL(field, aggregated string) string {
	value := `JSON_EXTRACT_JSON(e.payload_json,'` + field + `')`
	return `(CASE COALESCE(JSON_GET_TYPE(` + value + `),'null')
		WHEN 'null' THEN 'null' WHEN 'array' THEN COALESCE(` + aggregated + `,'[]') ELSE 'true' END):>JSON`
}

// projectedSeatRowsSQL aggregates the named fields of each object in the JSON
// array field of the requested tasks' rounds, in stored order. A join does
// this, because SingleStore cannot unnest an array in a correlated subquery.
func projectedSeatRowsSQL(field, fields, marks string) string {
	value := `JSON_EXTRACT_JSON(x.payload_json,'` + field + `')`
	return `SELECT x.id, x.task_id, JSON_AGG((CASE JSON_GET_TYPE(seat.table_col)
			WHEN 'object' THEN JSON_BUILD_OBJECT(` + fields + `) WHEN 'null' THEN 'null' ELSE 'true' END):>JSON ORDER BY seat.table_ord) AS seats
		FROM events_columnstore x JOIN TABLE(JSON_TO_ARRAY(CASE WHEN JSON_GET_TYPE(` + value + `)='array' THEN ` + value + ` ELSE '[]' END)) WITH ORDINALITY AS seat
		WHERE x.workspace_id=? AND x.event_shard_key IN (` + marks + `) AND x.task_id=x.event_shard_key AND x.kind='review.round_completed'
		GROUP BY x.id, x.task_id`
}

// headOrNullSQL reports a missing, null, or string JSON field, the shapes the
// Go fold decodes into a head.
func headOrNullSQL(field string) string {
	return `COALESCE(JSON_GET_TYPE(JSON_EXTRACT_JSON(payload_json,'` + field + `')),'null') IN ('string','null')`
}

// agentReviewEvidenceSQL selects and projects the rows of
// store.SelectAgentReviewEvidence, as the PostgreSQL backend does.
// newer_rounds counts the settled rounds after a row, so the latest round and
// every later row have none.
func agentReviewEvidenceSQL(marks string) string {
	keep := func(key string) string { return `'` + key + `',JSON_EXTRACT_JSON(e.payload_json,'` + key + `')` }
	seat := func(key string) string { return `'` + key + `',JSON_EXTRACT_JSON(seat.table_col,'` + key + `')` }
	return `SELECT e.id, e.task_id, e.kind, CASE JSON_GET_TYPE(e.payload_json)
	WHEN 'object' THEN CASE e.kind
		WHEN 'review.refresh_skipped' THEN JSON_BUILD_OBJECT(` + keep("reason_code") + `,` + keep("approved_head") + `,` + keep("new_head") + `)
		WHEN 'review.advisory_polish_fast_closed' THEN JSON_BUILD_OBJECT(` + keep("baseline_sha") + `,` + keep("head_sha") + `)
		WHEN 'review.completed' THEN JSON_BUILD_OBJECT(` + keep("approved_head_sha") + `,` + keep("reviewed_commit_sha") + `)
		WHEN 'review.round_completed' THEN JSON_BUILD_OBJECT(` + keep("verdict") + `,` + keep("approved_head_sha") + `,` + keep("reviewed_commit_sha") + `,
			'reviews',` + projectedSeatsSQL("reviews", "reviews.seats") + `,
			'carried_seats',` + projectedSeatsSQL("carried_seats", "carried.seats") + `)
		ELSE '{}' END
	WHEN 'null' THEN 'null'
	ELSE '[]' END AS payload, e.at
FROM (
	SELECT id, task_id, kind, names_head,
		SUM(is_round) OVER (PARTITION BY task_id) AS rounds,
		SUM(is_round) OVER (PARTITION BY task_id ORDER BY at DESC, id DESC ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) - is_round AS newer_rounds,
		ROW_NUMBER() OVER (PARTITION BY task_id, names_head ORDER BY at DESC, id DESC) AS position
	FROM (
		SELECT id, task_id, kind, at,
			CASE WHEN kind='review.round_completed' THEN 1 ELSE 0 END AS is_round,
			CASE WHEN kind IN ('review.round_completed','review.completed') AND JSON_GET_TYPE(payload_json)='object'
				AND ` + headOrNullSQL("approved_head_sha") + ` AND ` + headOrNullSQL("reviewed_commit_sha") + `
				AND (COALESCE(JSON_EXTRACT_STRING(payload_json,'approved_head_sha'),'')<>'' OR COALESCE(JSON_EXTRACT_STRING(payload_json,'reviewed_commit_sha'),'')<>'')
				THEN 1 ELSE 0 END AS names_head
		FROM events_columnstore
		WHERE workspace_id=? AND event_shard_key IN (` + marks + `) AND task_id=event_shard_key AND kind IN (` + taskMapMarks(len(store.AgentReviewEvidenceKinds)) + `)
	) scoped
) r
JOIN events_columnstore e ON e.id=r.id AND e.task_id=r.task_id
LEFT JOIN (` + projectedSeatRowsSQL("reviews", seat("review_seat")+`,`+seat("verdict")+`,`+seat("reviewed_commit_sha"), marks) + `) reviews ON reviews.id=r.id AND reviews.task_id=r.task_id
LEFT JOIN (` + projectedSeatRowsSQL("carried_seats", seat("seat_index")+`,`+seat("approved_head_sha"), marks) + `) carried ON carried.id=r.id AND carried.task_id=r.task_id
WHERE e.workspace_id=? AND e.event_shard_key IN (` + marks + `) AND e.task_id=e.event_shard_key
	AND ((r.kind<>'review.completed' AND r.rounds>0 AND r.newer_rounds=0) OR (r.names_head=1 AND r.position=1))
ORDER BY e.task_id, e.at, e.id`
}

// ListAgentReviewEvidence reads the requested tasks' review evidence in one
// query.
func (s *Store) ListAgentReviewEvidence(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListAgentReviewEvidence")
	out := map[string][]core.Event{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	// The statement names the tasks four times: the ranked rows, the two seat
	// joins, and the selected rows. Only the first also names the kinds.
	scope := append([]any{ws}, taskMapArgs(taskIDs)...)
	args := append(append([]any{}, scope...), taskMapArgs(store.AgentReviewEvidenceKinds)...)
	for range 3 {
		args = append(args, scope...)
	}
	raw, err := documentRows(ctx, s.db, agentReviewEvidenceSQL(taskMapMarks(len(taskIDs))), args...)
	if err != nil {
		return nil, err
	}
	events, err := scanNextActionRows(ssBatchFailureRows(ctx, "ListAgentReviewEvidence", "events", raw))
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		out[event.TaskID] = append(out[event.TaskID], event)
	}
	return out, nil
}
