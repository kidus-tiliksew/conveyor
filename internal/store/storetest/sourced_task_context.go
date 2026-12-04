package storetest

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func runSourcedTaskContextAttachment(t *testing.T, factory RequirementFactory) {
	t.Helper()
	st, ctx, ws := newRequirementFixture(t, factory)
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-sourced-" + core.NewTaskID(), Title: "Sourced"}, core.RequirementVersion{
		Content: "# Sourced\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Attach sourced context.\n```", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Attach sourced context."}},
	})
	requireOK(t, err)
	_, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version)
	requireOK(t, err)
	design, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-sourced-" + core.NewTaskID(), Title: "Sourced design", Category: "Architecture"}, core.SystemDesignVersion{Content: designContent("sourced"), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version)
	requireOK(t, err)

	newTask := func(state core.TaskState) core.Task {
		t.Helper()
		id := core.NewTaskID()
		task := core.Task{ID: id, Workspace: ws, Repo: "conveyor", Branch: "conveyor/task-" + id, Title: id, State: state}
		requireOK(t, st.CreateTask(ctx, task))
		return task
	}
	operatorTask := newTask(core.TaskRunning)
	sourcedTask := newTask(core.TaskRunning)
	_, err = st.UpdateTaskContext(ctx, operatorTask.ID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{requirement.ID}, DesignIDs: []string{design.ID}}})
	requireOK(t, err)
	attached, err := st.AttachSourcedTaskContext(ctx, sourcedTask.ID, []store.SourcedTaskContextAttachment{
		{Kind: store.TaskContextKindRequirement, ID: requirement.ID, Source: store.TaskContextSourceTriage, Justification: "Grounded."},
		{Kind: store.TaskContextKindSystemDesign, ID: design.ID, Source: store.TaskContextSourceTriage, Justification: "Governs."},
		{Kind: store.TaskContextKindRequirement, ID: requirement.ID, Source: store.TaskContextSourceTriage, Justification: "Duplicate in the call."},
	})
	requireOK(t, err)
	if len(attached) != 2 {
		t.Fatalf("attached=%+v, want requirement and design once", attached)
	}
	again, err := st.AttachSourcedTaskContext(ctx, sourcedTask.ID, []store.SourcedTaskContextAttachment{{Kind: store.TaskContextKindRequirement, ID: requirement.ID, Source: store.TaskContextSourcePlanning, Justification: "Already attached by the operator path."}})
	requireOK(t, err)
	if len(again) != 0 {
		t.Fatalf("dedupe attached=%+v", again)
	}
	events, err := st.ListEvents(ctx, sourcedTask.ID)
	requireOK(t, err)
	var designVersionPinned int
	for _, event := range events {
		var payload struct {
			ID            string `json:"id"`
			Version       int    `json:"version"`
			Source        string `json:"source"`
			Justification string `json:"justification"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil {
			continue
		}
		if event.Kind == store.TaskContextDesignAdded && payload.ID == design.ID {
			designVersionPinned = payload.Version
			if payload.Source != store.TaskContextSourceTriage || payload.Justification != "Governs." || payload.Version != designVersion.Version {
				t.Fatalf("design payload=%+v want version %d", payload, designVersion.Version)
			}
		}
	}
	if designVersionPinned == 0 {
		t.Fatal("design attachment missing")
	}
	links, err := st.ListLineageLinks(ctx)
	requireOK(t, err)
	type edge struct{ src, dst, kind string }
	count := map[edge]int{}
	for _, link := range links {
		if link.DstID == operatorTask.ID || link.DstID == sourcedTask.ID {
			count[edge{link.SrcID, link.DstID, link.Kind}]++
		}
	}
	for _, src := range []string{requirement.ID, design.ID} {
		if count[edge{src, operatorTask.ID, "serves"}]+count[edge{src, operatorTask.ID, "governs"}] == 0 {
			continue
		}
		op := 0
		so := 0
		for key, n := range count {
			if key.src == src && key.dst == operatorTask.ID {
				op += n
			}
			if key.src == src && key.dst == sourcedTask.ID {
				so += n
			}
		}
		if op == 0 || op != so {
			t.Fatalf("lineage for %s operator=%d sourced=%d counts=%v", src, op, so, count)
		}
	}
	_, err = st.UpdateTaskContext(ctx, sourcedTask.ID, store.TaskContextChange{Remove: store.TaskContextInput{RequirementIDs: []string{requirement.ID}}})
	requireOK(t, err)
	if _, err = st.AttachSourcedTaskContext(ctx, sourcedTask.ID, []store.SourcedTaskContextAttachment{{Kind: store.TaskContextKindRequirement, ID: "missing", Source: store.TaskContextSourceTriage, Justification: "no"}}); err == nil {
		t.Fatal("missing target attached")
	}
	closed := newTask(core.TaskClosed)
	if _, err = st.AttachSourcedTaskContext(ctx, closed.ID, []store.SourcedTaskContextAttachment{{Kind: store.TaskContextKindRequirement, ID: requirement.ID, Source: store.TaskContextSourceTriage, Justification: "closed"}}); !errors.Is(err, store.ErrTaskTerminal) {
		t.Fatalf("terminal error=%v", err)
	}
}
