package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func runConfirmCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestConfirmAndDismissPositionalTargets(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	f.requirements["req-1"] = &planFakeRequirement{
		doc: core.Requirement{ID: "req-1", CurrentVersion: 2},
		versions: []core.RequirementVersion{
			{RequirementID: "req-1", Version: 1, Confirmed: true},
			{RequirementID: "req-1", Version: 2, Confirmed: true},
			{RequirementID: "req-1", Version: 3},
		},
	}
	f.designs["component-1"] = &planFakeDesign{
		doc: core.SystemDesign{ID: "component-1", CurrentVersion: 1},
		versions: []core.SystemDesignVersion{
			{DocumentID: "component-1", Version: 1, Confirmed: true},
			{DocumentID: "component-1", Version: 2},
		},
	}
	f.decisions["DEC-5"] = core.Decision{ID: "DEC-5", Status: core.DecisionProposed}
	f.decisions["DEC-6"] = core.Decision{ID: "DEC-6", Status: core.DecisionProposed}

	// Consistent If-Match on both requirement and system-design confirms.
	if out, err := runConfirmCommand(t, "confirm", "requirement", "req-1", "3"); err != nil {
		t.Fatalf("confirm requirement: %v\n%s", err, out)
	}
	if out, err := runConfirmCommand(t, "confirm", "system-design", "component-1", "2"); err != nil {
		t.Fatalf("confirm system-design: %v\n%s", err, out)
	}
	if len(f.ifMatchHeaders) != 2 || f.ifMatchHeaders[0] != "2" || f.ifMatchHeaders[1] != "1" {
		t.Fatalf("ifMatchHeaders = %v, want [2 1]", f.ifMatchHeaders)
	}
	if out, err := runConfirmCommand(t, "confirm", "decision", "DEC-5"); err != nil {
		t.Fatalf("confirm decision: %v\n%s", err, out)
	}
	if out, err := runConfirmCommand(t, "dismiss", "decision", "DEC-6"); err != nil {
		t.Fatalf("dismiss decision: %v\n%s", err, out)
	}
	if f.decisions["DEC-5"].Status != core.DecisionConfirmed {
		t.Fatalf("DEC-5 status = %s, want confirmed", f.decisions["DEC-5"].Status)
	}
	if f.decisions["DEC-6"].Status != core.DecisionDismissed {
		t.Fatalf("DEC-6 status = %s, want dismissed", f.decisions["DEC-6"].Status)
	}
}

func TestConfirmBundleChecksMembersAndDismisses(t *testing.T) {
	var approved, rejected bool
	bundle := core.PlanningBundle{
		ID:     "bundle-1",
		Status: core.PlanningBundlePending,
		Documents: []core.PlanningBundleDocument{
			{Kind: core.PlanningBundleRequirement, ID: "req-1", Version: 1},
			{Kind: core.PlanningBundleDecision, ID: "DEC-9"},
		},
	}
	decStatus := core.DecisionDismissed

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/planning-bundles/bundle-1":
			planFakeJSON(w, http.StatusOK, bundle)
		case "GET /v1/requirements/req-1":
			planFakeJSON(w, http.StatusOK, map[string]any{"requirement": core.Requirement{ID: "req-1", CurrentVersion: 1}})
		case "GET /v1/requirements/req-1/versions":
			planFakeJSON(w, http.StatusOK, []core.RequirementVersion{{RequirementID: "req-1", Version: 1, Confirmed: true}})
		case "GET /v1/decisions/DEC-9":
			planFakeJSON(w, http.StatusOK, core.Decision{ID: "DEC-9", Status: decStatus})
		case "POST /v1/planning-bundles/bundle-1/approve":
			approved = true
			bundle.Status = core.PlanningBundleApproved
			planFakeJSON(w, http.StatusOK, bundle)
		case "POST /v1/planning-bundles/bundle-1/reject":
			rejected = true
			bundle.Status = core.PlanningBundleRejected
			planFakeJSON(w, http.StatusOK, bundle)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CONVEYOR_ADDR", srv.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "plan-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")

	// Refuses before calling /approve when member DEC-9 is dismissed.
	if out, err := runConfirmCommand(t, "confirm", "bundle", "bundle-1"); err == nil || !strings.Contains(err.Error(), "was dismissed") {
		t.Fatalf("expected dismissed member refusal, got err=%v out=%s", err, out)
	}
	if approved {
		t.Fatal("approve endpoint was called despite dismissed member")
	}

	// Once member is confirmed, approve succeeds.
	decStatus = core.DecisionConfirmed
	if out, err := runConfirmCommand(t, "confirm", "bundle", "bundle-1"); err != nil {
		t.Fatalf("confirm bundle: %v\n%s", err, out)
	}
	if !approved {
		t.Fatal("expected approve endpoint to be called")
	}

	// Dismiss bundle calls /reject.
	if out, err := runConfirmCommand(t, "dismiss", "bundle", "bundle-1"); err != nil {
		t.Fatalf("dismiss bundle: %v\n%s", err, out)
	}
	if !rejected {
		t.Fatal("expected reject endpoint to be called")
	}
}

func TestConfirmDraftLayerOrderStrictBindingAndResume(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)

	// Mutually exclusive with positional args.
	if _, err := runConfirmCommand(t, "confirm", "--draft", root, "decision", "DEC-1"); err == nil {
		t.Fatal("expected error combining --draft and positional args")
	}

	// Refuses when no items in the draft have been pushed yet.
	if _, err := runConfirmCommand(t, "confirm", "--draft", root); err == nil || !strings.Contains(err.Error(), "no posted push record") {
		t.Fatalf("expected unpushed refusal, got %v", err)
	}

	// Partly pushed draft: push requirements only, confirm --draft skips unpushed layers and confirms req-demo.
	mustPushPlan(t, root, PlanLayerRequirements)
	partOut, err := runConfirmCommand(t, "confirm", "--draft", root)
	if err != nil {
		t.Fatalf("confirm --draft partly pushed: %v\n%s", err, partOut)
	}
	expectPlanLine(t, partOut, "confirmed req-demo (req-demo v1)")

	// Push decisions & system-designs, confirming decisions along the way.
	mustPushPlan(t, root, PlanLayerDecisions)
	f.confirmAll()
	mustPushPlan(t, root, PlanLayerSystemDesigns)

	// Reset req-demo & DEC-1 to pending in fake factory to test layer-ordered `confirm --draft` across all 3 layers!
	f.mu.Lock()
	f.requirements["req-demo"].doc.CurrentVersion = 0
	f.requirements["req-demo"].versions[0].Confirmed = false
	decID := planPushRecord(t, root, "draft:dec/use-cli").ServerID
	dec := f.decisions[decID]
	dec.Status = core.DecisionProposed
	f.decisions[decID] = dec
	f.mu.Unlock()

	// Modify req-demo locally -> digest mismatch refuses before any confirm call.
	beforeConfirmCalls := len(f.confirmCalls)
	origReq := readTestDraftFile(t, root, "requirements/req-demo.md")
	writePlanFile(t, root, "requirements/req-demo.md", origReq+"\nEdited.\n")
	if _, err := runConfirmCommand(t, "confirm", "--draft", root); err == nil || !strings.Contains(err.Error(), "changed since push") {
		t.Fatalf("expected digest mismatch refusal, got %v", err)
	}
	if len(f.confirmCalls) != beforeConfirmCalls {
		t.Fatalf("expected 0 new confirm calls on digest mismatch, got %v", f.confirmCalls[beforeConfirmCalls:])
	}

	// Restore req-demo and confirm all 3 layers in order: requirements -> decisions -> system-designs.
	f.confirmCalls = nil
	writePlanFile(t, root, "requirements/req-demo.md", origReq)
	out, err := runConfirmCommand(t, "confirm", "--draft", root)
	if err != nil {
		t.Fatalf("confirm --draft: %v\n%s", err, out)
	}
	wantOrder := []string{
		"requirement:req-demo:v1",
		"decision:" + decID,
		"system-design:feature-demo:v1",
	}
	if len(f.confirmCalls) != len(wantOrder) {
		t.Fatalf("confirmCalls = %v, want %v", f.confirmCalls, wantOrder)
	}
	for i := range wantOrder {
		if f.confirmCalls[i] != wantOrder[i] {
			t.Fatalf("confirmCalls[%d] = %q, want %q", i, f.confirmCalls[i], wantOrder[i])
		}
	}

	// Rerunning confirm --draft skips already-confirmed items cleanly.
	if out2, err := runConfirmCommand(t, "confirm", "--draft", root); err != nil {
		t.Fatalf("rerun confirm --draft: %v\n%s", err, out2)
	} else {
		expectPlanLine(t, out2, "req-demo: req-demo v1 already confirmed")
	}
}

func readTestDraftFile(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
