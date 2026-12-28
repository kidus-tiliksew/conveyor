package planning

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/corpus"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestPlanningDelegatesConfirmedCorpusReadsToSharedExecutor(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-planning-corpus", Title: "Shared corpus"}, core.RequirementVersion{
		Content: "# Shared corpus\n\nThe full planning body is explicit-read only.", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Planning and triage share corpus reads."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: st}

	planningList, err := service.executeTool(ctx, core.PlanningSession{}, toolCall{Name: corpus.ListRequirements, ArgumentsJSON: `{}`}, "")
	if err != nil {
		t.Fatal(err)
	}
	sharedList, err := (corpus.Executor{Store: st}).Execute(ctx, corpus.ListRequirements, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(planningList.Output, sharedList) {
		t.Fatalf("planning=%+v shared=%+v", planningList.Output, sharedList)
	}
	if strings.Contains(string(core.JSONPayload(planningList.Output)), "explicit-read only") {
		t.Fatal("planning list leaked body content")
	}

	planningRead, err := service.executeTool(ctx, core.PlanningSession{}, toolCall{Name: corpus.ReadRequirement, ArgumentsJSON: `{"requirement_id":"req-planning-corpus"}`}, "")
	if err != nil || !strings.Contains(string(core.JSONPayload(planningRead.Output)), "explicit-read only") {
		t.Fatalf("read=%+v err=%v", planningRead.Output, err)
	}
	if err = validatePlanningToolArguments(toolCall{Name: corpus.ReadRequirement, ArgumentsJSON: `{"requirement_id":"req-planning-corpus","version":1}`}, DefaultMaxToolBytes); err == nil {
		t.Fatal("planning accepted historical-version corpus arguments")
	}
}

func TestPlanningRejectsArchivedCorpusIDs(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	_, v, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-archived", Title: "Archive"}, core.RequirementVersion{Content: "# Archived", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Exclude archived authority."}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, "req-archived", v.Version); err != nil {
		t.Fatal(err)
	}
	if err = st.ArchiveRequirement(ctx, "req-archived", "operator", nil); err != nil {
		t.Fatal(err)
	}
	_, dv, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-archived", Title: "Archive", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Archived\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, "design-archived", dv.Version); err != nil {
		t.Fatal(err)
	}
	if err = st.ArchiveSystemDesign(ctx, "design-archived", "operator", nil); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: st}
	for _, call := range []toolCall{{Name: corpus.ReadRequirement, ArgumentsJSON: `{"requirement_id":"req-archived"}`}, {Name: corpus.ReadSystemDesign, ArgumentsJSON: `{"document_id":"design-archived"}`}} {
		if _, err = service.executeTool(ctx, core.PlanningSession{}, call, ""); err == nil || !strings.Contains(err.Error(), "is archived") {
			t.Fatalf("planning read %s: %v", call.Name, err)
		}
	}
}

func TestPlanningReadDecisionServesFullAuthorityText(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	propose := func(decision core.Decision) core.Decision {
		t.Helper()
		decision.Origin = core.DecisionOriginOperator
		proposed, err := st.ProposeDecision(ctx, decision)
		if err != nil {
			t.Fatal(err)
		}
		return proposed
	}
	confirm := func(id string) {
		t.Helper()
		if _, err := st.ConfirmDecision(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// The summary list shows only the first line, so the numbered rule on a
	// later line is reachable only through the full read.
	original := propose(core.Decision{Statement: "Rewrite confirmed documents in batches.", Context: "Original context.", AlternativesRejected: "Original alternative."})
	confirm(original.ID)
	current := propose(core.Decision{
		Statement:            "Rewrite confirmed documents in batches.\n\n1. Check removed rules for payments and refunds.",
		Context:              "Sensitive areas differ per repository.",
		AlternativesRejected: "A fixed list misses other repositories.",
		Supersedes:           original.ID,
	})
	confirm(current.ID)
	proposed := propose(core.Decision{Statement: "Pending choice.", Context: "Not yet authority.", AlternativesRejected: "None."})
	dismissed := propose(core.Decision{Statement: "Dismissed choice.", Context: "Never authority.", AlternativesRejected: "None."})
	if _, err := st.DismissDecision(ctx, dismissed.ID); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: st}
	read := func(id string) (toolExecution, error) {
		return service.executeTool(ctx, core.PlanningSession{}, toolCall{Name: "read_decision", ArgumentsJSON: `{"decision_id":" ` + id + ` "}`}, "")
	}

	for _, want := range []decisionRecord{
		{
			ID: current.ID, Status: core.DecisionConfirmed, Kind: core.DecisionStandard, AuthorKind: core.DecisionHuman, OwnerKind: core.DecisionHuman, Lifecycle: core.DecisionActive, Statement: current.Statement, Context: current.Context,
			AlternativesRejected: current.AlternativesRejected, Supersedes: original.ID,
		},
		{
			ID: original.ID, Status: core.DecisionSuperseded, Kind: core.DecisionStandard, AuthorKind: core.DecisionHuman, OwnerKind: core.DecisionHuman, Lifecycle: core.DecisionLapsed, Statement: original.Statement, Context: original.Context,
			AlternativesRejected: original.AlternativesRejected, SupersededBy: current.ID,
		},
	} {
		got, err := read(want.ID)
		if err != nil {
			t.Fatalf("read %s: %v", want.ID, err)
		}
		if !reflect.DeepEqual(got.Output, want) {
			t.Fatalf("read %s=%+v want %+v", want.ID, got.Output, want)
		}
	}

	for _, id := range []string{proposed.ID, dismissed.ID, "DEC-999"} {
		_, err := read(id)
		var infrastructure *planningInfrastructureError
		if !errors.Is(err, store.ErrNotFound) || errors.As(err, &infrastructure) {
			t.Fatalf("read %s must be a recoverable not-found error, got %v", id, err)
		}
	}
}
