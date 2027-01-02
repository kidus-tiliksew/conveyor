package dispatch

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestRiskSelectionPins(t *testing.T) {
	requirements := []core.ServedRequirementContext{{ID: "req-a", Version: 3, Statements: []core.RequirementStatement{{AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1"}, {ID: "AC-1.1"}, {ID: "not a criterion"}}}}}}
	designs := []core.GovernanceDesignContext{{ID: "component-a", Version: 2}}
	pins, criteria := riskSelectionPins(requirements, designs)
	wantPins := []core.RiskEvidencePin{{Kind: "requirement", DocumentID: "req-a", Version: 3}, {Kind: "system_design", DocumentID: "component-a", Version: 2}}
	wantCriteria := []core.RiskEvidencePin{{Kind: "acceptance_criterion", DocumentID: "req-a", Version: 3, AcceptanceCriterionID: "AC-1.1"}}
	if !reflect.DeepEqual(pins, wantPins) || !reflect.DeepEqual(criteria, wantCriteria) {
		t.Fatalf("pins=%+v criteria=%+v", pins, criteria)
	}
	if pins, criteria := riskSelectionPins(nil, nil); pins == nil || criteria == nil || len(pins)+len(criteria) != 0 {
		t.Fatalf("no documents gave %+v %+v, want empty lists", pins, criteria)
	}
}

func TestRiskRequirementChanges(t *testing.T) {
	baseline := map[string]int{"req-kept": 2, "req-moved": 1, "req-gone": 4}
	current := map[string]int{"req-kept": 2, "req-moved": 3, "req-new": 1}
	later := riskRequirementChanges(baseline, current, false)
	want := []core.RiskChangedRequirement{
		{ID: "req-gone", Change: core.RiskRequirementRemoved, FromVersion: 4},
		{ID: "req-moved", Change: core.RiskRequirementVersionChanged, FromVersion: 1, ToVersion: 3},
		{ID: "req-new", Change: core.RiskRequirementAdded, ToVersion: 1},
	}
	if !reflect.DeepEqual(later, want) {
		t.Fatalf("later changes=%+v, want %+v", later, want)
	}
	// The first order compares with attachment records, so only a version
	// move of a requirement in both is a change.
	first := riskRequirementChanges(baseline, current, true)
	if !reflect.DeepEqual(first, want[1:2]) {
		t.Fatalf("first changes=%+v, want %+v", first, want[1:2])
	}
	if got := riskRequirementChanges(map[string]int{}, map[string]int{}, true); got == nil || len(got) != 0 {
		t.Fatalf("no change gave %+v, want an empty list", got)
	}
}

// Each submission records its own decisions, and its requirement changes are
// measured from the previous head risk order's recorded versions.
func TestHeadRiskOrderEvidence(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewMemory()
	task := riskTask(t, ctx, st, "risk-evidence", riskpolicy.ModeRecord)
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}
	batch := []core.Decision{{Kind: core.DecisionKind("standard"), Summary: "One queue owns job order", Statement: "Jobs queue in one place."}}
	first := HeadRiskOrderEvidence(ctx, st, cfg, task, batch)
	if len(first.Unavailable) != 0 || first.SelectionPins == nil || first.Criteria == nil || first.ChangedRequirements == nil || len(first.ChangedRequirements) != 0 {
		t.Fatalf("first evidence=%+v", first)
	}
	if !reflect.DeepEqual(first.ChangedDecisions, []core.RiskChangedDecision{{Kind: "standard", Summary: "One queue owns job order", Statement: "Jobs queue in one place."}}) {
		t.Fatalf("decisions=%+v", first.ChangedDecisions)
	}
	// A refresh records no decision.
	if refresh := HeadRiskOrderEvidence(ctx, st, cfg, task, nil); refresh.ChangedDecisions == nil || len(refresh.ChangedDecisions) != 0 {
		t.Fatalf("refresh decisions=%+v, want an empty list", refresh.ChangedDecisions)
	}
	// A previous head order recorded a requirement that the task no longer
	// serves, so the next submission reports its removal.
	previous := first.Clone()
	previous.SelectionPins = []core.RiskEvidencePin{{Kind: "requirement", DocumentID: "req-old", Version: 2}}
	_, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (store.HeadRiskOrderResult, error) {
		return st.EnsureHeadRiskOrderCommand(ctx, lease, store.HeadRiskOrderRequest{TaskID: task.ID, Subject: core.RiskOrderSubject{HeadSHA: strings.Repeat("1", 40), BaseSHA: strings.Repeat("b", 40)},
			ChangedPaths: []string{"a.go"}, Evidence: previous, QueueTimeout: time.Hour})
	})
	if err != nil {
		t.Fatal(err)
	}
	second := HeadRiskOrderEvidence(ctx, st, cfg, task, nil)
	if !reflect.DeepEqual(second.ChangedRequirements, []core.RiskChangedRequirement{{ID: "req-old", Change: core.RiskRequirementRemoved, FromVersion: 2}}) {
		t.Fatalf("second changes=%+v", second.ChangedRequirements)
	}
}

// The dispatcher's GitHub file reader pairs only with its GitHub path reader.
func TestChangedFilesReaderPairsWithThePathReader(t *testing.T) {
	st := store.NewMemory()
	d := New(st, &config.Config{Workspace: "test"}, nil)
	if d.ChangedFilesReader() == nil {
		t.Fatal("the default readers are not paired")
	}
	d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) { return nil, nil }
	if d.ChangedFilesReader() != nil {
		t.Fatal("a replaced path reader kept GitHub's file reader")
	}
	called := false
	d.ReviewChangedFiles = func(context.Context, *config.Config, core.Task) ([]riskpolicy.FileLines, error) {
		called = true
		return nil, nil
	}
	if read := d.ChangedFilesReader(); read == nil {
		t.Fatal("a replaced file reader was dropped")
	} else if _, _ = read(context.Background(), nil, core.Task{}); !called {
		t.Fatal("the replaced file reader was not the one returned")
	}
	if (&Dispatcher{}).ChangedFilesReader() != nil {
		t.Fatal("a dispatcher without readers returned one")
	}
}
