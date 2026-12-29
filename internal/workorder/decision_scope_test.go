package workorder

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// scopeFileDiff is one modified file with enough lines to pass the inline
// limit when large is true.
func scopeFileDiff(path string, large bool) string {
	lines := 1
	if large {
		lines = 2000
	}
	return fmt.Sprintf("diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1,%d @@\n-old\n%s", path, lines, strings.Repeat("+a line of new text\n", lines))
}

func confirmScopeDecision(t *testing.T, ctx context.Context, st store.Store, change func(*core.Decision)) string {
	t.Helper()
	decision := core.Decision{Statement: "Scope rule.", Context: "Fixture.", AlternativesRejected: "None.", Summary: "Scope summary.", Origin: core.DecisionOriginOperator}
	change(&decision)
	stored, err := st.ProposeDecision(ctx, decision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ConfirmDecision(ctx, stored.ID); err != nil {
		t.Fatal(err)
	}
	return stored.ID
}

func governPaths(repository string, paths ...string) func(*core.Decision) {
	return func(d *core.Decision) { d.Governs = []core.GovernedScope{{Repository: repository, Paths: paths}} }
}

func scopeIDs(scope *core.DecisionScope) []string {
	ids := []string{}
	if scope != nil {
		for _, match := range scope.Matches {
			ids = append(ids, match.ID)
		}
	}
	return ids
}

func requireScope(t *testing.T, scope *core.DecisionScope, complete bool, want ...string) {
	t.Helper()
	if scope == nil || scope.Complete != complete || (scope.IncompleteReason == "") != complete || !reflect.DeepEqual(scopeIDs(scope), append([]string{}, want...)) {
		t.Fatalf("scope=%+v, want complete=%t decisions=%v", scope, complete, want)
	}
}

// A later round reviews only the newest commit, and the decisions of the files
// that an earlier commit changed still apply.
func TestDecisionScopeCoversTheWholeChange(t *testing.T) {
	f := newDeltaFixture(t, config.LaterRoundReviewDelta)
	f.citable = true
	first := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "first/**"))
	second := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "second/**"))
	confirmScopeDecision(t, f.ctx, f.st, governPaths("other", "**"))
	diffs := map[string]string{
		deltaBase + "..." + deltaJudged: scopeFileDiff("first/a.go", true),
		deltaBase + "..." + deltaHead:   scopeFileDiff("first/a.go", true) + scopeFileDiff("second/b.go", false),
		deltaJudged + "..." + deltaHead: scopeFileDiff("second/b.go", false),
	}
	f.service.ReviewDiffBetween = func(_ context.Context, repo, baseline, head string) (string, error) {
		pair := baseline + "..." + head
		f.diffs = append(f.diffs, pair)
		if diff, ok := diffs[pair]; ok && repo == "acme/app" {
			return diff, nil
		}
		return "", fmt.Errorf("compared %s in %s", pair, repo)
	}
	read := func(id string) (Context, []string) {
		t.Helper()
		f.diffs = nil
		result, err := f.service.GetVisible(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return result, f.diffs
	}

	// No comparison exists before the first submission, and the task names no path.
	result, reads := read(f.implement)
	requireScope(t, result.Task.Context.DecisionScope, true)
	if len(reads) != 0 {
		t.Fatalf("an unsubmitted task read %v", reads)
	}

	f.mustSubmit(t)
	early := f.round(t, 1)[0].ID
	// The change is over the inline limit, and the review's own read serves both.
	result, reads = read(early)
	requireScope(t, result.Task.Context.DecisionScope, true, first)
	if want := []string{deltaBase + "..." + deltaJudged}; !reflect.DeepEqual(reads, want) || result.Outbound().Diff != "" {
		t.Fatalf("reads=%v, want %v once", reads, want)
	}

	f.bounce(t, 1)
	result, _ = read(f.implement)
	requireScope(t, result.Task.Context.DecisionScope, true, first)

	f.head = deltaHead
	f.mustSubmit(t)
	result, reads = read(f.round(t, 2)[0].ID)
	if result.Diff != diffs[deltaJudged+"..."+deltaHead] || result.ChangeSummary.FileCount != 1 {
		t.Fatalf("the later round's own diff changed: %+v", result.ChangeSummary)
	}
	requireScope(t, result.Task.Context.DecisionScope, true, first, second)
	if want := []string{deltaJudged + "..." + deltaHead, deltaBase + "..." + deltaHead}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("reads=%v, want %v", reads, want)
	}

	// The earlier round keeps its own commit after the newer submission.
	result, _ = read(early)
	requireScope(t, result.Task.Context.DecisionScope, true, first)
}

func TestWholeChangeComparison(t *testing.T) {
	event := func(kind string, fields map[string]any) core.Event {
		return core.Event{Kind: kind, Payload: core.JSONPayload(fields)}
	}
	opened := func(base, head, reviewBase string) core.Event {
		return event("pull_request.opened", map[string]any{"base_sha": base, "head_sha": head, "review_scope": "delta", "review_baseline_sha": reviewBase})
	}
	moved := func(kind, from, to string) core.Event {
		return event(kind, map[string]any{"approved_head": from, "new_head": to})
	}
	events := []core.Event{opened("base-1", "one", "base-1"), opened("base-2", "two", "one"), moved("approval.stale", "two", "fresh"),
		moved("review.refresh_head_advanced", "two", "fresher"), moved("review.refresh_skipped", "fresher", "clean"), opened("base-3", "three", "clean")}
	for _, test := range []struct {
		name     string
		order    core.WorkOrder
		task     core.Task
		events   []core.Event
		base     string
		head     string
		recorded bool
	}{
		{"nothing submitted", core.WorkOrder{}, core.Task{}, nil, "", "", false},
		{"latest submission", core.WorkOrder{}, core.Task{}, events, "base-3", "three", true},
		{"task head", core.WorkOrder{}, core.Task{ReviewedHeadSHA: "two"}, events, "base-2", "two", true},
		{"stale approval", core.WorkOrder{}, core.Task{ReviewedHeadSHA: "two", ApprovalStale: true, RefreshHeadSHA: "fresh"}, events, "base-2", "fresh", true},
		{"pinned head ignores its smaller baseline", core.WorkOrder{HeadSHA: "two", BaselineSHA: "one", ReviewScope: "delta"}, core.Task{ReviewedHeadSHA: "three"}, events, "base-2", "two", true},
		{"refresh", core.WorkOrder{HeadSHA: "fresher", BaselineSHA: "two", ReviewKind: "refresh"}, core.Task{}, events, "base-2", "fresher", true},
		{"refresh of a clean update", core.WorkOrder{HeadSHA: "clean"}, core.Task{}, events, "base-2", "clean", true},
		{"refresh without its event", core.WorkOrder{HeadSHA: "lost", BaselineSHA: "one", ReviewKind: "refresh"}, core.Task{}, events, "base-1", "lost", true},
		{"unknown head", core.WorkOrder{HeadSHA: "lost", BaselineSHA: "one"}, core.Task{}, events, "", "lost", false},
		{"events that lead in a circle", core.WorkOrder{HeadSHA: "a"}, core.Task{}, []core.Event{moved("approval.stale", "b", "a"), moved("approval.stale", "a", "b")}, "", "a", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, head, recorded := wholeChangeComparison(test.order, test.task, test.events)
			if base != test.base || head != test.head || recorded != test.recorded {
				t.Fatalf("comparison=%q %q %t, want %q %q %t", base, head, recorded, test.base, test.head, test.recorded)
			}
		})
	}
}

func TestDecisionScopeSourcesAndFailures(t *testing.T) {
	f := newDeltaFixture(t, "")
	byRequirement := confirmScopeDecision(t, f.ctx, f.st, func(d *core.Decision) {
		d.Governs = []core.GovernedScope{{Repository: "elsewhere", Paths: []string{"**"}}}
	})
	byText := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "declared/**"))
	byPlan := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "planned/*.go"))
	byOldName := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "old/**"))
	byDeleted := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "gone/**"))
	live, err := f.st.ListDecisions(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The requirement link is set on the pinned copy only, so its match proves
	// that the pinned decisions decide.
	pinned := core.GovernanceSnapshot{}
	for _, decision := range live {
		if decision.ID == byRequirement {
			decision.RequirementIDs = []string{"req-served"}
		}
		pinned.Decisions = append(pinned.Decisions, decision)
	}
	task := f.task
	task.Body, task.ReviewedHeadSHA = "Change `declared/a.go`.", deltaHead
	plan := &core.SpecVersion{Content: "## Approach\n`old/ignored.go`\n\n## Files touched\n- planned/{a,b}.go\n"}
	served := []core.ServedRequirementContext{{ID: "req-served"}}
	events := []core.Event{{Kind: store.SubmissionComparisonEventKind, Payload: core.JSONPayload(map[string]any{"base_sha": deltaBase, "head_sha": deltaHead})}}
	moves := "diff --git a/old/a.go b/new/a.go\nsimilarity index 100%\nrename from old/a.go\nrename to new/a.go\n" +
		"diff --git a/gone/b.go b/gone/b.go\ndeleted file mode 100644\n--- a/gone/b.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-old\n"
	declared := []string{byRequirement, byText, byPlan}
	for _, test := range []struct {
		name     string
		diff     string
		err      error
		events   []core.Event
		cfg      *config.Config
		complete bool
		reason   string
		want     []string
	}{
		{"rename and delete", moves, nil, events, f.cfg, true, "", append(append([]string{}, declared...), byOldName, byDeleted)},
		{"empty change", "", nil, events, f.cfg, true, "", declared},
		{"GitHub fails", "", errors.New("HTTP 502"), events, f.cfg, false, "could not read the whole change", declared},
		{"over the size limit", strings.Repeat("x", 25<<20+1), nil, events, f.cfg, false, "25 MiB", declared},
		{"no file names", "not a diff", nil, events, f.cfg, false, "file names", declared},
		{"one unreadable name", moves + "diff --git garbled\n", nil, events, f.cfg, false, "file names", declared},
		{"no recorded base", moves, nil, nil, f.cfg, false, "no recorded base commit", declared},
		{"no GitHub repository", moves, nil, events, &config.Config{Repos: []config.Repo{{Name: "app"}}}, false, "no GitHub connection", declared},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) { return test.diff, test.err }
			scope, err := f.service.decisionScopeForOrder(f.ctx, test.cfg, core.WorkOrder{ID: "scope", Stage: core.StageVerify}, task, test.events, served, &pinned, plan, reviewMaterial{})
			if err != nil {
				t.Fatal(err)
			}
			requireScope(t, scope, test.complete, test.want...)
			if !strings.Contains(scope.IncompleteReason, test.reason) || scope.OmittedDecisionCount != len(live)-len(test.want) || scope.DecisionListNote != core.ClaimDecisionReadNote {
				t.Fatalf("scope=%+v", scope)
			}
		})
	}

	// A store failure inside the GitHub access is no reason to deliver a
	// shorter list.
	f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		return "", fmt.Errorf("read the app connection: %w", store.ErrBackendOperation)
	}
	if _, err = f.service.decisionScopeForOrder(f.ctx, f.cfg, core.WorkOrder{}, task, events, served, &pinned, plan, reviewMaterial{}); !errors.Is(err, store.ErrBackendOperation) {
		t.Fatalf("store failure gave %v", err)
	}
	// The review's text serves only its exact pair.
	review := reviewMaterial{diff: moves, comparison: &dispatch.ReviewComparison{BaselineSHA: deltaJudged, HeadSHA: deltaHead}}
	f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) { return "", nil }
	scope, err := f.service.decisionScopeForOrder(f.ctx, f.cfg, core.WorkOrder{}, task, events, served, &pinned, plan, review)
	if err != nil {
		t.Fatal(err)
	}
	requireScope(t, scope, true, declared...)
	// Without a snapshot, the current decisions decide, and none of them has
	// the requirement link.
	scope, err = f.service.decisionScopeForOrder(f.ctx, f.cfg, core.WorkOrder{Stage: core.StageSpec}, task, nil, served, nil, nil, reviewMaterial{})
	if err != nil {
		t.Fatal(err)
	}
	requireScope(t, scope, false, byText)
}

// A claimed review keeps the decisions that its claim fixed, and an implement
// order shows the current ones.
func TestDecisionScopeFollowsTheOrdersAuthority(t *testing.T) {
	f := newDeltaFixture(t, "")
	f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		return scopeFileDiff("first/a.go", false), nil
	}
	early := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "first/**"))
	f.mustSubmit(t)
	seat := f.round(t, 1)[0].ID
	const session = "scope-review"
	if _, err := f.service.Claim(f.ctx, seat, core.WorkOrderClaim{SessionID: session, ClientToken: "token", ClaimantID: "reviewer", OwnerUserID: "usr-reviewer", Agent: "codex", Model: "reviewer", Lease: time.Hour}); err != nil {
		t.Fatal(err)
	}
	later := confirmScopeDecision(t, f.ctx, f.st, func(d *core.Decision) {
		d.Supersedes = early
		governPaths("app", "first/**")(d)
	})
	for id, want := range map[string]string{seat: early, f.implement: later} {
		result, err := f.service.GetVisible(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		requireScope(t, result.Task.Context.DecisionScope, true, want)
	}
}

// A refresh reviews only what moved after the approval, and its order still
// lists the decisions of the files that the approved commit changed.
func TestDecisionScopeCoversTheWholeChangeOnRefresh(t *testing.T) {
	f := newDeltaFixture(t, "")
	first := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "first/**"))
	second := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "second/**"))
	moved := scopeFileDiff("second/b.go", false)
	diffs := map[string]string{
		deltaBase + "..." + deltaJudged: scopeFileDiff("first/a.go", false),
		deltaBase + "..." + deltaHead:   scopeFileDiff("first/a.go", false) + moved,
		deltaJudged + "..." + deltaHead: moved,
	}
	var reads []string
	f.service.ReviewDiffBetween = func(_ context.Context, _, baseline, head string) (string, error) {
		pair := baseline + "..." + head
		reads = append(reads, pair)
		if diff, ok := diffs[pair]; ok {
			return diff, nil
		}
		return "", fmt.Errorf("compared %s", pair)
	}
	f.mustSubmit(t)
	claimReview := func(id, session string) {
		t.Helper()
		if _, err := f.service.Claim(f.ctx, id, core.WorkOrderClaim{SessionID: session, ClientToken: "token-" + session, ClaimantID: "reviewer", OwnerUserID: "usr-reviewer", Agent: "codex", Model: "reviewer", Lease: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	approved := f.round(t, 1)[0].ID
	claimReview(approved, "scope-approve")
	inapplicable, citable := false, true
	if _, err := f.service.SubmitVerdict(f.ctx, approved, "scope-approve", pipeline.Review{Verdict: "approve", ReasonCode: "approved", Summary: "The change is ready.", GovernanceAssessment: &core.GovernanceAssessment{
		DesignApplicable: &inapplicable, DecisionCitable: &citable, CitedIDs: []string{first}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{},
	}}); err != nil {
		t.Fatal(err)
	}
	if created, err := f.st.MarkTaskApprovalStale(f.ctx, f.task.ID, deltaJudged, deltaHead, config.RefreshReviewDelta, "head-changed"); err != nil || !created {
		t.Fatalf("stale approval created=%t err=%v", created, err)
	}
	if _, err := taskops.New(f.st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskRefreshReview, NextStage: core.StageReview, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	seat := f.round(t, 2)[0]
	if seat.ReviewKind != "refresh" || seat.ReviewScope != config.RefreshReviewDelta || seat.BaselineSHA != deltaJudged || seat.HeadSHA != deltaHead {
		t.Fatalf("refresh seat=%+v", seat)
	}
	claimReview(seat.ID, "scope-refresh")
	reads = nil
	result, err := f.service.Get(f.ctx, seat.ID, "scope-refresh")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{deltaJudged + "..." + deltaHead, deltaBase + "..." + deltaHead}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("reads=%v, want %v", reads, want)
	}
	if result.Diff != moved || len(result.ChangeSummary.Files) != 1 || result.ChangeSummary.Files[0].Path != "second/b.go" {
		t.Fatalf("refresh review shows %+v", result.ChangeSummary)
	}
	requireScope(t, result.Task.Context.DecisionScope, true, first, second)
}

// A claimed verification keeps the decisions that its claim fixed after a live
// one is replaced.
func TestDecisionScopeOfAClaimedVerification(t *testing.T) {
	f := newDeltaFixture(t, "", func(task *core.Task) { task.SetupContract.VerifyStage = true })
	f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		return scopeFileDiff("first/a.go", false), nil
	}
	original := confirmScopeDecision(t, f.ctx, f.st, governPaths("app", "first/**"))
	f.mustSubmit(t)
	orders, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var verify string
	for _, order := range orders {
		if order.Stage == core.StageVerify {
			verify = order.ID
		}
	}
	const session = "scope-verify"
	if _, err = f.service.Claim(f.ctx, verify, core.WorkOrderClaim{SessionID: session, ClientToken: "token", ClaimantID: "verifier", OwnerUserID: "usr-verifier", Agent: "codex", Model: "verifier", Lease: time.Hour}); err != nil {
		t.Fatal(err)
	}
	replacement := confirmScopeDecision(t, f.ctx, f.st, func(d *core.Decision) {
		d.Supersedes = original
		governPaths("app", "first/**")(d)
	})
	if stored, getErr := f.st.GetDecision(f.ctx, original); getErr != nil || stored.SupersededBy != replacement {
		t.Fatalf("the original decision was not replaced: %+v err=%v", stored, getErr)
	}
	result, err := f.service.Get(f.ctx, verify, session)
	if err != nil {
		t.Fatal(err)
	}
	if result.AuthoritySource != "pinned" {
		t.Fatalf("verification authority=%q", result.AuthoritySource)
	}
	requireScope(t, result.Task.Context.DecisionScope, true, original)
}
