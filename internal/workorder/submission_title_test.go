package workorder

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// titleCrateRead is one crate read with the workspace it was scoped to.
type titleCrateRead struct {
	workspace, id string
	found         bool
}

// titleCrateStore records each crate read, and fails it while fail is set.
type titleCrateStore struct {
	crateTestStore
	fail  error
	reads []titleCrateRead
}

func (s *titleCrateStore) GetCrate(ctx context.Context, id string) (store.CrateRecord, error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	record, err := store.CrateRecord{}, s.fail
	if err == nil {
		record, err = s.crateTestStore.GetCrate(ctx, id)
	}
	s.reads = append(s.reads, titleCrateRead{workspace, id, err == nil})
	return record, err
}

// titleWrite is one pull request update that a submission asked for, with
// what was already stored at that moment.
type titleWrite struct {
	observed, desired string
	attached          []string
	recorded          int
}

// titleFixture is a claimed implement order of one typed task, with one
// design that governs the changed path.
type titleFixture struct {
	limitFixture
	crates   *titleCrateStore
	crateID  string
	observed string
	writes   []titleWrite
	bodies   []string
	logs     []string
}

const titleDesign = "DESIGN-title"

// newTitleFixture stores task with a kind from the start. A crate branch puts
// the task in a crate with that branch, and linked makes the task the crate's
// consolidation task.
func newTitleFixture(t *testing.T, task core.Task, crateBranch string, linked bool) *titleFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	f := &titleFixture{crates: &titleCrateStore{crateTestStore: store.NewMemory().(crateTestStore)}}
	st := f.crates
	f.ctx, f.st, f.session, f.head = ctx, st, "implementer", strings.Repeat("a", 40)
	design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: titleDesign, Title: "Title", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Title\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	task.ID, task.Workspace, task.Repo, task.Source = "task-title", "test", "app", "mcp"
	task.State, task.NextStage, task.CreatedAt = core.TaskRunning, core.StageImplement, time.Now()
	if task.Branch == "" {
		task.Branch = "conveyor/task-title"
	}
	if task.BaseBranch == "" {
		task.BaseBranch = "main"
	}
	if crateBranch != "" {
		crate, crateErr := st.CreateCrate(ctx, store.CrateInput{Name: "June train", Branch: ptr(crateBranch)})
		if crateErr != nil {
			t.Fatal(crateErr)
		}
		f.crateID = crate.ID
		task.Crate = &core.TaskCrate{ID: crate.ID}
	}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if crateBranch != "" {
		// An ordinary member shares its crate with another task that the crate
		// names, so a set link alone proves nothing about this task.
		named := task.ID
		if !linked {
			named = "task-consolidation"
			other := core.Task{ID: named, Workspace: "test", Repo: "app", Title: "Ship June", Branch: crateBranch, BaseBranch: "main", State: core.TaskRunning, Crate: task.Crate, CreatedAt: time.Now()}
			if err = st.CreateTask(ctx, other); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = st.UpdateCrate(ctx, f.crateID, store.CratePatch{ConsolidationTaskIDSet: true, ConsolidationTaskID: ptr(named)}); err != nil {
			t.Fatal(err)
		}
	}
	f.task, f.order = task.ID, task.ID+"-implement"
	if err = st.CreateJob(ctx, core.Job{ID: f.order, TaskID: f.task, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: f.order, TaskID: f.task, JobID: f.order, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err = storetest.For(st).ClaimWorkOrder(ctx, f.order, core.WorkOrderClaim{SessionID: f.session, ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app", URL: "https://github.com/acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour}}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	f.service = &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		SubmissionPR: func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
			pr := githubtrigger.SubmissionPullRequest{Number: 7, URL: "https://github.com/acme/app/pull/7", Title: f.observed}
			pr.Head.SHA, pr.Head.Ref, pr.Base.SHA, pr.Base.Ref = f.head, branch, strings.Repeat("b", 40), task.BaseBranch
			return pr, nil
		},
		SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"internal/change.go"}, nil
		},
		ReconcileSubmissionPR: func(ctx context.Context, _ string, pr githubtrigger.SubmissionPullRequest, body string) error {
			write := titleWrite{observed: pr.Title, desired: pr.DesiredTitle}
			attached, err := store.TaskContextForTask(ctx, st, f.task)
			if err != nil {
				return err
			}
			for _, design := range attached.Designs {
				write.attached = append(write.attached, design.ID)
			}
			if write.recorded, err = st.CountEvents(ctx, f.task, "pull_request.opened"); err != nil {
				return err
			}
			f.writes, f.bodies = append(f.writes, write), append(f.bodies, body)
			return f.call("update")
		},
		Logf: func(format string, _ ...any) { f.logs = append(f.logs, format) },
	}
	prepareSubmissionTest(f.service)
	return f
}

func (f *titleFixture) template(t *testing.T) PullRequestTemplate {
	t.Helper()
	template, err := f.service.PullRequestTemplate(f.ctx, f.order, f.session)
	if err != nil {
		t.Fatal(err)
	}
	return template
}

func (f *titleFixture) crateReadLogs() int {
	count := 0
	for _, format := range f.logs {
		if strings.HasPrefix(format, "pull_request_title ") {
			count++
		}
	}
	return count
}

// TestSubmissionTitleTemplate serves the title that a new pull request opens
// with. It comes from the title as stored, after redaction, and the read
// changes nothing.
func TestSubmissionTitleTemplate(t *testing.T) {
	for _, tc := range []struct{ title, class, want string }{
		{"Rotate [REDACTED] in the deploy job", "feature", "[FEAT] Rotate [REDACTED] in the deploy job"},
		{"docs(api)!: describe [REDACTED]", "bug", "[DOCS] describe [REDACTED]"},
		{"feat(crates): group [REDACTED]", "chore", "[FEAT] group [REDACTED]"},
		{"fix: fix(web): remove flakes", "chore", "[FIX] remove flakes"},
		{"fix(web):", "chore", "[FIX] web"},
		{"fix:", "chore", "[FIX] Conveyor task task-title"},
		{"[fix] Rotate the key", "feature", "[fix] Rotate the key"},
		{"Rotate the key", "", "Rotate the key"},
	} {
		f := newTitleFixture(t, core.Task{Title: tc.title, Class: tc.class, Body: "Rotate hunter2-raw-secret in the deploy job."}, "", false)
		before := f.state(t)
		got := f.template(t)
		want := PullRequestTemplate{TaskID: f.task, Repository: "acme/app", RepositoryURL: "https://github.com/acme/app", Branch: "conveyor/task-title", Base: "main", Title: tc.want, Body: got.Body}
		if got != want || !strings.Contains(got.Body, "Conveyor task [`task-title`](https://conveyor.example/w/test/tasks/task-title)") {
			t.Errorf("template %+v, want %+v", got, want)
		}
		if after := f.state(t); !reflect.DeepEqual(after, before) || after.task.Title != tc.title {
			t.Errorf("the read changed the task:\nbefore %+v\n after %+v", before, after)
		}
		// The opened title is the observed title of the next submission, which
		// must keep it.
		stored, err := f.st.GetTask(f.ctx, f.task)
		if err != nil {
			t.Fatal(err)
		}
		if again := f.service.pullRequestTitle(f.ctx, stored, "main", got.Title); again != got.Title {
			t.Errorf("a second pass changed %q to %q", got.Title, again)
		}
	}
}

// TestSubmissionTitleCrateRead covers what the crate's record adds. Creation
// and submission each read the crate of a member once, in the task's own
// workspace, and read none for another task. A failed read blocks neither.
func TestSubmissionTitleCrateRead(t *testing.T) {
	down := errors.New("crate store down")
	for _, tc := range []struct {
		name        string
		branch      string
		base        string
		crateBranch string
		linked      bool
		fail        error
		title       string
		reads       int
	}{
		{"linked custom branch", "train/june", "main", "crate/june", true, nil, "[CRATE] Ship June", 1},
		{"other member", "topic", "crate/june", "crate/june", false, nil, "[FIX] Ship June", 1},
		{"other member on a crate name", "crate/topic", "crate/june", "crate/june", false, nil, "[FIX] Ship June", 1},
		{"no crate", "topic", "main", "", false, nil, "[FIX] Ship June", 0},
		{"no crate and a failing store", "topic", "main", "", false, down, "[FIX] Ship June", 0},
		{"unread custom branch", "train/june", "main", "crate/june", true, down, "Ship June", 1},
		{"unread crate branch", "crate/june", "main", "crate/june", true, down, "[CRATE] Ship June", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTitleFixture(t, core.Task{Title: "Ship June", Class: "bug", Branch: tc.branch, BaseBranch: tc.base}, tc.crateBranch, tc.linked)
			f.crates.fail, f.observed = tc.fail, "Ship June"
			var reads []titleCrateRead
			for range tc.reads {
				reads = append(reads, titleCrateRead{"test", f.crateID, tc.fail == nil})
			}
			failed := 0
			if tc.fail != nil {
				failed = tc.reads
			}

			f.crates.reads, f.logs = nil, nil
			if got := f.template(t).Title; got != tc.title {
				t.Errorf("created title %q, want %q", got, tc.title)
			}
			if !reflect.DeepEqual(f.crates.reads, reads) || f.crateReadLogs() != failed {
				t.Errorf("creation read %+v and logged %d failures, want %+v and %d", f.crates.reads, f.crateReadLogs(), reads, failed)
			}

			f.crates.reads, f.logs = nil, nil
			if _, err := f.act(false); err != nil {
				t.Fatal(err)
			}
			desired := tc.title
			if desired == f.observed {
				desired = ""
			}
			if len(f.writes) != 1 || f.writes[0].desired != desired {
				t.Errorf("submission wrote %+v, want the title %q", f.writes, desired)
			}
			if !reflect.DeepEqual(f.crates.reads, reads) || f.crateReadLogs() != failed {
				t.Errorf("submission read %+v and logged %d failures, want %+v and %d", f.crates.reads, f.crateReadLogs(), reads, failed)
			}

			// The counter itself works: the same store answers a direct read,
			// and the next title after a failure has the crate's tag.
			if tc.fail != nil && tc.crateBranch != "" {
				f.crates.fail, f.crates.reads = nil, nil
				if got := f.template(t).Title; got != "[CRATE] Ship June" {
					t.Errorf("title after the store recovers %q", got)
				}
				if want := []titleCrateRead{{"test", f.crateID, true}}; !reflect.DeepEqual(f.crates.reads, want) {
					t.Errorf("reads after the store recovers %+v, want %+v", f.crates.reads, want)
				}
			}
			if tc.crateBranch == "" {
				f.crates.fail, f.crates.reads = nil, nil
				if _, err := f.crates.GetCrate(f.ctx, "crate-missing"); err == nil || len(f.crates.reads) != 1 {
					t.Errorf("a direct read of a missing crate gave err=%v and %d reads", err, len(f.crates.reads))
				}
			}
		})
	}
}

// TestSubmissionTitleReconcile keeps the author's wording at submission, and
// a conventional type that opens it becomes the tag in its place. The
// update comes after the design is attached and before the pull request is
// recorded. A preview and a repeated submission update nothing.
func TestSubmissionTitleReconcile(t *testing.T) {
	for _, tc := range []struct{ name, title, class, observed, desired string }{
		{"author's type", "docs: write the guide", "bug", "fix: my own words", "[FIX] my own words"},
		{"author's wording", "docs: write the guide", "bug", "My own words", "[DOCS] My own words"},
		{"author's repeated types", "Write the guide", "feature", "fix: fix(web): my own words", "[FIX] my own words"},
		{"author's empty type", "Write the guide", "feature", "fix:", "[FIX] Write the guide"},
		{"class", "Write the guide", "feature", "My own words", "[FEAT] My own words"},
		{"author's tag", "docs: write the guide", "bug", "[wip] my own words", ""},
		{"tag from an earlier submission", "Write the guide", "feature", "[FEAT] My own words", ""},
		{"no kind", "Write the guide", "", "My own words", ""},
		{"no observed title", "Write the guide", "feature", "", ""},
		{"blank observed title", "Write the guide", "feature", "  ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTitleFixture(t, core.Task{Title: tc.title, Class: tc.class}, "", false)
			f.observed = tc.observed
			if _, err := f.act(true); err != nil {
				t.Fatal(err)
			}
			if len(f.writes) != 0 {
				t.Fatalf("the preview wrote %+v", f.writes)
			}
			result, err := f.act(false)
			if err != nil || result["await_review"] != true {
				t.Fatalf("submission %v err=%v", result, err)
			}
			want := []titleWrite{{observed: tc.observed, desired: tc.desired, attached: []string{titleDesign}, recorded: 0}}
			if !reflect.DeepEqual(f.writes, want) {
				t.Fatalf("submission wrote %+v, want %+v", f.writes, want)
			}
			if !strings.Contains(f.bodies[0], "Conveyor task [`task-title`](https://conveyor.example/w/test/tasks/task-title)") {
				t.Errorf("body %q names no task", f.bodies[0])
			}
			state := f.state(t)
			if state.task.Title != tc.title || state.order.State != core.WorkOrderSubmitted {
				t.Errorf("task title %q and order %s after submission", state.task.Title, state.order.State)
			}
			if count, err := f.st.CountEvents(f.ctx, f.task, "pull_request.opened"); err != nil || count != 1 {
				t.Errorf("%d recorded pull requests err=%v, want 1", count, err)
			}
			if _, err = f.act(false); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(f.writes, want) {
				t.Errorf("the repeated submission wrote %+v", f.writes[1:])
			}
			if tc.desired == "" {
				return
			}
			// A pull request that already has the new title needs no update.
			again := newTitleFixture(t, core.Task{Title: tc.title, Class: tc.class}, "", false)
			again.observed = tc.desired
			if _, err = again.act(false); err != nil {
				t.Fatal(err)
			}
			if len(again.writes) != 1 || again.writes[0].desired != "" {
				t.Errorf("a second pass over %q wrote %+v", tc.desired, again.writes)
			}
		})
	}
}

// TestSubmissionTitleFailure refuses the submission when GitHub refuses the
// update. The claim stays whole and no pull request is recorded, and the same
// claim then submits.
func TestSubmissionTitleFailure(t *testing.T) {
	const (
		change   = "Conveyor did not hand this change to review."
		wording  = "My own words"
		early    = "task.context_design_added"
		both     = "Conveyor cannot update the title or the body of the pull request."
		bothStep = "Check that Conveyor has permission to update the pull request."
		body     = "Conveyor cannot update the task link in the pull request body."
		bodyStep = "Check that Conveyor can update the pull request body."
	)
	detail := errors.New(limitResponse + " for " + limitToken)
	reset := time.Date(2026, 12, 23, 10, 7, 36, 0, time.UTC)
	refused := func(message, step string) core.RefusalBody {
		return core.RefusalBody{Error: "pr_body_sync", Message: message, Unchanged: change, NextStep: &core.RefusalStep{Actor: core.RefusalThisAgent, Text: step}}
	}
	for _, tc := range []struct {
		name, observed, desired string
		fail                    error
		want                    core.RefusalBody
	}{
		{"permission", wording, "[FEAT] " + wording, githubtrigger.PermissionError(detail), refused(both, bothStep)},
		{"status", wording, "[FEAT] " + wording, githubtrigger.StatusError(502, detail), refused(both, bothStep)},
		{"request limit", wording, "[FEAT] " + wording, githubtrigger.RateLimitedError(reset, detail), limitBody(t, change, "Submit the same head again.", "2026-12-23T10:07:36Z")},
		{"body only", "[wip] " + wording, "", githubtrigger.PermissionError(detail), refused(body, bodyStep)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTitleFixture(t, core.Task{Title: "Write the guide", Class: "feature"}, "", false)
			f.observed, f.failAt, f.fail = tc.observed, "update", tc.fail
			write := titleWrite{observed: tc.observed, desired: tc.desired, attached: []string{titleDesign}}
			before := f.state(t)
			result, err := f.act(false)
			if want := []titleWrite{write}; !reflect.DeepEqual(f.writes, want) || len(f.served) != 1 {
				t.Fatalf("attempted %+v with %d failures, want %+v and 1", f.writes, len(f.served), want)
			}
			if result != nil || err == nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
			checkLimitRefusal(t, err, tc.want)
			if strings.Contains(refusalCauseText(err), wording) {
				t.Errorf("the refusal repeats the title: %s", refusalCauseText(err))
			}
			after := f.state(t)
			if added := after.added(t, before); !slices.Equal(added, []string{early}) {
				t.Errorf("the refusal added events %q, want %q", added, early)
			}
			if !after.running(f.order) || !reflect.DeepEqual(after.order, before.order) || !reflect.DeepEqual(after.jobs, before.jobs) {
				t.Errorf("the refusal changed the claim:\nbefore %+v\n after %+v", before, after)
			}
			if !reflect.DeepEqual(after.task, before.task) {
				t.Errorf("the refusal changed the task:\nbefore %+v\n after %+v", before.task, after.task)
			}

			f.fail = nil
			fresh := newTitleFixture(t, core.Task{Title: "Write the guide", Class: "feature"}, "", false)
			fresh.observed = tc.observed
			for name, submission := range map[string]struct {
				f      *titleFixture
				before limitState
				writes []titleWrite
			}{"same claim": {f, after, []titleWrite{write, write}}, "fresh claim": {fresh, fresh.state(t), []titleWrite{write}}} {
				result, err := submission.f.act(false)
				if err != nil || result["await_review"] != true {
					t.Fatalf("%s: submission %v err=%v", name, result, err)
				}
				if !reflect.DeepEqual(submission.f.writes, submission.writes) {
					t.Errorf("%s: wrote %+v, want %+v", name, submission.f.writes, submission.writes)
				}
				done := submission.f.state(t)
				if added := done.added(t, submission.before); !slices.Contains(added, "pull_request.opened") || done.order.State != core.WorkOrderSubmitted || done.task.NextStage != core.StageReview {
					t.Errorf("%s: added %q, order %s, next stage %s", name, added, done.order.State, done.task.NextStage)
				}
			}
		})
	}
}
