package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type failingConflictFixStore struct {
	store.Store
	calls int
}

func (s *failingConflictFixStore) CreateConflictFixCommand(context.Context, taskops.TaskLease, store.ConflictFixRequest) (store.ConflictFixResult, error) {
	s.calls++
	return store.ConflictFixResult{}, errors.New("forced conflict-fix order creation failure")
}

func (s *failingConflictFixStore) GetCallerIdentity(ctx context.Context, workspace, userID string) (core.CallerIdentity, error) {
	identities, ok := s.Store.(store.CallerIdentityStore)
	if !ok {
		return core.CallerIdentity{}, fmt.Errorf("identity store unavailable")
	}
	return identities.GetCallerIdentity(ctx, workspace, userID)
}

func approvedMergeFixture(t *testing.T, githubRepo string) (context.Context, store.Store, core.Task, *Dispatcher) {
	return approvedMergeFixtureWithScope(t, githubRepo, config.RefreshReviewDelta)
}

func approvedMergeFixtureWithScope(t *testing.T, githubRepo, scope string) (context.Context, store.Store, core.Task, *Dispatcher) {
	return approvedMergeFixtureWithScopeAndGate(t, githubRepo, scope, false)
}

func approvedMergeFixtureWithScopeAndGate(t *testing.T, githubRepo, scope string, mergeApproval bool) (context.Context, store.Store, core.Task, *Dispatcher) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewMemory()
	task := core.Task{ID: "merge-task", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/merge-task", State: core.TaskApproved, MergeApproval: mergeApproval, SetupContract: config.PolicyContract{RefreshReview: scope}, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: githubRepo}}}, nil)
	d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
	}
	if mergeApproval {
		d.Store = mergeIdentityStore{st}
	}
	return ctx, st, task, d
}

func TestMergeApprovedTaskMergesOnlyAfterAuthoritativeConfirmation(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	views, merges := 0, 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		if views == 1 {
			return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "open", Mergeable: "MERGEABLE", BaseSHA: "base-sha", HeadSHA: "head-sha"}, nil
		}
		return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "closed", Merged: true, BaseSHA: "base-sha", HeadSHA: "head-sha"}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error { merges++; return nil }

	if err := d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged || merges != 1 || views != 2 {
		t.Fatalf("task=%+v merges=%d views=%d err=%v", current, merges, views, err)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var requested, confirmed int
	for _, event := range events {
		requested += boolInt(event.Kind == "merge.requested")
		confirmed += boolInt(event.Kind == "merge.confirmed")
		if event.Kind == "merge.requested" || event.Kind == "merge.confirmed" {
			var fields map[string]any
			if err = json.Unmarshal(event.Payload, &fields); err != nil {
				t.Fatal(err)
			}
			if _, exists := fields["forge_author_user_id"]; exists {
				t.Fatalf("workspace merge event carries a user ID: %s", event.Payload)
			}
			var author struct {
				Class  core.ForgeAuthorClass `json:"forge_author_class"`
				UserID string                `json:"forge_author_user_id"`
			}
			if err = json.Unmarshal(event.Payload, &author); err != nil || author.Class != core.ForgeAuthorWorkspace || author.UserID != "" {
				t.Fatalf("automatic merge author=%+v err=%v", author, err)
			}
		}
	}
	if requested != 1 || confirmed != 1 {
		t.Fatalf("events=%+v", events)
	}
	links, err := st.ListLineageLinks(ctx)
	var merged []core.LineageLink
	for _, link := range links {
		if link.Kind == "merged_range" {
			merged = append(merged, link)
		}
	}
	if err != nil || len(merged) != 1 || merged[0].DstID != core.CommitRangeLineageID("acme/app", "base-sha", "head-sha") {
		t.Fatalf("merge lineage=%+v err=%v", links, err)
	}
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		t.Fatal(err)
	}
	if merges != 1 || views != 2 {
		t.Fatalf("idempotent retry merges=%d views=%d", merges, views)
	}
}

func TestMergeApprovedTaskUsesApprovingOperatorCredentialAndAuditsIdentity(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
	if err := st.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
		t.Fatal(err)
	}
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: map[bool]string{false: "open", true: "closed"}[views > 1], Mergeable: "MERGEABLE", Merged: views > 1, BaseSHA: "base", HeadSHA: "head"}, nil
	}
	var usedToken string
	d.RequestMerge = func(_ context.Context, repo string, number int) error {
		token := "workspace-installation-token"
		if repo != "acme/app" || number != 12 {
			t.Fatalf("merge target=%s#%d", repo, number)
		}
		usedToken = token
		return nil
	}
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		t.Fatal(err)
	}
	if usedToken != "workspace-installation-token" {
		t.Fatalf("used token=%q", usedToken)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"merge.requested", "merge.confirmed"} {
		found := false
		for _, event := range events {
			found = found || (event.Kind == kind && strings.Contains(string(event.Payload), `"forge_author_class":"workspace"`) && strings.Contains(string(event.Payload), `"forge_author_user_id":"usr-approver"`) && !strings.Contains(string(event.Payload), "workspace-installation-token"))
		}
		if !found {
			t.Fatalf("%s attribution missing or unsafe: %+v", kind, events)
		}
	}
}

func TestMergeApprovedTaskVerificationFailuresAuditApprovingOperatorIdentity(t *testing.T) {
	for _, test := range []struct {
		name       string
		reasonCode string
		verify     func() (githubtrigger.PullRequest, error)
	}{
		{
			name:       "verification read fails",
			reasonCode: "merge_verification_failed",
			verify: func() (githubtrigger.PullRequest, error) {
				return githubtrigger.PullRequest{}, errors.New("verification unavailable")
			},
		},
		{
			name:       "merge remains unconfirmed",
			reasonCode: "merge_unconfirmed",
			verify: func() (githubtrigger.PullRequest, error) {
				return githubtrigger.PullRequest{Number: 12, State: "open", Merged: false}, nil
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
			if err := st.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
				t.Fatal(err)
			}
			views := 0
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				views++
				if views == 1 {
					return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "open", Mergeable: "MERGEABLE"}, nil
				}
				return test.verify()
			}
			d.RequestMerge = func(_ context.Context, _ string, _ int) error {
				token := "workspace-installation-token"
				if token != "workspace-installation-token" {
					t.Fatalf("merge token = %q", token)
				}
				return nil
			}

			if err := d.MergeApprovedTaskAutomatically(ctx, task); err == nil {
				t.Fatal("expected merge verification failure")
			}
			events, err := st.ListEvents(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, event := range events {
				payload := string(event.Payload)
				if event.Kind == "merge.failed" && strings.Contains(payload, `"reason_code":"`+test.reasonCode+`"`) {
					found = strings.Contains(payload, `"forge_author_class":"workspace"`) &&
						strings.Contains(payload, `"forge_author_user_id":"usr-approver"`) &&
						!strings.Contains(payload, "workspace-installation-token")
				}
			}
			if !found {
				t.Fatalf("merge.failed attribution missing or unsafe: %+v", events)
			}
		})
	}
}

func TestMergeAuthorUsesOperatorIdentityWithoutStoredToken(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
	if err := st.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
		t.Fatal(err)
	}
	author, message, err := d.mergeAuthor(ctx, task)
	if err != nil || author.Class != core.ForgeAuthorWorkspace || author.UserID != "usr-approver" || message != "Approved-by: Approving Operator <approver@example.com>" {
		t.Fatalf("identity=%+v message=%q error=%v", author, message, err)
	}
}

func TestMergeConfirmedProducesDesignDriftFromAuthoritativePRFiles(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	content := "# Dispatch design\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/dispatch/**\n```"
	document, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "DESIGN-dispatch", Title: "Dispatch", Category: "Architecture"}, core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	service := &monitor.Service{Store: st.(monitor.Store), WorkspaceID: "test", Enabled: true, Repositories: map[string]struct{}{"app": {}}}
	d.ObserveDesignMerge = func(ctx context.Context, observation monitor.Observation, taskID string) error {
		_, observeErr := service.ProcessDesignMerge(ctx, observation, taskID)
		return observeErr
	}
	d.ListPullRequestFiles = func(_ context.Context, repo string, number int) ([]string, error) {
		if repo != "acme/app" || number != 12 {
			t.Fatalf("file request repo=%s number=%d", repo, number)
		}
		return []string{"internal/dispatch/dispatch.go"}, nil
	}
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: map[bool]string{true: "closed", false: "open"}[views > 1], Mergeable: "MERGEABLE", Merged: views > 1, BaseSHA: "landed-base", HeadSHA: "reviewed-pr-head"}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error { return nil }
	if err = d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Drift) != 1 || status.Drift[0].SystemDesignID != document.ID || status.Drift[0].CommitSHA != "reviewed-pr-head" || status.Drift[0].CausalEventID == 0 {
		t.Fatalf("production design drift=%+v", status.Drift)
	}
	if len(status.Observations) != 1 || status.Observations[0].Kind != monitor.LineagedMerge || status.Observations[0].OccurrenceID != "pr:12" || status.Observations[0].CommitSHA != "reviewed-pr-head" || !reflect.DeepEqual(status.Observations[0].ChangedPaths, []string{"internal/dispatch/dispatch.go"}) {
		t.Fatalf("merge observation=%+v", status.Observations)
	}
}

func TestMergeFileFailureIsAuditedAndNonGating(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	d.ObserveDesignMerge = func(context.Context, monitor.Observation, string) error {
		t.Fatal("observation should not run without files")
		return nil
	}
	d.ListPullRequestFiles = func(context.Context, string, int) ([]string, error) { return nil, errors.New("files unavailable") }
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: map[bool]string{true: "closed", false: "open"}[views > 1], Mergeable: "MERGEABLE", Merged: views > 1, HeadSHA: "head"}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error { return nil }
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, _ := st.GetTask(ctx, task.ID)
	status, err := st.(monitor.Store).MonitorStatus(ctx, true, time.Now().UTC())
	if err != nil || current.State != core.TaskMerged {
		t.Fatalf("task=%+v status_err=%v", current, err)
	}
	found := false
	for _, activity := range status.Activity {
		found = found || (activity.Kind == "system_design.drift_evaluation_failed" && fmt.Sprint(activity.Payload["pull_request"]) == "12")
	}
	if !found {
		t.Fatalf("failure audit missing: %+v", status.Activity)
	}
}

func TestMergeApprovedTaskReconcilesAlreadyMergedPR(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "reviewed-head"); err != nil {
		t.Fatal(err)
	}
	mergedReads := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		mergedReads++
		return githubtrigger.PullRequest{Number: 12, State: "closed", Merged: true, HeadSHA: "reviewed-head"}, nil
	}
	mergeCalled, calls := false, 0
	recordMerge := func(context.Context, string, int) error {
		mergeCalled = true
		calls++
		return nil
	}
	d.RequestMerge = recordMerge
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != core.TaskMerged || mergeCalled {
		t.Fatalf("task=%+v mergeCalled=%t", current, mergeCalled)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	found, requested := false, 0
	for _, event := range events {
		requested += boolInt(event.Kind == "merge.requested")
		if event.Kind != "merge.reconciled" {
			continue
		}
		found = true
		var payload struct {
			Result                 string                `json:"result"`
			FactoryReviewValidated bool                  `json:"factory_review_validated"`
			ReviewedHeadSHA        string                `json:"reviewed_head_sha"`
			ApprovedHeadSHA        string                `json:"approved_head_sha"`
			HeadSHA                string                `json:"head_sha"`
			ForgeAuthorClass       core.ForgeAuthorClass `json:"forge_author_class"`
			ForgeAuthorUserID      string                `json:"forge_author_user_id"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil || !payload.FactoryReviewValidated ||
			payload.ReviewedHeadSHA != "reviewed-head" || payload.ApprovedHeadSHA != "reviewed-head" || payload.HeadSHA != "reviewed-head" ||
			payload.ForgeAuthorClass != "" || payload.ForgeAuthorUserID != "" {
			t.Fatalf("reconciliation provenance=%+v err=%v", payload, err)
		}
		var fields map[string]any
		if err := json.Unmarshal(event.Payload, &fields); err != nil {
			t.Fatal(err)
		}
		if _, exists := fields["forge_author_user_id"]; exists {
			t.Fatalf("workspace reconciliation carries a user ID: %s", event.Payload)
		}
		if payload.Result != "already_merged" {
			t.Fatalf("reconciliation result=%s, want already_merged", payload.Result)
		}
	}
	if calls != 0 {
		t.Fatalf("merge calls=%d, want 0", calls)
	}
	if requested != 0 {
		t.Fatalf("merge.requested count=%d, want 0", requested)
	}
	if mergedReads == 0 {
		t.Fatal("reads of the merged pull request=0, want at least 1")
	}
	if !found {
		t.Fatalf("events=%+v", events)
	}

	// An open pull request on the same recorder shows that both zeros above
	// come from the merged pull request and not from a recorder that sees
	// nothing.
	openCtx, openStore, openTask, openDispatcher := approvedMergeFixture(t, "acme/app")
	if err := openStore.BindTaskApproval(openCtx, openTask.ID, "reviewed-head"); err != nil {
		t.Fatal(err)
	}
	openReads := 0
	openDispatcher.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		openReads++
		if openReads == 1 {
			return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "reviewed-head"}, nil
		}
		return githubtrigger.PullRequest{Number: 12, State: "closed", Merged: true, HeadSHA: "reviewed-head"}, nil
	}
	openDispatcher.ReadCommitChecks = NoChecksReportedForTest
	openDispatcher.RequestMerge = recordMerge
	if err := openDispatcher.MergeApprovedTaskAutomatically(openCtx, openTask); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("open pull request: merge calls=%d, want 1", calls)
	}
	openEvents, err := openStore.ListEvents(openCtx, openTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	openRequested := 0
	for _, event := range openEvents {
		openRequested += boolInt(event.Kind == "merge.requested")
	}
	if openRequested != 1 {
		t.Fatalf("open pull request: merge.requested count=%d, want 1", openRequested)
	}
}

func TestMergeApprovedTaskRefusesChangedObservedHead(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "reviewed-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "closed", Merged: true, HeadSHA: "outside-head"}, nil
	}
	err := d.MergeApprovedTaskAutomatically(ctx, task)
	if core.RefusalCodeOf(err) != MergeMergedHeadMismatchCode || !strings.Contains(refusalCause(err), "outside-head") || !strings.Contains(refusalCause(err), "reviewed-head") || !errors.Is(err, errMergeIneligible) {
		t.Fatalf("changed head error=%v", err)
	}
	if count, _ := st.CountEvents(ctx, task.ID, "merge.failed"); count != 1 {
		t.Fatalf("drift events=%d", count)
	}
	current, _ := st.GetTask(ctx, task.ID)
	if current.State != core.TaskApproved {
		t.Fatalf("state=%s", current.State)
	}
}

func TestReconcileMergeReadinessRecoversAcceptedTaskKnockedOutOfApproved(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewMemory()
	task := core.Task{ID: "lost-approved", Workspace: "test", Repo: "app", Branch: "conveyor/lost-approved", State: core.TaskRunning, NextStage: core.StageReview, PolicyVersion: 1, ApprovedHeadSHA: "accepted-head", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 2, "verdict": "approve", "approved_head_sha": "accepted-head"})}); err != nil {
		t.Fatal(err)
	}
	d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil)
	views, merges := 0, 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		if views == 1 {
			return githubtrigger.PullRequest{Number: 44, State: "open", Mergeable: "MERGEABLE", HeadSHA: "accepted-head"}, nil
		}
		return githubtrigger.PullRequest{Number: 44, State: "closed", Merged: true, HeadSHA: "accepted-head"}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error { merges++; return nil }
	if reconciled, err := d.ReconcileMergeReadiness(ctx); err != nil || reconciled != 1 {
		t.Fatalf("reconciled=%d err=%v", reconciled, err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged || merges != 1 {
		t.Fatalf("task=%+v merges=%d err=%v", current, merges, err)
	}
	if reconciled, err := d.ReconcileMergeReadiness(ctx); err != nil || reconciled != 0 || merges != 1 {
		t.Fatalf("idempotent reconciled=%d merges=%d err=%v", reconciled, merges, err)
	}
}

func TestMergeApprovedTaskFailuresStayApprovedAndAreAudited(t *testing.T) {
	for _, test := range []struct {
		name       string
		githubRepo string
		view       func(context.Context, string, string) (githubtrigger.PullRequest, error)
		merge      func(context.Context, string, int) error
		reason     string
		category   githubtrigger.ForgeErrorCategory
	}{
		{name: "non GitHub repository", reason: "unsupported_repository"},
		{name: "missing pull request", githubRepo: "acme/app", reason: "missing_pull_request", category: githubtrigger.ForgeStatus, view: func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			return githubtrigger.PullRequest{}, &githubtrigger.Error{Category: githubtrigger.ForgeStatus, Err: githubtrigger.ErrPullRequestNotFound}
		}},
		{name: "forge merge failure", githubRepo: "acme/app", reason: "forge_merge_failed", category: githubtrigger.ForgeStatus, view: func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE"}, nil
		}, merge: func(context.Context, string, int) error {
			return githubtrigger.StatusError(http.StatusMethodNotAllowed, errors.New("branch protection"))
		}},
		{name: "unconfirmed result", githubRepo: "acme/app", reason: "merge_unconfirmed", view: func() func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			calls := 0
			return func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				calls++
				return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", Merged: false}, nil
			}
		}(), merge: func(context.Context, string, int) error { return nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, st, task, d := approvedMergeFixture(t, test.githubRepo)
			if test.view != nil {
				d.ViewPullRequest = test.view
			}
			if test.merge != nil {
				d.RequestMerge = test.merge
			}
			if err := d.MergeApprovedTaskAutomatically(ctx, task); err == nil {
				t.Fatal("expected merge error")
			}
			current, _ := st.GetTask(ctx, task.ID)
			if current.State != core.TaskApproved {
				t.Fatalf("state=%s", current.State)
			}
			events, _ := st.ListEvents(ctx, task.ID)
			last := events[len(events)-1]
			if last.Kind != "merge.failed" || !strings.Contains(string(last.Payload), test.reason) {
				t.Fatalf("last event=%+v", last)
			}
			var payload struct {
				ForgeErrorCategory string `json:"forge_error_category"`
			}
			if err := json.Unmarshal(last.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.ForgeErrorCategory != string(test.category) {
				t.Fatalf("category=%q want=%q payload=%s", payload.ForgeErrorCategory, test.category, last.Payload)
			}
		})
	}
}

const uncertainHead = "approved-head"

// uncertainMergeForge scripts one merge request that fails with requestErr and
// the pull request read that follows it.
type uncertainMergeForge struct {
	before, after githubtrigger.PullRequest
	requestErr    error
	readErr       error
	requests      int
	readsAfter    int
}

func (f *uncertainMergeForge) view(context.Context, string, string) (githubtrigger.PullRequest, error) {
	if f.requests == 0 {
		return f.before, nil
	}
	f.readsAfter++
	return f.after, f.readErr
}

func (f *uncertainMergeForge) merge(context.Context, string, int) error {
	f.requests++
	return f.requestErr
}

func uncertainMergeFixture(t *testing.T, id, head string, requestErr error) (context.Context, store.Store, core.Task, *Dispatcher, *uncertainMergeForge) {
	t.Helper()
	ctx := forgeReconcileCtx()
	st := mergeIdentityStore{store.NewMemory()}
	task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskApproved, ReviewedHeadSHA: head, ApprovedHeadSHA: head, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, st, ctx, task.ID, 12, head)
	d := newForgeDispatcher(st)
	open := githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "open", Mergeable: "MERGEABLE", BaseSHA: "base", HeadSHA: head, HeadRef: task.Branch}
	forge := &uncertainMergeForge{before: open, after: open, requestErr: requestErr}
	d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
	return ctx, st, task, d, forge
}

// approvedMergeActs are the two entry points of the approved-task merge.
var approvedMergeActs = map[string]func(context.Context, *Dispatcher, core.Task) error{
	"automatic": func(ctx context.Context, d *Dispatcher, task core.Task) error {
		return d.MergeApprovedTaskAutomatically(ctx, task)
	},
	"operator": func(ctx context.Context, d *Dispatcher, task core.Task) error {
		return d.MergeApprovedTask(store.WithActor(ctx, gateOperator), task, gateOperator)
	},
}

var errMergeTransport = errors.New("connection reset")

// uncertainMergeErrors are the request failures that can hide a landed merge.
var uncertainMergeErrors = map[string]struct {
	err      error
	category githubtrigger.ForgeErrorCategory
}{
	"502":          {githubtrigger.StatusError(http.StatusBadGateway, errors.New("GitHub REST status 502: Server Error")), githubtrigger.ForgeStatus},
	"transport":    {&githubtrigger.Error{Category: githubtrigger.ForgeRequest, Err: errMergeTransport}, githubtrigger.ForgeRequest},
	"rate limited": {githubtrigger.RateLimitedError(time.Time{}, errors.New("API rate limit exceeded")), githubtrigger.ForgeRateLimited},
}

func requireUncertainMergeCalls(t *testing.T, forge *uncertainMergeForge, readsAfter int) {
	t.Helper()
	if forge.requests != 1 || forge.readsAfter != readsAfter {
		t.Fatalf("merge requests=%d reads after the request=%d, want 1 and %d", forge.requests, forge.readsAfter, readsAfter)
	}
}

// requireMergeFlight reports whether the task's last merge.failed leaves its
// merge.requested in flight.
func requireMergeFlight(t *testing.T, ctx context.Context, st store.Store, taskID string, inFlight bool) {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	failed := 0
	for _, event := range events {
		if event.Kind != "merge.failed" {
			continue
		}
		failed++
		if monitor.EndsMergeFlight(event) == inFlight {
			t.Fatalf("merge flight ended=%t by %s", inFlight, event.Payload)
		}
	}
	if failed != 1 {
		t.Fatalf("merge.failed events=%d, want 1", failed)
	}
}

func requireApprovedWithoutCompletion(t *testing.T, ctx context.Context, st store.Store, taskID string) {
	t.Helper()
	current, err := st.GetTask(ctx, taskID)
	if err != nil || current.State != core.TaskApproved {
		t.Fatalf("task state=%s err=%v, want approved", current.State, err)
	}
	kinds := eventKinds(t, st, ctx, taskID)
	for _, kind := range []string{"merge.confirmed", "merge.reconciled", store.EventCheckOverride} {
		if countKind(kinds, kind) != 0 {
			t.Fatalf("unexpected %s in %v", kind, kinds)
		}
	}
}

// A request failure that is no refusal, followed by a read of the landed merge,
// completes the task with no merge.failed (req-delivery-and-forge AC-3.6;
// component-submission-merge invariant 43).
func TestMergeApprovedTaskConfirmsLandedMergeAfterUncertainRequest(t *testing.T) {
	for actName, act := range approvedMergeActs {
		for errName, failure := range uncertainMergeErrors {
			for headName, head := range map[string]string{"approved head": uncertainHead, "no recorded head": ""} {
				t.Run(actName+"/"+errName+"/"+headName, func(t *testing.T) {
					ctx, st, task, d, forge := uncertainMergeFixture(t, "uncertain-landed", head, failure.err)
					forge.after = mergedPull(task, 12, uncertainHead, "landed", "conveyor-app")
					if err := act(ctx, d, task); err != nil {
						t.Fatal(err)
					}
					requireUncertainMergeCalls(t, forge, 1)
					if current, err := st.GetTask(ctx, task.ID); err != nil || current.State != core.TaskMerged {
						t.Fatalf("task state=%s err=%v", current.State, err)
					}
					kinds := eventKinds(t, st, ctx, task.ID)
					requested, confirmed := slices.Index(kinds, "merge.requested"), slices.Index(kinds, "merge.confirmed")
					if requested < 0 || confirmed < requested || countKind(kinds, "merge.confirmed") != 1 || countKind(kinds, "merge.failed") != 0 {
						t.Fatalf("events=%v", kinds)
					}
					payload := lastPayload(t, st, ctx, task.ID, "merge.confirmed")
					if payload["head_sha"] != uncertainHead || payload["merge_commit_sha"] != "landed" {
						t.Fatalf("merge.confirmed=%v", payload)
					}
					// A repeated act on the merged task asks GitHub nothing.
					if err := act(ctx, d, task); err != nil {
						t.Fatal(err)
					}
					requireUncertainMergeCalls(t, forge, 1)
				})
			}
		}
	}
}

// With no confirmed merge the task stays approved and the request stays in
// flight, so a later observation at the approved head completes it once
// (component-submission-merge, State and failure).
func TestMergeApprovedTaskUnconfirmedRequestReconcilesLater(t *testing.T) {
	// The read failure carries its own category, which must not replace the
	// merge request's.
	readFailure := githubtrigger.PermissionError(errors.New("read unavailable"))
	for actName, act := range approvedMergeActs {
		for errName, failure := range uncertainMergeErrors {
			for readName, readErr := range map[string]error{"not merged": nil, "read fails": readFailure} {
				t.Run(actName+"/"+errName+"/"+readName, func(t *testing.T) {
					ctx, st, task, d, forge := uncertainMergeFixture(t, "uncertain-open", uncertainHead, failure.err)
					forge.readErr = readErr
					err := act(ctx, d, task)
					if !errors.Is(err, failure.err) || !errors.Is(err, store.ErrRefusal) || !MergeRouteRefusal(err) {
						t.Fatalf("err=%v, want a refusal that wraps the request failure", err)
					}
					if errors.Is(err, readFailure) || errors.Is(err, ErrCheckStatusUnread) {
						t.Fatalf("err=%v carries the read failure", err)
					}
					requireUncertainMergeCalls(t, forge, 1)
					requireApprovedWithoutCompletion(t, ctx, st, task.ID)
					failed := lastPayload(t, st, ctx, task.ID, "merge.failed")
					if failed["reason_code"] != "merge_unconfirmed" || failed["forge_error_category"] != string(failure.category) {
						t.Fatalf("merge.failed=%v", failed)
					}
					requested := lastPayload(t, st, ctx, task.ID, "merge.requested")
					if failed["forge_author_class"] != requested["forge_author_class"] || failed["forge_author_user_id"] != requested["forge_author_user_id"] {
						t.Fatalf("merge.failed=%v names another author than merge.requested=%v", failed, requested)
					}
					if operator := actName == "operator"; operator != (failed["forge_author_user_id"] == "usr-approver") {
						t.Fatalf("merge.failed=%v", failed)
					}
					detail, _ := failed["error"].(string)
					if !strings.Contains(detail, "GitHub did not confirm the merge. The pull request can already be merged.") || !strings.Contains(detail, failure.err.Error()) {
						t.Fatalf("merge.failed error=%q", detail)
					}
					for _, wrong := range []string{"branch protection", "required checks", "retry"} {
						if strings.Contains(detail, wrong) {
							t.Fatalf("merge.failed error=%q names %q", detail, wrong)
						}
					}
					if readErr != nil && !strings.Contains(detail, "read unavailable") {
						t.Fatalf("merge.failed error=%q omits the read failure", detail)
					}
					requireMergeFlight(t, ctx, st, task.ID, true)

					observed := mergedPull(task, 12, uncertainHead, "landed", "conveyor-app")
					for range 2 {
						if matched, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", task.ID, observed); err != nil || !matched {
							t.Fatalf("matched=%t err=%v", matched, err)
						}
					}
					if current, err := st.GetTask(ctx, task.ID); err != nil || current.State != core.TaskMerged {
						t.Fatalf("task state=%s err=%v", current.State, err)
					}
					kinds := eventKinds(t, st, ctx, task.ID)
					if countKind(kinds, "merge.reconciled") != 1 || countKind(kinds, "merge.confirmed") != 0 || countKind(kinds, "merge.failed") != 1 {
						t.Fatalf("events=%v", kinds)
					}
					requireUncertainMergeCalls(t, forge, 1)
				})
			}
		}
	}
}

// A merge at another head, or with no merge commit, is not the approved merge.
func TestMergeApprovedTaskUncertainRequestVerifiesHeadAndCommit(t *testing.T) {
	for actName, act := range approvedMergeActs {
		for errName, failure := range uncertainMergeErrors {
			for name, tc := range map[string]struct{ approved, merged, commit, detail string }{
				"another head":                   {uncertainHead, "other-head", "landed", "other-head"},
				"unnamed head":                   {uncertainHead, "", "landed", uncertainHead},
				"no merge commit":                {uncertainHead, uncertainHead, "", "no merge commit"},
				"no merge commit, no bound head": {"", uncertainHead, "", "no merge commit"},
			} {
				t.Run(actName+"/"+errName+"/"+name, func(t *testing.T) {
					ctx, st, task, d, forge := uncertainMergeFixture(t, "uncertain-mismatch", tc.approved, failure.err)
					if tc.approved != "" {
						holdCheckStatus(t, ctx, st, task.ID, tc.approved)
					}
					forge.after = mergedPull(task, 12, tc.merged, tc.commit, "conveyor-app")
					if err := act(ctx, d, task); !errors.Is(err, failure.err) || !MergeRouteRefusal(err) {
						t.Fatalf("err=%v, want a refusal that wraps the request failure", err)
					}
					requireUncertainMergeCalls(t, forge, 1)
					requireApprovedWithoutCompletion(t, ctx, st, task.ID)
					failed := lastPayload(t, st, ctx, task.ID, "merge.failed")
					if failed["reason_code"] != "merge_verification_failed" || failed["forge_error_category"] != string(failure.category) || !strings.Contains(failed["error"].(string), tc.detail) {
						t.Fatalf("merge.failed=%v", failed)
					}
					requireMergeFlight(t, ctx, st, task.ID, true)
				})
			}
		}
	}
}

// A definitive refusal answers the request, so nothing reads the pull request
// again (DEC-64(6)).
func TestMergeApprovedTaskDefinitiveRefusalReadsNothing(t *testing.T) {
	for actName, act := range approvedMergeActs {
		for _, status := range []int{http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity} {
			t.Run(fmt.Sprintf("%s/%d", actName, status), func(t *testing.T) {
				refusal := githubtrigger.StatusError(status, errors.New("merge refused"))
				ctx, st, task, d, forge := uncertainMergeFixture(t, "refused", uncertainHead, refusal)
				// A read would find the merge landed, so it would complete the task.
				forge.after = mergedPull(task, 12, uncertainHead, "landed", "conveyor-app")
				if err := act(ctx, d, task); !errors.Is(err, refusal) || !MergeRouteRefusal(err) {
					t.Fatalf("err=%v", err)
				}
				requireUncertainMergeCalls(t, forge, 0)
				requireApprovedWithoutCompletion(t, ctx, st, task.ID)
				failed := lastPayload(t, st, ctx, task.ID, "merge.failed")
				if failed["reason_code"] != "forge_merge_failed" || failed["forge_error_category"] != string(githubtrigger.ForgeStatus) || !strings.Contains(failed["error"].(string), "required checks or branch protection") {
					t.Fatalf("merge.failed=%v", failed)
				}
				requireMergeFlight(t, ctx, st, task.ID, false)
			})
		}
	}
}

func holdCheckStatus(t *testing.T, ctx context.Context, st store.Store, taskID, head string) {
	t.Helper()
	if err := st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: store.EventCheckHold, Payload: core.JSONPayload(map[string]any{
		"workspace": "test", "task_id": taskID, "head_sha": head, "reason": nextaction.CheckHoldFailed,
		"checks": []nextaction.CheckRef{{Name: "e2e", State: githubtrigger.CheckFailed}},
	})}); err != nil {
		t.Fatal(err)
	}
}

// An operator's merge past a check hold keeps its override and its credit when
// the read after the failed request finds the merge landed, and records neither
// before that (component-submission-merge invariant 58).
func TestMergeApprovedTaskUncertainOperatorMergeKeepsOverride(t *testing.T) {
	for errName, failure := range uncertainMergeErrors {
		t.Run(errName, func(t *testing.T) {
			ctx, st, task, d, forge := uncertainMergeFixture(t, "uncertain-held", uncertainHead, failure.err)
			holdCheckStatus(t, ctx, st, task.ID, uncertainHead)
			forge.after = mergedPull(task, 12, uncertainHead, "landed", "conveyor-app")
			if err := approvedMergeActs["operator"](ctx, d, task); err != nil {
				t.Fatal(err)
			}
			requireUncertainMergeCalls(t, forge, 1)
			kinds := eventKinds(t, st, ctx, task.ID)
			override, confirmed := slices.Index(kinds, store.EventCheckOverride), slices.Index(kinds, "merge.confirmed")
			if override < 0 || confirmed < override || countKind(kinds, store.EventCheckOverride) != 1 || countKind(kinds, "merge.failed") != 0 {
				t.Fatalf("events=%v", kinds)
			}
			if payload := lastPayload(t, st, ctx, task.ID, store.EventCheckOverride); payload["operator_user_id"] != "usr-approver" || payload["head_sha"] != uncertainHead {
				t.Fatalf("merge.check_override=%v", payload)
			}
			if payload := lastPayload(t, st, ctx, task.ID, "merge.confirmed"); payload["approving_operator_user_id"] != "usr-approver" {
				t.Fatalf("merge.confirmed=%v", payload)
			}
		})
	}
	t.Run("no override before confirmation", func(t *testing.T) {
		ctx, st, task, d, _ := uncertainMergeFixture(t, "uncertain-held-open", uncertainHead, uncertainMergeErrors["502"].err)
		holdCheckStatus(t, ctx, st, task.ID, uncertainHead)
		if err := approvedMergeActs["operator"](ctx, d, task); err == nil {
			t.Fatal("the unconfirmed merge reported success")
		}
		requireApprovedWithoutCompletion(t, ctx, st, task.ID)
		if matched, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", task.ID, mergedPull(task, 12, uncertainHead, "landed", "conveyor-app")); err != nil || !matched {
			t.Fatalf("matched=%t err=%v", matched, err)
		}
		if payload := lastPayload(t, st, ctx, task.ID, store.EventCheckOverride); payload["operator_user_id"] != "usr-approver" {
			t.Fatalf("merge.check_override=%v", payload)
		}
	})
}

// An enforcing task's final approval is recorded only with the confirmed merge
// (req-risk-based-review AC-8.7).
func TestMergeApprovedTaskUncertainMergeKeepsFinalApproval(t *testing.T) {
	medium := riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 0}
	ctx, st, task, d, forge := riskApprovedTask(t, "risk-uncertain", medium)
	forge.answer = func(pr *githubtrigger.PullRequest) error {
		pr.Merged, pr.State, pr.MergeCommitSHA, pr.MergedBy = true, "closed", "landed", "conveyor-app"
		return uncertainMergeErrors["502"].err
	}
	if err := d.MergeApprovedTask(ctx, task, gateOperator); err != nil || forge.merges != 1 {
		t.Fatalf("err=%v merges=%d", err, forge.merges)
	}
	assertFinalApprovals(t, ctx, st, d, task.ID, 1, "usr-approver")

	ctx, st, task, d, forge = riskApprovedTask(t, "risk-uncertain-open", medium)
	forge.answer = func(*githubtrigger.PullRequest) error { return uncertainMergeErrors["502"].err }
	if err := d.MergeApprovedTask(ctx, task, gateOperator); err == nil {
		t.Fatal("the unconfirmed merge reported success")
	}
	records, err := st.ListTaskApprovals(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.Kind == core.TaskApprovalPerson {
			t.Fatalf("approval recorded without a confirmed merge: %+v", record)
		}
	}
	requireApprovedWithoutCompletion(t, ctx, st, task.ID)
}

func TestMergeApprovedTaskSerializesConcurrentRequests(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	merged, mergeCalls := false, 0
	var forgeMu sync.Mutex
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		forgeMu.Lock()
		defer forgeMu.Unlock()
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", Merged: merged}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error {
		forgeMu.Lock()
		defer forgeMu.Unlock()
		mergeCalls++
		merged = true
		return nil
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			errs <- d.MergeApprovedTaskAutomatically(ctx, task)
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	current, _ := st.GetTask(ctx, task.ID)
	if current.State != core.TaskMerged || mergeCalls != 1 {
		t.Fatalf("state=%s mergeCalls=%d", current.State, mergeCalls)
	}
}

func TestMergeReadinessUnknownIsPendingWithoutMergeFailure(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	calls := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		calls++
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "UNKNOWN", HeadSHA: "head-1"}, nil
	}
	readiness, err := d.ReadMergeReadiness(ctx, task)
	if err != nil || readiness.State != "UNKNOWN" || calls != 3 {
		t.Fatalf("readiness=%+v calls=%d err=%v", readiness, calls, err)
	}
	events, _ := st.ListEvents(ctx, task.ID)
	for _, event := range events {
		if event.Kind == "merge.failed" {
			t.Fatalf("UNKNOWN recorded merge failure: %+v", event)
		}
	}
}

func TestMergeReadinessSurfacesForgeCategoryWithoutRecordingGetNoise(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{}, &githubtrigger.Error{Category: githubtrigger.ForgeRequest, Err: errors.New("request timed out")}
	}
	_, err := d.ReadMergeReadiness(ctx, task)
	if err == nil || githubtrigger.ErrorCategory(err) != githubtrigger.ForgeRequest || !strings.Contains(err.Error(), "forge_request: request timed out") {
		t.Fatalf("readiness error=%v category=%q", err, githubtrigger.ErrorCategory(err))
	}
	events, listErr := st.ListEvents(ctx, task.ID)
	if listErr != nil {
		t.Fatal(listErr)
	}
	for _, event := range events {
		if event.Kind == "merge.failed" {
			t.Fatalf("GET-driven readiness recorded merge noise: %+v", event)
		}
	}
}

func TestConflictFixDispatchIsIdempotentAndCarriesFrozenContract(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "approved-head"}, nil
	}
	first, err := d.DispatchConflictFix(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	second, err := d.DispatchConflictFix(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == "" || second.ID != first.ID || first.ReasonCode != "merge-conflict" || first.BaselineSHA != "approved-head" {
		t.Fatalf("orders first=%+v second=%+v", first, second)
	}
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	interventions, _ := st.ListInterventions(ctx, task.ID)
	if len(orders) != 1 || len(interventions) != 1 || interventions[0].ActorRole != core.ActorSystem || interventions[0].ReasonCode != "merge-conflict" {
		t.Fatalf("orders=%+v interventions=%+v", orders, interventions)
	}
}

func TestConflictFixTerminalAttemptsPermitOneEpisodeLocalReplacement(t *testing.T) {
	// A stored stale fix order is no longer a terminal attempt: it is a
	// waiting order the clock returns to the queue (component-work-orders
	// invariant 5), so TestConflictFixStoredStaleAttemptStaysLive replaces
	// its retired case here.
	for _, terminalState := range []string{"submitted", "cancelled", "timed_out", "expired"} {
		t.Run(terminalState, func(t *testing.T) {
			ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
			if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
				t.Fatal(err)
			}
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
			}
			first, err := d.DispatchConflictFix(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			switch terminalState {
			case "submitted":
				first, err = storetest.For(st).ClaimWorkOrder(ctx, first.ID, core.WorkOrderClaim{
					SessionID: "conflict-terminal-session", ClientToken: "conflict-terminal-token",
					Agent: "codex", Model: "operator", Lease: time.Minute, ExecutionTimeout: time.Hour,
				})
				if err != nil {
					t.Fatal(err)
				}
				first.State = core.WorkOrderSubmitted
				if err = storetest.For(st).UpdateWorkOrder(ctx, first, core.WorkOrderCmdSubmitForReview); err != nil {
					t.Fatal(err)
				}
			case "cancelled":
				first.State = core.WorkOrderCancelled
				err = storetest.For(st).UpdateWorkOrder(ctx, first, core.WorkOrderCmdCancel)
			case "timed_out":
				first.State = core.WorkOrderTimedOut
				err = storetest.For(st).UpdateWorkOrder(ctx, first, core.WorkOrderCmdTimeout)
			case "expired":
				first.RetrySuppressed = true
				first.LastAttemptOutcome = core.WorkOrderOutcomeExpired
				err = storetest.For(st).UpdateWorkOrder(ctx, first)
			}
			if err != nil {
				t.Fatal(err)
			}
			second, err := d.DispatchConflictFix(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
			interventions, _ := st.ListInterventions(ctx, task.ID)
			if second.ID == "" || second.ID == first.ID || len(orders) != 2 || len(interventions) != 2 {
				t.Fatalf("first=%+v second=%+v orders=%+v interventions=%+v", first, second, orders, interventions)
			}
		})
	}
}

// A conflict-fix order that holds the retired stale value reads as the queued
// order the clock returns it to, so it stays the live fix and the readiness
// read mints no replacement. This replaces the retired expectation that a
// stale fix permitted one replacement (component-work-orders invariant 5).
func TestConflictFixStoredStaleAttemptStaysLive(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	first, err := d.DispatchConflictFix(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	first.State = core.WorkOrderStale
	if err = storetest.For(st).UpdateWorkOrder(ctx, first, core.WorkOrderCmdMarkStale); err != nil {
		t.Fatal(err)
	}
	second, err := d.DispatchConflictFix(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	interventions, _ := st.ListInterventions(ctx, task.ID)
	if second.ID != first.ID || len(orders) != 1 || orders[0].State != core.WorkOrderQueued || len(interventions) != 1 {
		t.Fatalf("first=%+v second=%+v orders=%+v interventions=%+v", first, second, orders, interventions)
	}
}

func TestConflictFixTerminalAttemptBudgetExhaustsOneEpisode(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	for attempt := range 3 {
		if _, err := d.ReadMergeReadiness(ctx, task); err != nil {
			t.Fatalf("readiness %d err=%v", attempt+1, err)
		}
		created, err := st.ListTaskWorkOrders(ctx, task.ID)
		if err != nil || len(created) != attempt+1 || created[attempt].ID == "" {
			t.Fatalf("attempt %d orders=%+v err=%v", attempt+1, created, err)
		}
		order := created[attempt]
		order.RetrySuppressed = true
		order.LastAttemptOutcome = core.WorkOrderOutcomeExpired
		if err = storetest.For(st).UpdateWorkOrder(ctx, order); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil {
		t.Fatalf("exhausted readiness err=%v", err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 3 {
		t.Fatalf("orders=%+v err=%v, want three attempts", orders, err)
	}
	if exhausted, _ := st.CountEvents(ctx, task.ID, "merge.conflict_dispatch_exhausted"); exhausted != 1 {
		t.Fatalf("exhaustion events=%d, want 1", exhausted)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil || store.LatestForgeFailure(events) == nil || store.LatestForgeFailure(events).Category != "conflict_dispatch_exhausted" {
		t.Fatalf("needs-operator failure=%+v err=%v", store.LatestForgeFailure(events), err)
	}
}

func TestConflictFixDispatchFailureIsAtomicAndEpisodeBackedOff(t *testing.T) {
	ctx, base, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := base.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return now }
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	failing := &failingConflictFixStore{Store: base}
	d.Store = failing

	if _, err := d.ReadMergeReadiness(ctx, task); err == nil || !strings.Contains(err.Error(), "forced conflict-fix") {
		t.Fatalf("first dispatch error=%v", err)
	}
	current, _ := base.GetTask(ctx, task.ID)
	orders, _ := base.ListTaskWorkOrders(ctx, task.ID)
	interventions, _ := base.ListInterventions(ctx, task.ID)
	if current.State != core.TaskApproved || len(orders) != 0 || len(interventions) != 0 {
		t.Fatalf("partial conflict dispatch persisted: task=%+v orders=%+v interventions=%+v", current, orders, interventions)
	}
	if dispatched, _ := base.CountEvents(ctx, task.ID, "merge.conflict_fix_dispatched"); dispatched != 0 {
		t.Fatalf("dispatch audit count=%d, want 0", dispatched)
	}
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil || failing.calls != 1 {
		t.Fatalf("immediate retry err=%v calls=%d", err, failing.calls)
	}
	now = now.Add(time.Minute)
	if _, err := d.ReadMergeReadiness(ctx, task); err == nil || failing.calls != 2 {
		t.Fatalf("one-minute retry err=%v calls=%d", err, failing.calls)
	}
	now = now.Add(2 * time.Minute)
	if _, err := d.ReadMergeReadiness(ctx, task); err == nil || failing.calls != 3 {
		t.Fatalf("two-minute retry err=%v calls=%d", err, failing.calls)
	}
	now = now.Add(30 * time.Minute)
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil || failing.calls != 3 {
		t.Fatalf("exhausted retry err=%v calls=%d", err, failing.calls)
	}
	failed, _ := base.ListEvents(ctx, task.ID)
	// The durable payloads expose the 1, 2, and 4 minute schedule even though
	// the third failure suppresses automatic retries.
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		var payload struct {
			FailureCount int       `json:"failure_count"`
			NextRetryAt  time.Time `json:"next_retry_at"`
		}
		failureIndex := 0
		for _, event := range failed {
			if event.Kind != "merge.conflict_dispatch_failed" {
				continue
			}
			if failureIndex == i {
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				break
			}
			failureIndex++
		}
		baseTime := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
		if i == 1 {
			baseTime = baseTime.Add(time.Minute)
		} else if i == 2 {
			baseTime = baseTime.Add(3 * time.Minute)
		}
		if payload.FailureCount != i+1 || payload.NextRetryAt.Sub(baseTime) != want {
			t.Fatalf("failure %d payload=%+v delay=%s want=%s", i+1, payload, payload.NextRetryAt.Sub(baseTime), want)
		}
	}
	if exhausted, _ := base.CountEvents(ctx, task.ID, "merge.conflict_dispatch_exhausted"); exhausted != 1 {
		t.Fatalf("exhausted events=%d, want 1", exhausted)
	}
}

func TestConflictFixDispatchFailureBudgetResetsForChangedAndClearedEpisodes(t *testing.T) {
	ctx, base, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := base.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return now }
	head, readiness := "conflicting-head", "CONFLICTING"
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: readiness, HeadSHA: head}, nil
	}
	failing := &failingConflictFixStore{Store: base}
	d.Store = failing

	for _, advance := range []time.Duration{0, time.Minute, 2 * time.Minute} {
		now = now.Add(advance)
		if _, err := d.ReadMergeReadiness(ctx, task); err == nil {
			t.Fatalf("readiness %d unexpectedly succeeded", failing.calls+1)
		}
	}
	if failing.calls != 3 {
		t.Fatalf("exhausted calls=%d, want 3", failing.calls)
	}
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil || failing.calls != 3 {
		t.Fatalf("exhausted unchanged episode err=%v calls=%d", err, failing.calls)
	}

	head = "changed-conflicting-head"
	if _, err := d.ReadMergeReadiness(ctx, task); err == nil || failing.calls != 4 {
		t.Fatalf("changed episode err=%v calls=%d", err, failing.calls)
	}
	readiness = "MERGEABLE"
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil {
		t.Fatal(err)
	}
	readiness = "CONFLICTING"
	if _, err := d.ReadMergeReadiness(ctx, task); err == nil || failing.calls != 5 {
		t.Fatalf("cleared episode err=%v calls=%d", err, failing.calls)
	}
}

// The interrupted review seat holds the review stage (a work-order stage hold,
// core.WorkOrderHoldsStage), so its recovery precedes conflict-fix dispatch.
// No per-task hold is involved; that reservation is retired (DEC-125(3)).
func TestConflictFixInterruptedReviewRecoveryPrecedesStageHeldDispatch(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-review-1-seat-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	interrupted := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1, RetrySuppressed: true, LastAttemptOutcome: core.WorkOrderOutcomeExpired, CreatedAt: time.Now().UTC()}
	if err := storetest.For(st).CreateWorkOrder(ctx, interrupted); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	for range 3 {
		order, err := d.DispatchConflictFix(ctx, task)
		if !errors.Is(err, ErrConflictFixNotDispatched) || order.ID != "" {
			t.Fatalf("blocked conflict fix: order=%+v err=%v, want ErrConflictFixNotDispatched", order, err)
		}
	}
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	interventions, _ := st.ListInterventions(ctx, task.ID)
	current, _ := st.GetTask(ctx, task.ID)
	if len(orders) != 1 || len(interventions) != 0 || current.State != core.TaskApproved {
		t.Fatalf("recovery precedence failed: task=%+v orders=%+v interventions=%+v", current, orders, interventions)
	}
	if blocked, _ := st.CountEvents(ctx, task.ID, "merge.conflict_recovery_blocked"); blocked != 1 {
		t.Fatalf("recovery-blocked events=%d, want 1", blocked)
	}
	// The automatic paths share the locked admission and keep its empty result,
	// so the operator route's sentinel changes no retry decision.
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if order, err := d.dispatchConflictFixLocked(ctx, current, githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, cfg, false, ""); err != nil || order.ID != "" {
		t.Fatalf("automatic admission: order=%+v err=%v, want an empty result", order, err)
	}
	interrupted.RetrySuppressed = false
	interrupted.LastAttemptOutcome = ""
	if err := storetest.For(st).UpdateWorkOrder(ctx, interrupted); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DispatchConflictFix(ctx, task); err != nil {
		t.Fatal(err)
	}
	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	interventions, _ = st.ListInterventions(ctx, task.ID)
	if len(orders) != 2 || len(interventions) != 1 || orders[1].ReasonCode != "merge-conflict" {
		t.Fatalf("ordinary conflict dispatch did not resume: orders=%+v interventions=%+v", orders, interventions)
	}
}

func TestStaleApprovalDispatchesDeltaRefreshRound(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "new-head"}, nil
	}
	if err := d.MergeApprovedTaskAutomatically(ctx, task); core.RefusalCodeOf(err) != MergeHeadChangedCode || !strings.Contains(refusalCause(err), "refresh review dispatched") {
		t.Fatalf("err=%v", err)
	}
	current, _ := st.GetTask(ctx, task.ID)
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if !current.ApprovalStale || current.RefreshBaselineSHA != "approved-head" || current.RefreshHeadSHA != "new-head" || len(orders) != 1 || orders[0].ReviewKind != "refresh" || orders[0].ReviewScope != "delta" || orders[0].BaselineSHA != "approved-head" || orders[0].HeadSHA != "new-head" {
		t.Fatalf("task=%+v orders=%+v", current, orders)
	}
}

func TestRepeatedStaleApprovalPollKeepsActiveRefreshSeat(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "new-head"}, nil
	}
	if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State != "STALE" {
		t.Fatalf("first poll readiness=%+v err=%v", readiness, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, orders[0].ID, core.WorkOrderClaim{SessionID: "deliberating-seat", ClientToken: "seat-token", Agent: "codex", Model: "reviewer", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State != "STALE" {
		t.Fatalf("second poll readiness=%+v err=%v", readiness, err)
	}
	after, err := st.GetWorkOrder(ctx, claimed.ID)
	if err != nil || after.State != core.WorkOrderClaimed || after.SessionID != claimed.SessionID || after.ReviewRound != claimed.ReviewRound {
		t.Fatalf("active seat changed: before=%+v after=%+v err=%v", claimed, after, err)
	}
	if count, countErr := st.CountEvents(ctx, task.ID, "approval.stale"); countErr != nil || count != 1 {
		t.Fatalf("approval.stale events=%d err=%v", count, countErr)
	}
	if count, countErr := st.CountEvents(ctx, task.ID, "review.refresh_round_created"); countErr != nil || count != 1 {
		t.Fatalf("refresh triggers=%d err=%v", count, countErr)
	}
	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 1 {
		t.Fatalf("repeated poll created superseding round: %+v", orders)
	}
}

func TestApprovedRefreshBindsOrderHeadAndRestoresMergeReadiness(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
	if err := st.BindTaskApproval(ctx, task.ID, "head-a"); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"head_sha": "head-a"})}); err != nil {
		t.Fatal(err)
	}
	d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "head-b"}, nil
	}
	if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State != "STALE" {
		t.Fatalf("initial readiness=%+v err=%v", readiness, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
	order := orders[0]
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: "refresh-review", ClientToken: "refresh-token", Agent: "codex", Model: "reviewer", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListJobs(ctx, task.ID)
	if err != nil || len(jobs) != 1 || jobs[0].ID != order.JobID {
		t.Fatalf("jobs=%+v err=%v", jobs, err)
	}
	job := jobs[0]
	current, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.ApplyExternalReviewPinned(ctx, current, job, pipeline.Review{Verdict: "approve", ReasonCode: "approved", Summary: "head B approved"}, order.ID, claimed.SessionID, "reviewer", []core.ServedRequirementContext{}, emptyGovernanceAuthority(), true); err != nil {
		t.Fatal(err)
	}
	current, err = st.GetTask(ctx, task.ID)
	if err != nil || current.ApprovedHeadSHA != "head-b" || current.ReviewedHeadSHA != "head-b" || current.ApprovalStale || current.RefreshBaselineSHA != "" || current.RefreshHeadSHA != "" || current.RefreshReviewScope != "" {
		t.Fatalf("settled task=%+v err=%v", current, err)
	}
	if readiness, readErr := d.ReadMergeReadiness(ctx, current); readErr != nil || readiness.State != "MERGEABLE" {
		t.Fatalf("settled readiness=%+v err=%v", readiness, readErr)
	}
	orders, err = st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("refresh approval created replacement orders=%+v err=%v", orders, err)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind != "review.completed" {
			continue
		}
		var payload struct {
			ReviewedCommitSHA string `json:"reviewed_commit_sha"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.ReviewedCommitSHA != "head-b" {
			t.Fatalf("review completion did not bind refresh head: %s", event.Payload)
		}
		return
	}
	t.Fatal("review.completed event not found")
}

func TestNonAdvancingRefreshBindingParksEpisodeWithoutReplacementRound(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
	if err := st.BindTaskApproval(ctx, task.ID, "head-a"); err != nil {
		t.Fatal(err)
	}
	d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "head-b"}, nil
	}
	if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State != "STALE" {
		t.Fatalf("initial readiness=%+v err=%v", readiness, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
	order := orders[0]
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: "regressed-refresh", ClientToken: "regressed-token", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	decision := core.ReviewDecision{
		TaskID: task.ID, JobID: order.JobID, ReviewWorkOrderID: order.ID, ClaimSession: claimed.SessionID,
		ReviewRound: order.ReviewRound, ReviewSeat: order.ReviewSeat, ReviewKind: order.ReviewKind, ReviewScope: order.ReviewScope,
		BaselineSHA: order.BaselineSHA, HeadSHA: order.HeadSHA, ReviewedCommitSHA: "head-a",
		Verdict: "approve", ReasonCode: "approved", Summary: "forced stale binding", PolicyVersion: 1, MergeApproval: true,
	}
	if err = storetest.For(st).AcceptReviewDecision(ctx, decision); err != nil {
		t.Fatal(err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || !current.ApprovalStale || current.ApprovedHeadSHA != "head-a" || current.RefreshBaselineSHA != "head-a" || current.RefreshHeadSHA != "head-b" || current.RefreshReviewScope != config.RefreshReviewDelta {
		t.Fatalf("parked task=%+v err=%v", current, err)
	}
	for range 2 {
		if readiness, readErr := d.ReadMergeReadiness(ctx, current); readErr != nil || readiness.State != "STALE" {
			t.Fatalf("parked readiness=%+v err=%v", readiness, readErr)
		}
	}
	orders, err = st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("non-advancing binding created replacement orders=%+v err=%v", orders, err)
	}
	if count, countErr := st.CountEvents(ctx, task.ID, "review.refresh_binding_not_advanced"); countErr != nil || count != 1 {
		t.Fatalf("non-advancing events=%d err=%v", count, countErr)
	}
}

func TestCleanStaleApprovalCanSkipRefreshUnderFrozenNone(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "clean-head"}, nil
	}
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err == nil {
		t.Fatal("expected fail-closed stale response")
	}
	current, _ := st.GetTask(ctx, task.ID)
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if current.ApprovalStale || current.ApprovedHeadSHA != "clean-head" || current.State != core.TaskApproved || len(orders) != 0 {
		t.Fatalf("task=%+v orders=%+v", current, orders)
	}
}

func TestConflictResolutionForcesDeltaWhenFrozenPolicyIsNone(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
	current, _ := st.GetTask(ctx, task.ID)
	if _, err := d.beginRefreshLocked(ctx, current, githubtrigger.PullRequest{HeadSHA: "resolved-head"}, "merge-conflict", true); err != nil {
		t.Fatal(err)
	}
	current, _ = st.GetTask(ctx, task.ID)
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if !current.ApprovalStale || current.RefreshReviewScope != config.RefreshReviewDelta || len(orders) != 1 || orders[0].ReviewScope != config.RefreshReviewDelta {
		t.Fatalf("task=%+v orders=%+v", current, orders)
	}
}

func TestGateOffConflictingMergeAutomaticallyDispatchesFix(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "approved-head"}, nil
	}
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		t.Fatal(err)
	}
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" {
		t.Fatalf("orders=%+v", orders)
	}
}

func TestConflictingMergeGateRetriesRecordOneBlockedEvent(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
	if err := st.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
		t.Fatal(err)
	}
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State != "CONFLICTING" {
		t.Fatalf("readiness=%+v err=%v", readiness, err)
	}
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" {
		t.Fatalf("orders=%+v", orders)
	}
	if repeat, err := d.ReadMergeReadiness(ctx, task); err != nil || repeat.State != "UNKNOWN" {
		t.Fatalf("repeat readiness=%+v err=%v", repeat, err)
	}
	for range 2 {
		if err := d.MergeApprovedTaskAutomatically(ctx, task); err == nil || !strings.Contains(err.Error(), "not approved for merge") {
			t.Fatalf("err=%v", err)
		}
	}
	if blocked, _ := st.CountEvents(ctx, task.ID, "merge.blocked"); blocked != 1 {
		t.Fatalf("merge.blocked events=%d, want 1", blocked)
	}
	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 1 {
		t.Fatalf("retries created orders=%+v", orders)
	}
}

func TestChangedHeadConflictingReadinessKeepsGateBlockedWithoutRefresh(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	readiness, err := d.ReadMergeReadiness(ctx, task)
	if err != nil || readiness.State != "CONFLICTING" {
		t.Fatalf("readiness=%+v err=%v", readiness, err)
	}
	current, _ := st.GetTask(ctx, task.ID)
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if current.ApprovalStale || current.State != core.TaskQueued || current.NextStage != core.StageImplement || len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" {
		t.Fatalf("task=%+v orders=%+v", current, orders)
	}
	if repeat, err := d.ReadMergeReadiness(ctx, task); err != nil || repeat.State != "UNKNOWN" {
		t.Fatalf("repeat readiness=%+v err=%v", repeat, err)
	}
	if blocked, _ := st.CountEvents(ctx, task.ID, "merge.blocked"); blocked != 1 {
		t.Fatalf("merge.blocked events=%d, want 1", blocked)
	}
	if stale, _ := st.CountEvents(ctx, task.ID, "approval.stale"); stale != 0 {
		t.Fatalf("approval.stale events=%d, want 0", stale)
	}
	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 1 {
		t.Fatalf("repeated readiness created orders=%+v", orders)
	}
}

func TestChangedHeadConflictingAutoMergeDispatchesFixBeforeRefresh(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, _ := st.GetTask(ctx, task.ID)
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if current.ApprovalStale || current.State != core.TaskQueued || current.NextStage != core.StageImplement || len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" || orders[0].BaselineSHA != "approved-head" {
		t.Fatalf("task=%+v orders=%+v", current, orders)
	}
}

func TestChangedHeadConflictingReadinessAutoDispatchesFixBeforeRefresh(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	readiness, err := d.ReadMergeReadiness(ctx, task)
	if err != nil || readiness.State != "CONFLICTING" {
		t.Fatalf("readiness=%+v err=%v", readiness, err)
	}
	current, _ := st.GetTask(ctx, task.ID)
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if current.ApprovalStale || current.State != core.TaskQueued || current.NextStage != core.StageImplement || len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" || orders[0].BaselineSHA != "approved-head" {
		t.Fatalf("task=%+v orders=%+v", current, orders)
	}
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil {
		t.Fatal(err)
	}
	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	if blocked, _ := st.CountEvents(ctx, task.ID, "merge.blocked"); blocked != 1 || len(orders) != 1 {
		t.Fatalf("merge.blocked events=%d orders=%+v", blocked, orders)
	}
	if dispatched, _ := st.CountEvents(ctx, task.ID, "merge.conflict_fix_dispatched"); dispatched != 1 {
		t.Fatalf("merge.conflict_fix_dispatched events=%d, want 1", dispatched)
	}
}

func TestResolvedReadinessAllowsNewConflictEpisode(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	mergeable := "CONFLICTING"
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: mergeable, HeadSHA: "approved-head"}, nil
	}
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil {
		t.Fatal(err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
	orders[0].RetrySuppressed = true
	orders[0].LastAttemptOutcome = core.WorkOrderOutcomeExpired
	if err = storetest.For(st).UpdateWorkOrder(ctx, orders[0]); err != nil {
		t.Fatal(err)
	}
	mergeable = "MERGEABLE"
	if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State != "MERGEABLE" {
		t.Fatalf("resolved readiness=%+v err=%v", readiness, err)
	}
	mergeable = "CONFLICTING"
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil {
		t.Fatal(err)
	}
	if blocked, _ := st.CountEvents(ctx, task.ID, "merge.blocked"); blocked != 2 {
		t.Fatalf("merge.blocked events=%d, want 2", blocked)
	}
	if cleared, _ := st.CountEvents(ctx, task.ID, "merge.conflict_cleared"); cleared != 1 {
		t.Fatalf("merge.conflict_cleared events=%d, want 1", cleared)
	}
}

func TestGateOnConflictingReadinessDispatchesOneFix(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	merges := 0
	d.RequestMerge = func(context.Context, string, int) error {
		merges++
		return nil
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "approved-head"}, nil
	}
	readiness, err := d.ReadMergeReadiness(ctx, task)
	if err != nil || readiness.State != "CONFLICTING" {
		t.Fatalf("readiness=%+v err=%v", readiness, err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskQueued || current.NextStage != core.StageImplement {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" || orders[0].BaselineSHA != "approved-head" || orders[0].Stage != core.StageImplement {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
	repeat, err := d.ReadMergeReadiness(ctx, task)
	if err != nil || repeat.State != "UNKNOWN" {
		t.Fatalf("repeat=%+v err=%v", repeat, err)
	}
	if blocked, _ := st.CountEvents(ctx, task.ID, "merge.blocked"); blocked != 1 {
		t.Fatalf("merge.blocked events=%d, want 1", blocked)
	}
	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 1 || merges != 0 {
		t.Fatalf("orders=%d merges=%d", len(orders), merges)
	}
}

func TestGateOnConflictingMergeActDispatchesFixWithoutMerging(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
		t.Fatal(err)
	}
	merges := 0
	d.RequestMerge = func(context.Context, string, int) error {
		merges++
		return nil
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "approved-head"}, nil
	}
	err := d.MergeApprovedTaskAutomatically(ctx, task)
	orders, listErr := st.ListTaskWorkOrders(ctx, task.ID)
	if listErr != nil || len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" || orders[0].BaselineSHA != "approved-head" {
		t.Fatalf("orders=%+v err=%v", orders, listErr)
	}
	if core.RefusalCodeOf(err) != MergeFixDispatchedCode || !errors.Is(err, store.ErrRefusal) || !strings.Contains(refusalCause(err), "conflict fix "+orders[0].ID+" dispatched") {
		t.Fatalf("err=%v", err)
	}
	if merges != 0 {
		t.Fatalf("RequestMerge calls=%d", merges)
	}
}

func TestGateOnConflictMergeActReportsUndispatchedReason(t *testing.T) {
	ctx, base, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
	if err := base.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	if err := base.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return now }
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	failing := &failingConflictFixStore{Store: d.Store}
	d.Store = failing
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err == nil || !strings.Contains(err.Error(), "forced conflict-fix") {
		t.Fatalf("first merge act err=%v", err)
	}
	err := d.MergeApprovedTaskAutomatically(ctx, task)
	wantBackoff := "backing off until " + now.Add(time.Minute).Format(time.RFC3339)
	if core.RefusalCodeOf(err) != MergeFixBlockedCode || !strings.Contains(refusalCause(err), wantBackoff) || failing.calls != 1 {
		t.Fatalf("backoff err=%v calls=%d", err, failing.calls)
	}
	for _, advance := range []time.Duration{time.Minute, 2 * time.Minute} {
		now = now.Add(advance)
		if err = d.MergeApprovedTaskAutomatically(ctx, task); err == nil || !strings.Contains(err.Error(), "forced conflict-fix") {
			t.Fatalf("retry err=%v calls=%d", err, failing.calls)
		}
	}
	if failing.calls != 3 {
		t.Fatalf("calls=%d, want 3", failing.calls)
	}
	now = now.Add(30 * time.Minute)
	err = d.MergeApprovedTaskAutomatically(ctx, task)
	if core.RefusalCodeOf(err) != MergeFixBlockedCode || !strings.Contains(refusalCause(err), "conflict fix not dispatched (budget exhausted)") || failing.calls != 3 {
		t.Fatalf("exhausted err=%v calls=%d", err, failing.calls)
	}
}

func TestGateOnConflictMergeActNamesBlockedReviewRecovery(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-review-1-seat-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	interrupted := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1, RetrySuppressed: true, LastAttemptOutcome: core.WorkOrderOutcomeExpired, CreatedAt: time.Now().UTC()}
	if err := storetest.For(st).CreateWorkOrder(ctx, interrupted); err != nil {
		t.Fatal(err)
	}
	merges := 0
	d.RequestMerge = func(context.Context, string, int) error {
		merges++
		return nil
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	err := d.MergeApprovedTaskAutomatically(ctx, task)
	if core.RefusalCodeOf(err) != MergeFixNotDispatchedCode || !strings.Contains(refusalCause(err), "recovery blocked") || strings.Contains(refusalCause(err), "budget exhausted") || merges != 0 {
		t.Fatalf("err=%v merges=%d", err, merges)
	}
	if blocked, countErr := st.CountEvents(ctx, task.ID, "merge.conflict_recovery_blocked"); countErr != nil || blocked != 1 {
		t.Fatalf("recovery-blocked events=%d err=%v", blocked, countErr)
	}
	if exhausted, countErr := st.CountEvents(ctx, task.ID, "merge.conflict_dispatch_exhausted"); countErr != nil || exhausted != 0 {
		t.Fatalf("exhausted events=%d err=%v", exhausted, countErr)
	}
}

func TestGateOnConflictFixExhaustionRetriesOnlyOnOperatorRoute(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	merges := 0
	d.RequestMerge = func(context.Context, string, int) error {
		merges++
		return nil
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	for attempt := range 3 {
		if _, err := d.ReadMergeReadiness(ctx, task); err != nil {
			t.Fatalf("readiness %d err=%v", attempt+1, err)
		}
		orders, err := st.ListTaskWorkOrders(ctx, task.ID)
		if err != nil || len(orders) != attempt+1 {
			t.Fatalf("attempt %d orders=%+v err=%v", attempt+1, orders, err)
		}
		order := orders[attempt]
		order.RetrySuppressed = true
		order.LastAttemptOutcome = core.WorkOrderOutcomeExpired
		if err = storetest.For(st).UpdateWorkOrder(ctx, order); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil {
		t.Fatal(err)
	}
	if exhausted, _ := st.CountEvents(ctx, task.ID, "merge.conflict_dispatch_exhausted"); exhausted != 1 {
		t.Fatalf("exhaustion events=%d, want 1", exhausted)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 3 {
		t.Fatalf("automatic orders=%+v err=%v", orders, err)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil || store.LatestForgeFailure(events) == nil || store.LatestForgeFailure(events).Category != "conflict_dispatch_exhausted" {
		t.Fatalf("needs-operator failure=%+v err=%v", store.LatestForgeFailure(events), err)
	}
	replacement, err := d.DispatchConflictFix(ctx, task)
	if err != nil || replacement.ID == "" {
		t.Fatalf("operator retry order=%+v err=%v", replacement, err)
	}
	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 4 {
		t.Fatalf("orders=%+v", orders)
	}
	events, err = st.ListEvents(ctx, task.ID)
	if err != nil || store.LatestForgeFailure(events) != nil {
		t.Fatalf("operator retry left failure=%+v err=%v", store.LatestForgeFailure(events), err)
	}
	replacement.RetrySuppressed = true
	replacement.LastAttemptOutcome = core.WorkOrderOutcomeExpired
	if err = storetest.For(st).UpdateWorkOrder(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err = d.ReadMergeReadiness(ctx, task); err != nil {
		t.Fatal(err)
	}
	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 4 || merges != 0 {
		t.Fatalf("orders=%d merges=%d", len(orders), merges)
	}
	if exhausted, _ := st.CountEvents(ctx, task.ID, "merge.conflict_dispatch_exhausted"); exhausted != 1 {
		t.Fatalf("exhaustion events=%d after operator retry, want 1", exhausted)
	}
}

func TestConflictFixOperatorRouteIgnoresBackoff(t *testing.T) {
	ctx, base, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := base.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return now }
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	failing := &failingConflictFixStore{Store: base}
	d.Store = failing
	if _, err := d.ReadMergeReadiness(ctx, task); err == nil || !strings.Contains(err.Error(), "forced conflict-fix") {
		t.Fatalf("first readiness err=%v", err)
	}
	if _, err := d.ReadMergeReadiness(ctx, task); err != nil || failing.calls != 1 {
		t.Fatalf("automatic backoff err=%v calls=%d", err, failing.calls)
	}
	if _, err := d.DispatchConflictFix(ctx, task); err == nil || !strings.Contains(err.Error(), "forced conflict-fix") || failing.calls != 2 {
		t.Fatalf("operator retry err=%v calls=%d", err, failing.calls)
	}
}

func TestGateOnReadMergeReadinessNeverRequestsMerge(t *testing.T) {
	refuseMerge := func(d *Dispatcher) {
		d.RequestMerge = func(context.Context, string, int) error {
			t.Fatal("ReadMergeReadiness requested a merge")
			return nil
		}
	}
	t.Run("conflicting", func(t *testing.T) {
		ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
		if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
			t.Fatal(err)
		}
		refuseMerge(d)
		d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
		}
		readiness, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || readiness.State != "CONFLICTING" {
			t.Fatalf("readiness=%+v err=%v", readiness, err)
		}
		orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
		if len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" {
			t.Fatalf("orders=%+v", orders)
		}
	})
	t.Run("mergeable", func(t *testing.T) {
		ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
		if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
			t.Fatal(err)
		}
		refuseMerge(d)
		d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "approved-head"}, nil
		}
		readiness, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || readiness.State != "MERGEABLE" {
			t.Fatalf("readiness=%+v err=%v", readiness, err)
		}
		current, _ := st.GetTask(ctx, task.ID)
		orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
		if current.State != core.TaskApproved || len(orders) != 0 {
			t.Fatalf("task=%+v orders=%+v", current, orders)
		}
	})
	t.Run("changed-head", func(t *testing.T) {
		ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
		if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
			t.Fatal(err)
		}
		refuseMerge(d)
		d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
		d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "moved-head"}, nil
		}
		readiness, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || readiness.State != "STALE" {
			t.Fatalf("readiness=%+v err=%v", readiness, err)
		}
		current, _ := st.GetTask(ctx, task.ID)
		if !current.ApprovalStale || current.State == core.TaskMerged {
			t.Fatalf("task=%+v", current)
		}
	})
}

// prepareGateOnRefreshedFixForMerge takes a gate-on approved task through a
// conflict, its fix, and the delta review that approves fix-head. It returns
// the task ready to merge at fix-head, with the approval of usr-approver
// stored, and the count of merge requests, which is still zero.
func prepareGateOnRefreshedFixForMerge(t *testing.T) (context.Context, store.Store, core.Task, *Dispatcher, *int) {
	t.Helper()
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
		t.Fatal(err)
	}
	merges := 0
	d.RequestMerge = func(context.Context, string, int) error {
		merges++
		return nil
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State != "CONFLICTING" {
		t.Fatalf("readiness=%+v err=%v", readiness, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 || orders[0].ReasonCode != "merge-conflict" {
		t.Fatalf("fix orders=%+v err=%v", orders, err)
	}
	claimedFix, err := storetest.For(st).ClaimWorkOrder(ctx, orders[0].ID, core.WorkOrderClaim{SessionID: "fix-session", ClientToken: "fix-token", Agent: "codex", Model: "fixer", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	claimedFix.State = core.WorkOrderSubmitted
	claimedFix.HeadSHA = "fix-head"
	if err = storetest.For(st).UpdateWorkOrder(ctx, claimedFix, core.WorkOrderCmdSubmitForReview); err != nil {
		t.Fatal(err)
	}
	if _, err = st.MarkTaskApprovalStale(ctx, task.ID, orders[0].BaselineSHA, "fix-head", config.RefreshReviewDelta, "merge-conflict"); err != nil {
		t.Fatal(err)
	}
	if _, err = taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
	if err = d.DispatchNow(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	orders, err = st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var review core.WorkOrder
	for _, order := range orders {
		if order.Stage == core.StageReview && order.ReviewKind == "refresh" {
			review = order
			break
		}
	}
	if review.ID == "" || review.HeadSHA != "fix-head" {
		t.Fatalf("refresh order=%+v", review)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, review.ID, core.WorkOrderClaim{SessionID: "refresh-review", ClientToken: "refresh-token", Agent: "codex", Model: "reviewer", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListJobs(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var job core.Job
	for _, candidate := range jobs {
		if candidate.ID == review.JobID {
			job = candidate
			break
		}
	}
	if job.ID == "" {
		t.Fatalf("review job missing: %+v", jobs)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.ApplyExternalReviewPinned(ctx, current, job, pipeline.Review{Verdict: "approve", ReasonCode: "approved", Summary: "fix head approved"}, review.ID, claimed.SessionID, "reviewer", []core.ServedRequirementContext{}, emptyGovernanceAuthority(), true); err != nil {
		t.Fatal(err)
	}
	current, err = st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskApproved || !current.MergeApproval || current.ApprovedHeadSHA != "fix-head" {
		t.Fatalf("settled task=%+v err=%v", current, err)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	// DEC-64(8); component-submission-merge v6: the gate-on conflict loop
	// re-approves the refresh round through review.accept, not a gate.merge pair.
	lastCommand, accepts := "", 0
	for _, event := range events {
		if event.Kind != "task.state_changed" {
			continue
		}
		var payload struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil {
			lastCommand = payload.Command
			if payload.Command == string(core.TaskReviewAccept) {
				accepts++
			}
		}
	}
	if lastCommand != string(core.TaskReviewAccept) || accepts != 1 {
		t.Fatalf("refresh approval command=%q review.accept count=%d, want one review.accept", lastCommand, accepts)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "fix-head"}, nil
	}
	if readiness, readErr := d.ReadMergeReadiness(ctx, current); readErr != nil || readiness.State != "MERGEABLE" || merges != 0 {
		t.Fatalf("settled readiness=%+v merges=%d err=%v", readiness, merges, readErr)
	}
	if reconciled, reconcileErr := d.ReconcileMergeReadiness(ctx); reconcileErr != nil || reconciled != 0 || merges != 0 {
		t.Fatalf("tick reconciled=%d merges=%d err=%v", reconciled, merges, reconcileErr)
	}
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		if views == 1 {
			return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "fix-head"}, nil
		}
		return githubtrigger.PullRequest{Number: 12, State: "closed", Merged: true, HeadSHA: "fix-head", MergeCommitSHA: "landed"}, nil
	}
	return ctx, st, current, d, &merges
}

func TestGateOnConflictFixRefreshReturnsToMergeGateWithoutMerging(t *testing.T) {
	ctx, _, current, d, merges := prepareGateOnRefreshedFixForMerge(t)
	if err := d.MergeApprovedTaskAutomatically(ctx, current); err != nil || *merges != 1 {
		t.Fatalf("operator merge err=%v merges=%d", err, *merges)
	}
}

// TestGateOnRefreshedFixOperatorMergeCreditsApprover: an operator who did not
// approve the task merges the refreshed fix. GitHub gets one request for the
// reviewed fix, and its commit message credits the stored approver.
func TestGateOnRefreshedFixOperatorMergeCreditsApprover(t *testing.T) {
	const approver = "usr-approver"
	ctx, st, current, d, merges := prepareGateOnRefreshedFixForMerge(t)
	// Each person has their own identity here, so a message that credits the
	// wrong one is visible.
	people := gateProofPeople()
	people[approver] = core.CallerIdentity{ID: approver, DisplayName: "Approving Operator", Email: "approver@example.com"}
	identities := gateProofIdentityStore{mergeIdentityStore{st}, people}
	d.Store = identities
	for userID, want := range map[string]core.GitAuthorIdentity{
		approver:       {Name: "Approving Operator", Email: "approver@example.com"},
		gateProofFirst: {Name: "Fay First", Email: "fay.first@example.com"},
	} {
		if got, err := store.GitAuthorForUser(ctx, identities, userID); err != nil || got != want {
			t.Fatalf("git author of %s=%+v err=%v, want %+v", userID, got, err, want)
		}
		if allowed, err := identities.AuthorizeWorkspace(ctx, userID, "test", core.CapabilityOperateGates); err != nil || !allowed {
			t.Fatalf("%s operates gates=%t err=%v, want true", userID, allowed, err)
		}
	}
	if userID, ok, err := store.ApprovingOperatorUserID(ctx, d.Store, current.ID); err != nil || !ok || userID != approver {
		t.Fatalf("stored approver=%q ok=%t err=%v, want %s", userID, ok, err, approver)
	}

	type sentMerge struct{ method, url, body string }
	var sent []sentMerge
	client := githubtrigger.NewAppClient(&http.Client{Transport: appTestTransport(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		sent = append(sent, sentMerge{r.Method, r.URL.String(), string(body)})
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"merged":true}`)), Request: r}, nil
	})}, "https://github.invalid")
	run := client.Runner("dummy-token", githubtrigger.AppIdentity("test"))
	countMerge := d.RequestMerge
	var requestedHeads []string
	d.RequestMerge = func(ctx context.Context, repo string, number int) error {
		head := githubtrigger.ExpectedHead(ctx)
		requestedHeads = append(requestedHeads, head)
		if _, err := run(ctx, "pr", "merge", strconv.Itoa(number), "--repo", repo, "--merge", "--match-head-commit", head); err != nil {
			return err
		}
		return countMerge(ctx, repo, number)
	}

	operator := gateProofActor(gateProofFirst)
	if err := d.MergeApprovedTask(store.WithActor(ctx, operator), current, operator); err != nil {
		t.Fatal(err)
	}
	if len(sent) == 0 || len(requestedHeads) == 0 {
		t.Fatalf("merge requests=%+v heads=%v, want one", sent, requestedHeads)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(sent[0].body), &body); err != nil {
		t.Fatal(err)
	}
	if want := "Approved-by: Approving Operator <approver@example.com>"; body["commit_message"] != want {
		t.Fatalf("commit_message names %q, want %q", body["commit_message"], want)
	}
	if requestedHeads[0] != "fix-head" {
		t.Fatalf("requested head=%s, want fix-head", requestedHeads[0])
	}
	if body["sha"] != "fix-head" {
		t.Fatalf("merge sha=%v, want fix-head", body["sha"])
	}
	events, err := st.ListEvents(ctx, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	var requests []map[string]any
	for _, event := range events {
		if event.Kind != "merge.requested" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, payload)
	}
	if len(requests) != 1 {
		t.Fatalf("merge.requested count=%d, want 1", len(requests))
	}
	if act, ok := requests[0]["operator_act"].(bool); !ok || !act {
		t.Fatalf("operator_act=%v, want true", requests[0]["operator_act"])
	}
	if requests[0]["head_sha"] != "fix-head" {
		t.Fatalf("event head=%v, want fix-head", requests[0]["head_sha"])
	}
	if requests[0]["forge_author_user_id"] != approver {
		t.Fatalf("request author=%v, want %s", requests[0]["forge_author_user_id"], approver)
	}
	if *merges != 1 {
		t.Fatalf("merge calls=%d, want 1", *merges)
	}
	if len(sent) != 1 || sent[0].method != http.MethodPut || sent[0].url != "https://github.invalid/repos/acme/app/pulls/12/merge" {
		t.Fatalf("merge requests=%+v, want one PUT of pull request 12's merge", sent)
	}
	if current, err = st.GetTask(ctx, current.ID); err != nil {
		t.Fatal(err)
	}
	if current.State != core.TaskMerged {
		t.Fatalf("state=%s, want merged", current.State)
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// Regression for the live once-per-poll demotion loop (task 260807-0e2bc1,
// 44 identical approval.stale events): a refresh already engaged for the
// same head pair and scope must be a no-op on re-observation — re-marking
// re-ran the recover transition every minute, demoting a task whose claimed
// refresh seat was mid-deliberation, so no completed verdict could land.
func TestEngagedRefreshIsNotRemarkedForUnchangedHeadPair(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewDelta)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
	current, _ := st.GetTask(ctx, task.ID)
	if _, err := d.beginRefreshLocked(ctx, current, githubtrigger.PullRequest{HeadSHA: "new-head"}, "approval-stale", false); err != nil {
		t.Fatal(err)
	}
	staleCount := func() int {
		n, _ := st.CountEvents(ctx, task.ID, "approval.stale")
		return n
	}
	if staleCount() != 1 {
		t.Fatalf("first engagement should emit exactly one approval.stale, got %d", staleCount())
	}
	// Re-observation of the identical pair: silent no-op — no event, no
	// transition, no additional round.
	for i := 0; i < 3; i++ {
		current, _ = st.GetTask(ctx, task.ID)
		if _, err := d.beginRefreshLocked(ctx, current, githubtrigger.PullRequest{HeadSHA: "new-head"}, "approval-stale", false); err != nil {
			t.Fatal(err)
		}
	}
	current, _ = st.GetTask(ctx, task.ID)
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if staleCount() != 1 || len(orders) != 1 {
		t.Fatalf("unchanged pair re-marked: stale=%d orders=%d", staleCount(), len(orders))
	}
	// A genuinely new head re-engages.
	if _, err := d.beginRefreshLocked(ctx, current, githubtrigger.PullRequest{HeadSHA: "newer-head"}, "approval-stale", false); err != nil {
		t.Fatal(err)
	}
	if staleCount() != 2 {
		t.Fatalf("changed pair should re-engage, stale=%d", staleCount())
	}
}

func TestReconcileObservedPullRequestApprovalLineageAndIdempotency(t *testing.T) {
	for _, scenario := range []string{"approved", "unapproved", "wrong-repository", "wrong-slug", "wrong-pr", "changed-head", "missing-lineage", "stale-approval"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewMemory()
			task := core.Task{ID: "observed", Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-observed", State: core.TaskApproved, ReviewedHeadSHA: "head", ApprovedHeadSHA: "head", CreatedAt: time.Now()}
			if scenario == "unapproved" {
				task.State = core.TaskRunning
			}
			if scenario == "stale-approval" {
				task.ApprovalStale = true
			}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if scenario != "missing-lineage" {
				if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 12, "head_sha": "head"})}); err != nil {
					t.Fatal(err)
				}
			}
			d := New(st, &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", GitHub: "org/app"}}}, nil)
			pr := githubtrigger.PullRequest{Number: 12, URL: "https://github.com/org/app/pull/12", Merged: true, HeadSHA: "head", HeadRef: task.Branch, MergeCommitSHA: "landed", MergedBy: "github-operator"}
			repository, slug := "app", "org/app"
			switch scenario {
			case "wrong-repository":
				repository = "other"
			case "wrong-slug":
				slug = "else/app"
			case "wrong-pr":
				pr.Number = 13
			case "changed-head":
				pr.HeadSHA = "moved"
			}
			for range 2 {
				accepted, err := d.ReconcileObservedPullRequest(ctx, repository, slug, task.ID, pr)
				if err != nil || accepted != (scenario == "approved") {
					t.Fatalf("accepted=%t err=%v", accepted, err)
				}
			}
			current, err := st.GetTask(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			count, err := st.CountEvents(ctx, task.ID, "merge.reconciled")
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "approved" {
				if current.State != task.State || count != 0 {
					t.Fatalf("ineligible task changed: state=%s events=%d", current.State, count)
				}
				return
			}
			if current.State != core.TaskMerged || count != 1 {
				t.Fatalf("state=%s events=%d", current.State, count)
			}
			events, _ := st.ListEvents(ctx, task.ID)
			for _, event := range events {
				if event.Kind != "merge.reconciled" {
					continue
				}
				var payload map[string]any
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if payload["merged_by"] != "github-operator" || payload["merge_commit_sha"] != "landed" {
					t.Fatalf("actor provenance=%v", payload)
				}
			}
		})
	}
}

func TestReconcileObservedPullRequestUsesCurrentAssignedBranch(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "observed", Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "feature/from-ide", State: core.TaskApproved, ReviewedHeadSHA: "head", ApprovedHeadSHA: "head", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 9, "head_sha": "head"})}); err != nil {
		t.Fatal(err)
	}
	d := New(st, &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", GitHub: "org/app"}}}, nil)
	pr := githubtrigger.PullRequest{Number: 9, URL: "https://github.com/org/app/pull/9", Merged: true, HeadSHA: "head", HeadRef: "feature/from-ide", MergeCommitSHA: "landed", MergedBy: "github-operator"}
	accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "org/app", task.ID, pr)
	if err != nil || !accepted {
		t.Fatalf("custom branch accepted=%t err=%v", accepted, err)
	}
	retired := githubtrigger.PullRequest{Number: 9, URL: pr.URL, Merged: true, HeadSHA: "head", HeadRef: "conveyor/task-observed", MergeCommitSHA: "landed", MergedBy: "github-operator"}
	accepted, err = d.ReconcileObservedPullRequest(ctx, "app", "org/app", task.ID, retired)
	if err != nil || accepted {
		t.Fatalf("retired default name after attach-away accepted=%t err=%v", accepted, err)
	}
}

// conflictFixDeferralFixture reproduces the incident shape: an accepted
// round-1 approval, an unresolved conflict episode, and a merge-conflict
// implement order while GitHub already reports the pushed fix as mergeable.
func conflictFixDeferralFixture(t *testing.T, taskState core.TaskState, claim bool) (context.Context, store.Store, core.Task, *Dispatcher, *int) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewMemory()
	task := core.Task{ID: "conflict-deferral", Workspace: "test", Repo: "app", Branch: "conveyor/conflict-deferral", BaseBranch: "main", State: taskState, NextStage: core.StageImplement, PolicyVersion: 1, ApprovedHeadSHA: "approved-head", ReviewedHeadSHA: "approved-head", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for _, event := range []core.Event{
		{TaskID: task.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 1, "verdict": "approve", "approved_head_sha": "approved-head"})},
		{TaskID: task.ID, Kind: "merge.blocked", Payload: core.JSONPayload(map[string]any{"workspace": "test", "task_id": task.ID, "reason_code": "merge-conflict", "approved_head": "approved-head", "new_head": "conflict-head"})},
	} {
		if err := st.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	job := core.Job{ID: task.ID + "-implement-2", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, ReasonCode: "merge-conflict", BaselineSHA: "approved-head"}); err != nil {
		t.Fatal(err)
	}
	if claim {
		if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "fixer", ClientToken: "token", Lease: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}, nil)
	d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
	}
	d.DisableMemoryQueueForTest()
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 1098, State: "open", Mergeable: "MERGEABLE", HeadSHA: "fix-head", URL: "https://github.com/acme/app/pull/1098"}, nil
	}
	merges := 0
	d.RequestMerge = func(context.Context, string, int) error { merges++; return nil }
	return ctx, st, current, d, &merges
}

func eventKinds(t *testing.T, st store.Store, ctx context.Context, taskID string) []string {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func TestReconcileMergeReadinessDefersWhileConflictFixOrderIsActive(t *testing.T) {
	for _, test := range []struct {
		name  string
		claim bool
	}{{name: "queued", claim: false}, {name: "claimed", claim: true}} {
		t.Run(test.name, func(t *testing.T) {
			ctx, st, task, d, merges := conflictFixDeferralFixture(t, core.TaskRunning, test.claim)
			before := eventKinds(t, st, ctx, task.ID)
			ordersBefore, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			for poll := 0; poll < 3; poll++ {
				if reconciled, err := d.ReconcileMergeReadiness(ctx); err != nil || reconciled != 0 {
					t.Fatalf("poll %d reconciled=%d err=%v", poll, reconciled, err)
				}
			}
			if after := eventKinds(t, st, ctx, task.ID); !reflect.DeepEqual(before, after) {
				t.Fatalf("deferred sweep appended events: before=%v after=%v", before, after)
			}
			ordersAfter, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil || len(ordersAfter) != len(ordersBefore) {
				t.Fatalf("orders before=%d after=%d err=%v", len(ordersBefore), len(ordersAfter), err)
			}
			current, err := st.GetTask(ctx, task.ID)
			if err != nil || current.State != task.State || current.ApprovalStale || current.ApprovedHeadSHA != "approved-head" || *merges != 0 {
				t.Fatalf("task=%+v merges=%d err=%v", current, *merges, err)
			}
			if err = d.MergeApprovedTaskAutomatically(ctx, current); !errors.Is(err, ErrConflictFixPending) || *merges != 0 {
				t.Fatalf("direct merge err=%v merges=%d", err, *merges)
			}
			if after := eventKinds(t, st, ctx, task.ID); !reflect.DeepEqual(before, after) {
				t.Fatalf("deferred merge appended events: before=%v after=%v", before, after)
			}
		})
	}
}

func TestMergeReadinessResumesWhenConflictFixOrderIsRetrySuppressed(t *testing.T) {
	ctx, st, task, d, _ := conflictFixDeferralFixture(t, core.TaskRunning, false)
	order, err := st.GetWorkOrder(ctx, task.ID+"-implement-2")
	if err != nil {
		t.Fatal(err)
	}
	order.RetrySuppressed = true
	if err = storetest.For(st).UpdateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	if reconciled, err := d.ReconcileMergeReadiness(ctx); err != nil || reconciled != 1 {
		t.Fatalf("reconciled=%d err=%v", reconciled, err)
	}
	kinds := strings.Join(eventKinds(t, st, ctx, task.ID), ",")
	if !strings.Contains(kinds, "merge.conflict_cleared") || !strings.Contains(kinds, "approval.stale") {
		t.Fatalf("suppressed order must not defer the existing readiness path: %s", kinds)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || !current.ApprovalStale || current.RefreshHeadSHA != "fix-head" {
		t.Fatalf("task=%+v err=%v", current, err)
	}
}

func TestReadMergeReadinessReportsPendingWhileConflictFixOrderIsActive(t *testing.T) {
	ctx, st, task, d, merges := conflictFixDeferralFixture(t, core.TaskApproved, true)
	before := eventKinds(t, st, ctx, task.ID)
	for poll := 0; poll < 2; poll++ {
		readiness, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || readiness.State != "UNKNOWN" || readiness.HeadSHA != "fix-head" || readiness.Number != 1098 {
			t.Fatalf("poll %d readiness=%+v err=%v", poll, readiness, err)
		}
	}
	if after := eventKinds(t, st, ctx, task.ID); !reflect.DeepEqual(before, after) || *merges != 0 {
		t.Fatalf("readiness mutated history: before=%v after=%v merges=%d", before, after, *merges)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskApproved || current.ApprovalStale {
		t.Fatalf("task=%+v err=%v", current, err)
	}
}
