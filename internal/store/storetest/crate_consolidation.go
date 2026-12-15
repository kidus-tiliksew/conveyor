package storetest

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func crateLinkPatch(taskID string) store.CratePatch {
	return store.CratePatch{ConsolidationTaskIDSet: true, ConsolidationTaskID: &taskID}
}

func crateStatePatch(state store.CrateState) store.CratePatch {
	return store.CratePatch{State: &state}
}

func consolidationRefusal(crateID, taskID string) func(error) bool {
	return func(err error) bool {
		var refusal *store.CrateConsolidationError
		return errors.As(err, &refusal) && refusal.CrateID == crateID && refusal.TaskID == taskID
	}
}

func intakeBranchRefusal(err error) bool {
	var refusal *store.TaskIntakeBranchError
	return errors.As(err, &refusal)
}

// requireCrateLink reads the crate through every crate read of the store and
// requires the same link, shipped value, and state from each: the detail
// read, both lists, and the insight inputs.
func requireCrateLink(t *testing.T, x Fixture, label, crateID, link string, shipped bool, state store.CrateState) {
	t.Helper()
	check := func(read string, crate store.Crate) {
		t.Helper()
		got := ""
		if crate.ConsolidationTaskID != nil {
			got = *crate.ConsolidationTaskID
		}
		if got != link || crate.Shipped != shipped || crate.State != state {
			t.Fatalf("%s: %s link=%q shipped=%v state=%s, want %q %v %s", label, read, got, crate.Shipped, crate.State, link, shipped, state)
		}
	}
	record, err := x.Backend.GetCrate(x.Context, crateID)
	requireOK(t, err)
	check("detail", record.Crate)
	crates, err := x.Backend.ListCrates(x.Context, store.CrateListQuery{})
	requireOK(t, err)
	rows, err := x.Backend.ListCratesWithBriefings(x.Context, store.CrateListQuery{})
	requireOK(t, err)
	for _, row := range rows {
		crates = append(crates, row.Crate)
	}
	found := 0
	for _, crate := range crates {
		if crate.ID == crateID {
			found++
			check("list", crate)
		}
	}
	if found != 2 {
		t.Fatalf("%s: the two lists hold the crate %d times, want 2", label, found)
	}
	inputs, err := x.Backend.ReadCrateInsightInputs(x.Context, crateID)
	requireOK(t, err)
	if inputs.Crate.Shipped != shipped {
		t.Fatalf("%s: insight shipped=%v, want %v", label, inputs.Crate.Shipped, shipped)
	}
}

// runCrateConsolidationLink holds every backend to the edit half of req-crates
// AC-7.8: a crate edit links only a member of the open crate, an omitted
// field keeps the link, null clears it, every read carries it, each change
// records its old and new value, and a refusal changes no row and no event.
func runCrateConsolidationLink(t *testing.T, x Fixture) {
	crate, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Linked"})
	requireOK(t, err)
	if crate.ConsolidationTaskID != nil {
		t.Fatalf("a new crate names consolidation task %s", *crate.ConsolidationTaskID)
	}
	other, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Other"})
	requireOK(t, err)
	member := crateTask(t, x, core.TaskRunning, crate.ID)
	second := crateTask(t, x, core.TaskRunning, crate.ID)
	elsewhere := crateTask(t, x, core.TaskRunning, other.ID)
	uncrated := crateTask(t, x, core.TaskRunning, "")

	// A crate of another workspace holds the foreign task, so only the
	// workspace rule can refuse it.
	workspace := x.Workspace + "-consolidation-other"
	system := store.WithActor(store.WithWorkspace(context.Background(), workspace), store.SystemActor())
	_, err = x.Backend.CreateWorkspace(system, workspace, "Consolidation other", &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}})
	requireOK(t, err)
	foreignCtx := store.WithWorkspace(x.Context, workspace)
	foreignCrate, err := x.Backend.CreateCrate(foreignCtx, store.CrateInput{Name: "Foreign"})
	requireOK(t, err)
	foreign := core.Task{ID: fixtureTaskID(), Workspace: workspace, Repo: "conveyor", Title: "Foreign", Body: "Foreign.", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(), Crate: &core.TaskCrate{ID: foreignCrate.ID}}
	foreign.Branch = "conveyor/task-" + foreign.ID
	requireOK(t, x.Backend.CreateTask(foreignCtx, foreign))

	closed, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Closed"})
	requireOK(t, err)
	closedMember := crateTask(t, x, core.TaskRunning, closed.ID)
	_, err = x.Backend.UpdateCrate(x.Context, closed.ID, crateStatePatch(store.CrateClosed))
	requireOK(t, err)

	requireRefused := func(label string) {
		t.Helper()
		before, events := crateSnapshot(t, x), len(crateEvents(t, x))
		closing := crateLinkPatch(member.ID)
		closing.State = func() *store.CrateState { s := store.CrateClosed; return &s }()
		renamed := crateLinkPatch(elsewhere.ID)
		renamed.Name = crateText("Never stored")
		for _, tc := range []struct {
			name  string
			id    string
			patch store.CratePatch
			check func(error) bool
		}{
			{"missing task", crate.ID, crateLinkPatch("261118-ffffff"), fieldRefusal("consolidation_task_id")},
			{"blank task", crate.ID, crateLinkPatch("  "), fieldRefusal("consolidation_task_id")},
			{"member of another crate", crate.ID, crateLinkPatch(elsewhere.ID), fieldRefusal("consolidation_task_id")},
			{"task in no crate", crate.ID, crateLinkPatch(uncrated.ID), fieldRefusal("consolidation_task_id")},
			{"task of another workspace", crate.ID, crateLinkPatch(foreign.ID), fieldRefusal("consolidation_task_id")},
			{"closed crate", closed.ID, crateLinkPatch(closedMember.ID), closedRefusal},
			{"link while closing", crate.ID, closing, closedRefusal},
			{"a valid field beside a refused link", crate.ID, renamed, fieldRefusal("consolidation_task_id")},
			{"missing crate", "crate-000000-000000", crateLinkPatch(member.ID), notFoundRefusal},
		} {
			if _, err := x.Backend.UpdateCrate(x.Context, tc.id, tc.patch); !tc.check(err) {
				t.Fatalf("%s, %s: err = %v", label, tc.name, err)
			}
		}
		if after := crateSnapshot(t, x); !reflect.DeepEqual(after, before) {
			t.Fatalf("%s: refusals changed crates:\nbefore %+v\nafter  %+v", label, before, after)
		}
		if after := len(crateEvents(t, x)); after != events {
			t.Fatalf("%s: refusals recorded %d crate events", label, after-events)
		}
	}
	requireRefused("with no link")
	if _, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Born linked", ConsolidationTaskID: &member.ID}); !fieldRefusal("consolidation_task_id")(err) {
		t.Fatalf("creation with a link err = %v", err)
	}

	requireChange := func(label string, old, want any) {
		t.Helper()
		events := crateEvents(t, x)
		last := events[len(events)-1]
		payload := decodeCratePayload(t, last)
		change, ok := payload.Changes["consolidation_task_id"]
		if last.Kind != store.CrateUpdatedEvent || last.ActorID == "" || payload.CrateID != crate.ID || !ok || len(payload.Changes) != 1 || change.Old != old || change.New != want {
			t.Fatalf("%s event = %s %+v, want old %v new %v", label, last.Kind, payload, old, want)
		}
	}
	linked, err := x.Backend.UpdateCrate(x.Context, crate.ID, crateLinkPatch(" "+member.ID+" "))
	requireOK(t, err)
	if linked.ConsolidationTaskID == nil || *linked.ConsolidationTaskID != member.ID || linked.TotalTaskCount != 2 {
		t.Fatalf("linked crate = %+v", linked)
	}
	requireChange("link", nil, member.ID)
	requireCrateLink(t, x, "linked", crate.ID, member.ID, false, store.CrateOpen)
	requireRefused("with a link")

	// An omitted field keeps the link, and the same value records nothing.
	_, err = x.Backend.UpdateCrate(x.Context, crate.ID, store.CratePatch{Name: crateText("Linked again")})
	requireOK(t, err)
	before := len(crateEvents(t, x))
	_, err = x.Backend.UpdateCrate(x.Context, crate.ID, crateLinkPatch(member.ID))
	requireOK(t, err)
	if after := len(crateEvents(t, x)); after != before {
		t.Fatalf("an equal link recorded %d events", after-before)
	}
	requireCrateLink(t, x, "renamed", crate.ID, member.ID, false, store.CrateOpen)

	// A person can replace and clear the link by an edit.
	_, err = x.Backend.UpdateCrate(x.Context, crate.ID, crateLinkPatch(second.ID))
	requireOK(t, err)
	requireChange("replace", member.ID, second.ID)
	_, err = x.Backend.UpdateCrate(x.Context, crate.ID, store.CratePatch{ConsolidationTaskIDSet: true})
	requireOK(t, err)
	requireChange("clear", second.ID, nil)
	requireCrateLink(t, x, "cleared", crate.ID, "", false, store.CrateOpen)

	// One edit can reopen a crate and link its member.
	reopen := crateLinkPatch(closedMember.ID)
	reopen.State = func() *store.CrateState { s := store.CrateOpen; return &s }()
	_, err = x.Backend.UpdateCrate(x.Context, closed.ID, reopen)
	requireOK(t, err)
	requireCrateLink(t, x, "reopened", closed.ID, closedMember.ID, false, store.CrateOpen)
}

// crateSnapshot is every crate row of the workspace by ID.
func crateSnapshot(t *testing.T, x Fixture) map[string]store.Crate {
	t.Helper()
	crates, err := x.Backend.ListCrates(x.Context, store.CrateListQuery{})
	requireOK(t, err)
	out := make(map[string]store.Crate, len(crates))
	for _, crate := range crates {
		out[crate.ID] = crate
	}
	return out
}

// runCrateConsolidationShipped holds every backend to req-crates AC-5.2 and
// AC-8.1: a linked open crate is shipped only while its consolidation task is
// merged, whatever its other members are, the merge leaves the crate open for
// later tasks, and an unlinked crate keeps the count rule.
func runCrateConsolidationShipped(t *testing.T, x Fixture) {
	branch := "crate/shipped-train"
	crate, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Train", Branch: &branch})
	requireOK(t, err)
	crateTask(t, x, core.TaskMerged, crate.ID)
	requireCrateLink(t, x, "every leaf merged, no link", crate.ID, "", true, store.CrateOpen)

	consolidation := crateTask(t, x, core.TaskApproved, crate.ID)
	_, err = x.Backend.UpdateCrate(x.Context, crate.ID, crateLinkPatch(consolidation.ID))
	requireOK(t, err)
	requireCrateLink(t, x, "every leaf merged, consolidation open", crate.ID, consolidation.ID, false, store.CrateOpen)

	// A closed consolidation task never merged, so the crate is not shipped
	// although no member is open.
	abandoned := crateTask(t, x, core.TaskClosed, crate.ID)
	finished, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Abandoned"})
	requireOK(t, err)
	crateTask(t, x, core.TaskMerged, finished.ID)
	dropped := crateTask(t, x, core.TaskClosed, finished.ID)
	requireCrateLink(t, x, "counts alone", finished.ID, "", true, store.CrateOpen)
	_, err = x.Backend.UpdateCrate(x.Context, finished.ID, crateLinkPatch(dropped.ID))
	requireOK(t, err)
	requireCrateLink(t, x, "closed consolidation", finished.ID, dropped.ID, false, store.CrateOpen)
	_, err = x.Backend.UpdateCrate(x.Context, finished.ID, store.CratePatch{ConsolidationTaskIDSet: true})
	requireOK(t, err)
	requireCrateLink(t, x, "closed consolidation cleared", finished.ID, "", true, store.CrateOpen)

	leaf := crateTask(t, x, core.TaskRunning, crate.ID)
	crateEventCount := len(crateEvents(t, x))
	crateInsightPerform(t, x, consolidation, core.TaskMergeConfirm)
	requireCrateLink(t, x, "consolidation merged, one leaf open", crate.ID, consolidation.ID, true, store.CrateOpen)
	record, err := x.Backend.GetCrate(x.Context, crate.ID)
	requireOK(t, err)
	if record.OpenTaskCount != 1 || record.MergedTaskCount != 2 || record.TotalTaskCount != 4 || record.ClosedAt != nil {
		t.Fatalf("counts changed with the link: %+v", record.Crate)
	}
	if after := len(crateEvents(t, x)); after != crateEventCount {
		t.Fatalf("the merge recorded %d crate events, want none", after-crateEventCount)
	}
	// The crate stays open, so a later task can still join and target its
	// branch (req-crates AC-8.1).
	later := crateMember(t, x, core.TaskQueued, crate.ID, branch)
	if got, err := x.Backend.GetTask(x.Context, later.ID); err != nil || got.TaskCrateID() != crate.ID || got.BaseBranch != branch {
		t.Fatalf("later task = %+v err=%v", got, err)
	}
	requireCrateLink(t, x, "after a later task", crate.ID, consolidation.ID, true, store.CrateOpen)

	// A link that matches no member never falls back to the counts.
	for _, id := range []string{leaf.ID, later.ID, abandoned.ID, consolidation.ID} {
		_, err = x.Backend.ClearTaskCrate(x.Context, id)
		requireOK(t, err)
	}
	requireCrateLink(t, x, "consolidation left the crate", crate.ID, consolidation.ID, false, store.CrateOpen)
	_, err = x.Backend.SetTaskCrate(x.Context, consolidation.ID, crate.ID, nil)
	requireOK(t, err)
	requireCrateLink(t, x, "consolidation came back", crate.ID, consolidation.ID, true, store.CrateOpen)

	// A person closes the crate. A closed crate is never shipped.
	_, err = x.Backend.UpdateCrate(x.Context, crate.ID, crateStatePatch(store.CrateClosed))
	requireOK(t, err)
	requireCrateLink(t, x, "closed", crate.ID, consolidation.ID, false, store.CrateClosed)
	_, err = x.Backend.UpdateCrate(x.Context, crate.ID, crateStatePatch(store.CrateOpen))
	requireOK(t, err)
	requireCrateLink(t, x, "reopened", crate.ID, consolidation.ID, true, store.CrateOpen)
}

func consolidationTask(x Fixture, crateID, branch string) core.Task {
	id := fixtureTaskID()
	return core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: "Consolidate " + id, Body: "Consolidate.", State: core.TaskQueued, NextStage: core.StageImplement,
		CreatedAt: time.Now().UTC(), BaseBranch: "main", Branch: branch, Crate: &core.TaskCrate{ID: crateID}}
}

func intakeBranchContext(x Fixture, branch string, consolidation bool) context.Context {
	return store.WithTaskIntakeBranch(x.Context, store.TaskIntakeBranch{Branch: branch, Consolidation: consolidation})
}

func createdPayload(t *testing.T, x Fixture, taskID string) store.TaskCreatedEvent {
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	for _, event := range events {
		if event.Kind == "task.created" {
			var created store.TaskCreatedEvent
			requireOK(t, jsonUnmarshal(event.Payload, &created))
			return created
		}
	}
	t.Fatalf("task %s has no task.created event", taskID)
	return store.TaskCreatedEvent{}
}

// runCrateConsolidationIntake holds every backend to the intake half of
// req-crates AC-7.8: one creation commits the task, its membership, the crate
// link, and the crate.updated event, also with attachments. task.created
// keeps the branch choice as the request stated it.
func runCrateConsolidationIntake(t *testing.T, x Fixture) {
	for _, tc := range []struct {
		name, crateBranch, stated, branch string
		attachments                       bool
	}{
		{"the crate branch by default", "crate/default-source", "", "crate/default-source", false},
		{"the crate branch stated", "crate/stated-source", "crate/stated-source", "crate/stated-source", false},
		{"another branch stated", "crate/other-source", "release/other", "release/other", false},
		{"a crate without a branch", "", "release/branchless", "release/branchless", false},
		{"attachments", "crate/attached-source", "", "crate/attached-source", true},
	} {
		input := store.CrateInput{Name: "Intake " + tc.name}
		if tc.crateBranch != "" {
			input.Branch = crateText(tc.crateBranch)
		}
		crate, err := x.Backend.CreateCrate(x.Context, input)
		requireOK(t, err)
		events := len(crateEvents(t, x))
		task := consolidationTask(x, crate.ID, tc.branch)
		ctx := intakeBranchContext(x, tc.stated, true)
		if tc.attachments {
			requireOK(t, x.Backend.CreateTaskWithAttachments(ctx, task, nil, store.TaskContextInput{}, []store.ArtifactUpload{{Name: "note.txt", ContentType: "text/plain", Content: []byte("note")}}))
		} else {
			requireOK(t, x.Backend.CreateTaskWithDependenciesAndContext(ctx, task, nil, store.TaskContextInput{}))
		}
		read, err := x.Backend.GetTask(x.Context, task.ID)
		requireOK(t, err)
		if read.Branch != tc.branch || read.BaseBranch != "main" || read.TaskCrateID() != crate.ID {
			t.Fatalf("%s: task = branch %s base %s crate %s", tc.name, read.Branch, read.BaseBranch, read.TaskCrateID())
		}
		requireCrateLink(t, x, tc.name, crate.ID, task.ID, false, store.CrateOpen)
		recorded := crateEvents(t, x)
		if len(recorded) != events+1 {
			t.Fatalf("%s: intake recorded %d crate events, want 1", tc.name, len(recorded)-events)
		}
		payload := decodeCratePayload(t, recorded[len(recorded)-1])
		if change := payload.Changes["consolidation_task_id"]; recorded[len(recorded)-1].Kind != store.CrateUpdatedEvent || payload.CrateID != crate.ID || len(payload.Changes) != 1 || change.Old != nil || change.New != task.ID {
			t.Fatalf("%s: crate event = %+v", tc.name, payload)
		}
		if created := createdPayload(t, x, task.ID); created.IntakeBranch != tc.stated || !created.Consolidation || created.BaseBranch != "main" {
			t.Fatalf("%s: task.created = %+v", tc.name, created)
		}
	}
	// An ordinary creation records neither field, as every older event does.
	if created := createdPayload(t, x, crateTask(t, x, core.TaskQueued, "").ID); created.IntakeBranch != "" || created.Consolidation {
		t.Fatalf("ordinary task.created = %+v", created)
	}
	plain := consolidationTask(x, "", "feature/stated")
	plain.Crate = nil
	requireOK(t, x.Backend.CreateTaskWithDependenciesAndContext(intakeBranchContext(x, "feature/stated", false), plain, nil, store.TaskContextInput{}))
	if created := createdPayload(t, x, plain.ID); created.IntakeBranch != "feature/stated" || created.Consolidation {
		t.Fatalf("stated branch task.created = %+v", created)
	}
}

// runCrateConsolidationIntakeRefusals holds every backend to the checks the
// creating transaction makes under its crate locks, so a caller that read an
// older crate cannot pass them. Each refusal leaves no task, link, or event
// (req-crates AC-7.8; req-task-branch-assignment AC-2.13).
func runCrateConsolidationIntakeRefusals(t *testing.T, x Fixture) {
	create := func(name, branch string) store.Crate {
		t.Helper()
		input := store.CrateInput{Name: name}
		if branch != "" {
			input.Branch = &branch
		}
		crate, err := x.Backend.CreateCrate(x.Context, input)
		requireOK(t, err)
		return crate
	}
	open := create("Open", "crate/open")
	otherCrate := create("Other", "crate/other")
	linked := create("Linked", "crate/linked")
	holder := crateTask(t, x, core.TaskRunning, linked.ID)
	_, err := x.Backend.UpdateCrate(x.Context, linked.ID, crateLinkPatch(holder.ID))
	requireOK(t, err)
	closed := create("Closed", "crate/closed")
	_, err = x.Backend.UpdateCrate(x.Context, closed.ID, crateStatePatch(store.CrateClosed))
	requireOK(t, err)
	occupant := consolidationTask(x, "", "release/occupied")
	occupant.Crate = nil
	requireOK(t, x.Backend.CreateTask(x.Context, occupant))
	inUse := func(err error) bool {
		var refusal *store.BranchInUseError
		return errors.As(err, &refusal) && refusal.OtherTaskID == occupant.ID
	}

	// An explicit crate branch is not unique, so two crates can share one. Only
	// the consolidated crate itself is left out of the branch check.
	sharedOpen, sharedOpenToo := create("Shared", "crate/shared"), create("Shared too", "crate/shared")
	sharedClosed, closedToo := create("Shared with a closed crate", "crate/shared-closed"), create("Closed too", "crate/shared-closed")
	_, err = x.Backend.UpdateCrate(x.Context, closedToo.ID, crateStatePatch(store.CrateClosed))
	requireOK(t, err)

	crates, events := crateSnapshot(t, x), len(crateEvents(t, x))
	for _, tc := range []struct {
		name, crateID, branch, stated string
		consolidation                 bool
		check                         func(error) bool
	}{
		{"missing crate", "crate-000000-000000", "release/a", "release/a", true, notFoundRefusal},
		{"closed crate", closed.ID, "crate/closed", "", true, closedRefusal},
		{"linked crate", linked.ID, "crate/linked", "", true, consolidationRefusal(linked.ID, holder.ID)},
		{"a default the crate no longer has", open.ID, "crate/older", "", true, intakeBranchRefusal},
		{"another crate's branch", open.ID, "crate/other", "crate/other", true, intakeBranchRefusal},
		{"a closed crate's branch", open.ID, "crate/closed", "crate/closed", true, intakeBranchRefusal},
		{"the crate branch without consolidation", open.ID, "crate/open", "crate/open", false, intakeBranchRefusal},
		{"a crate branch from no crate", "", "crate/other", "crate/other", false, intakeBranchRefusal},
		{"consolidation without a crate", "", "release/b", "release/b", true, intakeBranchRefusal},
		{"a default that a second open crate has", sharedOpen.ID, "crate/shared", "", true, intakeBranchRefusal},
		{"a stated branch that a second open crate has", sharedOpen.ID, "crate/shared", "crate/shared", true, intakeBranchRefusal},
		{"the same branch from the second crate", sharedOpenToo.ID, "crate/shared", "crate/shared", true, intakeBranchRefusal},
		{"a default that a closed crate has too", sharedClosed.ID, "crate/shared-closed", "", true, intakeBranchRefusal},
		{"a stated branch that a closed crate has too", sharedClosed.ID, "crate/shared-closed", "crate/shared-closed", true, intakeBranchRefusal},
		{"a shared branch without consolidation", sharedOpen.ID, "crate/shared", "crate/shared", false, intakeBranchRefusal},
		{"an occupied branch", open.ID, "release/occupied", "release/occupied", true, inUse},
	} {
		for _, attachments := range []bool{false, true} {
			task := consolidationTask(x, tc.crateID, tc.branch)
			if tc.crateID == "" {
				task.Crate = nil
			}
			ctx := intakeBranchContext(x, tc.stated, tc.consolidation)
			var err error
			if attachments {
				err = x.Backend.CreateTaskWithAttachments(ctx, task, nil, store.TaskContextInput{}, []store.ArtifactUpload{{Name: "note.txt", ContentType: "text/plain", Content: []byte("note")}})
			} else {
				err = x.Backend.CreateTaskWithDependenciesAndContext(ctx, task, nil, store.TaskContextInput{})
			}
			if !tc.check(err) {
				t.Fatalf("%s (attachments %v): err = %v", tc.name, attachments, err)
			}
			if _, err := x.Backend.GetTask(x.Context, task.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s (attachments %v) left a task: %v", tc.name, attachments, err)
			}
		}
	}
	if after := crateSnapshot(t, x); !reflect.DeepEqual(after, crates) {
		t.Fatalf("refusals changed crates:\nbefore %+v\nafter  %+v", crates, after)
	}
	if after := len(crateEvents(t, x)); after != events {
		t.Fatalf("refusals recorded %d crate events", after-events)
	}

	// A terminal task frees its branch for the next consolidation.
	crateInsightPerform(t, x, occupant, core.TaskCancel)
	requireOK(t, x.Backend.CreateTaskWithDependenciesAndContext(intakeBranchContext(x, "release/occupied", true), consolidationTask(x, open.ID, "release/occupied"), nil, store.TaskContextInput{}))
	// A crate that is the only one with its branch takes it, also when it got
	// there because the second crate gave the branch up.
	_, err = x.Backend.UpdateCrate(x.Context, sharedOpenToo.ID, store.CratePatch{BranchSet: true})
	requireOK(t, err)
	sole := consolidationTask(x, sharedOpen.ID, "crate/shared")
	requireOK(t, x.Backend.CreateTaskWithDependenciesAndContext(intakeBranchContext(x, "crate/shared", true), sole, nil, store.TaskContextInput{}))
	requireCrateLink(t, x, "sole owner of the branch", sharedOpen.ID, sole.ID, false, store.CrateOpen)
	// The other crate still takes its own branch.
	requireOK(t, x.Backend.CreateTaskWithDependenciesAndContext(intakeBranchContext(x, "", true), consolidationTask(x, otherCrate.ID, "crate/other"), nil, store.TaskContextInput{}))
}

// runCrateConsolidationIntakeRollback fails the creating transaction after it
// wrote the task, the membership, the link, and the crate event. Nothing
// remains, and the same creation then succeeds (req-crates AC-7.8).
func runCrateConsolidationIntakeRollback(t *testing.T, x Fixture) {
	fault := errors.New("injected consolidation failure")
	for _, attachments := range []bool{false, true} {
		branch := "crate/rollback"
		if attachments {
			branch = "crate/rollback-attached"
		}
		crate, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Rollback", Branch: &branch})
		requireOK(t, err)
		events := len(crateEvents(t, x))
		task := consolidationTask(x, crate.ID, branch)
		task.IntakeKey = "rollback-" + task.ID
		create := func(ctx context.Context) error {
			if attachments {
				return x.Backend.CreateTaskWithAttachments(ctx, task, nil, store.TaskContextInput{}, []store.ArtifactUpload{{Name: "note.txt", ContentType: "text/plain", Content: []byte("note")}})
			}
			return x.Backend.CreateTaskWithDependenciesAndContext(ctx, task, nil, store.TaskContextInput{})
		}
		ctx := intakeBranchContext(x, "", true)
		if err := create(store.WithCrateConsolidationFault(ctx, fault)); !errors.Is(err, fault) {
			t.Fatalf("attachments %v: faulted creation err = %v", attachments, err)
		}
		if _, err := x.Backend.GetTask(x.Context, task.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("attachments %v: faulted creation left a task: %v", attachments, err)
		}
		if _, found, err := x.Backend.GetTaskByIntakeKey(x.Context, task.IntakeKey); err != nil || found {
			t.Fatalf("attachments %v: faulted creation left its intake key: found=%v err=%v", attachments, found, err)
		}
		requireCrateLink(t, x, "after the fault", crate.ID, "", false, store.CrateOpen)
		if after := len(crateEvents(t, x)); after != events {
			t.Fatalf("attachments %v: faulted creation recorded %d crate events", attachments, after-events)
		}
		requireOK(t, create(ctx))
		requireCrateLink(t, x, "after the retry", crate.ID, task.ID, false, store.CrateOpen)
	}
}

// runCrateConsolidationIntakeRace lets several creations ask for one crate's
// consolidation at once, each from its own branch, so only the link can
// decide. Exactly one task and one link commit (req-crates AC-7.8).
func runCrateConsolidationIntakeRace(t *testing.T, x Fixture) {
	crate, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Race"})
	requireOK(t, err)
	const creators = 6
	tasks := make([]core.Task, creators)
	errs := make([]error, creators)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range tasks {
		tasks[i] = consolidationTask(x, crate.ID, "release/race-"+fixtureTaskID())
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = x.Backend.CreateTaskWithDependenciesAndContext(intakeBranchContext(x, tasks[i].Branch, true), tasks[i], nil, store.TaskContextInput{})
		}()
	}
	close(start)
	wg.Wait()
	winner := ""
	for i, err := range errs {
		if err == nil {
			if winner != "" {
				t.Fatalf("tasks %s and %s both won the consolidation", winner, tasks[i].ID)
			}
			winner = tasks[i].ID
		}
	}
	if winner == "" {
		t.Fatalf("no creation won the consolidation: %v", errs)
	}
	for i, err := range errs {
		if err == nil {
			continue
		}
		if !consolidationRefusal(crate.ID, winner)(err) {
			t.Fatalf("losing creation err = %v", err)
		}
		if _, err := x.Backend.GetTask(x.Context, tasks[i].ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("losing creation left a task: %v", err)
		}
	}
	record, err := x.Backend.GetCrate(x.Context, crate.ID)
	requireOK(t, err)
	if len(record.TaskIDs) != 1 || record.TaskIDs[0] != winner {
		t.Fatalf("members after the race = %v, want %s", record.TaskIDs, winner)
	}
	requireCrateLink(t, x, "after the race", crate.ID, winner, false, store.CrateOpen)
}
