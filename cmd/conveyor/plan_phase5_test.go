package main

import (
	"context"
	"strings"
	"testing"
)

func TestPlanApproveAllTasks(t *testing.T) {
	root := newPlanFixture(t)
	writePlanFile(t, root, "tasks/build.plan.md", planFixturePlan)
	writePlanFile(t, root, "tasks/second.md", "---\nrepo: conveyor\n---\n\nSecond task body.\n")
	writePlanFile(t, root, "tasks/second.plan.md", planFixturePlan)
	writePlanFile(t, root, "tasks/noplan.md", "---\nrepo: conveyor\n---\n\nNo plan task body.\n")

	// Reject extra args alongside --all-tasks.
	if _, err := runPlanCommand(t, "approve", root, "--all-tasks", "draft:task/build@sha256:00"); err == nil {
		t.Fatal("expected error when passing item args with --all-tasks")
	}

	// Approve all checked .plan.md tasks in one command.
	out, err := runPlanCommand(t, "approve", root, "--all-tasks")
	if err != nil {
		t.Fatalf("plan approve --all-tasks: %v\n%s", err, out)
	}
	if !strings.Contains(out, "approved draft:task/build@sha256:") || !strings.Contains(out, "approved draft:task/second@sha256:") {
		t.Fatalf("expected both planned tasks in output, got:\n%s", out)
	}
	if strings.Contains(out, "draft:task/noplan") {
		t.Fatalf("did not expect task without .plan.md to be approved, got:\n%s", out)
	}
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatalf("LoadPlanState: %v", err)
	}
	digests := planDigests(t, root)
	for _, id := range []string{"draft:task/build", "draft:task/second"} {
		if got := state.Approvals[id]; got != digests[id] {
			t.Fatalf("approval for %s = %q, want %q", id, got, digests[id])
		}
	}
	if _, ok := state.Approvals["draft:task/noplan"]; ok {
		t.Fatalf("unexpected approval recorded for draft:task/noplan")
	}

	// Draft with a check failure refuses --all-tasks and records nothing new.
	badRoot := newPlanFixture(t)
	writePlanFile(t, badRoot, "tasks/broken.md", "---\nrepo: conveyor\nconsolidation: true\n---\n\nMissing crate.\n")
	writePlanFile(t, badRoot, "tasks/broken.plan.md", planFixturePlan)
	if _, err := runPlanCommand(t, "approve", badRoot, "--all-tasks"); err == nil {
		t.Fatal("expected --all-tasks to fail when plan check fails")
	}
	badState, err := LoadPlanState(badRoot)
	if err != nil {
		t.Fatalf("LoadPlanState(badRoot): %v", err)
	}
	if len(badState.Approvals) != 0 {
		t.Fatalf("expected no approvals on failed check, got %v", badState.Approvals)
	}
}

func TestPlanTaskPhase5Fields(t *testing.T) {
	root := newPlanFixture(t)
	writePlanFile(t, root, "tasks/leaf.md", "---\nrepo: conveyor\ntitle: Explicit leaf title\nplan_review_seats: 2\nbranch: feature/custom\n---\n\nLeaf body.\n")
	writePlanFile(t, root, "tasks/leaf.plan.md", planFixturePlan)
	writePlanFile(t, root, "tasks/headed.md", "---\nrepo: conveyor\nreview_seats: 3\n---\n\n# Heading derived title\n\nBody.\n")
	writePlanFile(t, root, "tasks/headed.plan.md", planFixturePlan)
	writePlanFile(t, root, "tasks/consolidate.md", "---\nrepo: conveyor\ncrate: crate-261214-abcdef\nbase_branch: develop\nconsolidation: true\n---\n\nConsolidate crate.\n")

	draft := readPlanFixture(t, root)
	leafReq, err := BuildPlanItemRequest(draft.Item("draft:task/leaf")[0])
	if err != nil {
		t.Fatalf("leaf request: %v", err)
	}
	if leafReq.Body["title"] != "Explicit leaf title" || leafReq.Body["plan_review_seats"] != 2 || leafReq.Body["branch"] != "feature/custom" {
		t.Fatalf("leaf body = %#v", leafReq.Body)
	}

	headedReq, err := BuildPlanItemRequest(draft.Item("draft:task/headed")[0])
	if err != nil {
		t.Fatalf("headed request: %v", err)
	}
	if headedReq.Body["title"] != "Heading derived title" || headedReq.Body["plan_review_seats"] != 3 {
		t.Fatalf("headed body = %#v", headedReq.Body)
	}

	consolidateReq, err := BuildPlanItemRequest(draft.Item("draft:task/consolidate")[0])
	if err != nil {
		t.Fatalf("consolidate request: %v", err)
	}
	if consolidateReq.Body["consolidation"] != true || consolidateReq.Body["crate_id"] != "crate-261214-abcdef" || consolidateReq.Body["base_branch"] != "develop" {
		t.Fatalf("consolidate body = %#v", consolidateReq.Body)
	}

	// plan_review_seats without a .plan.md fails CheckPlanDraft.
	writePlanFile(t, root, "tasks/seats-no-plan.md", "---\nrepo: conveyor\nplan_review_seats: 2\n---\n\nBody.\n")
	draft2 := readPlanFixture(t, root)
	diags, err := CheckPlanDraft(context.Background(), draft2)
	if err != nil {
		t.Fatalf("CheckPlanDraft: %v", err)
	}
	foundSeatsErr := false
	for _, d := range diags {
		if d.ItemID == "draft:task/seats-no-plan" && strings.Contains(d.Reason, "plan_review_seats") {
			foundSeatsErr = true
		}
	}
	if !foundSeatsErr {
		t.Fatalf("expected plan_review_seats diagnostic, got %v", diags)
	}
}
