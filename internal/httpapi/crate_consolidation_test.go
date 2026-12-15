package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// setRepoBases gives the fixture's repositories other base branches.
func (f *crateFixture) setRepoBases(api, ui string) {
	f.cfgMu.Lock()
	defer f.cfgMu.Unlock()
	copied := *f.cfg
	copied.Repos = []config.Repo{{Name: "api", Base: api}, {Name: "ui", Base: ui}}
	f.cfg = &copied
}

func (f *crateFixture) crateRow(t *testing.T, id string) store.Crate {
	t.Helper()
	status, raw := f.do(t, f.viewer, http.MethodGet, "/v1/crates/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("read crate status=%d body=%s", status, raw)
	}
	var crate store.Crate
	if err := json.Unmarshal(raw, &crate); err != nil {
		t.Fatal(err)
	}
	return crate
}

func (f *crateFixture) requireLink(t *testing.T, label, crateID, taskID string) {
	t.Helper()
	crate := f.crateRow(t, crateID)
	got := ""
	if crate.ConsolidationTaskID != nil {
		got = *crate.ConsolidationTaskID
	}
	if got != taskID || crate.State != store.CrateOpen {
		t.Fatalf("%s: link=%q state=%s, want %q on an open crate", label, got, crate.State, taskID)
	}
}

// TestCrateConsolidationPatch: PATCH /v1/crates/{id} links a member task,
// keeps the link when the field is omitted, clears it on null, serves the
// field on every read, also as null, and refuses every other value with a
// structured error that records nothing (req-crates AC-7.8).
func TestCrateConsolidationPatch(t *testing.T) {
	f := newCrateFixture(t)
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Train"})
	other := f.createCrate(t, f.editor, map[string]any{"name": "Other"})
	closed := f.createCrate(t, f.editor, map[string]any{"name": "Closed"})
	member, elsewhere, closedMember := f.task(t, crate.ID), f.task(t, other.ID), f.task(t, closed.ID)
	path := "/v1/crates/" + crate.ID
	if status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+closed.ID, `{"state":"closed"}`); status != http.StatusOK {
		t.Fatalf("close status=%d body=%s", status, raw)
	}
	for _, read := range []string{path, "/v1/crates"} {
		if status, raw := f.do(t, f.viewer, http.MethodGet, read, nil); status != http.StatusOK || !strings.Contains(string(raw), `"consolidation_task_id":null`) {
			t.Fatalf("%s without a link status=%d body=%s", read, status, raw)
		}
	}

	before := f.recorded(t)
	for _, tc := range []struct {
		name, path, body string
		status           int
		code             string
	}{
		{"number", path, `{"consolidation_task_id":7}`, http.StatusBadRequest, "invalid_crate"},
		{"blank", path, `{"consolidation_task_id":" "}`, http.StatusBadRequest, "invalid_crate"},
		{"missing task", path, `{"consolidation_task_id":"261118-ffffff"}`, http.StatusBadRequest, "invalid_crate"},
		{"member of another crate", path, `{"consolidation_task_id":"` + elsewhere.ID + `"}`, http.StatusBadRequest, "invalid_crate"},
		{"closed crate", "/v1/crates/" + closed.ID, `{"consolidation_task_id":"` + closedMember.ID + `"}`, http.StatusConflict, "crate_closed"},
		{"missing crate", "/v1/crates/crate-000000-000000", `{"consolidation_task_id":"` + member.ID + `"}`, http.StatusNotFound, "crate_not_found"},
	} {
		status, raw := f.do(t, f.editor, http.MethodPatch, tc.path, tc.body)
		refusal := crateErrorCode(t, raw)
		if status != tc.status || refusal["error"] != tc.code || (tc.code == "invalid_crate" && refusal["field"] != "consolidation_task_id") {
			t.Fatalf("%s status=%d body=%s", tc.name, status, raw)
		}
	}
	if status, raw := f.do(t, f.editor, http.MethodPost, "/v1/crates", map[string]any{"name": "Born linked", "consolidation_task_id": member.ID}); status != http.StatusBadRequest || crateErrorCode(t, raw)["field"] != "consolidation_task_id" {
		t.Fatalf("creation with a link status=%d body=%s", status, raw)
	}
	if after := f.recorded(t); after != before {
		t.Fatalf("refused edits recorded state:\nbefore %s\nafter  %s", before, after)
	}

	status, raw := f.do(t, f.editor, http.MethodPatch, path, `{"consolidation_task_id":"`+member.ID+`"}`)
	if status != http.StatusOK || !strings.Contains(string(raw), `"consolidation_task_id":"`+member.ID+`"`) {
		t.Fatalf("link status=%d body=%s", status, raw)
	}
	if status, raw := f.do(t, f.editor, http.MethodPatch, path, `{"name":"Renamed"}`); status != http.StatusOK {
		t.Fatalf("rename status=%d body=%s", status, raw)
	}
	f.requireLink(t, "an omitted field", crate.ID, member.ID)
	if status, raw := f.do(t, f.editor, http.MethodPatch, path, `{"consolidation_task_id":null}`); status != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", status, raw)
	}
	f.requireLink(t, "null", crate.ID, "")
}

// TestCrateConsolidationIntake: consolidation true creates the task and the
// link together. The branch defaults to the crate's branch, the base defaults
// to the repository's configured base and never to the crate's branch, and
// explicit values win. Ordinary members keep their defaults (req-crates
// AC-7.2, AC-7.8; req-task-branch-assignment AC-2.13).
func TestCrateConsolidationIntake(t *testing.T) {
	for _, tc := range []struct {
		name, crateBranch, repo string
		extra                   map[string]any
		branch, base            string
		multipart               bool
	}{
		{"defaults", "crate/one", "api", nil, "crate/one", "main", false},
		{"defaults on a repository with another base", "crate/two", "ui", nil, "crate/two", "trunk", false},
		{"explicit crate branch", "crate/three", "api", map[string]any{"branch": " crate/three "}, "crate/three", "main", false},
		{"explicit other branch", "crate/four", "api", map[string]any{"branch": "release/four"}, "release/four", "main", false},
		{"explicit base", "crate/five", "ui", map[string]any{"base_branch": "stable"}, "crate/five", "stable", false},
		{"a crate without a branch", "", "api", map[string]any{"branch": "release/six"}, "release/six", "main", false},
		{"multipart", "crate/seven", "api", nil, "crate/seven", "main", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCrateFixture(t)
			body := map[string]any{"name": "Train"}
			if tc.crateBranch != "" {
				body["branch"] = tc.crateBranch
			}
			crate := f.createCrate(t, f.editor, body)
			// OnCreate runs after the commit, so it already sees the link.
			linkedAtDispatch := ""
			f.server.OnCreate = func(ctx context.Context, _ string) {
				f.notified.Add(1)
				if record, err := f.store.(store.CrateStore).GetCrate(ctx, crate.ID); err == nil && record.ConsolidationTaskID != nil {
					linkedAtDispatch = *record.ConsolidationTaskID
				}
			}
			fields := map[string]any{"body": "Consolidate.", "repo": tc.repo, "crate_id": crate.ID, "consolidation": true}
			for key, value := range tc.extra {
				fields[key] = value
			}
			var created restIntakeResult
			if tc.multipart {
				created = f.postTaskMultipart(t, f.editor, fields, "consolidate")
			} else {
				created = f.postTaskJSON(t, f.editor, fields)
			}
			if created.status != http.StatusCreated || created.task.Branch != tc.branch || created.task.BaseBranch != tc.base || created.task.TaskCrateID() != crate.ID {
				t.Fatalf("status=%d branch=%q base=%q body=%s", created.status, created.task.Branch, created.task.BaseBranch, created.body)
			}
			f.requireLink(t, "after intake", crate.ID, created.task.ID)
			if linkedAtDispatch != created.task.ID || f.notified.Load() != 1 {
				t.Fatalf("dispatch saw link %q after %d calls, want %q after 1", linkedAtDispatch, f.notified.Load(), created.task.ID)
			}
		})
	}

	f := newCrateFixture(t)
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Train", "branch": "crate/ordinary"})
	leaf := f.postTaskJSON(t, f.editor, map[string]any{"body": "Leaf.", "repo": "api", "crate_id": crate.ID, "consolidation": false})
	if leaf.status != http.StatusCreated || leaf.task.BaseBranch != "crate/ordinary" || leaf.task.Branch != "conveyor/task-"+leaf.task.ID {
		t.Fatalf("ordinary member status=%d body=%s", leaf.status, leaf.body)
	}
	named := f.postTaskJSON(t, f.editor, map[string]any{"body": "Named.", "repo": "api", "crate_id": crate.ID, "branch": "feature/named"})
	if named.status != http.StatusCreated || named.task.BaseBranch != "crate/ordinary" || named.task.Branch != "feature/named" {
		t.Fatalf("member with a branch status=%d body=%s", named.status, named.body)
	}
	f.requireLink(t, "ordinary members", crate.ID, "")
}

// TestCrateConsolidationIntakeRefusals: each refused branch or consolidation
// request answers a structured error, calls no dispatch, and records nothing
// (req-crates AC-7.8; req-task-branch-assignment AC-2.13).
func TestCrateConsolidationIntakeRefusals(t *testing.T) {
	f := newCrateFixture(t)
	open := f.createCrate(t, f.editor, map[string]any{"name": "Open", "branch": "crate/open"})
	branchless := f.createCrate(t, f.editor, map[string]any{"name": "Branchless"})
	f.createCrate(t, f.editor, map[string]any{"name": "Other", "branch": "crate/other"})
	closed := f.createCrate(t, f.editor, map[string]any{"name": "Closed", "branch": "crate/closed"})
	if status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+closed.ID, `{"state":"closed"}`); status != http.StatusOK {
		t.Fatalf("close status=%d body=%s", status, raw)
	}
	linked := f.createCrate(t, f.editor, map[string]any{"name": "Linked", "branch": "crate/linked"})
	first := f.postTaskJSON(t, f.editor, map[string]any{"body": "First.", "repo": "api", "crate_id": linked.ID, "consolidation": true})
	occupant := f.postTaskJSON(t, f.editor, map[string]any{"body": "Occupant.", "repo": "api", "branch": "release/held"})
	if first.status != http.StatusCreated || occupant.status != http.StatusCreated {
		t.Fatalf("seed statuses %d %d: %s %s", first.status, occupant.status, first.body, occupant.body)
	}
	// The repository base moved onto a branch a crate already has, so only
	// the check at intake can refuse it.
	rebased := f.createCrate(t, f.editor, map[string]any{"name": "Rebased", "branch": "stable"})
	reserved := f.createCrate(t, f.editor, map[string]any{"name": "Reserved", "branch": "conveyor/task-261118-aaaaaa"})

	// Two crates can hold one explicit branch. The exception for a
	// consolidation task covers its own crate alone.
	shared := f.createCrate(t, f.editor, map[string]any{"name": "Shared", "branch": "crate/shared"})
	sharedToo := f.createCrate(t, f.editor, map[string]any{"name": "Shared too", "branch": "crate/shared"})
	sharedClosed := f.createCrate(t, f.editor, map[string]any{"name": "Shared with a closed crate", "branch": "crate/shared-closed"})
	closedToo := f.createCrate(t, f.editor, map[string]any{"name": "Closed too", "branch": "crate/shared-closed"})
	if status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+closedToo.ID, `{"state":"closed"}`); status != http.StatusOK {
		t.Fatalf("close status=%d body=%s", status, raw)
	}

	before, dispatched := f.recorded(t), f.notified.Load()
	for _, tc := range []struct {
		name, repo string
		fields     map[string]any
		status     int
		code       string
	}{
		{"branch is a number", "api", map[string]any{"branch": 7}, http.StatusBadRequest, invalidTaskBranch},
		{"branch is null", "api", map[string]any{"branch": nil}, http.StatusBadRequest, invalidTaskBranch},
		{"branch is blank", "api", map[string]any{"branch": "  "}, http.StatusBadRequest, invalidTaskBranch},
		{"branch twice", "api", map[string]any{"branch": "a", "BRANCH": "b"}, http.StatusBadRequest, invalidTaskBranch},
		{"consolidation is a string", "api", map[string]any{"consolidation": "true", "crate_id": open.ID}, http.StatusBadRequest, invalidConsolidation},
		{"consolidation is null", "api", map[string]any{"consolidation": nil}, http.StatusBadRequest, invalidConsolidation},
		{"consolidation without a crate", "api", map[string]any{"consolidation": true, "branch": "release/a"}, http.StatusBadRequest, invalidConsolidation},
		{"consolidation without any branch", "api", map[string]any{"consolidation": true, "crate_id": branchless.ID}, http.StatusBadRequest, invalidConsolidation},
		{"consolidation of a missing crate", "api", map[string]any{"consolidation": true, "crate_id": "crate-000000-000000"}, http.StatusNotFound, "crate_not_found"},
		{"consolidation of a closed crate", "api", map[string]any{"consolidation": true, "crate_id": closed.ID}, http.StatusConflict, "crate_closed"},
		{"consolidation of a linked crate", "api", map[string]any{"consolidation": true, "crate_id": linked.ID, "branch": "release/b"}, http.StatusConflict, crateConsolidationExists},
		{"illegal name", "api", map[string]any{"branch": "bad..name"}, http.StatusBadRequest, invalidTaskBranch},
		{"generated name", "api", map[string]any{"branch": "conveyor/task-261118-ffffff"}, http.StatusBadRequest, invalidTaskBranch},
		{"generated name from the crate", "api", map[string]any{"consolidation": true, "crate_id": reserved.ID}, http.StatusBadRequest, invalidTaskBranch},
		{"stated base", "api", map[string]any{"branch": "stage", "base_branch": "stage"}, http.StatusBadRequest, invalidTaskBranch},
		{"repository base", "api", map[string]any{"branch": "main", "base_branch": "stage"}, http.StatusBadRequest, invalidTaskBranch},
		{"repository base other than main", "ui", map[string]any{"branch": "trunk", "base_branch": "stage"}, http.StatusBadRequest, invalidTaskBranch},
		{"consolidation into the crate branch", "api", map[string]any{"consolidation": true, "crate_id": open.ID, "base_branch": "crate/open"}, http.StatusBadRequest, invalidTaskBranch},
		{"a crate's branch", "api", map[string]any{"branch": "crate/other"}, http.StatusConflict, invalidTaskBranch},
		{"a closed crate's branch", "api", map[string]any{"branch": "crate/closed"}, http.StatusConflict, invalidTaskBranch},
		{"the task's own crate branch without consolidation", "api", map[string]any{"branch": "crate/open", "crate_id": open.ID, "base_branch": "main"}, http.StatusConflict, invalidTaskBranch},
		{"another crate's branch for a consolidation", "api", map[string]any{"consolidation": true, "crate_id": open.ID, "branch": "crate/other"}, http.StatusConflict, invalidTaskBranch},
		{"the crate's own branch when a second open crate has it", "api", map[string]any{"consolidation": true, "crate_id": shared.ID}, http.StatusConflict, invalidTaskBranch},
		{"that branch stated", "api", map[string]any{"consolidation": true, "crate_id": shared.ID, "branch": "crate/shared"}, http.StatusConflict, invalidTaskBranch},
		{"the crate's own branch when a closed crate has it too", "api", map[string]any{"consolidation": true, "crate_id": sharedClosed.ID}, http.StatusConflict, invalidTaskBranch},
		{"that branch stated beside the closed crate", "api", map[string]any{"consolidation": true, "crate_id": sharedClosed.ID, "branch": "crate/shared-closed"}, http.StatusConflict, invalidTaskBranch},
		{"a shared crate branch without consolidation", "api", map[string]any{"branch": "crate/shared"}, http.StatusConflict, invalidTaskBranch},
		{"a branch an open task holds", "api", map[string]any{"branch": "release/held"}, http.StatusConflict, "branch_in_use"},
		{"a held branch for a consolidation", "api", map[string]any{"consolidation": true, "crate_id": open.ID, "branch": "release/held"}, http.StatusConflict, "branch_in_use"},
	} {
		fields := map[string]any{"body": "Refused " + tc.name + ".", "repo": tc.repo}
		for key, value := range tc.fields {
			fields[key] = value
		}
		if refused := f.postTaskJSON(t, f.editor, fields); refused.status != tc.status || refused.code() != tc.code {
			t.Fatalf("%s status=%d body=%s, want %d %s", tc.name, refused.status, refused.body, tc.status, tc.code)
		}
		if refused := f.postTaskMultipart(t, f.editor, fields, "refused "+tc.name); refused.status != tc.status || refused.code() != tc.code {
			t.Fatalf("%s multipart status=%d body=%s, want %d %s", tc.name, refused.status, refused.body, tc.status, tc.code)
		}
	}
	f.setRepoBases("stable", "trunk")
	if refused := f.postTaskJSON(t, f.editor, map[string]any{"body": "Rebased.", "repo": "api", "crate_id": rebased.ID, "consolidation": true, "base_branch": "stage"}); refused.status != http.StatusBadRequest || refused.code() != invalidTaskBranch {
		t.Fatalf("crate branch that became the base status=%d body=%s", refused.status, refused.body)
	}
	if after := f.recorded(t); after != before {
		t.Fatalf("refused intake recorded state:\nbefore %s\nafter  %s", before, after)
	}
	if after := f.notified.Load(); after != dispatched {
		t.Fatalf("refused intake dispatched %d tasks", after-dispatched)
	}

	// Each refusal left the crates unlinked, and the sole owner of a branch
	// takes it once the second crate gives it up.
	for _, id := range []string{shared.ID, sharedToo.ID, sharedClosed.ID} {
		f.requireLink(t, "shared branch refused", id, "")
	}
	if status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+sharedToo.ID, `{"branch":null}`); status != http.StatusOK {
		t.Fatalf("clear the second crate's branch status=%d body=%s", status, raw)
	}
	sole := f.postTaskJSON(t, f.editor, map[string]any{"body": "Sole owner.", "repo": "api", "crate_id": shared.ID, "consolidation": true, "branch": "crate/shared", "base_branch": "stage"})
	if sole.status != http.StatusCreated || sole.task.Branch != "crate/shared" {
		t.Fatalf("sole owner status=%d body=%s", sole.status, sole.body)
	}
	f.requireLink(t, "sole owner", shared.ID, sole.task.ID)

	// The same branch is free in another repository, and in this one once the
	// task that held it is closed.
	if created := f.postTaskJSON(t, f.editor, map[string]any{"body": "Other repository.", "repo": "ui", "branch": "release/held"}); created.status != http.StatusCreated {
		t.Fatalf("branch in another repository status=%d body=%s", created.status, created.body)
	}
	if _, err := taskops.New(f.store).Perform(f.ctx, occupant.task.ID, taskops.Command{Kind: core.TaskCancel}); err != nil {
		t.Fatal(err)
	}
	if created := f.postTaskJSON(t, f.editor, map[string]any{"body": "After the holder.", "repo": "api", "crate_id": open.ID, "consolidation": true, "branch": "release/held"}); created.status != http.StatusCreated {
		t.Fatalf("branch of a closed task status=%d body=%s", created.status, created.body)
	}
}

// TestCrateConsolidationIntakeRetry: a keyed retry compares the branch choice
// the first request stated. It returns the original task after the link
// exists and after later edits of the branch and the link, never dispatches
// twice, and a changed choice is a conflict (req-crates AC-7.8;
// req-task-branch-assignment AC-2.13).
func TestCrateConsolidationIntakeRetry(t *testing.T) {
	f := newCrateFixture(t)
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Train", "branch": "crate/retry"})
	request := func(extra map[string]any) map[string]any {
		fields := map[string]any{"body": "Consolidate.", "repo": "api", "crate_id": crate.ID, "consolidation": true}
		for key, value := range extra {
			if value == nil {
				delete(fields, key)
				continue
			}
			fields[key] = value
		}
		return fields
	}
	first := f.postTaskMultipart(t, f.editor, request(nil), "retry")
	if first.status != http.StatusCreated {
		t.Fatalf("first status=%d body=%s", first.status, first.body)
	}
	compare := func(label string) {
		t.Helper()
		before := f.recorded(t)
		if again := f.postTaskMultipart(t, f.editor, request(nil), "retry"); again.status != http.StatusOK || again.task.ID != first.task.ID {
			t.Fatalf("%s: equal retry status=%d body=%s", label, again.status, again.body)
		}
		for name, fields := range map[string]map[string]any{
			"a stated branch equal to the default": request(map[string]any{"branch": "crate/retry"}),
			"another branch":                       request(map[string]any{"branch": "release/retry"}),
			"no consolidation":                     request(map[string]any{"consolidation": false}),
			"consolidation omitted":                request(map[string]any{"consolidation": nil}),
		} {
			if again := f.postTaskMultipart(t, f.editor, fields, "retry"); again.status != http.StatusConflict {
				t.Fatalf("%s: retry with %s status=%d body=%s", label, name, again.status, again.body)
			}
		}
		if after := f.recorded(t); after != before {
			t.Fatalf("%s: retries recorded state:\nbefore %s\nafter  %s", label, before, after)
		}
		if f.notified.Load() != 1 {
			t.Fatalf("%s: dispatched %d times, want 1", label, f.notified.Load())
		}
	}
	compare("with the link")

	// Later edits change the task's branch, the crate's link, and the crate's
	// branch and state. None of them is what the retry compares.
	if _, err := f.store.(interface {
		AttachTaskBranch(context.Context, string, string) (core.Task, error)
	}).AttachTaskBranch(f.ctx, first.task.ID, "release/attached"); err != nil {
		t.Fatal(err)
	}
	if status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+crate.ID, `{"consolidation_task_id":null,"branch":null}`); status != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", status, raw)
	}
	compare("after later edits")
	if status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+crate.ID, `{"state":"closed"}`); status != http.StatusOK {
		t.Fatalf("close status=%d body=%s", status, raw)
	}
	compare("after the close")

	// A stated branch on an ordinary task is compared in the same way.
	named := map[string]any{"body": "Named.", "repo": "api", "branch": "feature/named"}
	f2 := newCrateFixture(t)
	original := f2.postTaskMultipart(t, f2.editor, named, "named")
	if again := f2.postTaskMultipart(t, f2.editor, named, "named"); original.status != http.StatusCreated || again.status != http.StatusOK || again.task.ID != original.task.ID {
		t.Fatalf("named retry statuses %d %d: %s", original.status, again.status, again.body)
	}
	if again := f2.postTaskMultipart(t, f2.editor, map[string]any{"body": "Named.", "repo": "api"}, "named"); again.status != http.StatusConflict {
		t.Fatalf("retry without the branch status=%d body=%s", again.status, again.body)
	}
}

// TestCrateConsolidationIntakeConcurrentRetry: equal keyed requests that run
// at once create one task and one link, and each answers with that task, also
// when a request passes the key lookup before the winner commits.
func TestCrateConsolidationIntakeConcurrentRetry(t *testing.T) {
	f := newCrateFixture(t)
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Train", "branch": "crate/concurrent"})
	fields := map[string]any{"body": "Consolidate.", "repo": "api", "crate_id": crate.ID, "consolidation": true}
	// Every request waits in title generation, after the lookup and the early
	// crate checks, until all of them are there.
	const requests = 4
	var arrived sync.WaitGroup
	arrived.Add(requests)
	f.titleHook = func(context.Context, core.Task) (string, error) {
		arrived.Done()
		arrived.Wait()
		return "Consolidate", nil
	}
	results := make([]restIntakeResult, requests)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = f.postTaskMultipart(t, f.editor, fields, "concurrent")
		}()
	}
	wg.Wait()
	created := 0
	for _, result := range results {
		if result.status == http.StatusCreated {
			created++
		} else if result.status != http.StatusOK {
			t.Fatalf("concurrent retry status=%d body=%s", result.status, result.body)
		}
		if result.task.ID != results[0].task.ID {
			t.Fatalf("concurrent retries returned %s and %s", results[0].task.ID, result.task.ID)
		}
	}
	if created != 1 || f.notified.Load() != 1 {
		t.Fatalf("created %d tasks and dispatched %d, want 1 and 1", created, f.notified.Load())
	}
	f.requireLink(t, "after the race", crate.ID, results[0].task.ID)
}

// consolidationLateCommitStore commits the winning request between a retry's
// key lookup and its crate read.
type consolidationLateCommitStore struct {
	crateBackend
	once   sync.Once
	commit func()
}

func (s *consolidationLateCommitStore) GetCrate(ctx context.Context, id string) (store.CrateRecord, error) {
	s.once.Do(s.commit)
	return s.crateBackend.GetCrate(ctx, id)
}

// TestCrateConsolidationIntakeRetryAfterLateCommit: a retry whose key lookup
// ran before the first request committed then finds the crate linked. It
// looks the key up again and returns the original task, not the refusal.
func TestCrateConsolidationIntakeRetryAfterLateCommit(t *testing.T) {
	f := newCrateFixture(t)
	backend := f.store.(crateBackend)
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Train", "branch": "crate/late"})
	fields := map[string]any{"body": "Consolidate.", "repo": "api", "crate_id": crate.ID, "consolidation": true}
	var first restIntakeResult
	late := &consolidationLateCommitStore{crateBackend: backend}
	late.commit = func() {
		f.server.Store = backend
		first = f.postTaskMultipart(t, f.editor, fields, "late")
		f.server.Store = late
	}
	f.server.Store = late
	again := f.postTaskMultipart(t, f.editor, fields, "late")
	if first.status != http.StatusCreated || again.status != http.StatusOK || again.task.ID != first.task.ID {
		t.Fatalf("first status=%d, retry status=%d body=%s", first.status, again.status, again.body)
	}
}
