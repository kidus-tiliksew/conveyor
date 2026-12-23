package planning

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// A new requirement takes the stated category. A proposal for an existing
// document never changes one, and a refused call stores no version.
func TestPlanningToolsSetCategoryOnlyOnCreate(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	service := &Service{Store: st}
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-category", Goal: core.PlanningGoalOpen})
	if err != nil {
		t.Fatal(err)
	}
	finalize := func(args requirementArgs) (toolExecution, error) {
		return service.requirementTool(ctx, session, toolCall{ID: "finalize", Name: "finalize_requirement", ArgumentsJSON: jsonString(t, args)})
	}
	args := requirementArgs{
		Title: "Invoices", Category: "  Billing ", Prose: "# Invoices",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Invoices are numbered."}},
	}

	invalid := args
	invalid.Category = "Bill\ning"
	if _, err = finalize(invalid); err == nil {
		t.Fatal("a category with a line break was accepted")
	}
	if listed, listErr := st.ListRequirements(ctx, true); listErr != nil || len(listed) != 0 {
		t.Fatalf("refused create stored %+v err=%v", listed, listErr)
	}

	created, err := finalize(args)
	if err != nil {
		t.Fatal(err)
	}
	id := created.Produced.RequirementID
	stored, err := st.GetRequirement(ctx, id)
	if err != nil || stored.Category != "Billing" {
		t.Fatalf("created category=%q err=%v, want Billing", stored.Category, err)
	}

	revision := args
	revision.RequirementID, revision.Category, revision.Prose = id, "Payments", "# Invoices\n\nRevised."
	for _, name := range []string{"revise_requirement", "finalize_requirement"} {
		if _, err = service.requirementTool(ctx, session, toolCall{ID: "revise", Name: name, ArgumentsJSON: jsonString(t, revision)}); err == nil {
			t.Fatalf("%s accepted a changed category", name)
		}
	}
	stored, err = st.GetRequirement(ctx, id)
	versions, versionsErr := st.ListRequirementVersions(ctx, id)
	if err != nil || versionsErr != nil || stored.Category != "Billing" || len(versions) != 1 {
		t.Fatalf("after refused revision category=%q versions=%d errs=%v/%v", stored.Category, len(versions), err, versionsErr)
	}

	content := "# Runtime\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n```"
	design, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "component-runtime", Title: "Runtime", Category: "Component design"},
		core.SystemDesignVersion{DocumentID: "component-runtime", Content: content, Origin: core.SystemDesignOriginPlanning, OriginSessionID: session.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.systemDesignTool(ctx, session, toolCall{ID: "design", Name: "finalize_system_design", ArgumentsJSON: jsonString(t, systemDesignArgs{DocumentID: design.ID, Category: "Feature design", Content: content})})
	if err == nil {
		t.Fatal("finalize_system_design accepted a changed category")
	}
	designVersions, err := st.ListSystemDesignVersions(ctx, design.ID)
	if err != nil || len(designVersions) != 1 {
		t.Fatalf("design versions=%d err=%v, want 1", len(designVersions), err)
	}
}
