package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestServedRequirementsForTaskReportsAuthorityTruncation(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	st := NewMemory()
	task := core.Task{ID: "authority-root", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	const authorityNodes = 8
	for i := 0; i < authorityNodes; i++ {
		if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "requirement.serves_confirmed", Payload: core.JSONPayload(map[string]any{
			"requirement_id": fmt.Sprintf("req-%03d", i),
		})}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := ServedRequirementsForTask(ctx, st, task.ID, authorityNodes)
	var budgetErr *AuthorityBudgetError
	if !errors.As(err, &budgetErr) || budgetErr.Limit != authorityNodes || budgetErr.TaskID != task.ID {
		t.Fatalf("budget error=%+v err=%v", budgetErr, err)
	}
}

// A requirement that serves many other tasks is a hub whose links the
// authority walk never needs: resolution reads only the roots' own links, so
// it returns the one requirement however many tasks the requirement serves
// (component-work-orders; req-260802-72fc68 AC-2.1).
func TestServedRequirementsForTaskIgnoresHubFanoutBeyondRoots(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	human := WithActor(ctx, Actor{ID: "operator", Role: core.ActorHuman})
	st := NewMemory()
	requirement, version, err := st.CreateRequirement(human, core.Requirement{ID: "req-authority-hub", Title: "Authority hub"}, core.RequirementVersion{
		Content: "# Authority hub", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Serve many tasks."}}, Origin: core.RequirementOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(human, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 300; index++ {
		task := core.Task{ID: fmt.Sprintf("authority-hub-task-%03d", index), Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
		if err = st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if _, err = st.UpdateTaskContext(ctx, task.ID, TaskContextChange{Add: TaskContextInput{RequirementIDs: []string{requirement.ID}}}); err != nil {
			t.Fatal(err)
		}
	}
	// 300 serving tasks exceed both the fan-out (64) and the node budget
	// (256) of the default authority walk.
	for _, taskID := range []string{"authority-hub-task-000", "authority-hub-task-299"} {
		served, err := ServedRequirementsForTask(ctx, st, taskID)
		if err != nil {
			t.Fatalf("task %s: %v", taskID, err)
		}
		if len(served.Requirements) != 1 || served.Requirements[0].ID != requirement.ID || served.Requirements[0].Version != version.Version {
			t.Fatalf("task %s served=%+v", taskID, served.Requirements)
		}
	}
}

// requirementTree answers requirement reads from fixed records, so a test can
// hold links that no store write accepts.
type requirementTree struct {
	Store
	parents     map[string]string
	unconfirmed map[string]bool
	failing     string
	reads       int
}

func (s *requirementTree) GetRequirement(_ context.Context, id string) (core.Requirement, error) {
	s.reads++
	if id == s.failing {
		return core.Requirement{}, ErrBackendOperation
	}
	if _, ok := s.parents[id]; !ok {
		return core.Requirement{}, ErrNotFound
	}
	return core.Requirement{ID: id, Title: "Title " + id, CurrentVersion: 1}, nil
}

func (s *requirementTree) GetRequirementVersion(_ context.Context, id string, version int) (core.RequirementVersion, error) {
	// Every version also names requirements that do not exist, beside its parent.
	// A delivery that followed one of them would fail each case.
	return core.RequirementVersion{RequirementID: id, Version: version, Confirmed: !s.unconfirmed[id], ParentID: s.parents[id],
		RequirementMetadata: core.RequirementMetadata{Format: core.RequirementFormatStory, RelatedRequirementIDs: []string{"related-to-" + id},
			LegacyReplacements: []core.RequirementReplacement{{SourceID: "REQ-1", TargetRequirementID: "replacement-of-" + id, TargetVersion: 1}}}}, nil
}

func TestServedRequirementParents(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	const limit = 8
	// chain-0 is the root and chain-7 is the eighth requirement.
	chain := map[string]string{"chain-0": ""}
	for i := 1; i <= limit; i++ {
		chain[fmt.Sprintf("chain-%d", i)] = fmt.Sprintf("chain-%d", i-1)
	}
	full := []string{"chain-0", "chain-1", "chain-2", "chain-3", "chain-4", "chain-5", "chain-6", "chain-7"}
	branches := map[string]string{"root": "", "area": "root", "left": "area", "right": "area", "left-child": "left", "other": ""}
	for name, c := range map[string]struct {
		parents     map[string]string
		served      []string
		unconfirmed string
		failing     string
		want        []string
		problem     string
		is          error
		budget      bool
	}{
		"a shared parent counts once":          {parents: branches, served: []string{"left", "right"}, want: []string{"area", "left", "right", "root"}},
		"a served parent of a served child":    {parents: branches, served: []string{"root", "left", "area"}, want: []string{"area", "left", "root"}},
		"exactly the limit":                    {parents: chain, served: []string{"chain-7"}, want: full},
		"exactly the limit through two links":  {parents: chain, served: []string{"chain-3", "chain-7"}, want: full},
		"one over the limit":                   {parents: chain, served: []string{"chain-8"}, budget: true},
		"an unconfirmed served requirement":    {parents: branches, served: []string{"left", "other"}, unconfirmed: "other", want: []string{"area", "left", "root"}},
		"an unconfirmed parent":                {parents: branches, served: []string{"left"}, unconfirmed: "area", problem: "requirement left names parent area, which has no confirmed version"},
		"a parent served without confirmation": {parents: branches, served: []string{"area", "left"}, unconfirmed: "area", problem: "requirement left names parent area, which has no confirmed version"},
		"a missing parent":                     {parents: map[string]string{"child": "gone"}, served: []string{"child"}, problem: "requirement child names parent gone, which does not exist"},
		"a failed parent read":                 {parents: branches, served: []string{"left"}, failing: "root", problem: "read parent root of requirement area", is: ErrBackendOperation},
		"its own parent":                       {parents: map[string]string{"a": "a"}, served: []string{"a"}, problem: "form a cycle at a"},
		"a cycle above the served requirement": {parents: map[string]string{"leaf": "a", "a": "b", "b": "a"}, served: []string{"leaf"}, problem: "form a cycle at a"},
	} {
		t.Run(name, func(t *testing.T) {
			st := &requirementTree{Store: NewMemory(), parents: c.parents, unconfirmed: map[string]bool{c.unconfirmed: true}, failing: c.failing}
			task := core.Task{ID: "tree-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			for _, id := range c.served {
				if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "requirement.serves_confirmed", Payload: core.JSONPayload(map[string]any{"requirement_id": id})}); err != nil {
					t.Fatal(err)
				}
			}
			served, err := ServedRequirementsForTask(ctx, st, task.ID, limit)
			if st.reads > limit {
				t.Fatalf("read %d requirements, want at most %d", st.reads, limit)
			}
			if c.want != nil {
				var got []string
				for _, requirement := range served.Requirements {
					got = append(got, requirement.ID)
				}
				if err != nil || !reflect.DeepEqual(got, c.want) {
					t.Fatalf("served=%v err=%v, want %v", got, err, c.want)
				}
				return
			}
			var budget *AuthorityBudgetError
			if err == nil || len(served.Requirements) != 0 || errors.As(err, &budget) != c.budget || !strings.Contains(err.Error(), c.problem) {
				t.Fatalf("served=%+v err=%v, want only %q", served.Requirements, err, c.problem)
			}
			if c.is != nil && !errors.Is(err, c.is) {
				t.Fatalf("err=%v, want %v", err, c.is)
			}
			// A broken link must not read as an unknown task.
			if errors.Is(err, ErrNotFound) {
				t.Fatalf("err=%v has the category of a missing task", err)
			}
		})
	}
}
