package workorder

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// refusalCauseText is the refusal's message followed by the text of the error
// it wraps, so a test can read a diagnostic that the public message leaves
// out. Any other error answers its own text.
func refusalCauseText(err error) string {
	var refusal *core.Refusal
	if errors.As(err, &refusal) && refusal.Unwrap() != nil {
		return err.Error() + " | " + refusal.Unwrap().Error()
	}
	return err.Error()
}

// refusalCode is the code of the typed refusal err wraps, or "".
func refusalCode(err error) string {
	var refusal *core.Refusal
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}

// refusalSubmission is a claimed implement order whose head-rejected was
// rejected in review round 2, with a configurable repository list.
type refusalSubmission struct {
	ctx     context.Context
	st      store.Store
	service *Service
	order   core.WorkOrder
	task    core.Task
	cfg     *config.Config
}

func newRefusalSubmission(t *testing.T, state core.TaskState) *refusalSubmission {
	t.Helper()
	ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
	st := store.NewMemory()
	task := core.Task{ID: "task-refusal", Workspace: "test", Repo: "app", Title: "Refusal", Branch: "conveyor/task-refusal", BaseBranch: "main",
		Level: core.L0, State: state, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: "impl-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, ModelTier: "implementer", StartedAt: time.Now()}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "impl-session", ClientToken: "impl-token", Agent: "codex", Model: "implementer", Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{
		"verdict": "changes_requested", "reason_code": "bug", "review_round": 2,
		"reviews": []map[string]any{{"reason_code": "bug", "reviewed_commit_sha": "head-rejected"}},
	})}); err != nil {
		t.Fatal(err)
	}
	f := &refusalSubmission{ctx: ctx, st: st, order: claimed, task: task, cfg: &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main"}}}}
	f.service = &Service{Store: st, ConfigProvider: func(context.Context) (*config.Config, error) { return f.cfg, nil }}
	prepareSubmissionTest(f.service)
	return f
}

func (f *refusalSubmission) submit(head string, opts SubmissionOptions) error {
	_, err := f.service.SubmitForReviewWithOptions(f.ctx, f.order.ID, "impl-session", head, opts)
	return err
}

// TestRefusalNextStepSubmissionService drives each reachable change, preview,
// plan, and verdict refusal of the work order service through its public
// call. Each states its code, the one step and its actor, or its explicit
// absence with the real task status read, and what did not change. None
// writes an event (req-refusal-next-step AC-1.1 to AC-1.3, AC-1.5;
// feature-refusal-next-step change 3).
func TestRefusalNextStepSubmissionService(t *testing.T) {
	zero := 0
	none := "There is no next step. Read the task status with conveyor task status task-refusal."
	cases := []struct {
		name      string
		state     core.TaskState
		noRepo    bool
		call      func(f *refusalSubmission) error
		code      string
		actor     core.RefusalActor
		step      string
		unchanged string
		is        error
	}{
		{name: "head required", call: func(f *refusalSubmission) error { return f.submit(" ", SubmissionOptions{}) }, code: "head_required", actor: core.RefusalThisAgent, step: "Supply the pushed commit ID in head_sha.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "preview head required", call: func(f *refusalSubmission) error {
			_, err := f.service.PreviewSubmissionGovernance(f.ctx, f.order.ID, "impl-session", "")
			return err
		}, code: "head_required", actor: core.RefusalThisAgent, step: "Supply the pushed commit ID in head_sha.", unchanged: core.RefusalUnchangedPreview, is: store.ErrRefusal},
		{name: "preview repository missing", noRepo: true, call: func(f *refusalSubmission) error {
			_, err := f.service.PreviewSubmissionGovernance(f.ctx, f.order.ID, "impl-session", "head-new")
			return err
		}, code: "submission_repo_missing", actor: core.RefusalOperator, step: "Restore the configuration of task repository app.", unchanged: core.RefusalUnchangedPreview, is: store.ErrRefusal},
		{name: "submission seats", call: func(f *refusalSubmission) error { return f.submit("head-new", SubmissionOptions{ReviewSeats: &zero}) }, code: "submission_seats", actor: core.RefusalThisAgent, step: "Supply an integer review_seats of 1 or more.", unchanged: core.RefusalUnchangedChange},
		{name: "design required", call: func(f *refusalSubmission) error {
			return f.submit("head-new", SubmissionOptions{Dispositions: []core.SubmissionGovernanceDisposition{{Disposition: "attach"}}})
		}, code: "design_required", actor: core.RefusalThisAgent, step: "Supply a design ID for each governance disposition.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "disposition id", call: func(f *refusalSubmission) error {
			return f.submit("head-new", SubmissionOptions{FindingDispositions: []core.FindingDisposition{{Status: "fixed"}}})
		}, code: "disposition_id", actor: core.RefusalThisAgent, step: "Supply the finding ID.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "finding unknown", call: func(f *refusalSubmission) error {
			return f.submit("head-new", SubmissionOptions{FindingDispositions: []core.FindingDisposition{{FindingID: "F-9", Status: "wont_fix", Rationale: "r"}}})
		}, code: "finding_unknown", actor: core.RefusalThisAgent, step: "Use a finding ID from this task.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "dispute reason", call: func(f *refusalSubmission) error {
			return f.submit("head-rejected", SubmissionOptions{DisputeEscalation: true})
		}, code: "dispute_reason", actor: core.RefusalThisAgent, step: "Explain the dispute in dispute_rationale.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "dispute head", call: func(f *refusalSubmission) error {
			return f.submit("head-other", SubmissionOptions{DisputeEscalation: true, DisputeRationale: "not a bug"})
		}, code: "dispute_head", actor: core.RefusalThisAgent, step: "Submit the dispute with the head commit that review just rejected.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "dispute governance", call: func(f *refusalSubmission) error {
			return f.submit("head-rejected", SubmissionOptions{DisputeEscalation: true, DisputeRationale: "not a bug", Dispositions: []core.SubmissionGovernanceDisposition{{DesignID: "component-a", Disposition: "attach"}}})
		}, code: "dispute_governance", actor: core.RefusalThisAgent, step: "Remove governance_dispositions from the dispute.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "submitted head rejected", call: func(f *refusalSubmission) error { return f.submit("head-rejected", SubmissionOptions{}) }, code: "submitted_head_rejected", actor: core.RefusalThisAgent, step: "Push a new commit that addresses the findings.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "repository missing", noRepo: true, call: func(f *refusalSubmission) error { return f.submit("head-new", SubmissionOptions{}) }, code: "submission_repo_missing", actor: core.RefusalOperator, step: "Restore the configuration of task repository app.", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "submission state", state: core.TaskParked, call: func(f *refusalSubmission) error { return f.submit("head-new", SubmissionOptions{}) }, code: "submission_state", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "dispute state", state: core.TaskParked, call: func(f *refusalSubmission) error {
			return f.submit("head-rejected", SubmissionOptions{DisputeEscalation: true, DisputeRationale: "not a bug"})
		}, code: "dispute_state", unchanged: core.RefusalUnchangedChange, is: store.ErrRefusal},
		{name: "plan stage", call: func(f *refusalSubmission) error {
			_, err := f.service.SubmitPlan(f.ctx, f.order.ID, "impl-session", pipeline.StructuredPlan{Markdown: "x"})
			return err
		}, code: "plan_stage", actor: core.RefusalThisAgent, step: "Submit the plan with the plan order of the task.", unchanged: core.RefusalUnchangedPlan},
		{name: "verdict stage", call: func(f *refusalSubmission) error {
			_, err := f.service.SubmitVerdict(f.ctx, f.order.ID, "impl-session", pipeline.Review{Verdict: "approve"})
			return err
		}, code: "verdict_stage", actor: core.RefusalThisAgent, step: "Submit the verdict with a review order.", unchanged: core.RefusalUnchangedVerdict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := tc.state
			if state == "" {
				state = core.TaskRunning
			}
			f := newRefusalSubmission(t, state)
			if tc.noRepo {
				f.cfg.Repos = nil
			}
			before, err := f.st.ListEvents(f.ctx, f.task.ID)
			if err != nil {
				t.Fatal(err)
			}
			err = tc.call(f)
			var refusal *core.Refusal
			if !errors.As(err, &refusal) || refusal.Code != tc.code || !strings.HasPrefix(refusal.Unchanged, tc.unchanged) || refusal.Unwrap() == nil {
				t.Fatalf("err=%v refusal=%+v", err, refusal)
			}
			if tc.actor == "" {
				if refusal.NextStep != nil || !strings.HasSuffix(refusal.Unchanged, none) {
					t.Fatalf("no-step refusal %+v", refusal)
				}
			} else if refusal.NextStep == nil || refusal.NextStep.Actor != tc.actor || refusal.NextStep.Text != tc.step {
				t.Fatalf("step %+v", refusal.NextStep)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("lost errors.Is %v: %v", tc.is, err)
			}
			if after, _ := f.st.ListEvents(f.ctx, f.task.ID); len(after) != len(before) {
				t.Fatalf("refusal wrote %d events", len(after)-len(before))
			}
		})
	}
}

// TestRefusalNextStepSubmissionHelpers checks the refusals whose producers
// need a forge or a recorded submission: each safe message leaves the forge
// text in the cause, the rejected head names one act, a partial submission
// names the operator's status read with the real task ID, and a retry
// conflict of verification names the calling agent (req-refusal-next-step
// AC-1.1, AC-1.5).
func TestRefusalNextStepSubmissionHelpers(t *testing.T) {
	forge := store.Refuse(errors.New("token ghs_secret rejected"))
	cases := []struct {
		name, code string
		actor      core.RefusalActor
		err        error
	}{
		{"forge context", "forge_context", core.RefusalOperator, refuseForgeContext(forge, core.RefusalUnchangedChange)},
		{"safe change", "submission_diff", core.RefusalThisAgent, refuseChangeSafe(forge, "submission_diff", "Conveyor cannot read the review diff for head h from GitHub.", core.RefusalThisAgent, "Check.")},
		{"rejected head", "submitted_head_rejected", core.RefusalThisAgent, refuseRejectedHead(store.Refusef("head_sha h was already rejected; push a new commit, or pass dispute_escalation=true with dispute_rationale to escalate to an operator"), "h")},
		{"publication pending", "publication_pending", core.RefusalFactory, refuseChange(store.Refusef("pending"), "publication_pending", core.RefusalFactory, "Reconcile the GitHub issue publication of the task.", core.RefusalUnchangedChange)},
		{"retry conflict", "verification_retry_conflict", core.RefusalThisAgent, verificationRetryConflict()},
	}
	for _, tc := range cases {
		var refusal *core.Refusal
		if !errors.As(tc.err, &refusal) || refusal.Code != tc.code || refusal.NextStep == nil || refusal.NextStep.Actor != tc.actor {
			t.Fatalf("%s: %+v", tc.name, refusal)
		}
		if strings.Contains(tc.err.Error(), "ghs_secret") || strings.Contains(tc.err.Error(), "dispute_escalation") {
			t.Fatalf("%s: message carries cause text: %q", tc.name, tc.err.Error())
		}
	}
	if !errors.Is(cases[0].err, store.ErrRefusal) || !errors.Is(cases[4].err, store.ErrVerificationConflict) {
		t.Fatal("refusal lost its class")
	}
}
