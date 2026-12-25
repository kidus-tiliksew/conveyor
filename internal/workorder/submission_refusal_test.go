package workorder

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/docsconfig"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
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

// Texts that a failing GitHub call holds and no refusal may show.
const (
	limitToken    = "ghs_limit-token-sentinel"
	limitResponse = "github-response-sentinel"
)

// limitFixture is a claimed submission whose GitHub calls are recorded in
// order. The call named failAt fails with fail for as long as fail is set.
type limitFixture struct {
	ctx           context.Context
	st            store.Store
	service       *Service
	task, order   string
	session, head string
	calls         []string
	failAt        string
	fail          error
	served        []error
	tokens        []string
	restore       func()
	designID      string
}

func (f *limitFixture) call(name string) error {
	f.calls = append(f.calls, name)
	if f.fail == nil || name != f.failAt {
		return nil
	}
	f.served = append(f.served, f.fail)
	return f.fail
}

// newLimitFixture serves an ordinary submission with one matching design and
// a recorded risk mode, or a conflict fix whose refresh is already dispatched.
func newLimitFixture(t *testing.T, conflictFix bool, privateKey string) *limitFixture {
	t.Helper()
	f := &limitFixture{}
	changed, policyState, base := []string{"internal/server.go"}, "absent", strings.Repeat("b", 40)
	workspace := "demo"
	if conflictFix {
		c := newConflictSubmission(t, config.PolicyContract{})
		c.dispatchExistingRefresh(t, strings.Repeat("a", 40), config.RefreshReviewDelta)
		f.ctx, f.st, f.service, f.task, f.order, f.session, f.head = c.ctx, c.st, c.service, c.task.ID, c.order.ID, "fixer", strings.Repeat("a", 40)
		changed, policyState, workspace = []string{"README.md"}, "present", "test"
	} else {
		d := documentationSubmission(t, "absent", "", nil, withRiskPolicy(riskpolicy.ModeRecord))
		f.ctx, f.st, f.service, f.task, f.order, f.session, f.head = d.ctx, d.st, d.service, d.task.ID, d.job.ID, "implementer", strings.Repeat("a", 40)
		design, version, err := f.st.CreateSystemDesign(f.ctx, core.SystemDesign{ID: "DESIGN-gov", Title: "Gov", Category: "Architecture"}, core.SystemDesignVersion{
			Content: "# Gov\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.st.ConfirmSystemDesignVersion(f.ctx, design.ID, version.Version); err != nil {
			t.Fatal(err)
		}
		f.designID = design.ID
	}
	policy, err := docsconfig.Parse([]byte("schema_version: 1\ndocs:\n  - path: docs/api.md\n    governs: [internal/**]\n"))
	if err != nil {
		t.Fatal(err)
	}
	f.service.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		_ = f.call("policy")
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: policyState, Policy: policy}
	}
	f.service.DiscoverRiskDeclaration = func(context.Context, string, string) riskpolicy.DeclarationInput {
		_ = f.call("risk")
		return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}
	}
	f.service.SubmissionChangedPaths = func(_ context.Context, _ *config.Config, task core.Task) ([]string, error) {
		if err := f.call("paths"); err != nil {
			return nil, fmt.Errorf("compare head %s: %w", task.ReviewedHeadSHA, err)
		}
		return changed, nil
	}
	f.restore = func() {
		f.fail = nil
		f.service.SubmissionPR = func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
			if err := f.call("pr"); err != nil {
				return githubtrigger.SubmissionPullRequest{}, err
			}
			// The conflict fix is already linked, so it makes no "body" call.
			pr := githubtrigger.SubmissionPullRequest{Number: 54, URL: "https://github.com/acme/app/pull/54", Body: conflictSubmissionLinked}
			pr.Head.SHA, pr.Head.Ref, pr.Base.SHA, pr.Base.Ref = f.head, branch, base, "main"
			return pr, nil
		}
		f.service.ReviewDiffBetween = func(_ context.Context, _, _, head string) (string, error) {
			if err := f.call("diff"); err != nil {
				return "", fmt.Errorf("compare diff head %s: %w", head, err)
			}
			return "diff", nil
		}
		f.service.ReconcileSubmissionPR = func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
			return f.call("body")
		}
	}
	f.restore()
	f.service.WorkspaceGitHubApps = documentationAppStore{credential: core.WorkspaceGitHubAppCredential{
		WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{WorkspaceID: workspace, AppID: 41, InstallationID: 12, Connected: true}, PrivateKey: privateKey,
	}}
	f.service.GitHubApps = &githubtrigger.AppClient{Runner: func(token, _ string) githubtrigger.AppRunner {
		return func(_ context.Context, args ...string) ([]byte, error) {
			switch endpoint := args[1]; {
			case strings.HasSuffix(endpoint, "/access_tokens"):
				if err := f.call("token"); err != nil {
					return nil, err
				}
				return json.Marshal(map[string]any{"token": limitToken, "expires_at": time.Now().Add(30 * time.Minute)})
			default:
				f.tokens = append(f.tokens, token)
				if err := f.call("repositories"); err != nil {
					return nil, err
				}
				return []byte(`[{"repositories":[{"full_name":"acme/app"}]}]`), nil
			}
		}
	}}
	return f
}

func (f *limitFixture) act(preview bool, dispositions ...core.SubmissionGovernanceDisposition) (map[string]any, error) {
	if preview {
		return f.service.PreviewSubmissionGovernance(f.ctx, f.order, f.session, f.head)
	}
	return f.service.SubmitForReviewWithOptions(f.ctx, f.order, f.session, f.head, SubmissionOptions{Dispositions: dispositions})
}

// limitState is what a refusal must leave: the claimed order, its running
// job, the task, and the history.
type limitState struct {
	order  core.WorkOrder
	jobs   []core.Job
	task   core.Task
	events []core.Event
}

func (f *limitFixture) state(t *testing.T) limitState {
	t.Helper()
	var state limitState
	var errs [4]error
	state.order, errs[0] = f.st.GetWorkOrder(f.ctx, f.order)
	state.jobs, errs[1] = f.st.ListJobs(f.ctx, f.task)
	state.task, errs[2] = f.st.GetTask(f.ctx, f.task)
	state.events, errs[3] = f.st.ListEvents(f.ctx, f.task)
	if err := errors.Join(errs[:]...); err != nil {
		t.Fatal(err)
	}
	return state
}

// added lists the kinds of the events after before, once before is proved to
// be the unchanged start of the history.
func (s limitState) added(t *testing.T, before limitState) []string {
	t.Helper()
	if len(s.events) < len(before.events) || !reflect.DeepEqual(s.events[:len(before.events)], before.events) {
		t.Fatal("the earlier history changed")
	}
	kinds := []string{}
	for _, event := range s.events[len(before.events):] {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func (s limitState) running(order string) bool {
	for _, job := range s.jobs {
		if job.ID == order {
			return s.order.State == core.WorkOrderClaimed && job.State == core.JobRunning
		}
	}
	return false
}

// checkLimitRefusal compares the whole refusal with want, its texts included.
func checkLimitRefusal(t *testing.T, err error, want core.RefusalBody) {
	t.Helper()
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || !errors.Is(err, store.ErrRefusal) {
		t.Fatalf("no typed refusal marked as a refusal: %v", err)
	}
	got := refusal.Body()
	after, words := "", ""
	if got.NextStep != nil && got.NextStep.After != nil {
		after = got.NextStep.After.Format(time.RFC3339Nano)
	}
	if want.NextStep.After != nil {
		words = " Not before " + want.NextStep.After.Format(time.RFC3339) + "."
	}
	raw, marshalErr := json.Marshal(got)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	for _, text := range []string{err.Error(), string(raw), got.ToolText(""), got.CommandText()} {
		if strings.Contains(text, limitResponse) || strings.Contains(text, limitToken) {
			t.Errorf("a GitHub response or token sentinel is in the text %q", text)
		}
	}
	if !reflect.DeepEqual(got, want) {
		wanted, _ := json.Marshal(want)
		t.Errorf("refusal\n got %s after=%q\nwant %s", raw, after, wanted)
	}
	text := want.Message + " " + want.Unchanged + " Next: " + want.NextStep.Actor.Words() + ": " + want.NextStep.Text + words
	if got.CommandText() != text || got.ToolText("") != want.Error+": "+text {
		t.Errorf("texts\n got %q\n and %q\nwant %q", got.CommandText(), got.ToolText(""), text)
	}
}

// limitBody is the answer to a used-up request limit. An empty after means
// that GitHub gave no time.
func limitBody(t *testing.T, unchanged, step, after string) core.RefusalBody {
	t.Helper()
	next := &core.RefusalStep{Actor: core.RefusalThisAgent, Text: "Wait for the limit to reset. " + step}
	if after != "" {
		at, err := time.Parse(time.RFC3339, after)
		if err != nil {
			t.Fatal(err)
		}
		at = at.UTC()
		next.Text, next.After = step, &at
	}
	return core.RefusalBody{Error: "submission_github_rate_limited", Message: "The workspace's GitHub App has used up its GitHub request limit.", Unchanged: unchanged, NextStep: next}
}

// TestSubmissionLimit fails each GitHub call of a submission, a preview and a
// conflict fix once with a used-up request limit and once with every other
// failure. The limit has its own code, the calling agent as the one who acts,
// and a reset time that is never early. Every other failure keeps its answer.
// The refusal leaves the claim, and the same act succeeds afterwards
// (req-refusal-next-step REQ-1, AC-1.3; DEC-255; component-submission-merge).
func TestSubmissionLimit(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	const (
		change  = "Conveyor did not hand this change to review."
		applied = "Conveyor applied no design dispositions."
		submit  = "Submit the same head again."
		preview = "Run the preview again."
		fix     = "Submit the same conflict-fix head again."
		agent   = core.RefusalThisAgent
		person  = core.RefusalOperator
	)
	early := []string{}
	late := []string{"risk.rated", "task.context_design_added"}
	noPR := func(s *Service) { s.SubmissionPR = nil }
	noDiff := func(s *Service) { s.ReviewDiffBetween = nil }
	noBody := func(s *Service) { s.ReconcileSubmissionPR = nil }
	head := strings.Repeat("a", 40)
	// access marks a call that first gets the workspace's GitHub access: the
	// token and the repository list. Leaving its hook out
	// makes the service read that access.
	rows := []struct {
		name      string
		access    func(*Service)
		calls     []string
		code      string
		message   string
		actor     core.RefusalActor
		step      string
		unchanged string
		again     string
		added     []string
	}{
		{"S1", noPR, nil, "forge_context", "Conveyor cannot reach GitHub with the workspace's GitHub connection.", person, "Check the GitHub connection of the workspace.", change, submit, early},
		{"P1", noPR, nil, "forge_context", "Conveyor cannot reach GitHub with the workspace's GitHub connection.", person, "Check the GitHub connection of the workspace.", applied, preview, early},
		{"S2", nil, []string{"pr"}, "pr_read", "Conveyor cannot read the pull request of branch conveyor/evidence-task.", agent, "Check that GitHub can read the pull request of the branch.", change, submit, early},
		{"P2", nil, []string{"pr"}, "pr_read", "Conveyor cannot read the pull request of branch conveyor/evidence-task.", agent, "Check that GitHub can read the pull request of the branch.", change, preview, early},
		{"S3", nil, []string{"pr", "paths"}, "governance_paths", "Conveyor cannot list the changed paths for the design check.", agent, "Check the base and head commits that list the changed paths.", change, submit, early},
		{"P3", nil, []string{"pr", "paths"}, "governance_paths", "Conveyor cannot list the changed paths for the design check.", agent, "Check the base and head commits that list the changed paths.", change, preview, early},
		{"S4", noDiff, []string{"pr", "paths"}, "submission_diff", "Conveyor cannot read the review diff for head " + head + " from GitHub.", agent, "Check that GitHub can read the base and head commits of the comparison.", change, submit, early},
		{"S5", nil, []string{"pr", "paths", "diff"}, "submission_diff", "Conveyor cannot read the review diff for head " + head + " from GitHub.", agent, "Check that GitHub can read the base and head commits of the comparison.", change, submit, early},
		{"S6", noBody, []string{"pr", "paths", "diff", "policy", "risk"}, "forge_context", "Conveyor cannot reach GitHub with the workspace's GitHub connection.", person, "Check the GitHub connection of the workspace.", change, submit, late},
		{"S7", nil, []string{"pr", "paths", "diff", "policy", "risk", "body"}, "pr_body_sync", "Conveyor cannot update the task link in the pull request body.", agent, "Check that Conveyor can update the pull request body.", change, submit, late},
		{"F1", noPR, nil, "refresh_forge", "Conveyor cannot reach GitHub for the conflict fix.", person, "Check the GitHub access of the workspace for the conflict fix.", change, fix, early},
		{"F2", nil, []string{"pr"}, "refresh_pr_read", "Conveyor cannot read the conflict-fix pull request.", agent, "Check that the conflict-fix pull request exists and GitHub can read it.", change, fix, early},
		{"F3", nil, []string{"pr", "policy", "paths"}, "docs_paths", "Conveyor cannot list the changed paths for the documentation check.", agent, "Check that GitHub can read the commits of the documentation comparison.", change, fix, early},
	}
	detail := errors.New(limitResponse + " for " + limitToken)
	reset := time.Date(2026, 12, 23, 10, 7, 36, 0, time.FixedZone("UTC+3", 3*60*60))
	kinds := []struct {
		name      string
		fail      error
		limited   bool
		at        time.Time
		after     string
		category  githubtrigger.ForgeErrorCategory
		transient bool
	}{
		{"untimed", githubtrigger.RateLimitedError(time.Time{}, detail), true, time.Time{}, "", githubtrigger.ForgeRateLimited, false},
		{"exact", githubtrigger.RateLimitedError(reset, detail), true, reset, "2026-12-23T07:07:36Z", githubtrigger.ForgeRateLimited, false},
		{"fractional", githubtrigger.RateLimitedError(reset.Add(time.Millisecond), detail), true, reset.Add(time.Millisecond), "2026-12-23T07:07:37Z", githubtrigger.ForgeRateLimited, false},
		{"permission", githubtrigger.PermissionError(detail), false, time.Time{}, "", githubtrigger.ForgePermission, false},
		{"transport", &githubtrigger.Error{Category: githubtrigger.ForgeRequest, Err: detail}, false, time.Time{}, "", githubtrigger.ForgeRequest, true},
		{"status", githubtrigger.StatusError(http.StatusBadGateway, detail), false, time.Time{}, "", githubtrigger.ForgeStatus, true},
		{"limit words", githubtrigger.StatusError(http.StatusConflict, fmt.Errorf("API rate limit exceeded: %w", detail)), false, time.Time{}, "", githubtrigger.ForgeStatus, false},
	}
	for _, row := range rows {
		stages := []string{""}
		if row.access != nil {
			stages = []string{"token", "repositories"}
		}
		for i, stage := range stages {
			name, calls := row.name, slices.Clone(row.calls)
			if stage != "" {
				name, calls = name+" "+stage, append(calls, stages[:i+1]...)
			}
			for _, kind := range kinds {
				t.Run(name+"/"+kind.name, func(t *testing.T) {
					isPreview, isFix := row.name[0] == 'P', row.name[0] == 'F'
					f := newLimitFixture(t, isFix, privateKey)
					if row.access != nil {
						row.access(f.service)
					}
					f.failAt, f.fail = calls[len(calls)-1], kind.fail
					before := f.state(t)
					result, err := f.act(isPreview)
					if result != nil || err == nil {
						t.Fatalf("result=%v err=%v", result, err)
					}
					// The call failed as injected, after each earlier call
					// succeeded once. A used-up limit is never read again.
					wantCalls := slices.Clone(calls)
					if row.name == "F2" && kind.transient {
						wantCalls = append(wantCalls, "pr", "pr")
					}
					if !slices.Equal(f.calls, wantCalls) {
						t.Errorf("GitHub calls %v, want %v", f.calls, wantCalls)
					}
					if len(f.served) == 0 || !strings.Contains(f.served[0].Error(), limitResponse) || !strings.Contains(f.served[0].Error(), limitToken) {
						t.Fatalf("the fake returned %v without the sentinels", f.served)
					}
					if row.access == nil && (!strings.Contains(refusalCauseText(err), limitResponse) || !strings.Contains(refusalCauseText(err), limitToken)) {
						t.Errorf("the cause lost the GitHub detail: %s", refusalCauseText(err))
					}
					if stage == "repositories" && !slices.Equal(f.tokens, []string{limitToken}) {
						t.Errorf("the repository read used tokens %q", f.tokens)
					}
					want := core.RefusalBody{Error: row.code, Message: row.message, Unchanged: row.unchanged, NextStep: &core.RefusalStep{Actor: row.actor, Text: row.step}}
					switch {
					case kind.limited:
						want = limitBody(t, row.unchanged, row.again, kind.after)
					case row.access != nil && kind.category == githubtrigger.ForgePermission:
						// The App gave no access, so no step about the pull request
						// or the commits can help.
						workspace := "demo"
						if isFix {
							workspace = "test"
						}
						want.Message = "workspace " + workspace + " GitHub App is missing, revoked, suspended, or lacks access to repository acme/app; connect the GitHub App in workspace settings."
						want.NextStep = &core.RefusalStep{Actor: person, Text: "Connect the GitHub App in workspace settings."}
					}
					checkLimitRefusal(t, err, want)
					if at, limited := githubtrigger.RateLimitRetryAt(err); limited != kind.limited || !at.Equal(kind.at) || githubtrigger.ErrorCategory(err) != kind.category {
						t.Errorf("cause: limited=%t at=%s category=%s", limited, at, githubtrigger.ErrorCategory(err))
					}
					after := f.state(t)
					if !after.running(f.order) || !reflect.DeepEqual(after.order, before.order) || !reflect.DeepEqual(after.jobs, before.jobs) || !reflect.DeepEqual(after.task, before.task) {
						t.Errorf("the refusal changed the claim:\nbefore %+v\n after %+v", before, after)
					}
					if added := after.added(t, before); !slices.Equal(added, row.added) {
						t.Errorf("the refusal added events %q, want %q", added, row.added)
					}
					// The same act then succeeds, and the same reads show the
					// writes that the refusal did not make.
					f.restore()
					result, err = f.act(isPreview)
					if err != nil {
						t.Fatal(err)
					}
					done := f.state(t)
					added := done.added(t, after)
					switch {
					case isPreview:
						raw, _ := json.Marshal(result["governance_candidates"])
						if !strings.Contains(string(raw), f.designID) || len(added) != 0 {
							t.Errorf("preview %s added %q", raw, added)
						}
					case isFix:
						if result["refresh_already_dispatched"] != true || result["replayed"] != nil || done.order.State != core.WorkOrderSubmitted || !slices.Contains(added, "work_order.updated") {
							t.Errorf("conflict fix %v added %q", result, added)
						}
					default:
						if result["await_review"] != true || done.order.State != core.WorkOrderSubmitted || !slices.Contains(added, "pull_request.opened") || !slices.Contains(added, "work_order.updated") {
							t.Errorf("submission %v added %q", result, added)
						}
					}
				})
			}
		}
	}

	// A failure that can pass still gets its next read.
	t.Run("F2/read again", func(t *testing.T) {
		f := newLimitFixture(t, true, privateKey)
		read := f.service.SubmissionPR
		f.failAt, f.fail = "pr", githubtrigger.StatusError(http.StatusBadGateway, detail)
		f.service.SubmissionPR = func(ctx context.Context, repo, branch string) (githubtrigger.SubmissionPullRequest, error) {
			pr, err := read(ctx, repo, branch)
			f.fail = nil
			return pr, err
		}
		result, err := f.act(false)
		if want := []string{"pr", "pr", "policy", "paths"}; err != nil || result["refresh_already_dispatched"] != true || len(f.served) != 1 || !slices.Equal(f.calls, want) {
			t.Fatalf("result=%v err=%v served=%v calls=%v", result, err, f.served, f.calls)
		}
	})

	// Conveyor has already rated the head and attached the designs when a late
	// limit refuses. The same head then goes through admission again.
	attach := core.SubmissionGovernanceDisposition{DesignID: "DESIGN-gov", Disposition: core.SubmissionGovernanceAttach}
	skip := core.SubmissionGovernanceDisposition{DesignID: "DESIGN-gov", Disposition: core.SubmissionGovernanceSkip, Reason: "the invariants do not apply"}
	for _, failAt := range []string{"repositories", "body"} {
		for _, tc := range []struct {
			name         string
			dispositions []core.SubmissionGovernanceDisposition
			attached     int
		}{{"default", nil, 1}, {"attach", []core.SubmissionGovernanceDisposition{attach}, 1}, {"skip", []core.SubmissionGovernanceDisposition{skip}, 0}} {
			t.Run("late "+failAt+"/"+tc.name, func(t *testing.T) {
				f := newLimitFixture(t, false, privateKey)
				if failAt == "repositories" {
					noBody(f.service)
				}
				f.failAt, f.fail = failAt, githubtrigger.RateLimitedError(reset, detail)
				_, err := f.act(false, tc.dispositions...)
				checkLimitRefusal(t, err, limitBody(t, change, submit, "2026-12-23T07:07:36Z"))
				refused := f.state(t)
				designs, designErr := store.TaskContextForTask(f.ctx, f.st, f.task)
				ratings, ratingErr := f.st.ListTaskRiskRatings(f.ctx, f.task)
				if len(f.served) != 1 || designErr != nil || ratingErr != nil || len(designs.Designs) != tc.attached || len(ratings) != 1 || !refused.running(f.order) {
					t.Fatalf("after the limit: served=%v designs=%+v ratings=%+v errors=%v %v", f.served, designs.Designs, ratings, designErr, ratingErr)
				}
				f.restore()
				result, err := f.act(false, tc.dispositions...)
				if tc.name == "attach" {
					// The design is attached, so it is no longer a candidate.
					checkLimitRefusal(t, err, core.RefusalBody{Error: "design_not_candidate", Message: `governance disposition design_id "DESIGN-gov" is not a current candidate (candidates: )`,
						Unchanged: change, NextStep: &core.RefusalStep{Actor: agent, Text: "Use only the current preview candidates."}})
					if again := f.state(t); !reflect.DeepEqual(again, refused) {
						t.Fatalf("the second refusal changed state:\nbefore %+v\n after %+v", refused, again)
					}
					candidates, previewErr := f.act(true)
					if left, ok := candidates["governance_candidates"].([]core.SubmissionGovernanceCandidate); previewErr != nil || !ok || len(left) != 0 {
						t.Fatalf("preview=%v err=%v", candidates, previewErr)
					}
					result, err = f.act(false)
				}
				if err != nil {
					t.Fatal(err)
				}
				receipt, ok := result["governance"].(core.SubmissionGovernanceResult)
				if !ok || len(receipt.Attached) != 0 || len(receipt.Skipped) != 1-tc.attached || result["replayed"] != nil {
					t.Fatalf("result=%v", result)
				}
				done := f.state(t)
				designs, designErr = store.TaskContextForTask(f.ctx, f.st, f.task)
				ratings, ratingErr = f.st.ListTaskRiskRatings(f.ctx, f.task)
				added := done.added(t, refused)
				if designErr != nil || ratingErr != nil || len(designs.Designs) != tc.attached || len(ratings) != 1 || done.order.State != core.WorkOrderSubmitted ||
					!slices.Contains(added, "pull_request.opened") || slices.Contains(added, "risk.rated") || slices.Contains(added, "task.context_design_added") {
					t.Fatalf("after the second submission: designs=%+v ratings=%+v added=%q errors=%v %v", designs.Designs, ratings, added, designErr, ratingErr)
				}
			})
		}
	}

	// The real GitHub client carries the limit from an HTTP answer to the
	// refusal, on every request that a submission makes and on a later page.
	// Each access reads the repository list again.
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	requests := []string{"token", "repositories 1", "repositories 1 page 2", "pull request", "repositories 2", "changed files", "repositories 3", "diff", "repositories 4", "body"}
	for i := range len(requests) + 1 {
		limited := append(slices.Clone(requests), "none")[i]
		t.Run("REST/"+limited, func(t *testing.T) {
			f := newLimitFixture(t, false, privateKey)
			f.service.GitHubApps = &githubtrigger.AppClient{}
			f.service.Dispatcher.GitHubApps, f.service.Dispatcher.WorkspaceGitHubApps = f.service.GitHubApps, f.service.WorkspaceGitHubApps
			f.service.SubmissionPR, f.service.SubmissionChangedPaths, f.service.ReviewDiffBetween, f.service.ReconcileSubmissionPR = nil, nil, nil, nil
			var seen []string
			lists := 0
			http.DefaultTransport = appTestTransport(func(r *http.Request) (*http.Response, error) {
				name, body, header := "", "", http.Header{}
				switch path := r.URL.Path; {
				case path == "/app/installations/12/access_tokens":
					name, body = "token", fmt.Sprintf(`{"token":%q,"expires_at":%q}`, limitToken, time.Now().Add(30*time.Minute).Format(time.RFC3339))
				case path == "/installation/repositories" && r.URL.Query().Get("page") == "2":
					name, body = fmt.Sprintf("repositories %d page 2", lists), `{"repositories":[{"full_name":"acme/app"}]}`
				case path == "/installation/repositories":
					lists++
					name, body = fmt.Sprintf("repositories %d", lists), `{"repositories":[{"full_name":"acme/app"}]}`
					if lists == 1 {
						body = `{"repositories":[]}`
						header.Set("Link", `<https://api.github.com/installation/repositories?per_page=100&page=2>; rel="next"`)
					}
				case path == "/repos/acme/app/pulls":
					name, body = "pull request", fmt.Sprintf(`[{"number":54,"html_url":"https://github.com/acme/app/pull/54","head":{"sha":%q,"ref":"conveyor/evidence-task"},"base":{"sha":%q,"ref":"main"}}]`, f.head, strings.Repeat("b", 40))
				case strings.HasPrefix(path, "/repos/acme/app/compare/") && strings.Contains(r.Header.Get("Accept"), "diff"):
					name, body = "diff", "diff"
				case strings.HasPrefix(path, "/repos/acme/app/compare/"):
					name, body = "changed files", `{"files":[{"filename":"internal/server.go"}]}`
				case path == "/repos/acme/app/pulls/54" && r.Method == http.MethodPatch:
					name, body = "body", "{}"
				default:
					t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL)
				}
				if len(seen) > 0 && r.Header.Get("Authorization") != "Bearer "+limitToken {
					t.Errorf("%s did not use the workspace token", name)
				}
				seen = append(seen, name)
				status := http.StatusOK
				if name == limited {
					status, body = http.StatusForbidden, fmt.Sprintf(`{"message":%q}`, detail)
					header.Set("X-RateLimit-Remaining", "0")
					header.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			result, err := f.act(false)
			if want := requests[:min(i+1, len(requests))]; !slices.Equal(seen, want) {
				t.Fatalf("GitHub requests %q, want %q", seen, want)
			}
			if limited == "none" {
				if err != nil || result["await_review"] != true {
					t.Fatalf("result=%v err=%v", result, err)
				}
				return
			}
			checkLimitRefusal(t, err, limitBody(t, change, submit, "2026-12-23T07:07:36Z"))
		})
	}
}

// TestSubmissionAppAccess takes the App's access away from each GitHub read of
// a submission, a preview and a conflict fix. The refusal that the caller reads
// names the workspace, the repository and the settings fix, keeps its code and
// leaves the claim. The same act then succeeds over the same requests once the
// App has access.
func TestSubmissionAppAccess(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	const (
		change  = "Conveyor did not hand this change to review."
		applied = "Conveyor applied no design dispositions."
	)
	noPR := func(s *Service) { s.SubmissionPR = nil }
	noPaths := func(s *Service) { s.SubmissionChangedPaths = nil }
	noDiff := func(s *Service) { s.ReviewDiffBetween = nil }
	noBody := func(s *Service) { s.ReconcileSubmissionPR = nil }
	for _, row := range []struct {
		name      string
		access    func(*Service)
		before    []string
		code      string
		unchanged string
		added     []string
	}{
		{"submission", noPR, nil, "forge_context", change, nil},
		{"submission paths", noPaths, []string{"pr"}, "governance_paths", change, nil},
		{"submission diff", noDiff, []string{"pr", "paths"}, "submission_diff", change, nil},
		// Conveyor has rated the head and attached the design by then.
		{"submission body", noBody, []string{"pr", "paths", "diff", "policy", "risk"}, "forge_context", change, []string{"risk.rated", "task.context_design_added"}},
		{"preview", noPR, nil, "forge_context", applied, nil},
		{"preview paths", noPaths, []string{"pr"}, "governance_paths", change, nil},
		// The declaration of a conflict fix is read only after its pull request.
		{"fix", noPR, nil, "refresh_forge", change, nil},
		{"fix paths", noPaths, []string{"pr", "policy"}, "docs_paths", change, nil},
	} {
		for _, denial := range []string{"no App", "uncovered repository"} {
			t.Run(row.name+"/"+denial, func(t *testing.T) {
				isPreview, isFix := strings.HasPrefix(row.name, "preview"), strings.HasPrefix(row.name, "fix")
				f := newLimitFixture(t, isFix, privateKey)
				workspace, connected := "demo", f.service.WorkspaceGitHubApps
				if isFix {
					workspace = "test"
				}
				row.access(f.service)
				covered := "acme/app"
				client := &githubtrigger.AppClient{Runner: func(_, _ string) githubtrigger.AppRunner {
					return func(_ context.Context, args ...string) ([]byte, error) {
						if strings.HasSuffix(args[1], "/access_tokens") {
							_ = f.call("token")
							return json.Marshal(map[string]any{"token": limitToken, "expires_at": time.Now().Add(30 * time.Minute)})
						}
						_ = f.call("repositories")
						return json.Marshal([]map[string]any{{"repositories": []map[string]string{{"full_name": covered}}}})
					}
				}}
				apps := func(st store.WorkspaceGitHubAppStore) {
					f.service.GitHubApps, f.service.WorkspaceGitHubApps = client, st
					if f.service.Dispatcher == nil {
						f.service.Dispatcher = dispatch.New(f.st, &config.Config{}, nil)
					}
					f.service.Dispatcher.GitHubApps, f.service.Dispatcher.WorkspaceGitHubApps = client, st
				}
				// GitHub itself answers the reads whose seam this row removed.
				original := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = original })
				http.DefaultTransport = appTestTransport(func(r *http.Request) (*http.Response, error) {
					name, body := "", ""
					switch path := r.URL.Path; {
					case r.Header.Get("Authorization") != "Bearer "+limitToken:
						t.Errorf("%s lacks the App's token", path)
					case path == "/repos/acme/app/pulls":
						name, body = "GET pr", fmt.Sprintf(`[{"number":54,"html_url":"https://github.com/acme/app/pull/54","head":{"sha":%q,"ref":%q},"base":{"sha":%q,"ref":"main"}}]`, f.head, strings.TrimPrefix(r.URL.Query().Get("head"), "acme:"), strings.Repeat("b", 40))
					case strings.HasPrefix(path, "/repos/acme/app/compare/") && strings.Contains(r.Header.Get("Accept"), "diff"):
						name, body = "GET diff", "diff"
					case strings.HasPrefix(path, "/repos/acme/app/compare/"):
						name, body = "GET paths", `{"files":[{"filename":"README.md"}]}`
						if !isFix {
							body = `{"files":[{"filename":"internal/server.go"}]}`
						}
					case path == "/repos/acme/app/pulls/54" && r.Method == http.MethodPatch:
						name, body = "PATCH body", "{}"
					default:
						t.Errorf("unexpected GitHub request %s %s", r.Method, path)
					}
					_ = f.call(name)
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})
				wantCalls := slices.Clone(row.before)
				if denial == "no App" {
					apps(documentationAppStore{})
				} else {
					apps(connected)
					covered = "acme/other"
					wantCalls = append(wantCalls, "token", "repositories")
				}
				before := f.state(t)
				result, err := f.act(isPreview)
				if result != nil || err == nil {
					t.Fatalf("result=%v err=%v", result, err)
				}
				if !slices.Equal(f.calls, wantCalls) {
					t.Fatalf("GitHub calls %q, want %q", f.calls, wantCalls)
				}
				checkLimitRefusal(t, err, core.RefusalBody{Error: row.code, Unchanged: row.unchanged,
					Message:  "workspace " + workspace + " GitHub App is missing, revoked, suspended, or lacks access to repository acme/app; connect the GitHub App in workspace settings.",
					NextStep: &core.RefusalStep{Actor: core.RefusalOperator, Text: "Connect the GitHub App in workspace settings."}})
				if githubtrigger.ErrorCategory(err) != githubtrigger.ForgePermission {
					t.Fatalf("category %q", githubtrigger.ErrorCategory(err))
				}
				after := f.state(t)
				if !after.running(f.order) || !reflect.DeepEqual(after.order, before.order) || !reflect.DeepEqual(after.jobs, before.jobs) || !reflect.DeepEqual(after.task, before.task) {
					t.Fatalf("the refusal changed the claim:\nbefore %+v\n after %+v", before, after)
				}
				if added := after.added(t, before); !slices.Equal(added, append([]string{}, row.added...)) {
					t.Fatalf("the refusal added events %q, want %q", added, row.added)
				}

				covered = "acme/app"
				apps(connected)
				f.calls = nil
				if result, err = f.act(isPreview); err != nil {
					t.Fatal(err)
				}
				if last := slices.IndexFunc(f.calls, func(call string) bool { return strings.Contains(call, " ") }); last < 1 || f.calls[last-1] != "repositories" {
					t.Fatalf("with access: GitHub calls %q, want the removed read after the coverage read", f.calls)
				}
				done := f.state(t)
				if added := done.added(t, after); isPreview != (len(added) == 0) || !isPreview && (done.order.State != core.WorkOrderSubmitted || !slices.Contains(added, "work_order.updated")) || len(result) == 0 {
					t.Fatalf("with access: result=%v state=%s added %q", result, done.order.State, added)
				}
			})
		}
	}
}
