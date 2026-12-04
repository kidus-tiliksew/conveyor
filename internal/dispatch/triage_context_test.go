package dispatch

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func newTriageContextFixture(t *testing.T) (*Dispatcher, core.Task, core.Requirement, core.SystemDesign) {
	t.Helper()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "dispatcher", Role: core.ActorSystem})
	st := store.NewMemory()
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-triage-context", Title: "Triage context"}, core.RequirementVersion{
		Content: "# Triage context\n\nTasks are grounded in confirmed intent.", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Triage attaches grounded context."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	design, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-triage-context", Title: "Triage context design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Triage context design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "triage-context-task", Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	return New(st, nil, nil), task, requirement, design
}

func TestTriageAttachesRequirementAndDesign(t *testing.T) {
	d, task, requirement, design := newTriageContextFixture(t)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "dispatcher", Role: core.ActorSystem})
	d.attachTriageContext(ctx, task, pipeline.Triage{
		RequirementProposals:  []pipeline.ContextProposal{{ID: requirement.ID, Justification: "REQ-1 requires grounded triage."}},
		SystemDesignProposals: []pipeline.ContextProposal{{ID: design.ID, Justification: "The confirmed body governs dispatch."}},
	})
	proposals, err := d.Store.ListTaskContextProposals(ctx, task.ID, core.TaskContextProposalProposed)
	if err != nil || len(proposals) != 0 {
		t.Fatalf("proposals=%+v err=%v, want none", proposals, err)
	}
	events, err := d.Store.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, event := range events {
		if event.Kind != store.TaskContextRequirementAdded && event.Kind != store.TaskContextDesignAdded {
			continue
		}
		var payload struct {
			ID            string `json:"id"`
			Version       int    `json:"version"`
			Source        string `json:"source"`
			Justification string `json:"justification"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Source != store.TaskContextSourceTriage || payload.Justification == "" || payload.Version <= 0 {
			t.Fatalf("payload=%+v", payload)
		}
		seen[payload.ID] = true
	}
	if !seen[requirement.ID] || !seen[design.ID] {
		t.Fatalf("attached=%v", seen)
	}
}

func TestTriageDropsInvalidAndDedupes(t *testing.T) {
	d, task, requirement, design := newTriageContextFixture(t)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "dispatcher", Role: core.ActorSystem})
	if _, err := d.Store.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{requirement.ID}}}); err != nil {
		t.Fatal(err)
	}
	d.attachTriageContext(ctx, task, pipeline.Triage{RequirementProposals: []pipeline.ContextProposal{
		{ID: requirement.ID, Justification: "Already attached."},
		{ID: "req-missing", Justification: "Unknown."},
		{ID: design.ID, Justification: "  "},
	}, SystemDesignProposals: []pipeline.ContextProposal{
		{ID: design.ID, Justification: "The confirmed body governs dispatch."},
	}})
	events, err := d.Store.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var added int
	for _, event := range events {
		if event.Kind == store.TaskContextRequirementAdded || event.Kind == store.TaskContextDesignAdded {
			added++
		}
	}
	if added != 2 {
		t.Fatalf("attachment events=%d, want the operator requirement and the triage design", added)
	}
}
