package nextaction

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func heldKitChange() *KitChange {
	return &KitChange{Kits: []string{"checkout", "refund"}, BaseSHA: "base", HeadSHA: "head", ChangeDigest: "digest"}
}

// The kit change comes after a conflict and before every merge row, and no
// merge setting hides it. Other states never show it.
//
// case: req-verification-kits AC-12.1
func TestKitChangePrecedence(t *testing.T) {
	now := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	held := CheckStatus{Hold: &CheckHold{Reason: CheckHoldFailed, Checks: []CheckRef{{Name: "e2e", State: "failed"}}}}
	approved := core.Task{ID: "t", Workspace: "w", State: core.TaskApproved}
	gated := approved
	gated.MergeApproval = true
	in := func(task core.Task, change func(*Input)) Input {
		input := Input{Task: task, KitChange: heldKitChange(), Now: now}
		if change != nil {
			change(&input)
		}
		return input
	}
	state := func(s core.TaskState, gate core.GateKind) core.Task {
		task := approved
		task.State, task.GateKind = s, gate
		return task
	}
	for name, c := range map[string]struct {
		in        Input
		kind      string
		secondary []string
	}{
		"gate off":                {in(approved, nil), KindKitChange, []string{KindMerging}},
		"gate off, failed check":  {in(approved, func(i *Input) { i.CheckStatus = held }), KindKitChange, []string{KindCheckHold, KindMerging}},
		"gate on":                 {in(gated, nil), KindKitChange, []string{KindMergeExecution}},
		"gate on, failed check":   {in(gated, func(i *Input) { i.CheckStatus = held }), KindKitChange, []string{KindMergeExecution}},
		"risk needs a person":     {in(approved, func(i *Input) { i.RiskHumanApprovals = 1 }), KindKitChange, []string{KindMergeExecution}},
		"conflict retries":        {in(gated, func(i *Input) { i.MergeConflict = MergeConflict{Open: true} }), KindRetrying, []string{KindKitChange, KindMergeExecution}},
		"conflict stopped":        {in(gated, func(i *Input) { i.MergeConflict = MergeConflict{Open: true, Exhausted: true} }), KindMergeConflict, []string{KindKitChange, KindMergeExecution}},
		"risk, conflict stopped":  {in(approved, func(i *Input) { i.RiskHumanApprovals, i.MergeConflict = 1, MergeConflict{Open: true, Exhausted: true} }), KindMergeConflict, []string{KindKitChange, KindMergeExecution}},
		"no change, gate off":     {in(approved, func(i *Input) { i.KitChange = nil }), KindMerging, nil},
		"no change, failed check": {in(approved, func(i *Input) { i.KitChange, i.CheckStatus = nil, held }), KindCheckHold, []string{KindMerging}},
		"no change, gate on":      {in(gated, func(i *Input) { i.KitChange = nil }), KindMergeExecution, nil},
		"merged":                  {in(state(core.TaskMerged, ""), nil), KindTerminal, nil},
		"closed":                  {in(state(core.TaskClosed, ""), nil), KindTerminal, nil},
		"parked":                  {in(state(core.TaskParked, ""), nil), KindParked, nil},
		"running":                 {in(state(core.TaskRunning, ""), nil), KindWorking, nil},
		"queued":                  {in(state(core.TaskQueued, ""), nil), KindWorking, nil},
		"person's merge gate":     {in(state(core.TaskAwaiting, core.GateKindMergeApproval), nil), KindMergeApproval, nil},
		"person's limit gate":     {in(state(core.TaskAwaiting, core.GateKindReviewBounceLimit), nil), KindReviewBounceLimit, nil},
	} {
		got := Project(c.in)
		var secondary []string
		for _, row := range got.Details.Secondary {
			secondary = append(secondary, row.Kind)
		}
		if got.Kind != c.kind || !slices.Equal(secondary, c.secondary) {
			t.Errorf("%s: %s then %v, want %s then %v", name, got.Kind, secondary, c.kind, c.secondary)
		}
		if (got.Details.KitChange != nil) != (c.kind == KindKitChange) {
			t.Errorf("%s: kit change details %+v", name, got.Details.KitChange)
		}
	}
}

func TestKitChangeStatesOneDecision(t *testing.T) {
	task := core.Task{ID: "t-1", Workspace: "team {id}/a", State: core.TaskApproved}
	in := Input{Task: task, KitChange: heldKitChange(), Capabilities: map[core.Capability]bool{core.CapabilityOperateGates: true}}
	got := Project(in)
	if got.Actor != ActorOperator || !got.Judgment || got.Deadline != nil || got.IfIgnored == "" || got.Label == "" {
		t.Fatalf("statement %+v", got)
	}
	for _, kit := range in.KitChange.Kits {
		if !strings.Contains(got.Summary, kit) || !strings.Contains(got.Question, kit) {
			t.Errorf("%s is not named: %q, %q", kit, got.Summary, got.Question)
		}
	}
	if !reflect.DeepEqual(got.Details.KitChange, in.KitChange) {
		t.Fatalf("details %+v", got.Details.KitChange)
	}
	// The workspace ID is escaped, so a placeholder or a slash inside it does
	// not change the route.
	const route = "/v1/workspaces/team%20%7Bid%7D%2Fa/tasks/t-1/verification-kit-changes"
	want := map[string]string{"approve_kit_change": route + "/approval", "reject_kit_change": route + "/rejection"}
	if len(got.Choices) != len(want) || len(got.Details.Refusals) != 0 {
		t.Fatalf("choices %+v, refusals %+v", got.Choices, got.Details.Refusals)
	}
	for _, choice := range got.Choices {
		if choice.Path != want[choice.ID] || choice.Method != "POST" || choice.Capability != string(core.CapabilityOperateGates) || !choice.Allowed || choice.Effect == "" {
			t.Errorf("choice %+v", choice)
		}
	}
	// A reader without the capability sees the same choices and holds neither.
	in.Capabilities = map[core.Capability]bool{core.CapabilityRequestChanges: true}
	for _, choice := range Project(in).Choices {
		if choice.Allowed {
			t.Errorf("%s is allowed without operate_gates", choice.ID)
		}
	}
	compact := CompactFrom(Project(in))
	if compact.Kind != got.Kind || compact.Summary != got.Summary || compact.Judgment != got.Judgment || compact.Actor != got.Actor {
		t.Fatalf("compact %+v", compact)
	}
}
