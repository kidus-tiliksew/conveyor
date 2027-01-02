package storetest

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runPlanningArtifactConformance proves that every backend attaches a
// planning file to an open task or crate before work starts, lists it by its
// owner apart from other roles, keeps it inside its workspace, and refuses a
// claimed task, a finished task, a closed crate, and the ordinary write.
func runPlanningArtifactConformance(t *testing.T, factory Factory) {
	x := factory.fresh(t, nil)
	st, ctx := x.Backend, x.Context
	requireRefusal := func(t *testing.T, label string, err error, want string) {
		t.Helper()
		var refusal *store.ArtifactRefusal
		if !errors.As(err, &refusal) || !bytes.Contains([]byte(err.Error()), []byte(want)) {
			t.Fatalf("%s: err = %v, want an artifact refusal naming %q", label, err, want)
		}
	}
	suite := []byte(`{"cases":[{"id":"CASE-1","steps":["open the page"]}]}`)
	mockup := []byte("<!doctype html><html><body><script>alert(1)</script><p>Mockup</p></body></html>")

	open := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageImplement)
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Planning files " + core.NewTaskID()})
	requireOK(t, err)

	onTask, err := st.AttachPlanningArtifact(ctx, core.Artifact{Name: "suite.cases.json", ContentType: "application/json; charset=utf-8", TaskID: open}, suite)
	requireOK(t, err)
	if onTask.Role != core.ArtifactRolePlanningContext || onTask.TaskID != open || onTask.ContentType != "application/json" || onTask.SizeBytes != int64(len(suite)) {
		t.Fatalf("task planning file = %+v", onTask)
	}
	onCrate, err := st.AttachPlanningArtifact(ctx, core.Artifact{Name: "mockup.html", ContentType: "text/html", CrateID: crate.ID}, mockup)
	requireOK(t, err)
	if onCrate.Role != core.ArtifactRolePlanningContext || onCrate.CrateID != crate.ID || onCrate.TaskID != "" || onCrate.ContentType != "text/html" {
		t.Fatalf("crate planning file = %+v", onCrate)
	}
	// A repeated attach of the same bytes keeps one link.
	again, err := st.AttachPlanningArtifact(ctx, core.Artifact{Name: "mockup-again.html", ContentType: "text/html", CrateID: crate.ID}, mockup)
	requireOK(t, err)
	if again.ID != onCrate.ID {
		t.Fatalf("repeated attach id = %s, want %s", again.ID, onCrate.ID)
	}
	// Ordinary task context of the same task stays apart from planning files.
	contextFile, err := st.CreateArtifact(ctx, core.Artifact{Name: "notes.txt", ContentType: "text/plain", TaskID: open}, []byte("ordinary task context"))
	requireOK(t, err)

	links, err := st.ListArtifactsForOwners(ctx, store.ArtifactOwners{TaskIDs: []string{open}, CrateIDs: []string{crate.ID}})
	requireOK(t, err)
	var planningLinks, crateLinks int
	for _, link := range links {
		if link.Role == core.ArtifactRolePlanningContext {
			planningLinks++
		}
		if link.CrateID == crate.ID {
			crateLinks++
		}
	}
	if len(links) != 3 || planningLinks != 2 || crateLinks != 1 {
		t.Fatalf("owner read = %+v, want the two planning files and the task context file", links)
	}
	selected, more := store.SelectPlanningArtifacts(links, open, crate.ID)
	if more || len(selected) != 2 || selected[0].ID != onTask.ID || selected[1].ID != onCrate.ID {
		t.Fatalf("selected planning files = %+v more=%v", selected, more)
	}
	for _, s := range selected {
		if s.ID == contextFile.ID {
			t.Fatal("task context was selected as a planning file")
		}
	}
	page, total, err := st.ListArtifactPage(ctx, store.PageQuery{Limit: 50})
	requireOK(t, err)
	found := false
	for _, row := range page {
		if row.ID == onCrate.ID && row.CrateID == crate.ID && row.Role == core.ArtifactRolePlanningContext {
			found = true
		}
	}
	if !found || total < 3 {
		t.Fatalf("listing page of %d rows did not name the crate link: %+v", total, page)
	}
	stored, content, err := st.GetArtifact(ctx, onCrate.ID)
	requireOK(t, err)
	if !bytes.Equal(content, mockup) || stored.ContentType != "text/html" {
		t.Fatalf("stored crate file = %+v, %d bytes", stored, len(content))
	}

	// Another workspace sees none of it and cannot attach to these owners.
	foreign := store.WithWorkspace(ctx, "foreign-"+x.Workspace)
	foreignLinks, err := st.ListArtifactsForOwners(foreign, store.ArtifactOwners{TaskIDs: []string{open}, CrateIDs: []string{crate.ID}})
	requireOK(t, err)
	if len(foreignLinks) != 0 {
		t.Fatalf("another workspace read %+v", foreignLinks)
	}
	_, err = st.AttachPlanningArtifact(foreign, core.Artifact{Name: "x.md", ContentType: "text/markdown", TaskID: open}, []byte("# x"))
	requireRefusal(t, "foreign task", err, "not found")
	_, err = st.AttachPlanningArtifact(foreign, core.Artifact{Name: "x.md", ContentType: "text/markdown", CrateID: crate.ID}, []byte("# x"))
	requireRefusal(t, "foreign crate", err, "not found")

	// The ordinary write refuses a planning file, and the planning write
	// refuses bad content and a second owner.
	_, err = st.CreateArtifact(ctx, core.Artifact{Name: "x.json", ContentType: "application/json", Role: core.ArtifactRolePlanningContext, TaskID: open}, suite)
	requireRefusal(t, "ordinary write", err, "planning file upload")
	_, err = st.AttachPlanningArtifact(ctx, core.Artifact{Name: "bad.json", ContentType: "application/json", TaskID: open}, []byte("{not json"))
	requireRefusal(t, "invalid JSON", err, "valid JSON")
	_, err = st.AttachPlanningArtifact(ctx, core.Artifact{Name: "two.md", ContentType: "text/markdown", TaskID: open, CrateID: crate.ID}, []byte("# two"))
	requireRefusal(t, "two owners", err, "not 2 of them")
	_, err = st.AttachPlanningArtifact(ctx, core.Artifact{Name: "none.md", ContentType: "text/markdown"}, []byte("# none"))
	requireRefusal(t, "no owner", err, "one task or one crate")
	_, err = st.CreateArtifact(ctx, core.Artifact{Name: "c.txt", ContentType: "text/plain", CrateID: crate.ID}, []byte("crate context"))
	requireRefusal(t, "crate task context", err, "only a planning file")

	// A finished task and a closed crate take no planning file.
	finished := createTask(t, st, ctx, x.Workspace, core.TaskClosed, core.StageImplement)
	_, err = st.AttachPlanningArtifact(ctx, core.Artifact{Name: "late.md", ContentType: "text/markdown", TaskID: finished}, []byte("# late"))
	requireRefusal(t, "finished task", err, "takes no planning file")
	closedState := store.CrateClosed
	_, err = st.UpdateCrate(ctx, crate.ID, store.CratePatch{State: &closedState})
	requireOK(t, err)
	_, err = st.AttachPlanningArtifact(ctx, core.Artifact{Name: "late.md", ContentType: "text/markdown", CrateID: crate.ID}, []byte("# late"))
	requireRefusal(t, "closed crate", err, "is closed")

	// A claimed implement order ends the attach window, and a release does
	// not reopen it.
	claimed := createTask(t, st, ctx, x.Workspace, core.TaskRunning, core.StageImplement)
	orderID, now := claimed+"-implement-1", time.Now().UTC().Truncate(time.Microsecond)
	requireOK(t, st.CreateJob(ctx, core.Job{ID: orderID, TaskID: claimed, Stage: core.StageImplement, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, core.WorkOrder{ID: orderID, TaskID: claimed, JobID: orderID, Stage: core.StageImplement, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}))
	_, err = st.AttachPlanningArtifact(ctx, core.Artifact{Name: "queued.md", ContentType: "text/markdown", TaskID: claimed}, []byte("# before the claim"))
	requireOK(t, err)
	_, err = ClaimWorkOrder(ctx, st, orderID, core.WorkOrderClaim{ClaimantID: "run:planning-files", SessionID: "session-" + orderID, ClientToken: "token-" + orderID,
		Agent: "claude-code", Model: "planning-files-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	_, err = st.AttachPlanningArtifact(ctx, core.Artifact{Name: "claimed.md", ContentType: "text/markdown", TaskID: claimed}, []byte("# after the claim"))
	requireRefusal(t, "claimed task", err, "has been claimed")
	_, err = ReleaseWorkerClaim(ctx, st, orderID, "", core.WorkOrderRelease{SessionID: "session-" + orderID, Reason: "stopped for the planning file test"})
	requireOK(t, err)
	_, err = st.AttachPlanningArtifact(ctx, core.Artifact{Name: "released.md", ContentType: "text/markdown", TaskID: claimed}, []byte("# after the release"))
	requireRefusal(t, "released task", err, "has been claimed")
}
