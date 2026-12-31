package dispatch

import (
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// An automatic fix from a workspace with every check off passes the same gates as
// any task that has them on: no approval without its verification, no approval by
// reviewers alone, and no merge without a person.
func TestAutomaticFixTaskPassesNoGateAlone(t *testing.T) {
	ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main"}}}
	task, err := store.NewAutoFixTask(cfg, "test", store.AutoFixCandidate{ReportID: "rpt-261231-000001", Occurrence: 1, Repository: "app"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	task.State, task.NextStage, task.ReviewedHeadSHA = core.TaskRunning, core.StageReview, gateHead
	st := mergeIdentityStore{store.NewMemory()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if core.VerifyReviewReady(task, nil) {
		t.Error("review is open before the verification of the commit")
	}
	for _, command := range []core.TaskCommand{core.TaskReviewAccept, core.TaskMergeRecover} {
		if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: command, RecoveryStage: core.StageImplement, ProjectStages: true}); err == nil {
			t.Errorf("%s passed without a verification", command)
		}
	}
	required, _, enforced := store.EnforcedRiskRequirements(task, nil)
	if !enforced || required.HumanApprovals < 1 || required.AgentReviews < 1 {
		t.Errorf("required=%+v enforced=%t", required, enforced)
	}
	decision := core.ReviewDecision{PolicyVersion: task.PolicyVersion, MergeApproval: task.MergeApproval}
	if store.ReviewAcceptAdmitted(decision, "approve", required.HumanApprovals > 0) {
		t.Error("reviewers alone approve the change")
	}
	decision.ReviewKind = "refresh"
	if store.ReviewAcceptAdmitted(decision, "approve", required.HumanApprovals > 0) {
		t.Error("a review of new commits alone approves the change")
	}
	approved := task
	approved.ID, approved.Branch, approved.State, approved.NextStage, approved.ApprovedHeadSHA = task.ID+"-approved", task.Branch+"-approved", core.TaskApproved, "", gateHead
	if err := st.CreateTask(ctx, approved); err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, st, ctx, approved.ID, 7, gateHead)
	d := newForgeDispatcher(st)
	forge := &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: gateHead, HeadRef: approved.Branch, URL: "https://github.test/acme/app/pull/7"}}
	d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
	_ = d.MergeApprovedTaskAutomatically(ctx, approved)
	if current, err := st.GetTask(ctx, approved.ID); err != nil || current.State == core.TaskMerged || forge.merges != 0 {
		t.Errorf("state=%s merge requests=%d err=%v, want no automatic merge", current.State, forge.merges, err)
	}
}
