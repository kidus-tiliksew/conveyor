package dispatch

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func TestSourceIssueNumberEnforcesConfiguredRepository(t *testing.T) {
	for _, source := range []string{"github:acme/api#42", "https://github.com/acme/api/issues/42"} {
		number, err := sourceIssueNumber("acme/api", source)
		if err != nil || number != 42 {
			t.Fatalf("source=%q number=%d err=%v", source, number, err)
		}
	}
	if _, err := sourceIssueNumber("acme/api", "github:other/api#42"); err == nil {
		t.Fatal("cross-repository source issue was accepted")
	}
}

// TestTaskIssueSource states which sources name a GitHub issue, so intake and
// publication read a source the same way (req-intake-and-triage REQ-4;
// component-task-lifecycle).
func TestTaskIssueSource(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   bool
	}{
		{"github:org/api#7", true},
		{"GitHub:Org/Api#7", true},
		{" github:org/api#7 ", true},
		{"https://github.com/org/api/issues/7", true},
		{"https://github.com/org/api/ISSUES/7", true},
		{"//github.com/org/api/issues/7", true},
		{"http://GITHUB.com/org/api/issues/7", true},
		{"github:release", false},
		{"github:org/api#0", false},
		{"github:org/api#x", false},
		{"https://github.com/org/api/pull/7", false},
		{"https://example.com/org/api/issues/7", false},
		{"mcp:issue-7", false},
		{"cli", false},
		// The number reads as strconv.Atoi reads it.
		{"github:org/api#+7", true},
		{"github:org/api#007", true},
		{"github:org/api#-7", false},
		{"github:org/api#99999999999999999999", false},
		// A slug is one nonempty owner and one nonempty repository.
		{"github:release#7", false},
		{"github:/api#7", false},
		{"github:org/#7", false},
		{"github:org/api/extra#7", false},
		{"https://github.com/org//issues/7", false},
		{"custom://github.com/org/api/issues/7", true},
		{"github:other/api#7", true},
		{"https://github.com/other/api/issues/7", true},
	} {
		if got := core.TaskSourceNamesIssue(tc.source); got != tc.want {
			t.Errorf("source=%q names an issue=%t, want %t", tc.source, got, tc.want)
		}
	}
}

// TestStoredIssuePublication pins what publication reads from a stored source.
// Every number and error is the output of the two functions at commit
// 75b9a60591bd, before their parser moved, so a stored task publishes as before.
func TestStoredIssuePublication(t *testing.T) {
	const (
		otherSlug = `GitHub source repository "other/api" does not match configured repository "org/api"`
		invalid   = `invalid GitHub source issue `
	)
	for _, tc := range []struct {
		source string
		// pullRequest is the number the pull request closes, in any letter case.
		pullRequest int
		// approved and approvedErr are the case-sensitive read of an approved plan.
		approved    int
		approvedErr string
	}{
		{"github:org/api#7", 7, 7, ""},
		{"GitHub:Org/Api#7", 7, 0, ""},
		{" github:org/api#7 ", 7, 7, ""},
		{"https://github.com/org/api/issues/7", 7, 7, ""},
		{"https://github.com/org/api/ISSUES/7", 7, 0, ""},
		{"//github.com/org/api/issues/7", 7, 7, ""},
		{"http://GITHUB.com/org/api/issues/7", 7, 7, ""},
		{"github:release", 0, 0, ""},
		{"github:org/api#0", 0, 0, invalid + `"github:org/api#0"`},
		{"github:org/api#x", 0, 0, invalid + `"github:org/api#x"`},
		{"https://github.com/org/api/pull/7", 0, 0, ""},
		{"https://example.com/org/api/issues/7", 0, 0, ""},
		{"mcp:issue-7", 0, 0, ""},
		{"cli", 0, 0, ""},
		{"github:org/api#+7", 7, 7, ""},
		{"github:org/api#007", 7, 7, ""},
		{"github:org/api#-7", 0, 0, invalid + `"github:org/api#-7"`},
		{"github:org/api#99999999999999999999", 0, 0, invalid + `"github:org/api#99999999999999999999"`},
		{"github:release#7", 0, 0, `GitHub source repository "release" does not match configured repository "org/api"`},
		{"github:/api#7", 0, 0, `GitHub source repository "/api" does not match configured repository "org/api"`},
		{"github:org/#7", 0, 0, `GitHub source repository "org/" does not match configured repository "org/api"`},
		{"github:org/api/extra#7", 0, 0, `GitHub source repository "org/api/extra" does not match configured repository "org/api"`},
		{"https://github.com/org//issues/7", 0, 0, `GitHub source repository "org/" does not match configured repository "org/api"`},
		{"custom://github.com/org/api/issues/7", 7, 7, ""},
		{"github:other/api#7", 0, 0, otherSlug},
		{"https://github.com/other/api/issues/7", 0, 0, otherSlug},
		{"github:other/api#x", 0, 0, otherSlug},
	} {
		if got := sameRepositorySourceIssue("org/api", tc.source); got != tc.pullRequest {
			t.Errorf("source=%q pull request closes %d, want %d", tc.source, got, tc.pullRequest)
		}
		got, err := sourceIssueNumber("org/api", tc.source)
		message := ""
		if err != nil {
			message = err.Error()
		}
		if got != tc.approved || message != tc.approvedErr {
			t.Errorf("source=%q approved plan reads %d err=%q, want %d err=%q", tc.source, got, message, tc.approved, tc.approvedErr)
		}
	}
	// A malformed slug that equals the configured one still reads as before.
	if got, err := sourceIssueNumber("release", "github:release#7"); got != 7 || err != nil {
		t.Errorf("malformed slug reads %d err=%v, want 7", got, err)
	}
}

func TestPRBodyClosesDurablyAssociatedIssue(t *testing.T) {
	task := core.Task{ID: "task-1", Source: "cli", GitHub: &core.GitHubLifecycle{IssueNumber: 42}}
	body := PRBody(task, PRBodyContext{})
	if want := "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nCloses #42\n"; body != want {
		t.Fatalf("body=%q, want %q", body, want)
	}
}

// The managed region names each attached evidence file and its kind, and
// nothing else about it. Bytes, digests, file links, the task source, and
// the old disclaimer stay out of the pull request.
func TestPRBodyListsEvidenceCompactly(t *testing.T) {
	const digest = "9ed9d9aa5b104390d2221a19ac78811991324b58db44ab2b067e776d28995e1e"
	task := core.Task{ID: "task-1", Workspace: "demo", Source: "github:acme/app#7"}
	evidence := func(name, contentType string) core.Artifact {
		return core.Artifact{ID: digest, Name: name, ContentType: contentType, SizeBytes: 4242,
			Role: core.ArtifactRoleVerificationEvidence, TaskID: task.ID,
			DownloadURL: "https://private.invalid/artifact?token=secret"}
	}
	other := evidence("other.png", "image/png")
	other.TaskID = "task-2"
	context := evidence("notes.png", "image/png")
	context.Role = core.ArtifactRoleTaskContext
	unsupported := evidence("trace.zip", "application/zip")
	const link = "<!-- conveyor:task-link -->\nConveyor task [`task-1`](https://conveyor.example/w/demo/tasks/task-1)\n\nCloses #7\n"
	for _, tc := range []struct {
		name     string
		evidence []core.Artifact
		want     string
	}{
		{"no evidence", nil, link},
		{"only ineligible files", []core.Artifact{other, context, unsupported}, link},
		{"every media type", []core.Artifact{
			evidence(" policy `desktop`.png ", "image/png"), evidence("shot.jpg", "image/jpeg"),
			evidence("shot.webp", "IMAGE/WEBP"), evidence("run.mp4", "video/mp4"),
			evidence("run\nclip.webm", "video/webm; codecs=vp9"), other,
		}, link + "\n<!-- conveyor:verification-evidence -->\n**Evidence attached in Conveyor:** " +
			"`policy 'desktop'.png` (PNG), `shot.jpg` (JPEG), `shot.webp` (WebP), `run.mp4` (MP4), `run clip.webm` (WebM)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := PRBody(task, PRBodyContext{PublicURL: "https://conveyor.example", Repository: "acme/app"}, tc.evidence...)
			if body != tc.want {
				t.Fatalf("body=%q\nwant %q", body, tc.want)
			}
			for _, leak := range []string{"Source:", digest, "4242", "bytes", "private.invalid", "token=secret", "control-plane", "other.png", "notes.png", "trace.zip"} {
				if strings.Contains(body, leak) {
					t.Fatalf("body holds %q: %q", leak, body)
				}
			}
		})
	}
}

// The check of the public address and the link that the managed region renders
// are one answer. Each address either gives the exact link in both, or one
// fixed reason and a plain task ID. A reason never repeats the address.
func TestPRBodyLinksWorkspaceTaskPage(t *testing.T) {
	const suffix = "/w/demo/tasks/261029-c8c07f"
	long := "https://conveyor.example/" + strings.Repeat("a", 487) // 512 bytes
	valid := core.Task{ID: "261029-c8c07f", Workspace: "demo", Source: "mcp"}
	unset := "CONVEYOR_PUBLIC_URL is not set"
	notHTTP := "CONVEYOR_PUBLIC_URL is not an HTTP or HTTPS address with a host"
	credentials := "CONVEYOR_PUBLIC_URL contains credentials"
	query := "CONVEYOR_PUBLIC_URL has a query or a fragment"
	markdown := "CONVEYOR_PUBLIC_URL is unsafe in a Markdown link"
	identity := "the task record has no workspace ID or no task ID"
	for _, tc := range []struct {
		name, publicURL string
		task            core.Task
		link, reason    string
	}{
		{"missing", "", valid, "", unset},
		{"only spaces and slashes", " // ", valid, "", unset},
		{"FTP", "ftp://conveyor.example", valid, "", notHTTP},
		{"no scheme", "conveyor.example", valid, "", notHTTP},
		{"no host", "https://", valid, "", notHTTP},
		{"path without a host", "https:///private-sentinel", valid, "", notHTTP},
		{"broken escape", "https://conveyor.example/%zz-private-sentinel", valid, "", notHTTP},
		{"512 bytes after trimming", " " + long + "/ ", valid, long + suffix, ""},
		{"513 bytes after trimming", " " + long + "a/ ", valid, "", "CONVEYOR_PUBLIC_URL is longer than 512 bytes"},
		{"parenthesis in the path", "https://conveyor.example/a)b", valid, "", markdown},
		{"IPv6 host in brackets", "https://[::1]:8443", valid, "", markdown},
		{"path prefix", " http://conveyor.example:8080/base/ ", valid, "http://conveyor.example:8080/base" + suffix, ""},
		{"space in the path prefix", "https://conveyor.example/my base", valid, "https://conveyor.example/my%20base" + suffix, ""},
		{"host", "https://conveyor.example", valid, "https://conveyor.example" + suffix, ""},
		{"host with a last slash", "https://conveyor.example/", valid, "https://conveyor.example" + suffix, ""},
		{"HTTP host", "http://conveyor.example", valid, "http://conveyor.example" + suffix, ""},
		{"host with a port", "https://conveyor.example:8443", valid, "https://conveyor.example:8443" + suffix, ""},
		{"password", "https://user:private-sentinel@conveyor.example", valid, "", credentials},
		{"query", "https://conveyor.example?x=private-sentinel", valid, "", query},
		{"empty query", "https://conveyor.example/?", valid, "", query},
		{"fragment", "https://conveyor.example#private-sentinel", valid, "", query},
		{"space in the task ID", "https://conveyor.example", core.Task{ID: "a b", Workspace: "demo"}, "https://conveyor.example/w/demo/tasks/a%20b", ""},
		{"task without a workspace", "https://conveyor.example", core.Task{ID: "no-workspace"}, "", identity},
		{"workspace without a task", "https://conveyor.example", core.Task{Workspace: "demo"}, "", identity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link, err := CheckedTaskDashboardURL(tc.publicURL, tc.task.Workspace, tc.task.ID)
			reason := ""
			if err != nil {
				reason = err.Error()
			}
			if link != tc.link || reason != tc.reason || errors.Is(err, ErrTaskLinkIdentity) != (tc.reason == identity) {
				t.Fatalf("link=%q reason=%q, want %q and %q", link, reason, tc.link, tc.reason)
			}
			if compatible := TaskDashboardURL(tc.publicURL, tc.task.Workspace, tc.task.ID); compatible != tc.link {
				t.Fatalf("TaskDashboardURL=%q, want %q", compatible, tc.link)
			}
			want := "Conveyor task `" + tc.task.ID + "`\n"
			if tc.link != "" {
				want = "Conveyor task [`" + tc.task.ID + "`](" + tc.link + ")\n"
			}
			if body := PRBody(tc.task, PRBodyContext{PublicURL: tc.publicURL}); !strings.HasPrefix(body, "<!-- conveyor:task-link -->\n"+want) {
				t.Fatalf("body=%q, want the line %q", body, want)
			}
		})
	}
}

// A task filed from an issue in its own repository closes that issue with or
// without a published association, once, and a source in another repository
// closes nothing (req-delivery-and-forge AC-8.6).
func TestPRBodyClosesSameRepositorySourceIssue(t *testing.T) {
	ctx := PRBodyContext{Repository: "acme/app"}
	for _, tc := range []struct {
		name      string
		source    string
		published int
		repo      string
		want      []string
	}{
		{name: "source issue without association", source: "github:acme/app#7", want: []string{"Closes #7"}},
		{name: "source issue url without association", source: "https://github.com/acme/app/issues/7", want: []string{"Closes #7"}},
		{name: "source slug differs in case", source: "github:Acme/App#7", repo: "acme/APP", want: []string{"Closes #7"}},
		{name: "source issue equals association", source: "github:acme/app#7", published: 7, want: []string{"Closes #7"}},
		{name: "association without source issue", source: "mcp", published: 42, want: []string{"Closes #42"}},
		{name: "source in another repository", source: "github:other/app#7"},
		{name: "source in another repository with association", source: "github:other/app#7", published: 42, want: []string{"Closes #42"}},
		{name: "malformed source issue", source: "github:acme/app#seven"},
		{name: "no repository slug", source: "github:acme/app#7", repo: "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := core.Task{ID: "task-1", Workspace: "demo", Source: tc.source}
			if tc.published > 0 {
				task.GitHub = &core.GitHubLifecycle{IssueNumber: tc.published}
			}
			bodyContext := ctx
			switch tc.repo {
			case "":
			case "-":
				bodyContext.Repository = ""
			default:
				bodyContext.Repository = tc.repo
			}
			body := PRBody(task, bodyContext)
			if got := strings.Count(body, "Closes #"); got != len(tc.want) {
				t.Fatalf("body=%q has %d closing lines, want %v", body, got, tc.want)
			}
			for _, want := range tc.want {
				if strings.Count(body, want+"\n") != 1 {
					t.Fatalf("body=%q, want one %q", body, want)
				}
			}
		})
	}
}

func TestSpecApprovalQueuesSourceIssueLifecycle(t *testing.T) {
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "spec-task", Workspace: "test", Repo: "app", Source: "github:acme/app#19", State: core.TaskRunning, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "## Intent\nApproved"})
	if err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: "spec-job", TaskID: task.ID, Stage: core.StageSpec, State: core.JobDone}
	if err = st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	gate, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true})
	if err != nil {
		t.Fatal(err)
	}
	task = gate.Task
	d := New(st, issuePublishingConfig(), nil)
	if err = d.HandleIntervention(ctx, task, job, core.Intervention{Action: core.InterventionApprove}); err != nil {
		t.Fatal(err)
	}
	lifecycle, ok, err := st.GetGitHubLifecycle(ctx, task.ID)
	if err != nil || !ok || lifecycle.SpecVersion != spec.Version || lifecycle.SourceIssueNumber != 19 {
		t.Fatalf("lifecycle=%+v ok=%t err=%v", lifecycle, ok, err)
	}
}

func TestIssuePublisherRejectsLifecycleFromDifferentConfiguredRepository(t *testing.T) {
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "repo-boundary", Workspace: "test", Repo: "app", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, task.ID, spec.Version); err != nil {
		t.Fatal(err)
	}
	if err = st.QueueGitHubLifecycle(ctx, core.GitHubLifecycle{TaskID: task.ID, Repository: "other/app", SpecVersion: spec.Version}); err != nil {
		t.Fatal(err)
	}
	d := New(st, issuePublishingConfig(), nil)
	worker := &githubIssuePublicationWorker{dispatcher: d}
	err = worker.Work(ctx, testJob(queue.GitHubIssuePublicationArgs{WorkspaceID: "test", TaskID: task.ID}, 1, 1, 5))
	if err == nil || !strings.Contains(err.Error(), "does not match configured") {
		t.Fatalf("error=%v", err)
	}
	lifecycle, _, _ := st.GetGitHubLifecycle(ctx, task.ID)
	if lifecycle.LastError == "" || lifecycle.State != core.GitHubPublicationRetrying {
		t.Fatalf("lifecycle=%+v", lifecycle)
	}
}

func TestIssuePublisherBoundsAmbiguousRecoveryBeforeOneCreateReauthorization(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewMemory()
	task := core.Task{ID: "lost-ack", Workspace: "test", Repo: "app", Title: "Lost ack", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, task.ID, spec.Version); err != nil {
		t.Fatal(err)
	}
	if err = st.QueueGitHubLifecycle(ctx, core.GitHubLifecycle{TaskID: task.ID, Repository: "acme/app", SpecVersion: spec.Version}); err != nil {
		t.Fatal(err)
	}
	d := New(st, issuePublishingConfig(), nil)
	publishCalls := 0
	authorizedCreates := 0
	d.PublishIssue = func(publishCtx context.Context, publication githubtrigger.IssuePublication) (githubtrigger.IssuePublicationResult, error) {
		publishCalls++
		switch publishCalls {
		case 1:
			if !publication.AllowCreate {
				t.Fatal("first publication did not permit create")
			}
			if err := publication.BeforeCreate(publishCtx); err != nil {
				t.Fatal(err)
			}
			authorizedCreates++
			return githubtrigger.IssuePublicationResult{}, errors.New("GitHub rejected create before accepting it")
		case 2, 3:
			if publication.AllowCreate {
				t.Fatalf("recovery miss %d permitted an early create", publishCalls-1)
			}
			return githubtrigger.IssuePublicationResult{}, githubtrigger.ErrIssueReconciliationPending
		case 4:
			if !publication.AllowCreate {
				t.Fatal("bounded reconciliation did not reauthorize create")
			}
			if err := publication.BeforeCreate(publishCtx); err != nil {
				t.Fatal(err)
			}
			authorizedCreates++
			return githubtrigger.IssuePublicationResult{Number: 42, URL: "https://github.com/acme/app/issues/42"}, nil
		default:
			t.Fatalf("unexpected publication call %d", publishCalls)
			return githubtrigger.IssuePublicationResult{}, nil
		}
	}
	worker := &githubIssuePublicationWorker{dispatcher: d}
	job := func(attempt int) queue.Job {
		return testJob(queue.GitHubIssuePublicationArgs{WorkspaceID: "test", TaskID: task.ID}, int64(attempt), attempt, 5)
	}
	if err = worker.Work(ctx, job(1)); err == nil {
		t.Fatal("first ambiguous publication succeeded")
	}
	lifecycle, _, _ := st.GetGitHubLifecycle(ctx, task.ID)
	if lifecycle.CreateState != core.GitHubCreateReconciling || lifecycle.CreateAttempts != 1 || lifecycle.ReconcileMisses != 0 || lifecycle.Attempts != 1 {
		t.Fatalf("lifecycle after failed create=%+v", lifecycle)
	}
	if err = worker.Work(ctx, job(2)); !errors.Is(err, githubtrigger.ErrIssueReconciliationPending) {
		t.Fatalf("first reconciliation error=%v", err)
	}
	lifecycle, _, _ = st.GetGitHubLifecycle(ctx, task.ID)
	if lifecycle.CreateAttempts != 1 || lifecycle.ReconcileMisses != 1 || authorizedCreates != 1 {
		t.Fatalf("lifecycle after first reconciliation miss=%+v authorizedCreates=%d", lifecycle, authorizedCreates)
	}
	if err = worker.Work(ctx, job(3)); !errors.Is(err, githubtrigger.ErrIssueReconciliationPending) {
		t.Fatalf("second reconciliation error=%v", err)
	}
	lifecycle, _, _ = st.GetGitHubLifecycle(ctx, task.ID)
	if lifecycle.CreateAttempts != 1 || lifecycle.ReconcileMisses != githubIssueReconciliationMissesBeforeCreate || authorizedCreates != 1 {
		t.Fatalf("lifecycle after bounded reconciliation=%+v authorizedCreates=%d", lifecycle, authorizedCreates)
	}
	if err = worker.Work(ctx, job(4)); err != nil {
		t.Fatal(err)
	}
	lifecycle, _, _ = st.GetGitHubLifecycle(ctx, task.ID)
	if lifecycle.State != core.GitHubPublicationPublished || lifecycle.CreateState != core.GitHubCreateConfirmed || lifecycle.CreateAttempts != 2 || lifecycle.ReconcileMisses != 0 || lifecycle.IssueNumber != 42 || authorizedCreates != 2 {
		t.Fatalf("lifecycle after reauthorized create=%+v authorizedCreates=%d", lifecycle, authorizedCreates)
	}
}

func TestReconcileGitHubLifecyclesRepairsApprovalOutboxGapOnce(t *testing.T) {
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "reconcile-issue", Workspace: "test", Repo: "app", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, task.ID, spec.Version); err != nil {
		t.Fatal(err)
	}
	d := New(st, issuePublishingConfig(), nil)
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 1 {
		t.Fatalf("first reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 0 {
		t.Fatalf("second reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
}

// The lifecycle reconcile reads only its candidates: superseded tasks and
// approved plans without a lifecycle row. Finished tasks whose lifecycle is
// queued are never read, and the repair matches the full-list sweep's
// (component-runtime, Reconcile tick).
func TestReconcileGitHubLifecyclesSkipsPublishedTerminalHistory(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewMemory()
	terminal := storetest.SeedTerminalHistory(t, st, ctx, "test", "app", 40, 20)
	task := core.Task{ID: "reconcile-issue", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/reconcile-issue", State: core.TaskQueued, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, task.ID, spec.Version); err != nil {
		t.Fatal(err)
	}
	recorder := storetest.NewReadRecorder(st)
	d := New(recorder, issuePublishingConfig(), nil)
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 1 {
		t.Fatalf("first reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
	if lifecycle, ok, getErr := st.GetGitHubLifecycle(ctx, task.ID); getErr != nil || !ok || lifecycle.SpecVersion != spec.Version {
		t.Fatalf("lifecycle=%+v ok=%t err=%v", lifecycle, ok, getErr)
	}
	recorder.RequireNoTerminalReads(t, terminal)
	recorder.Reset()
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 0 {
		t.Fatalf("second reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
	if _, read := recorder.TaskRowState(task.ID); read {
		t.Fatal("second reconcile read the repaired task")
	}
	recorder.RequireNoTerminalReads(t, terminal)
}

// issuePublishingConfig is a workspace with issue publication turned on an
// hour before the test, so every approval the test makes follows it.
func issuePublishingConfig() *config.Config {
	return &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}},
		IssuePublication: config.IssuePublication{Enabled: true, EnabledAt: time.Now().UTC().Add(-time.Hour)}}
}

// issuePublicationWorkspace seeds a memory workspace whose dispatcher reads
// the stored policy document on every call, so a setting change takes effect
// the way an operator's configuration write does.
func issuePublicationWorkspace(t *testing.T) (context.Context, store.Backend, *Dispatcher, func(bool)) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewVolatileBackend()
	deployment := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", URL: "https://github.com/acme/app.git", Base: "main", GitHub: "acme/app"}}}
	if _, err := st.BootstrapWorkspaceConfig(ctx, deployment); err != nil {
		t.Fatal(err)
	}
	d := New(st, nil, nil)
	d.ConfigProvider = func(ctx context.Context) (*config.Config, error) { return st.RuntimeConfig(ctx, deployment) }
	set := func(enabled bool) {
		t.Helper()
		current, err := st.WorkspaceConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		next, err := st.RuntimeConfig(ctx, deployment)
		if err != nil {
			t.Fatal(err)
		}
		next.IssuePublication.Enabled = enabled
		if _, err = st.UpdateWorkspaceConfig(ctx, current.Version, next); err != nil {
			t.Fatal(err)
		}
	}
	return ctx, st, d, set
}

// approveThroughGate files a task with a pending plan gate and approves it
// the way an operator does, so the approval path queues any publication.
func approveThroughGate(t *testing.T, ctx context.Context, st store.Store, d *Dispatcher, id string) core.Task {
	t.Helper()
	task := core.Task{ID: id, Workspace: "test", Repo: "app", Source: "github:acme/app#19", Title: id, BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskRunning, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: id, Content: "## Intent\nApproved"}); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: id + "-spec", TaskID: id, Stage: core.StageSpec, State: core.JobDone}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	gate, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true})
	if err != nil {
		t.Fatal(err)
	}
	if err = d.HandleIntervention(ctx, gate.Task, job, core.Intervention{Action: core.InterventionApprove}); err != nil {
		t.Fatal(err)
	}
	approved, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return approved
}

// finishedApprovedTask is a merged or closed task whose plan was approved
// while publication was off, so it has no lifecycle row.
func finishedApprovedTask(t *testing.T, ctx context.Context, st store.Store, id string, state core.TaskState) core.Task {
	t.Helper()
	task := core.Task{ID: id, Workspace: "test", Repo: "app", Source: "cli", Title: id, BaseBranch: "main", Branch: "conveyor/" + id, State: state, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: id, Content: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, id, spec.Version); err != nil {
		t.Fatal(err)
	}
	return task
}

// waitPastApproval separates approval and turn-on times beyond the
// microsecond precision both durable backends store.
func waitPastApproval(t *testing.T, ctx context.Context, st store.Store, taskID string) {
	t.Helper()
	spec, ok, err := st.GetLatestSpecVersion(ctx, taskID)
	if err != nil || !ok || spec.ApprovedAt.IsZero() {
		t.Fatalf("approval=%+v ok=%t err=%v", spec, ok, err)
	}
	for !time.Now().After(spec.ApprovedAt.Add(time.Millisecond)) {
		runtime.Gosched()
	}
}

func refuseForgeCalls(t *testing.T, d *Dispatcher) {
	d.PublishIssue = func(context.Context, githubtrigger.IssuePublication) (githubtrigger.IssuePublicationResult, error) {
		t.Error("issue publication called the forge")
		return githubtrigger.IssuePublicationResult{}, errors.New("forge call refused")
	}
}

// An absent setting is off: approval queues no lifecycle, reconciliation
// repairs none, and no forge call is made for the source issue
// (req-delivery-and-forge AC-8.1, AC-8.2).
func TestIssuePublicationOffQueuesNothingAtApproval(t *testing.T) {
	ctx, st, d, _ := issuePublicationWorkspace(t)
	refuseForgeCalls(t, d)
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IssuePublication.Enabled {
		t.Fatalf("absent setting=%+v, want off", cfg.IssuePublication)
	}
	task := approveThroughGate(t, ctx, st, d, "off-approval")
	if spec, _, _ := st.GetLatestSpecVersion(ctx, task.ID); !spec.Approved {
		t.Fatalf("plan not approved: %+v", spec)
	}
	if _, ok, getErr := st.GetGitHubLifecycle(ctx, task.ID); getErr != nil || ok {
		t.Fatalf("approval with publication off queued a lifecycle ok=%t err=%v", ok, getErr)
	}
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 0 {
		t.Fatalf("reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
	if _, ok, _ := st.GetGitHubLifecycle(ctx, task.ID); ok || task.GitHub != nil {
		t.Fatalf("reconcile queued a lifecycle; association=%+v", task.GitHub)
	}
	if count, countErr := st.CountEvents(ctx, task.ID, "github_issue.publication_queued"); countErr != nil || count != 0 {
		t.Fatalf("queued events=%d err=%v", count, countErr)
	}
}

// Turning the setting on publishes for a later approval and for no task
// approved earlier, including a finished one, across a reconcile tick
// (req-delivery-and-forge AC-8.3).
func TestIssuePublicationTurnOnPublishesOnlyLaterApprovals(t *testing.T) {
	ctx, st, d, set := issuePublicationWorkspace(t)
	earlierMerged := finishedApprovedTask(t, ctx, st, "earlier-merged", core.TaskMerged)
	earlierClosed := finishedApprovedTask(t, ctx, st, "earlier-closed", core.TaskClosed)
	waitPastApproval(t, ctx, st, earlierClosed.ID)
	set(true)
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IssuePublication.Enabled || cfg.IssuePublication.EnabledAt.IsZero() {
		t.Fatalf("turned-on setting=%+v", cfg.IssuePublication)
	}
	later := approveThroughGate(t, ctx, st, d, "later-approval")
	lifecycle, ok, err := st.GetGitHubLifecycle(ctx, later.ID)
	if err != nil || !ok || lifecycle.State != core.GitHubPublicationQueued || lifecycle.SourceIssueNumber != 19 {
		t.Fatalf("later approval lifecycle=%+v ok=%t err=%v", lifecycle, ok, err)
	}
	// A later approval whose queueing was lost before a restart is repaired.
	gap := core.Task{ID: "later-gap", Workspace: "test", Repo: "app", Source: "cli", BaseBranch: "main", Branch: "conveyor/later-gap", State: core.TaskRunning, CreatedAt: time.Now()}
	if err = st.CreateTask(ctx, gap); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: gap.ID, Content: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, gap.ID, spec.Version); err != nil {
		t.Fatal(err)
	}
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 1 {
		t.Fatalf("reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
	if _, ok, _ := st.GetGitHubLifecycle(ctx, gap.ID); !ok {
		t.Fatal("later approval's lost lifecycle was not repaired")
	}
	for _, earlier := range []core.Task{earlierMerged, earlierClosed} {
		if _, ok, getErr := st.GetGitHubLifecycle(ctx, earlier.ID); getErr != nil || ok {
			t.Fatalf("task %s approved before the turn-on was queued ok=%t err=%v", earlier.ID, ok, getErr)
		}
	}
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 0 {
		t.Fatalf("repeat reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
}

// Turning the setting off ends a queued, uncreated publication skipped
// without a forge write, and leaves a published issue unchanged
// (req-delivery-and-forge AC-8.4).
func TestIssuePublicationTurnOffSkipsQueuedPublication(t *testing.T) {
	ctx, st, d, set := issuePublicationWorkspace(t)
	set(true)
	queued := approveThroughGate(t, ctx, st, d, "queued-publication")
	published := approveThroughGate(t, ctx, st, d, "published-publication")
	done, _, err := st.GetGitHubLifecycle(ctx, published.ID)
	if err != nil {
		t.Fatal(err)
	}
	done.State, done.IssueNumber, done.IssueURL, done.Outcome = core.GitHubPublicationPublished, 7, "https://github.com/acme/app/issues/7", "created"
	if err = st.UpdateGitHubLifecycle(ctx, done); err != nil {
		t.Fatal(err)
	}
	set(false)
	refuseForgeCalls(t, d)
	worker := &githubIssuePublicationWorker{dispatcher: d}
	for i, taskID := range []string{queued.ID, published.ID} {
		if err = worker.Work(ctx, githubIssuePublicationJob(taskID, i+1)); err != nil {
			t.Fatalf("publication of %s with the setting off: %v", taskID, err)
		}
	}
	skipped, ok, err := st.GetGitHubLifecycle(ctx, queued.ID)
	if err != nil || !ok || skipped.State != core.GitHubPublicationSkipped || skipped.Outcome != "skipped" || skipped.IssueNumber != 0 || skipped.Attempts != 0 || skipped.CreateAttempts != 0 {
		t.Fatalf("queued publication after turn-off=%+v ok=%t err=%v", skipped, ok, err)
	}
	if count, countErr := st.CountEvents(ctx, queued.ID, "github_issue.publication_skipped"); countErr != nil || count != 1 {
		t.Fatalf("skipped events=%d err=%v", count, countErr)
	}
	unchanged, _, _ := st.GetGitHubLifecycle(ctx, published.ID)
	if unchanged.State != core.GitHubPublicationPublished || unchanged.IssueNumber != 7 || unchanged.Outcome != "created" {
		t.Fatalf("published issue changed: %+v", unchanged)
	}
	// Turning the setting on again never revives the skipped publication.
	set(true)
	if err = worker.Work(ctx, githubIssuePublicationJob(queued.ID, 3)); err != nil {
		t.Fatal(err)
	}
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 0 {
		t.Fatalf("reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
	if again, _, _ := st.GetGitHubLifecycle(ctx, queued.ID); again.State != core.GitHubPublicationSkipped {
		t.Fatalf("skipped publication reopened: %+v", again)
	}
}

// A turn-on that commits after the approval but before the approval path
// reads the configuration queues nothing for that approval: the persisted
// approval time precedes the turn-on (req-delivery-and-forge AC-8.2, AC-8.3).
func TestIssuePublicationTurnOnAfterApprovalCommitQueuesNothing(t *testing.T) {
	ctx, st, d, set := issuePublicationWorkspace(t)
	refuseForgeCalls(t, d)
	const taskID = "approved-before-turn-on"
	read := d.ConfigProvider
	turnedOn := false
	d.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
		// The first configuration read after the approval commits turns the
		// setting on, exactly between the approval and queueApprovedIssue.
		if spec, ok, err := st.GetLatestSpecVersion(ctx, taskID); err == nil && ok && spec.Approved && !turnedOn {
			turnedOn = true
			waitPastApproval(t, ctx, st, taskID)
			set(true)
		}
		return read(ctx)
	}
	task := approveThroughGate(t, ctx, st, d, taskID)
	if !turnedOn {
		t.Fatal("the setting was not turned on between approval and the configuration read")
	}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	spec, _, err := st.GetLatestSpecVersion(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IssuePublication.Enabled || !spec.ApprovedAt.Before(cfg.IssuePublication.EnabledAt) {
		t.Fatalf("setting=%+v approved_at=%s, want a turn-on after the approval", cfg.IssuePublication, spec.ApprovedAt)
	}
	if _, ok, getErr := st.GetGitHubLifecycle(ctx, task.ID); getErr != nil || ok {
		t.Fatalf("approval before the turn-on queued a lifecycle ok=%t err=%v", ok, getErr)
	}
	if repaired, reconcileErr := d.ReconcileGitHubLifecycles(ctx); reconcileErr != nil || repaired != 0 {
		t.Fatalf("reconcile repaired=%d err=%v", repaired, reconcileErr)
	}
	if _, ok, _ := st.GetGitHubLifecycle(ctx, task.ID); ok {
		t.Fatal("reconcile queued the approval made before the turn-on")
	}
	// A plan approved after the turn-on still publishes through the same path.
	later := approveThroughGate(t, ctx, st, d, "approved-after-turn-on")
	if lifecycle, ok, getErr := st.GetGitHubLifecycle(ctx, later.ID); getErr != nil || !ok || lifecycle.State != core.GitHubPublicationQueued {
		t.Fatalf("later approval lifecycle=%+v ok=%t err=%v", lifecycle, ok, getErr)
	}
}

// A publication queued before a turn-off never publishes after a later
// turn-on, even when no handler ran while the setting was off. A published
// issue stays unchanged and a later approval still publishes
// (req-delivery-and-forge AC-8.3, AC-8.4; DEC-91).
func TestIssuePublicationReenableSkipsEarlierQueuedPublication(t *testing.T) {
	ctx, st, d, set := issuePublicationWorkspace(t)
	set(true)
	queued := approveThroughGate(t, ctx, st, d, "queued-before-off")
	published := approveThroughGate(t, ctx, st, d, "published-before-off")
	done, _, err := st.GetGitHubLifecycle(ctx, published.ID)
	if err != nil {
		t.Fatal(err)
	}
	done.State, done.IssueNumber, done.IssueURL, done.Outcome = core.GitHubPublicationPublished, 8, "https://github.com/acme/app/issues/8", "created"
	if err = st.UpdateGitHubLifecycle(ctx, done); err != nil {
		t.Fatal(err)
	}
	set(false)
	waitPastApproval(t, ctx, st, published.ID)
	set(true)
	refuseForgeCalls(t, d)
	worker := &githubIssuePublicationWorker{dispatcher: d}
	for i, taskID := range []string{queued.ID, published.ID} {
		if err = worker.Work(ctx, githubIssuePublicationJob(taskID, i+1)); err != nil {
			t.Fatalf("publication of %s after the off/on cycle: %v", taskID, err)
		}
	}
	skipped, _, err := st.GetGitHubLifecycle(ctx, queued.ID)
	if err != nil || skipped.State != core.GitHubPublicationSkipped || skipped.Outcome != "skipped" || skipped.IssueNumber != 0 || skipped.Attempts != 0 {
		t.Fatalf("earlier queued publication after the off/on cycle=%+v err=%v", skipped, err)
	}
	if count, countErr := st.CountEvents(ctx, queued.ID, "github_issue.publication_skipped"); countErr != nil || count != 1 {
		t.Fatalf("skipped events=%d err=%v", count, countErr)
	}
	if unchanged, _, _ := st.GetGitHubLifecycle(ctx, published.ID); unchanged.State != core.GitHubPublicationPublished || unchanged.IssueNumber != 8 || unchanged.Outcome != "created" {
		t.Fatalf("published issue changed: %+v", unchanged)
	}
	later := approveThroughGate(t, ctx, st, d, "approved-after-reenable")
	publishes := 0
	d.PublishIssue = func(context.Context, githubtrigger.IssuePublication) (githubtrigger.IssuePublicationResult, error) {
		publishes++
		return githubtrigger.IssuePublicationResult{Number: 9, URL: "https://github.com/acme/app/issues/9"}, nil
	}
	if err = worker.Work(ctx, githubIssuePublicationJob(later.ID, 3)); err != nil {
		t.Fatal(err)
	}
	if lifecycle, _, _ := st.GetGitHubLifecycle(ctx, later.ID); publishes != 1 || lifecycle.State != core.GitHubPublicationPublished || lifecycle.IssueNumber != 9 {
		t.Fatalf("later approval publishes=%d lifecycle=%+v", publishes, lifecycle)
	}
}

// TestTaskPRTitleKinds states which tag a pull request title gets. Each row
// gives the whole title, and rows that get no tag sit beside a close variant
// that gets one.
func TestTaskPRTitleKinds(t *testing.T) {
	member := PullRequestCrateFacts{TargetsCrateBranch: true}
	linked := PullRequestCrateFacts{Linked: true}
	unread := PullRequestCrateFacts{LookupFailed: true}
	for _, tc := range []struct {
		name string
		// title and class are the stored task's. summary defaults to title.
		title, class string
		// head, base and repoBase default to an ordinary task branch into main.
		head, base, repoBase string
		crate                PullRequestCrateFacts
		summary              string
		want                 string
	}{
		// An existing tag wins over every other rule and is not changed.
		{name: "lower-case tag", title: "Repair login", class: "bug", summary: "[fix] x", want: "[fix] x"},
		{name: "unknown tag", title: "Repair login", class: "bug", summary: "[x] text", want: "[x] text"},
		{name: "tag with a space", title: "Repair login", class: "bug", summary: "[team A] x", want: "[team A] x"},
		{name: "tagged task title", title: "[fix] x", class: "feature", want: "[fix] x"},
		{name: "tag in a crate pull request", title: "Ship June", class: "bug", head: "crate/june", crate: linked, summary: "[fix] x", want: "[fix] x"},
		{name: "tag in a release pull request", title: "Release", class: "chore", head: "develop", base: "master", summary: "[fix] x", want: "[fix] x"},
		{name: "own tag again", title: "Repair login", class: "bug", summary: "[FIX] Repair login", want: "[FIX] Repair login"},
		{name: "own release tag again", title: "Release", head: "develop", base: "master", summary: "[DEVELOP>MASTER] Release", want: "[DEVELOP>MASTER] Release"},

		// Text that only looks like a tag.
		{name: "Markdown link", title: "Repair login", class: "bug", summary: "[x](url)", want: "[FIX] [x](url)"},
		{name: "brackets alone", title: "Repair login", class: "bug", summary: "[x]", want: "[FIX] [x]"},
		{name: "empty brackets", title: "Repair login", class: "bug", summary: "[] x", want: "[FIX] [] x"},
		{name: "nested brackets", title: "Repair login", class: "bug", summary: "[a [b]] x", want: "[FIX] [a [b]] x"},
		{name: "leading space", title: "Repair login", class: "bug", summary: " [fix] x", want: "[FIX]  [fix] x"},
		{name: "line break in brackets", title: "Repair login", class: "bug", summary: "[a\nb] x", want: "[FIX] [a b] x"},
		{name: "line separator in brackets", title: "Repair login", class: "bug", summary: "[a\u2028b] x", want: "[FIX] [a b] x"},
		{name: "tag later in the title", title: "Repair login", class: "bug", summary: "Repair [fix] x", want: "[FIX] Repair [fix] x"},

		// The crate's record decides first, on any branch.
		{name: "linked custom branch", title: "Ship June", class: "chore", head: "train/june", crate: linked, want: "[CRATE] Ship June"},
		{name: "linked crate branch", title: "Ship June", class: "chore", head: "crate/june", crate: linked, want: "[CRATE] Ship June"},
		{name: "linked release branches", title: "Ship June", class: "chore", head: "develop", base: "master", repoBase: "master", crate: linked, want: "[CRATE] Ship June"},
		{name: "linked into the crate branch", title: "Ship June", class: "chore", head: "train/june", base: "crate/june", crate: PullRequestCrateFacts{Linked: true, TargetsCrateBranch: true}, want: "[CRATE] Ship June"},
		{name: "linked typed title", title: "fix: june", class: "bug", head: "train/june", crate: linked, want: "[CRATE] june"},

		// The branch name counts only for a merge into the configured base.
		{name: "crate branch into main", title: "Ship June", class: "chore", head: "crate/june", want: "[CRATE] Ship June"},
		{name: "crate branch into a configured develop", title: "Ship June", class: "chore", head: "crate/june", base: "develop", repoBase: "develop", want: "[CRATE] Ship June"},
		{name: "crate branch into another develop", title: "Ship June", class: "chore", head: "crate/june", base: "develop", want: "[CHORE] Ship June"},
		{name: "crate topic into staging", title: "Add export", class: "feature", head: "crate/topic", base: "staging", want: "[FEAT] Add export"},
		{name: "crate topic into a crate branch", title: "Add export", class: "feature", head: "crate/topic", base: "crate/june", crate: member, want: "[FEAT] Add export"},
		{name: "crate topic into a crate branch that is the base", title: "Add export", class: "feature", head: "crate/topic", base: "crate/june", repoBase: "crate/june", crate: member, want: "[FEAT] Add export"},
		{name: "no name after crate/", title: "Ship June", class: "chore", head: "crate/", want: "[CHORE] Ship June"},
		{name: "crate/ inside a branch", title: "Ship June", class: "chore", head: "topic/crate/june", want: "[CHORE] Ship June"},
		{name: "ordinary member", title: "Add export", class: "feature", head: "topic", base: "train/june", crate: member, want: "[FEAT] Add export"},

		// An unread crate gives no guess, except from the branch name.
		{name: "unread crate, crate branch", title: "Ship June", class: "chore", head: "crate/june", crate: unread, want: "[CRATE] Ship June"},
		{name: "unread crate, class", title: "Ship June", class: "bug", head: "train/june", crate: unread, want: "Ship June"},
		{name: "unread crate, type", title: "fix: june", class: "bug", head: "train/june", crate: unread, want: "fix: june"},
		{name: "unread crate, release", title: "Ship June", class: "bug", head: "develop", base: "master", crate: unread, want: "Ship June"},

		// Only the exact branch pair is a release.
		{name: "release", title: "Release 4", class: "chore", head: "develop", base: "master", want: "[DEVELOP>MASTER] Release 4"},
		{name: "release before type", title: "fix: release", class: "bug", head: "develop", base: "master", want: "[DEVELOP>MASTER] release"},
		{name: "crate before the author's type", title: "Ship June", class: "chore", head: "crate/june", summary: "feat(crates): june", want: "[CRATE] june"},
		{name: "release with only a scope", title: "fix(deploy):", class: "bug", head: "develop", base: "master", want: "[DEVELOP>MASTER] deploy"},
		{name: "develop into main", title: "Release 4", class: "chore", head: "develop", base: "main", want: "[CHORE] Release 4"},
		{name: "other branch into master", title: "Release 4", class: "chore", head: "develop-2", base: "master", want: "[CHORE] Release 4"},

		// A type at the start of the title becomes the tag, and the title
		// keeps only the words after it.
		{name: "fix", title: "fix: x", class: "feature", want: "[FIX] x"},
		{name: "feat", title: "feat: x", class: "bug", want: "[FEAT] x"},
		{name: "chore", title: "chore: x", class: "bug", want: "[CHORE] x"},
		{name: "refactor", title: "refactor: x", class: "bug", want: "[REFACTOR] x"},
		{name: "docs", title: "docs: x", class: "bug", want: "[DOCS] x"},
		{name: "test", title: "test: x", class: "bug", want: "[TEST] x"},
		{name: "perf", title: "perf: x", class: "bug", want: "[PERF] x"},
		{name: "ci", title: "ci: x", class: "bug", want: "[CI] x"},
		{name: "scope and breaking mark", title: "docs(api)!: x", class: "bug", want: "[DOCS] x"},
		{name: "scope", title: "perf(store): x", class: "bug", want: "[PERF] x"},
		{name: "breaking mark", title: "refactor!: x", class: "bug", want: "[REFACTOR] x"},
		{name: "colon without a space", title: "docs:x", class: "bug", want: "[DOCS] x"},
		{name: "type without a class", title: "docs: x", want: "[DOCS] x"},
		{name: "scope in a web fix", title: "fix(web): remove flakes", class: "bug", want: "[FIX] remove flakes"},
		{name: "feature filed as a chore", title: "feat(crates): group tasks", class: "chore", want: "[FEAT] group tasks"},
		{name: "several spaces and a break after the colon", title: "fix(web):  \n remove flakes", class: "bug", want: "[FIX] remove flakes"},
		{name: "only a scope after the type", title: "fix(web):", class: "bug", want: "[FIX] web"},
		{name: "only a scope and spaces", title: "fix(web):  ", class: "bug", want: "[FIX] web"},
		{name: "two types", title: "fix: fix(web): remove flakes", class: "bug", want: "[FIX] remove flakes"},
		{name: "two different types", title: "feat: fix: remove flakes", class: "bug", want: "[FEAT] remove flakes"},
		{name: "two types and only a scope", title: "fix: fix(web):", class: "bug", want: "[FIX] web"},
		{name: "type word without a colon stays", title: "fix:  fix(web) the build", class: "bug", want: "[FIX] fix(web) the build"},
		{name: "nothing after the type", title: "fix:", class: "chore", want: "[FIX] Conveyor task task-1"},
		{name: "nothing after the breaking mark", title: "feat!: ", class: "chore", want: "[FEAT] Conveyor task task-1"},
		{name: "author's empty type, task title words", title: "Repair login", class: "chore", summary: "fix:", want: "[FIX] Repair login"},
		{name: "author's empty type, typed task title", title: "feat(export): add export", class: "chore", summary: "fix: ", want: "[FIX] add export"},
		{name: "author's empty type, scoped task title", title: "docs(guide):", class: "chore", summary: "fix:", want: "[FIX] guide"},

		// The author's own type wins over the task's type and class.
		{name: "author's own type", title: "Add export", class: "feature", summary: "fix: my words", want: "[FIX] my words"},
		{name: "author's type over the task's type", title: "feat: export", class: "feature", summary: "fix(api): my words", want: "[FIX] my words"},
		{name: "author's wording without a type", title: "docs: guide", class: "bug", summary: "My words", want: "[DOCS] My words"},
		{name: "author's wording, class only", title: "Add export", class: "chore", summary: "My words", want: "[CHORE] My words"},

		// Prose and near misses state no type.
		{name: "missing colon", title: "fix the build", class: "chore", want: "[CHORE] fix the build"},
		{name: "scope without a colon", title: "fix(api) the build", class: "chore", want: "[CHORE] fix(api) the build"},
		{name: "empty scope", title: "fix(): x", class: "chore", want: "[CHORE] fix(): x"},
		{name: "upper case", title: "Fix: x", class: "chore", want: "[CHORE] Fix: x"},
		{name: "longer word", title: "fixes: x", class: "chore", want: "[CHORE] fixes: x"},
		{name: "unlisted type", title: "style: x", class: "chore", want: "[CHORE] style: x"},
		{name: "type later in the title", title: "Then fix: x", class: "chore", want: "[CHORE] Then fix: x"},
		{name: "space before the type", title: " fix: x", class: "chore", want: "[CHORE]  fix: x"},

		{name: "bug", title: "Repair login", class: "bug", want: "[FIX] Repair login"},
		{name: "feature", title: "Add export", class: "feature", want: "[FEAT] Add export"},
		{name: "chore class", title: "Bump tools", class: "chore", want: "[CHORE] Bump tools"},
		{name: "no class", title: "Bump tools", want: "Bump tools"},
		{name: "unknown class", title: "Bump tools", class: "epic", want: "Bump tools"},
	} {
		task := core.Task{ID: "task-1", Title: tc.title, Class: tc.class, Branch: "conveyor/task-1", BaseBranch: "main"}
		repoBase, summary := "main", tc.title
		if tc.head != "" {
			task.Branch = tc.head
		}
		if tc.base != "" {
			task.BaseBranch = tc.base
		}
		if tc.repoBase != "" {
			repoBase = tc.repoBase
		}
		if tc.summary != "" {
			summary = tc.summary
		}
		got := TaskPullRequestTitle(task, repoBase, tc.crate, summary)
		if got != tc.want {
			t.Errorf("%s: title %q, want %q", tc.name, got, tc.want)
		}
		if again := TaskPullRequestTitle(task, repoBase, tc.crate, got); again != got {
			t.Errorf("%s: a second pass changed %q to %q", tc.name, got, again)
		}
	}
}

// TestTaskPRTitleBounds keeps a title on one line and within 256 characters,
// and takes away nothing else from the summary.
func TestTaskPRTitleBounds(t *testing.T) {
	// Each of these letters has two bytes, so a cut by bytes shows.
	letters := func(n int) string { return strings.Repeat("é", n) }
	typed := core.Task{Title: "Repair login", Class: "bug", Branch: "conveyor/task-1", BaseBranch: "main"}
	plain := typed
	plain.Class = ""
	for _, tc := range []struct {
		name          string
		task          core.Task
		summary, want string
		length        int
	}{
		{"NUL", typed, "a\x00b", "[FIX] a b", 9},
		{"one run of breaks", typed, "a\r\n\t\u2028\u2029\u0085b", "[FIX] a b", 9},
		{"two runs", typed, "a\nb\nc", "[FIX] a b c", 11},
		{"ordinary spaces stay", typed, "  a  b \n c  ", "[FIX]   a  b   c  ", 18},
		{"break after a kept tag", typed, "[fix] a\nb", "[fix] a b", 9},
		{"break without a tag", plain, "a\nb", "a b", 3},
		{"joined emoji and symbols stay", typed, "Ship 👩‍💻 “now” – 100%", "[FIX] Ship 👩‍💻 “now” – 100%", 27},

		{"255 with a tag", typed, letters(249), "[FIX] " + letters(249), 255},
		{"256 with a tag", typed, letters(250), "[FIX] " + letters(250), 256},
		{"257 with a tag", typed, letters(251), "[FIX] " + letters(249) + "…", 256},
		{"255 without a tag", plain, letters(255), letters(255), 255},
		{"256 without a tag", plain, letters(256), letters(256), 256},
		{"257 without a tag", plain, letters(257), letters(255) + "…", 256},
		{"257 with a kept tag", typed, "[team A] " + letters(248), "[team A] " + letters(246) + "…", 256},
		{"breaks count after they are joined", typed, letters(249) + "\r\n", "[FIX] " + letters(249) + " ", 256},
		{"type taken off before the cut", typed, "feat(web): " + letters(251), "[FEAT] " + letters(248) + "…", 256},
		{"type taken off within the limit", typed, "feat(web): " + letters(249), "[FEAT] " + letters(249), 256},
		{"blank", typed, "", "", 0},
	} {
		got := TaskPullRequestTitle(tc.task, "main", PullRequestCrateFacts{}, tc.summary)
		if got != tc.want {
			t.Errorf("%s: title %q, want %q", tc.name, got, tc.want)
		}
		if length := len([]rune(got)); length != tc.length {
			t.Errorf("%s: %d characters, want %d", tc.name, length, tc.length)
		}
		if again := TaskPullRequestTitle(tc.task, "main", PullRequestCrateFacts{}, got); again != got {
			t.Errorf("%s: a second pass changed %q to %q", tc.name, got, again)
		}
	}
}
