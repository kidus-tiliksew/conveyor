package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestPlanRevisePendingAmendmentAndDrop(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	baseContent := planRequirementText("Revised capability", "AC-1.1")
	f.requirements["req-rev"] = &planFakeRequirement{
		doc: core.Requirement{ID: "req-rev", Slug: "revised-capability", CurrentVersion: 1},
		versions: []core.RequirementVersion{
			{RequirementID: "req-rev", Version: 1, Content: baseContent, Confirmed: true},
		},
	}

	root := t.TempDir()
	writePlanFile(t, root, "requirements/req-rev.base.md", baseContent)
	writePlanFile(t, root, "requirements/req-rev.md", "---\nmode: revise\nbase_version: 1\n---\n"+planRequirementText("Revised capability", "AC-1.1", "AC-1.2"))

	// Push v2 (pending).
	out := mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "posted req-rev:", "req-rev v2 (pending)")

	// Amend req-rev locally while v2 is still pending -> pushes v3 beside v2 and records PendingVersions: [2].
	writePlanFile(t, root, "requirements/req-rev.md", "---\nmode: revise\nbase_version: 1\n---\n"+planRequirementText("Revised capability", "AC-1.1", "AC-1.2", "AC-1.3"))
	out = mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "posted req-rev:", "req-rev v3 (pending)")

	rec := planPushRecord(t, root, "req-rev")
	if rec.Version != 3 || len(rec.PendingVersions) != 1 || rec.PendingVersions[0] != 2 {
		t.Fatalf("push record = %+v, want Version=3 PendingVersions=[2]", rec)
	}

	// `plan drop` dismisses both pending v2 and pending v3, removes req-rev.md and req-rev.base.md, and clears state.
	dropOut, err := runConfirmCommand(t, "plan", "drop", root, "req-rev")
	if err != nil {
		t.Fatalf("plan drop: %v\n%s", err, dropOut)
	}
	expectPlanLine(t, dropOut, "dropped req-rev")
	if len(f.dismissCalls) != 2 || f.dismissCalls[0] != "requirement:req-rev:v2" || f.dismissCalls[1] != "requirement:req-rev:v3" {
		t.Fatalf("dismissCalls = %v, want [requirement:req-rev:v2 requirement:req-rev:v3]", f.dismissCalls)
	}
	for _, rel := range []string{"requirements/req-rev.md", "requirements/req-rev.base.md"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after drop (err=%v)", rel, err)
		}
	}
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Pushes["req-rev"]; ok {
		t.Fatalf("req-rev still in state.Pushes: %+v", state.Pushes)
	}
}

func TestPlanDropRefusesConfirmedAndResumesDropping(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)
	mustPushPlan(t, root, PlanLayerRequirements)

	// Confirm req-demo on server -> plan drop must refuse and keep local file & state intact.
	f.confirmAll()
	if _, err := runConfirmCommand(t, "plan", "drop", root, "req-demo"); err == nil || !strings.Contains(err.Error(), "already confirmed") {
		t.Fatalf("expected confirmed refusal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "requirements", "req-demo.md")); err != nil {
		t.Fatalf("req-demo.md removed despite confirmed refusal: %v", err)
	}
	if rec := planPushRecord(t, root, "req-demo"); rec.Phase != PlanPushPosted {
		t.Fatalf("req-demo phase = %q, want %q", rec.Phase, PlanPushPosted)
	}

	// Simulate a crash mid-drop on a task with .plan.md and a pending decision.
	mustPushPlan(t, root, PlanLayerDecisions)
	decID := planPushRecord(t, root, "draft:dec/use-cli").ServerID
	// Pre-dismiss DEC-1 on server so drop sees 409 already-dismissed and treats it as satisfied.
	f.setDecisionStatus(decID, core.DecisionDismissed)

	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	decRec := state.Pushes["draft:dec/use-cli"]
	decRec.Phase = PlanPushDropping
	decRec.DropIntentAt = &now
	state.Pushes["draft:dec/use-cli"] = decRec
	if err := SavePlanState(root, state); err != nil {
		t.Fatal(err)
	}

	// Drop the dropping decision and the unpushed task (with .plan.md sidecar).
	out, err := runConfirmCommand(t, "plan", "drop", root, "draft:dec/use-cli", "draft:task/build")
	if err != nil {
		t.Fatalf("plan drop resume: %v\n%s", err, out)
	}
	expectPlanLine(t, out, "dropped draft:dec/use-cli")
	expectPlanLine(t, out, "dropped draft:task/build")

	for _, rel := range []string{"decisions/use-cli.yaml", "tasks/build.md", "tasks/build.plan.md"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after drop (err=%v)", rel, err)
		}
	}
	after, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Approvals["draft:task/build"]; ok {
		t.Fatalf("draft:task/build still in state.Approvals: %+v", after.Approvals)
	}
}

func TestPlanStateBackwardCompatDecode(t *testing.T) {
	root := t.TempDir()
	legacy := `{"draft_id":"d-1","approvals":{"draft:task/a":"sha256:abc"},"pushes":{"req-1":{"digest":"sha256:123","phase":"posted","server_id":"req-1","version":1}}}`
	writePlanFile(t, root, ".plan/state.json", legacy)
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatalf("LoadPlanState legacy: %v", err)
	}
	rec := state.Pushes["req-1"]
	if rec.Phase != PlanPushPosted || rec.DropIntentAt != nil || len(rec.PendingVersions) != 0 {
		t.Fatalf("decoded legacy record = %+v", rec)
	}
	if _, err := json.Marshal(state); err != nil {
		t.Fatal(err)
	}
}

func TestPlanDropRefusesIntentAndCreatedTasks(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)

	// Record an intent phase for req-demo (simulating crash before posted saved).
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	state.Pushes["req-demo"] = PlanPushRecord{
		Digest:   state.Approvals["req-demo"],
		Phase:    PlanPushIntent,
		IntentAt: &now,
	}
	if err := SavePlanState(root, state); err != nil {
		t.Fatal(err)
	}
	if _, err := runConfirmCommand(t, "plan", "drop", root, "req-demo"); err == nil || !strings.Contains(err.Error(), "recorded intent") {
		t.Fatalf("expected intent refusal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "requirements", "req-demo.md")); err != nil {
		t.Fatalf("req-demo.md removed despite intent refusal: %v", err)
	}

	// Clear intent, push through tasks, and verify plan drop refuses a created task.
	delete(state.Pushes, "req-demo")
	if err := SavePlanState(root, state); err != nil {
		t.Fatal(err)
	}
	pushPlanThrough(t, f, root, PlanLayerTasks)
	mustPushPlan(t, root, PlanLayerTasks)

	if _, err := runConfirmCommand(t, "plan", "drop", root, "draft:task/build"); err == nil || !strings.Contains(err.Error(), "already created on the server") {
		t.Fatalf("expected created-task refusal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "tasks", "build.md")); err != nil {
		t.Fatalf("tasks/build.md removed despite created-task refusal: %v", err)
	}
}
