package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// latestHistoryArms splits latestHistorySQL into its UNION ALL arms and returns
// the first two arms (task/pr/bounce and gate-source).
func latestHistoryArms(t *testing.T) (string, string) {
	t.Helper()
	arms := strings.Split(latestHistorySQL, "\nUNION ALL\n")
	if len(arms) != 5 {
		t.Fatalf("latestHistorySQL has %d arms, want 5", len(arms))
	}
	return arms[0], arms[1]
}

// TestLatestHistorySQLKindPredicate pins the outer kind predicate of the
// first latestHistorySQL arm: it names exactly the three kinds the arm
// folds, before any JSON test, so PostgreSQL can seek the (task_id, kind,
// at, id) index of migration 097. The gate-source arm is unchanged.
func TestLatestHistorySQLKindPredicate(t *testing.T) {
	first, second := latestHistoryArms(t)
	const predicate = "AND e.kind IN ('task.state_changed', 'pull_request.opened', 'pipeline.bounce_limit') AND ("
	at := strings.Index(first, predicate)
	if at < 0 {
		t.Fatalf("the first arm has no outer kind predicate:\n%s", first)
	}
	where := strings.Index(first, "WHERE ")
	if where < 0 || where > at {
		t.Fatalf("the kind predicate is not in the first arm's WHERE clause:\n%s", first)
	}
	if json := strings.Index(first[where:], "jsonb_typeof"); json >= 0 && where+json < at {
		t.Fatalf("a JSON test precedes the kind predicate:\n%s", first)
	}
	if strings.Count(latestHistorySQL, predicate) != 1 {
		t.Fatal("the kind predicate appears outside the first arm")
	}
	const gateSource = `(SELECT DISTINCT ON (e.task_id) e.task_id, $3::text AS kind,
	CASE
		WHEN jsonb_typeof(e.payload_json) = 'object' AND jsonb_typeof(e.payload_json->'source') = 'string' THEN left(e.payload_json->>'source', 64)
		ELSE ''
	END AS value
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = ANY($4::text[])
ORDER BY e.task_id, e.at DESC, e.id DESC)`
	if second != gateSource {
		t.Fatalf("the gate-source arm changed:\n%s", second)
	}
}

// TestLatestHistoryKindIndexEligibleIntegration proves on representative
// data that the first latestHistorySQL arm can seek the
// events_task_kind_marker_idx index of migration 097. Sequential and bitmap
// scans are switched off for the EXPLAIN only, so the check asks whether the index is
// usable and freezes no cost-dependent production plan.
func TestLatestHistoryKindIndexEligibleIntegration(t *testing.T) {
	s := newMarkerFoldSeed(t)
	var page []string
	// Unrelated events dominate each task's history, as on a production
	// workspace, and carry the keys the arm's JSON tests read.
	for i := range 10 {
		task := s.task(fmt.Sprintf("history %d", i))
		page = append(page, task)
		for j := range 150 {
			s.event(task, "", "task.note", fmt.Sprintf(`{"command":"unrelated %d","number":%d,"window":%d,"body":%q}`, j, j+1, j+1, strings.Repeat("x", 512)))
		}
		s.event(task, "", "task.state_changed", `{"command":"triage.park"}`)
		s.event(task, "", "pull_request.opened", `{"number":7}`)
		s.event(task, "", "pipeline.bounce_limit", `{"window":2}`)
	}
	first, _ := latestHistoryArms(t)
	first = strings.TrimSuffix(strings.TrimPrefix(first, "("), ")")
	tx, err := s.st.pool.Begin(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(s.ctx) }()
	if _, err = tx.Exec(s.ctx, `ANALYZE events`); err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{`SET LOCAL enable_seqscan = off`, `SET LOCAL enable_bitmapscan = off`} {
		if _, err = tx.Exec(s.ctx, setting); err != nil {
			t.Fatal(err)
		}
	}
	var plan string
	if err = tx.QueryRow(s.ctx, `EXPLAIN (FORMAT JSON) `+first, s.ws, page).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, `"Index Name": "events_task_kind_marker_idx"`) {
		t.Fatalf("the first history arm cannot use events_task_kind_marker_idx:\n%s", plan)
	}
	// The read still returns each task's three folded values.
	history, err := s.st.ListNextActionHistory(s.ctx, page)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range page {
		events, err := s.st.ListEvents(s.ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		want := store.FoldNextActionHistory(events, nil)
		got := history[task]
		if got.ParkCommand != want.ParkCommand || got.PullRequest != want.PullRequest || got.BounceCount != want.BounceCount || got.ParkCommand != "triage.park" || got.PullRequest != 7 || got.BounceCount != 2 {
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(want)
			t.Fatalf("history of %s = %s, want %s", task, g, w)
		}
	}
}

// A batch of review orders is refused whole: an order that is missing or
// belongs to another task leaves none of the orders before it in the answer.
func TestPostgresVerificationBatchRejectsLaterOrderIntegration(t *testing.T) {
	seed := newBatchReadSeed(t, conformanceStore(t))
	refs := seed.reviewRefs()
	got, err := seed.st.ReadVerificationReviews(seed.ctx, refs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[refs[0].OrderID].Order.TaskID != seed.first || got[refs[1].OrderID].Order.TaskID != seed.second {
		t.Fatalf("own orders = %+v, want both", got)
	}
	for _, tc := range []struct {
		name  string
		later store.VerificationReviewRef
		want  error
	}{
		{"missing", store.VerificationReviewRef{TaskID: seed.first, OrderID: batchReadMissing}, store.ErrNotFound},
		{"foreign", store.VerificationReviewRef{TaskID: seed.first, OrderID: refs[1].OrderID}, store.ErrVerificationAccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := seed.st.ReadVerificationReviews(seed.ctx, []store.VerificationReviewRef{refs[0], tc.later})
			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
			if got != nil {
				t.Errorf("the refused batch returned a non-nil map of %d orders with error %v, want nil", len(got), err)
			}
		})
	}
}
