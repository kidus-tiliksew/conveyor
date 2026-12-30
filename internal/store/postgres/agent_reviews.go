package postgres

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// projectedSeatsSQL keeps the named fields of each object in a JSON array
// field, and a fixed stand-in for a value the Go fold cannot decode.
func projectedSeatsSQL(field, fields string) string {
	return `CASE COALESCE(jsonb_typeof(` + field + `),'null')
		WHEN 'null' THEN 'null'::jsonb
		WHEN 'array' THEN (SELECT COALESCE(jsonb_agg(CASE jsonb_typeof(seat.item)
				WHEN 'object' THEN jsonb_build_object(` + fields + `)
				WHEN 'null' THEN 'null'::jsonb
				ELSE 'true'::jsonb END ORDER BY seat.position), '[]'::jsonb)
			FROM jsonb_array_elements(` + field + `) WITH ORDINALITY AS seat(item, position))
		ELSE 'true'::jsonb END`
}

// agentReviewEvidenceSQL selects and projects the rows of
// store.SelectAgentReviewEvidence. newer_rounds counts the settled rounds after
// a row, so the latest round and every later row have none. The payload is
// read again only for the selected rows, because a round holds every seat's
// review text.
var agentReviewEvidenceSQL = `WITH scoped AS (
	SELECT e.id, e.task_id, e.kind, e.at,
		(e.kind = 'review.round_completed') AS is_round,
		(e.kind IN ('review.round_completed','review.completed')
			AND jsonb_typeof(e.payload_json) = 'object'
			AND COALESCE(jsonb_typeof(e.payload_json->'approved_head_sha'),'null') IN ('string','null')
			AND COALESCE(jsonb_typeof(e.payload_json->'reviewed_commit_sha'),'null') IN ('string','null')
			AND (COALESCE(e.payload_json->>'approved_head_sha','') <> '' OR COALESCE(e.payload_json->>'reviewed_commit_sha','') <> '')) AS names_head
	FROM events e
	JOIN tasks t ON t.id = e.task_id
	WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = ANY($3::text[])
), ranked AS (
	SELECT id, kind, names_head,
		COUNT(*) FILTER (WHERE is_round) OVER (PARTITION BY task_id) AS rounds,
		COUNT(*) FILTER (WHERE is_round) OVER (PARTITION BY task_id ORDER BY at DESC, id DESC ROWS UNBOUNDED PRECEDING)
			- CASE WHEN is_round THEN 1 ELSE 0 END AS newer_rounds,
		ROW_NUMBER() OVER (PARTITION BY task_id, names_head ORDER BY at DESC, id DESC) AS position
	FROM scoped
)
SELECT e.id, e.task_id, e.kind, e.at, CASE jsonb_typeof(e.payload_json)
	WHEN 'object' THEN CASE e.kind
		WHEN 'review.refresh_skipped' THEN jsonb_build_object('reason_code', e.payload_json->'reason_code', 'approved_head', e.payload_json->'approved_head', 'new_head', e.payload_json->'new_head')
		WHEN 'review.advisory_polish_fast_closed' THEN jsonb_build_object('baseline_sha', e.payload_json->'baseline_sha', 'head_sha', e.payload_json->'head_sha')
		WHEN 'review.completed' THEN jsonb_build_object('approved_head_sha', e.payload_json->'approved_head_sha', 'reviewed_commit_sha', e.payload_json->'reviewed_commit_sha')
		WHEN 'review.round_completed' THEN jsonb_build_object('verdict', e.payload_json->'verdict',
			'approved_head_sha', e.payload_json->'approved_head_sha', 'reviewed_commit_sha', e.payload_json->'reviewed_commit_sha',
			'reviews', ` + projectedSeatsSQL(`e.payload_json->'reviews'`, `'review_seat', seat.item->'review_seat', 'verdict', seat.item->'verdict', 'reviewed_commit_sha', seat.item->'reviewed_commit_sha'`) + `,
			'carried_seats', ` + projectedSeatsSQL(`e.payload_json->'carried_seats'`, `'seat_index', seat.item->'seat_index', 'approved_head_sha', seat.item->'approved_head_sha'`) + `)
		ELSE '{}'::jsonb END
	WHEN 'null' THEN 'null'::jsonb
	ELSE '[]'::jsonb END AS payload
FROM ranked r
JOIN events e ON e.id = r.id
WHERE (r.kind <> 'review.completed' AND r.rounds > 0 AND r.newer_rounds = 0) OR (r.names_head AND r.position = 1)
ORDER BY e.task_id, e.at, e.id`

// ListAgentReviewEvidence reads the requested tasks' review evidence in one
// query.
func (s *Store) ListAgentReviewEvidence(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListAgentReviewEvidence")
	out := map[string][]core.Event{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, agentReviewEvidenceSQL, workspace(ctx), taskIDs, store.AgentReviewEvidenceKinds)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListAgentReviewEvidence", "events", rows)
	defer rows.Close()
	for rows.Next() {
		var event core.Event
		var payload []byte
		if err = rows.Scan(&event.ID, &event.TaskID, &event.Kind, &event.At, &payload); err != nil {
			return nil, err
		}
		event.Payload = payload
		out[event.TaskID] = append(out[event.TaskID], event)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
