package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func (f *sessionIntakeFixture) setReviewSeats(count int) {
	f.cfgMu.Lock()
	defer f.cfgMu.Unlock()
	copied := *f.cfg
	copied.Review = config.ReviewPanel{Seats: make([]config.ReviewSeat, count)}
	f.cfg = &copied
}

func (f *sessionIntakeFixture) planVersion(t *testing.T, taskID string) core.SpecVersion {
	t.Helper()
	plan, found, err := f.store.GetSpecVersion(store.WithWorkspace(t.Context(), "alpha"), taskID, core.IntakePlanVersion)
	if err != nil || !found {
		t.Fatalf("plan version 1 of %s: found=%t err=%v", taskID, found, err)
	}
	return plan
}

// TestIntakePlanReviewSeats proves each surface stores the count that
// plan_review_seats or its alias states on plan version 1, stores none when
// neither is stated, and approves an operator's plan unless it is paused.
func TestIntakePlanReviewSeats(t *testing.T) {
	f := newSessionIntakeFixture(t)
	f.setReviewSeats(2)
	for _, door := range f.intakeDoors(humanIntakeToken(core.WorkspaceRoleOperator)) {
		for name, tc := range map[string]struct {
			fields map[string]any
			want   int
		}{
			"omitted":         {nil, 0},
			"canonical":       {map[string]any{"plan_review_seats": 3}, 3},
			"alias":           {map[string]any{"review_seats": 4}, 4},
			"equal aliases":   {map[string]any{"plan_review_seats": 3, "review_seats": 3}, 3},
			"at the minimum":  {map[string]any{"plan_review_seats": 2}, 2},
			"approved at two": {map[string]any{"plan_review_seats": 2, "plan_approved": true}, 2},
			"paused at three": {map[string]any{"plan_review_seats": 3, "pause_plan": true}, 3},
		} {
			fields := map[string]any{"plan": intakeTestPlan}
			for key, value := range tc.fields {
				fields[key] = value
			}
			if door.name == "mcp" && fields["plan_approved"] != nil {
				continue
			}
			task, created, refusal := door.file(t, "seats-"+door.name+"-"+name, fields)
			if refusal != "" || !created {
				t.Fatalf("%s %s: refusal=%q", door.name, name, refusal)
			}
			plan := f.planVersion(t, task.ID)
			if got := plan.ReviewSeats; (tc.want == 0) != (got == nil) || (got != nil && *got != tc.want) {
				t.Fatalf("%s %s: stored seats=%v, want %d", door.name, name, got, tc.want)
			}
			if plan.Approved != (fields["pause_plan"] != true) {
				t.Fatalf("%s %s: approved=%t", door.name, name, plan.Approved)
			}
		}
	}
}

// TestIntakePlanReviewSeatsRefusals proves each refused count writes nothing
// and calls no title generator on every surface, and that a count below the
// task's minimum keeps its own code, also for a plan its filer approves
// (req-task-plan-state AC-2.7; req-review-gates-evidence AC-2.8).
func TestIntakePlanReviewSeatsRefusals(t *testing.T) {
	f := newSessionIntakeFixture(t)
	f.setReviewSeats(2)
	for _, door := range f.intakeDoors(humanIntakeToken(core.WorkspaceRoleOperator)) {
		used := "used-" + door.name
		if _, _, refusal := door.file(t, used, map[string]any{"plan": intakeTestPlan}); refusal != "" {
			t.Fatal(refusal)
		}
		for name, tc := range map[string]struct {
			fields map[string]any
			code   string
		}{
			"null":                   {map[string]any{"plan_review_seats": nil}, invalidPlanIntake},
			"null alias":             {map[string]any{"review_seats": nil}, invalidPlanIntake},
			"text":                   {map[string]any{"plan_review_seats": "3"}, invalidPlanIntake},
			"boolean":                {map[string]any{"plan_review_seats": true}, invalidPlanIntake},
			"fraction":               {map[string]any{"plan_review_seats": 2.5}, invalidPlanIntake},
			"zero":                   {map[string]any{"plan_review_seats": 0}, invalidPlanIntake},
			"negative alias":         {map[string]any{"review_seats": -1}, invalidPlanIntake},
			"over the maximum":       {map[string]any{"plan_review_seats": maxReviewSeats + 1}, invalidPlanIntake},
			"disagreeing aliases":    {map[string]any{"plan_review_seats": 3, "review_seats": 4}, invalidPlanIntake},
			"one valid, one invalid": {map[string]any{"plan_review_seats": 3, "review_seats": "3"}, invalidPlanIntake},
			"no plan":                {map[string]any{"plan": nil, "plan_review_seats": 3}, invalidPlanIntake},
		} {
			fields := map[string]any{"plan": intakeTestPlan}
			for key, value := range tc.fields {
				fields[key] = value
			}
			if name == "no plan" {
				delete(fields, "plan")
			}
			for _, key := range []string{"fresh-" + door.name, used} {
				tasks, titles, notified := f.taskCount(t), f.titles.Load(), f.notified.Load()
				if _, _, refusal := door.file(t, key, fields); !strings.Contains(refusal, tc.code) {
					t.Fatalf("%s %s key %s: refusal=%q", door.name, name, key, refusal)
				}
				f.requireNoSideEffects(t, door.name+" "+name, tasks, titles, notified)
			}
		}
		for _, approved := range []bool{false, true} {
			fields := map[string]any{"plan": intakeTestPlan, "plan_review_seats": 1}
			if approved {
				if door.name == "mcp" {
					continue
				}
				fields["plan_approved"] = true
			}
			tasks, titles, notified := f.taskCount(t), f.titles.Load(), f.notified.Load()
			_, _, refusal := door.file(t, "below-"+door.name, fields)
			if !strings.Contains(refusal, planReviewSeatsBelowMinimum) || !strings.Contains(refusal, "minimum review seat count 2") {
				t.Fatalf("%s approved=%t: refusal=%q", door.name, approved, refusal)
			}
			f.requireNoSideEffects(t, door.name+" below the minimum", tasks, titles, notified)
		}
	}
	// A literal that only rounds to an integer is refused, not rounded.
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks?workspace_id=alpha", strings.NewReader(`{"body":"Rounded","repo":"api","plan":"x","plan_review_seats":2.99999999999999999}`))
	request.Header.Set("Authorization", "Bearer "+humanIntakeToken(core.WorkspaceRoleOperator))
	if result := f.serveIntake(t, request); result.status != http.StatusBadRequest || result.code() != invalidPlanIntake || !strings.Contains(result.body, "plan_review_seats must be an integer") {
		t.Fatalf("rounded literal: status=%d body=%s", result.status, result.body)
	}
}

// TestIntakePlanReviewSeatsRetry proves a keyed retry compares the stated
// count with plan version 1 and not with the policy of today: a minimum raised
// after the filing refuses no matching retry (req-task-plan-state AC-2.7;
// req-intake-and-triage AC-2.1, AC-2.2).
func TestIntakePlanReviewSeatsRetry(t *testing.T) {
	f := newSessionIntakeFixture(t)
	for _, door := range f.intakeDoors(humanIntakeToken(core.WorkspaceRoleOperator)) {
		if !door.keyed {
			continue
		}
		f.setReviewSeats(1)
		seated, unseated := "seated-"+door.name, "unseated-"+door.name
		first, _, refusal := door.file(t, seated, map[string]any{"plan": intakeTestPlan, "plan_review_seats": 2})
		if refusal != "" {
			t.Fatal(refusal)
		}
		if _, _, refusal = door.file(t, unseated, map[string]any{"plan": intakeTestPlan}); refusal != "" {
			t.Fatal(refusal)
		}
		f.setReviewSeats(5)
		tasks, titles, notified := f.taskCount(t), f.titles.Load(), f.notified.Load()
		for _, field := range []string{"plan_review_seats", "review_seats"} {
			if again, created, refusal := door.file(t, seated, map[string]any{"plan": intakeTestPlan, field: 2}); refusal != "" || created || again.ID != first.ID {
				t.Fatalf("%s: retry with %s: created=%t refusal=%q", door.name, field, created, refusal)
			}
		}
		for name, tc := range map[string]struct {
			key    string
			fields map[string]any
		}{
			"another count":           {seated, map[string]any{"plan": intakeTestPlan, "plan_review_seats": 3}},
			"no count":                {seated, map[string]any{"plan": intakeTestPlan}},
			"a count where none was":  {unseated, map[string]any{"plan": intakeTestPlan, "plan_review_seats": 1}},
			"the same count, no plan": {unseated, nil},
		} {
			if _, _, refusal := door.file(t, tc.key, tc.fields); !strings.Contains(refusal, "already used by a different task") {
				t.Fatalf("%s: %s: refusal=%q", door.name, name, refusal)
			}
		}
		f.requireNoSideEffects(t, door.name+" retries", tasks, titles, notified)
	}
}
