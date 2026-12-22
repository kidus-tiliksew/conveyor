package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// Each queue handler works in the workspace of the log partition that holds
// its job and refuses a job whose arguments name another one
// (component-durable-queue, How it works, step 1). These tests capture the
// process log, so none of them runs in parallel.

const (
	// foreignWorkspace is the other workspace of a mismatched job.
	foreignWorkspace = "other"
	// ambientWorkspace is bound on the context a handler receives. Neither the
	// envelope nor the arguments name it, so a handler that binds no workspace
	// is visible.
	ambientWorkspace = "ambient"
	discardReason    = "the last attempt failed"
)

// workspaceCase is one job kind with a record its handler would act on. job
// names home in the envelope and in the arguments.
type workspaceCase struct {
	home   string
	d      *Dispatcher
	job    queue.Job
	taskID string
	// row reads the record the handler changes, for the snapshot.
	row func(context.Context) (any, error)
	// calls counts forge, recipient-check, and mail calls.
	calls func() int
	// worked requires the effect of a matching Work call, and discarded the
	// effect of a matching Discarded call.
	worked    func(t *testing.T, lines []string)
	discarded func(t *testing.T)
	// private lists job data that no log line may hold.
	private []string
}

func noRow(context.Context) (any, error) { return nil, nil }

func inWorkspace(t *testing.T, workspace string) context.Context {
	return store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
}

func dispatchTaskCase(t *testing.T) workspaceCase {
	ctx := inWorkspace(t, "test")
	cfg := &config.Config{
		Workspace: "test",
		Routing:   config.Routing{Stages: map[string]config.StageRoute{"spec": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}},
		Repos:     []config.Repo{{Name: "app", URL: "https://example.test/app.git", Base: "main"}},
	}
	st := store.NewMemoryWithConfig(cfg)
	task := core.Task{ID: "workspace-dispatch", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/workspace-dispatch", State: core.TaskQueued, NextStage: core.StageSpec, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	return workspaceCase{
		home: "test", d: New(st, cfg, nil), taskID: task.ID, row: noRow, calls: func() int { return 0 },
		job: testJob(queue.DispatchTaskArgs{WorkspaceID: "test", TaskID: task.ID}, 1, 1, 5),
		worked: func(t *testing.T, _ []string) {
			orders, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil || len(orders) != 1 || orders[0].State != core.WorkOrderQueued {
				t.Fatalf("work orders=%+v err=%v, want one queued order", orders, err)
			}
		},
		discarded: func(t *testing.T) {
			current, err := st.GetTask(ctx, task.ID)
			if err != nil || current.State != core.TaskParked {
				t.Fatalf("task state=%s err=%v, want parked", current.State, err)
			}
			events, err := st.ListEvents(ctx, task.ID)
			if err != nil || !slices.ContainsFunc(events, func(event core.Event) bool {
				return event.Kind == "dispatch.failed" && strings.Contains(string(event.Payload), discardReason)
			}) {
				t.Fatalf("no dispatch.failed event with the reason, err=%v", err)
			}
		},
	}
}

func issuePublicationCase(t *testing.T) workspaceCase {
	ctx, st, worker, taskID := githubIssuePublicationFixture(t)
	calls := 0
	worker.dispatcher.PublishIssue = func(publishCtx context.Context, publication githubtrigger.IssuePublication) (githubtrigger.IssuePublicationResult, error) {
		calls++
		if err := publication.BeforeCreate(publishCtx); err != nil {
			return githubtrigger.IssuePublicationResult{}, err
		}
		return githubtrigger.IssuePublicationResult{Number: 42, URL: "https://github.com/acme/app/issues/42"}, nil
	}
	read := func(t *testing.T) core.GitHubLifecycle {
		row, ok, err := st.GetGitHubLifecycle(ctx, taskID)
		if err != nil || !ok {
			t.Fatalf("issue publication found=%t err=%v", ok, err)
		}
		return row
	}
	return workspaceCase{
		home: "test", d: worker.dispatcher, taskID: taskID, calls: func() int { return calls },
		job: githubIssuePublicationJob(taskID, 1),
		row: func(ctx context.Context) (any, error) {
			row, _, err := st.GetGitHubLifecycle(ctx, taskID)
			return row, err
		},
		worked: func(t *testing.T, _ []string) {
			if row := read(t); row.State != core.GitHubPublicationPublished || row.IssueNumber != 42 || calls != 1 {
				t.Fatalf("issue publication=%+v forge calls=%d, want published once", row, calls)
			}
		},
		discarded: func(t *testing.T) {
			if row := read(t); row.State != core.GitHubPublicationFailed || row.LastError != discardReason {
				t.Fatalf("issue publication=%+v, want failed with the reason", row)
			}
		},
	}
}

func reviewPublicationCase(t *testing.T) workspaceCase {
	ctx, st, worker, publication := reviewPublicationFixture(t, "approve")
	calls := 0
	worker.dispatcher.PublishReview = func(context.Context, githubtrigger.ReviewPublication) (githubtrigger.ReviewPublicationResult, error) {
		calls++
		return githubtrigger.ReviewPublicationResult{CommentID: 51, ReviewedCommitSHA: "head-1"}, nil
	}
	read := func(t *testing.T) core.ReviewPublication {
		row, err := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	return workspaceCase{
		home: "test", d: worker.dispatcher, taskID: publication.TaskID, calls: func() int { return calls },
		job: reviewPublicationJob(publication.ReviewWorkOrderID, 1),
		row: func(ctx context.Context) (any, error) {
			return st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
		},
		worked: func(t *testing.T, _ []string) {
			if row := read(t); row.State != core.ReviewPublicationPublished || row.CommentID != 51 || calls != 1 {
				t.Fatalf("review publication=%+v forge calls=%d, want published once", row, calls)
			}
		},
		discarded: func(t *testing.T) {
			if row := read(t); row.State != core.ReviewPublicationFailed || row.LastError != discardReason {
				t.Fatalf("review publication=%+v, want failed with the reason", row)
			}
		},
	}
}

func policyStatusCase(t *testing.T) workspaceCase {
	ctx, st, task, d, forge := riskGateFixture(t, "workspace-policy", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 0})
	policy := withPolicyForge(d, forge)
	return workspaceCase{
		home: "test", d: d, taskID: task.ID, calls: func() int { return len(policy.states()) },
		job: policyJob(task.ID, gateHead, 1),
		row: func(context.Context) (any, error) {
			row, _, err := st.GetReviewPolicyStatus(ctx, task.ID, gateHead)
			return row, err
		},
		worked: func(t *testing.T, _ []string) {
			row := policyRow(t, st, ctx, task.ID, gateHead)
			if row.State != core.ReviewPolicyStatusPublished || row.Published != core.PolicyStatusPending || len(policy.states()) != 1 {
				t.Fatalf("policy status=%+v forge calls=%v, want pending published once", row, policy.states())
			}
		},
		discarded: func(t *testing.T) {
			if row := policyRow(t, st, ctx, task.ID, gateHead); row.State != core.ReviewPolicyStatusFailed || row.LastError != discardReason {
				t.Fatalf("policy status=%+v, want failed with the reason", row)
			}
		},
	}
}

func pullRequestCloseCase(t *testing.T) workspaceCase {
	ctx, st, d, retired, _ := closeOwnershipFixture(t, true)
	calls, closes := 0, 0
	pr := githubtrigger.PullRequest{Number: 42, URL: "https://github.com/org/repo/pull/42", State: "open"}
	d.PullRequestForClose = func(context.Context, string, string) (githubtrigger.PullRequest, error) { calls++; return pr, nil }
	d.PullRequestForNumber = func(context.Context, string, int) (githubtrigger.PullRequest, error) { calls++; return pr, nil }
	d.ClosePullRequest = func(context.Context, string, int, string, string) error {
		calls++
		closes++
		pr.State = "closed"
		return nil
	}
	return workspaceCase{
		home: "demo", d: d, taskID: retired.ID, calls: func() int { return calls },
		job: testJob(queue.PullRequestCloseArgs{WorkspaceID: "demo", TaskID: retired.ID}, 1, 1, 5),
		row: func(context.Context) (any, error) {
			row, _, err := st.GetPullRequestClose(ctx, retired.ID)
			return row, err
		},
		worked: func(t *testing.T, _ []string) {
			row, ok, err := st.GetPullRequestClose(ctx, retired.ID)
			if err != nil || !ok || !row.Terminal() || row.State != "closed" || row.Outcome != "closed" || closes != 1 {
				t.Fatalf("close=%+v found=%t closes=%d err=%v, want closed once", row, ok, closes, err)
			}
		},
	}
}

func orderClockCase(t *testing.T) workspaceCase {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "head"); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(-time.Minute)
	event := core.Event{TaskID: task.ID, Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{"head_sha": "head", "reason": "pending"})}
	if _, err := st.RecordCheckStatusDeadline(ctx, task.ID, "head", due, event); err != nil {
		t.Fatal(err)
	}
	calls := 0
	d.ReadCommitChecks = func(context.Context, string, string) (githubtrigger.CheckStatus, error) {
		calls++
		return githubtrigger.CheckStatus{Checks: []githubtrigger.Check{{Name: "deploy", State: githubtrigger.CheckPending}}}, nil
	}
	return workspaceCase{
		home: "test", d: d, taskID: task.ID, row: noRow, calls: func() int { return calls },
		job: orderClockJob(),
		worked: func(t *testing.T, _ []string) {
			current, err := st.GetTask(ctx, task.ID)
			if err != nil || current.CheckStatusDeadline != nil || calls != 1 {
				t.Fatalf("deadline=%v forge reads=%d err=%v, want the due deadline cleared after one read", current.CheckStatusDeadline, calls, err)
			}
		},
	}
}

// mailSpy records the workspace each recipient check and send runs in.
type mailSpy struct {
	checks, sends []string
	recipients    []string
}

func (s *mailSpy) check(ctx context.Context, _ string, workspaceIDs []string) (bool, error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.checks, s.recipients = append(s.checks, workspace), workspaceIDs
	return true, nil
}

func (s *mailSpy) Send(ctx context.Context, _ mailer.Message) (mailer.Receipt, error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.sends = append(s.sends, workspace)
	return mailer.Receipt{Provider: mailer.ProviderResend, MessageID: "id"}, nil
}

// emailCase queues one email to a person. Its recipient workspace list names
// neither workspace of a mismatch, so it can never decide the check.
func emailCase(t *testing.T, enabled bool) workspaceCase {
	st := store.NewMemory()
	spy := &mailSpy{}
	d := New(st, &config.Config{Workspace: "ws"}, nil)
	d.CheckEmailRecipient = spy.check
	if enabled {
		d.MailSender = spy
	}
	args := emailArgs()
	args.RecipientUserID, args.RecipientWorkspaceIDs = secretRecipient, []string{"digest-1", "digest-2"}
	return workspaceCase{
		home: "ws", d: d, row: noRow, calls: func() int { return len(spy.checks) + len(spy.sends) },
		job:     testJob(args, 1, 1, queue.EmailSendMaxAttempts),
		private: emailSecrets,
		worked: func(t *testing.T, lines []string) {
			if !enabled {
				if len(spy.checks)+len(spy.sends) != 0 || len(lines) != 1 || !strings.Contains(lines[0], "mail delivery is disabled") {
					t.Fatalf("disabled mail: checks=%d sends=%d log lines=%d, want only the disabled line", len(spy.checks), len(spy.sends), len(lines))
				}
				return
			}
			if !slices.Equal(spy.checks, []string{"ws"}) || !slices.Equal(spy.sends, []string{"ws"}) || !slices.Equal(spy.recipients, args.RecipientWorkspaceIDs) {
				t.Fatalf("recipient checks in %q, sends in %q, recipient workspaces %q, want one of each in the envelope's workspace", spy.checks, spy.sends, spy.recipients)
			}
		},
	}
}

var workspaceCases = []struct {
	name string
	new  func(*testing.T) workspaceCase
}{
	{"dispatch_task", dispatchTaskCase},
	{"github_issue_publication", issuePublicationCase},
	{"review_publication", reviewPublicationCase},
	{"review_policy_status", policyStatusCase},
	{"pull_request.close", pullRequestCloseCase},
	{"order_clock", orderClockCase},
	{"email_send", func(t *testing.T) workspaceCase { return emailCase(t, true) }},
	{"email_send_mail_disabled", func(t *testing.T) workspaceCase { return emailCase(t, false) }},
}

// mismatches builds both forms of a mismatched job, each with only one name
// changed. The record stays in home, so the first form exposes a handler that
// works in the envelope's workspace without the check, and the second one a
// handler that works in the arguments' workspace.
var mismatches = []struct {
	name string
	job  func(*testing.T, workspaceCase) (job queue.Job, argsWorkspace string)
}{
	{"arguments_name_another", func(t *testing.T, c workspaceCase) (queue.Job, string) {
		return withArgsWorkspace(t, c.job, foreignWorkspace), foreignWorkspace
	}},
	{"held_by_another", func(_ *testing.T, c workspaceCase) (queue.Job, string) {
		job := c.job
		job.WorkspaceID = foreignWorkspace
		return job, c.home
	}},
}

func withArgsWorkspace(t *testing.T, job queue.Job, workspace string) queue.Job {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(job.Args, &fields); err != nil {
		t.Fatal("the job arguments do not decode")
	}
	fields["workspace_id"], _ = json.Marshal(workspace)
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal("the job arguments do not encode")
	}
	job.Args = encoded
	return job
}

// registration returns the handlers the daemon would register for the job.
func (c workspaceCase) registration(t *testing.T) queue.Registration {
	t.Helper()
	for _, registration := range c.d.Registrations(&ShutdownMarker{}) {
		if registration.Kind == c.job.Kind {
			return registration
		}
	}
	t.Fatalf("no registration for %s", c.job.Kind)
	return queue.Registration{}
}

// snapshot reads the tasks, events, jobs, and work orders of both workspaces
// and the handler's own record.
func (c workspaceCase) snapshot(t *testing.T, st store.Store) string {
	t.Helper()
	var state []any
	for _, workspace := range []string{c.home, foreignWorkspace} {
		ctx := inWorkspace(t, workspace)
		tasks, err := st.ListTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		state = append(state, workspace, tasks)
		for _, task := range tasks {
			events, eventsErr := st.ListEvents(ctx, task.ID)
			jobs, jobsErr := st.ListJobs(ctx, task.ID)
			orders, ordersErr := st.ListTaskWorkOrders(ctx, task.ID)
			if eventsErr != nil || jobsErr != nil || ordersErr != nil {
				t.Fatalf("snapshot events=%v jobs=%v orders=%v", eventsErr, jobsErr, ordersErr)
			}
			state = append(state, events, jobs, orders)
		}
	}
	row, err := c.row(inWorkspace(t, c.home))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(append(state, row))
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// addForeignTask gives the other workspace a task, so its half of a snapshot
// is not empty.
func (c workspaceCase) addForeignTask(t *testing.T) {
	t.Helper()
	task := core.Task{ID: "foreign-task", Workspace: foreignWorkspace, Repo: "app", BaseBranch: "main", Branch: "conveyor/foreign-task", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := c.d.Store.CreateTask(inWorkspace(t, foreignWorkspace), task); err != nil {
		t.Fatal(err)
	}
}

type processLogWriter struct{ logs *logCapture }

func (w processLogWriter) Write(line []byte) (int, error) {
	w.logs.logf("%s", strings.TrimSuffix(string(line), "\n"))
	return len(line), nil
}

// call runs one handler call from a context bound to ambientWorkspace and
// returns its error and the log lines it wrote. A panic becomes an error: the
// trap store panics on every call.
func (c workspaceCase) call(t *testing.T, handle func(context.Context) error) (lines []string, err error) {
	t.Helper()
	logs := &logCapture{}
	previous := log.Writer()
	log.SetOutput(processLogWriter{logs})
	c.d.emailLogf = logs.logf
	defer func() {
		log.SetOutput(previous)
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("the handler panicked: %v", recovered)
		}
		lines = logs.all()
	}()
	return nil, handle(store.WithWorkspace(t.Context(), ambientWorkspace))
}

// trapStore has no store behind it, so any call on it panics.
type trapStore struct{ store.Store }

// refuse runs a mismatched call twice, on the real store and on the trap, and
// requires no error, no store call, no changed state, and no outside call. The
// trap catches a read that finds nothing, which leaves no trace in a snapshot.
// check receives the log lines of each run.
func (c workspaceCase) refuse(t *testing.T, handle func(context.Context) error, check func([]string)) {
	t.Helper()
	stored := c.d.Store
	before, calls := c.snapshot(t, stored), c.calls()
	lines, err := c.call(t, handle)
	if err != nil {
		t.Errorf("a mismatched job failed, so the queue would retry it: %v", err)
	}
	if after := c.snapshot(t, stored); after != before {
		t.Errorf("a mismatched job changed stored state")
	}
	check(lines)
	c.d.Store = trapStore{}
	lines, err = c.call(t, handle)
	c.d.Store = stored
	if err != nil {
		t.Errorf("a mismatched job reached the store: %v", err)
	}
	check(lines)
	if made := c.calls() - calls; made != 0 {
		t.Errorf("a mismatched job made %d forge, recipient-check, or mail calls", made)
	}
}

// Every Work function completes a job whose arguments name another workspace:
// no store call, no outside call, and one log line that names both workspaces.
func TestQueueWorkRefusesAnotherWorkspace(t *testing.T) {
	for _, tc := range workspaceCases {
		for _, mismatch := range mismatches {
			t.Run(tc.name+"/"+mismatch.name, func(t *testing.T) {
				c := tc.new(t)
				c.addForeignTask(t)
				job, argsWorkspace := mismatch.job(t, c)
				work := c.registration(t).Handle
				c.refuse(t, func(ctx context.Context) error { return work(ctx, job) }, func(lines []string) {
					t.Helper()
					if len(lines) != 1 {
						t.Errorf("log lines=%d, want one", len(lines))
						return
					}
					if !strings.Contains(lines[0], fmt.Sprintf(" workspace=%q args_workspace=%q", job.WorkspaceID, argsWorkspace)) {
						t.Error("the log line does not name both workspaces")
					}
					for i, private := range append(c.private, c.taskID) {
						if private != "" && strings.Contains(lines[0], private) {
							t.Errorf("the log line holds private job value %d", i)
						}
					}
				})
			})
		}
	}
}

// Every Discarded function returns nil for a mismatched job and leaves its
// record alone. The matching twin then changes that same record, so the
// refusal had something to protect.
func TestQueueDiscardRefusesAnotherWorkspace(t *testing.T) {
	covered := 0
	for _, tc := range workspaceCases {
		if probe := tc.new(t); probe.registration(t).Discarded == nil {
			continue
		}
		covered++
		for _, mismatch := range mismatches {
			t.Run(tc.name+"/"+mismatch.name, func(t *testing.T) {
				c := tc.new(t)
				c.addForeignTask(t)
				job, _ := mismatch.job(t, c)
				discard := c.registration(t).Discarded
				c.refuse(t, func(ctx context.Context) error { return discard(ctx, job, discardReason) }, func(lines []string) {
					t.Helper()
					if len(lines) != 0 {
						t.Errorf("log lines=%d, want none", len(lines))
					}
				})
				if t.Failed() {
					return
				}
				if _, err := c.call(t, func(ctx context.Context) error { return discard(ctx, c.job, discardReason) }); err != nil {
					t.Fatalf("matching discard: %v", err)
				}
				c.discarded(t)
			})
		}
	}
	if covered != 4 {
		t.Fatalf("discard handlers covered=%d, want 4", covered)
	}
}

// A matching job has its normal effect in the envelope's workspace, whatever
// workspace the handler's context was bound to before.
func TestQueueWorkRunsInTheEnvelopeWorkspace(t *testing.T) {
	for _, tc := range workspaceCases {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.new(t)
			work := c.registration(t).Handle
			lines, err := c.call(t, func(ctx context.Context) error { return work(ctx, c.job) })
			if err != nil {
				t.Fatalf("matching job: %v", err)
			}
			c.worked(t, lines)
		})
	}
}

// The workspace name in the arguments is not trusted text. The refusal line
// hides a credential shape in it and stays one line.
func TestForeignJobLineHidesUntrustedText(t *testing.T) {
	const credential = "cv_pat_0123456789abcdef_fixture-value"
	for _, tc := range []struct {
		name string
		c    workspaceCase
	}{{"order_clock", orderClockCase(t)}, {"email_send", emailCase(t, true)}} {
		job := withArgsWorkspace(t, tc.c.job, credential+"\nforged line")
		work := tc.c.registration(t).Handle
		lines, err := tc.c.call(t, func(ctx context.Context) error { return work(ctx, job) })
		if err != nil || len(lines) != 1 {
			t.Fatalf("%s: log lines=%d failed=%t, want one line and no failure", tc.name, len(lines), err != nil)
		}
		if strings.Contains(lines[0], credential) || strings.Contains(lines[0], "\n") || !strings.Contains(lines[0], "[REDACTED:pattern]") {
			t.Errorf("%s: the refusal line holds a credential or a line break", tc.name)
		}
	}
}

// With mail off, a job that does not decode still completes with the disabled
// line, as it did before the workspace check read the arguments first.
func TestDisabledMailCompletesAnUndecodableJob(t *testing.T) {
	c := emailCase(t, false)
	job := c.job
	job.Args = json.RawMessage(`{`)
	lines, err := c.call(t, func(ctx context.Context) error { return c.registration(t).Handle(ctx, job) })
	if err != nil {
		t.Fatal("an undecodable job failed with mail off")
	}
	c.worked(t, lines)
}
