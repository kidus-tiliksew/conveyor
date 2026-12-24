package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
)

type recoverStatement02f0 struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Gate         string `json:"gate"`
	CurrentOrder string `json:"current_order"`
	Choices      []struct {
		ID        string `json:"id"`
		Method    string `json:"method"`
		Path      string `json:"path"`
		Direction string `json:"direction"`
		Command   string `json:"command"`
	} `json:"choices"`
}

func (s recoverStatement02f0) action() nextaction.NextAction {
	action := nextaction.NextAction{Kind: s.Kind, Label: "Label of " + s.Name, Details: nextaction.Details{GateKind: s.Gate}}
	if s.CurrentOrder != "" {
		action.CurrentOrder = &nextaction.OrderView{ID: s.CurrentOrder}
	}
	for _, choice := range s.Choices {
		action.Choices = append(action.Choices, nextaction.Choice{ID: choice.ID, Method: choice.Method, Path: choice.Path, Direction: choice.Direction})
	}
	return action
}

// statusStep02f0 is the whole step of a refusal that has no command to offer.
func statusStep02f0(taskID string) core.RefusalStep {
	return core.RefusalStep{
		Actor: core.RefusalOperator, Text: "There is no action to take here. Check the task status.",
		Tool: `get_task_status({"task_id":"` + taskID + `"})`, Command: "conveyor task status " + taskID,
	}
}

// The refusal offers, for each statement of the shared table, exactly the
// commands that the table states. The task status is held to the same table in
// cmd/conveyor, so the two outputs cannot differ.
func TestRecoverChoiceParity02f0(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "nextaction", "testdata", "choice_commands.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Task         string                 `json:"task"`
		Statements   []recoverStatement02f0 `json:"statements"`
		UnusualPaths []recoverStatement02f0 `json:"unusual_paths"`
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	if len(table.Statements) == 0 || len(table.UnusualPaths) == 0 {
		t.Fatal("the expected table is empty")
	}
	for _, statement := range slices.Concat(table.Statements, table.UnusualPaths) {
		t.Run(statement.Name, func(t *testing.T) {
			var want []string
			for _, choice := range statement.Choices {
				if choice.Command != "" && !slices.Contains(want, choice.Command) {
					want = append(want, choice.Command)
				}
			}
			action := statement.action()
			if got := taskRecoverAlternativeCommands(table.Task, action); !slices.Equal(got, want) {
				t.Fatalf("commands\n got %q\nwant %q", got, want)
			}
			wantStep := core.RefusalStep{Actor: core.RefusalOperator}
			switch len(want) {
			case 0:
				wantStep = statusStep02f0(table.Task)
			case 1:
				wantStep.Text, wantStep.Command = "Take the step that the task offers.", want[0]
			default:
				wantStep.Text = "Choose one of the steps that the task offers: " + strings.Join(want, "; ") + "."
			}
			if step := taskRecoverRefusal(table.Task, action).NextStep; step == nil || *step != wantStep {
				t.Fatalf("next step\n got %+v\nwant %+v", step, wantStep)
			}
		})
	}
}

// The text around the commands is fixed for no command, one command, and
// several. The refusal and its wrapped cause are compared whole.
func TestRecoverEnvelope02f0(t *testing.T) {
	choice := func(id, path string) nextaction.Choice { return nextaction.Choice{ID: id, Method: "POST", Path: path} }
	merge := choice("merge", "/v1/tasks/t-9/merge")
	closeTask := choice("close", "/v1/tasks/t-9/close")
	fix := choice("fix_merge_conflict", "/v1/tasks/t-9/merge-conflict-fix")
	confirm := choice("confirm:decision:DEC-3", "/v1/decisions/DEC-3/confirm")
	answer := choice("answer", "/v1/work-orders/o-1/recover")
	take := func(command string) core.RefusalStep {
		return core.RefusalStep{Actor: core.RefusalOperator, Text: "Take the step that the task offers.", Command: command}
	}
	for _, tc := range []struct {
		name, kind, label string
		choices           []nextaction.Choice
		step              core.RefusalStep
		run               string
	}{
		{"no choice has a command", "merge_conflict", "Merge conflict", []nextaction.Choice{fix},
			statusStep02f0("t-9"), "Run: conveyor task status t-9"},
		{"a command beside the choice without one", "merge_conflict", "Merge conflict", []nextaction.Choice{fix, merge},
			take("conveyor task merge t-9"), "Run: conveyor task merge t-9"},
		{"a question with only document choices", "agent_question", "Agent question", []nextaction.Choice{confirm},
			statusStep02f0("t-9"), "Run: conveyor task status t-9"},
		{"a question that offers nothing", "agent_question", "Agent question", nil,
			statusStep02f0("t-9"), "Run: conveyor task status t-9"},
		{"a question that offers an answer", "agent_question", "Agent question", []nextaction.Choice{confirm, answer},
			take(`conveyor order recover o-1 --direction "<answer>"`), `Run: conveyor order recover o-1 --direction "<answer>"`},
		{"the same command twice", "merge_execution", "Merge branch", []nextaction.Choice{merge, merge},
			take("conveyor task merge t-9"), "Run: conveyor task merge t-9"},
		{"several commands and a repeated one", "merge_execution", "Merge branch", []nextaction.Choice{merge, closeTask, merge},
			core.RefusalStep{Actor: core.RefusalOperator, Text: "Choose one of the steps that the task offers: conveyor task merge t-9; conveyor task close t-9."}, "Choose one of: conveyor task merge t-9; conveyor task close t-9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal := taskRecoverRefusal("t-9", nextaction.NextAction{Kind: tc.kind, Label: tc.label, Choices: tc.choices, CurrentOrder: &nextaction.OrderView{ID: "o-1"}})
			want := core.RefusalBody{
				Error:     "task_recover_" + tc.kind,
				Message:   "The task is not stopped, so there is nothing to recover. It is at this step: " + tc.label + ".",
				Unchanged: "Conveyor did not change the task.",
				NextStep:  &tc.step,
			}
			if got := refusal.Body(); !reflect.DeepEqual(got, want) {
				t.Fatalf("refusal\n got %+v step %+v\nwant %+v step %+v", got, got.NextStep, want, want.NextStep)
			}
			if got, want := refusal.Unwrap().Error(), "Task t-9 cannot be recovered right now because it is at "+tc.label+" ("+tc.kind+"). "+tc.run; got != want {
				t.Fatalf("cause\n got %q\nwant %q", got, want)
			}
		})
	}
}

// A refused recovery at a findings dispute offers both ways out, in the order
// that the task offers them. Rejecting closes the task, so a person must see
// that they can settle the findings instead.
func TestRecoverDispute02f0(t *testing.T) {
	server, st, ctx := newTaskRecoverTestServer(t)
	const id = "task-dispute"
	if err := st.CreateTask(ctx, core.Task{
		ID: id, Workspace: "demo", State: core.TaskAwaiting, GateKind: core.GateKindFindingDispute,
		NextStage: core.StageReview, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+id+"/next-action?workspace_id=demo", nil)
	request.Header.Set("Authorization", "Bearer token")
	statement := httptest.NewRecorder()
	server.Handler().ServeHTTP(statement, request)
	if statement.Code != http.StatusOK {
		t.Fatalf("next action status=%d want 200 body=%s", statement.Code, statement.Body)
	}
	var action nextaction.NextAction
	if err := json.Unmarshal(statement.Body.Bytes(), &action); err != nil {
		t.Fatal(err)
	}
	var offered []string
	for _, choice := range action.Choices {
		offered = append(offered, choice.ID+" "+choice.Method+" "+choice.Path)
	}
	wantOffered := []string{"adjudicate_findings POST /v1/tasks/" + id + "/adjudicate-findings", "reject POST /v1/tasks/" + id + "/review"}
	if action.Kind != nextaction.KindFindingDispute || !slices.Equal(offered, wantOffered) {
		t.Fatalf("%s offers\n got %q\nwant %q", action.Kind, offered, wantOffered)
	}

	before, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	response := doTaskRecoverRequest(server, id, `{"request_id":"recover-dispute-1"}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("status=%d want 409 body=%s", response.Code, response.Body)
	}
	refusal, ok := core.ParseRefusalBody(response.Body.Bytes())
	if !ok {
		t.Fatalf("body is not a refusal: %s", response.Body)
	}
	want := core.RefusalBody{
		Error:     "task_recover_finding_dispute",
		Message:   "The task is not stopped, so there is nothing to recover. It is at this step: Resolve finding dispute.",
		Unchanged: "Conveyor did not change the task.",
		NextStep: &core.RefusalStep{Actor: core.RefusalOperator, Text: "Choose one of the steps that the task offers: " +
			"conveyor task adjudicate " + id + ` --finding <id> --resolution <upheld|overruled|wont_fix> --rationale "<rationale>"; ` +
			"conveyor task reject " + id + " --reason <reason>."},
	}
	if !reflect.DeepEqual(refusal, want) {
		t.Fatalf("refusal\n got %+v step %+v\nwant %+v step %+v", refusal, refusal.NextStep, want, want.NextStep)
	}
	after, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("the refused recovery changed the task\nbefore %+v\nafter  %+v", before, after)
	}

	// The same read sees a change that the task does accept, so the equal
	// reads above mean that the refusal wrote nothing.
	request = httptest.NewRequest(http.MethodPost, "/v1/tasks/"+id+"/close?workspace_id=demo", strings.NewReader(`{"reason":"control"}`))
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", "application/json")
	control := httptest.NewRecorder()
	server.Handler().ServeHTTP(control, request)
	if control.Code != http.StatusOK {
		t.Fatalf("control close status=%d body=%s", control.Code, control.Body)
	}
	if changed, err := st.GetTask(ctx, id); err != nil || reflect.DeepEqual(changed, before) {
		t.Fatalf("the task read missed the control close: %+v err=%v", changed, err)
	}
}
