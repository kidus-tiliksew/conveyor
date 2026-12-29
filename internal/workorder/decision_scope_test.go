package workorder

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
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

// scopeTree confirms requirements in f's store. Each entry is an ID and its
// parent, and a parent comes before its children.
func scopeTree(t *testing.T, ctx context.Context, st store.Store, nodes ...[2]string) {
	t.Helper()
	for _, node := range nodes {
		version := core.RequirementVersion{Origin: core.RequirementOriginOperator, ParentID: node[1], Content: "# " + node[0],
			Statements: []core.RequirementStatement{{ID: "REQ-" + node[0][len(node[0])-1:], Statement: "Rule of " + node[0] + "."}}}
		if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: node[0], Title: node[0]}, version); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.ConfirmRequirementVersion(ctx, node[0], 1); err != nil {
			t.Fatal(err)
		}
	}
}

func moveScopeRequirement(t *testing.T, ctx context.Context, st store.Store, id, parent string) {
	t.Helper()
	current, err := st.GetRequirement(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	version, err := st.GetRequirementVersion(ctx, id, current.CurrentVersion)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: id, Content: version.Content, Statements: version.Statements, Origin: core.RequirementOriginOperator, ParentID: parent})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, id, moved.Version); err != nil {
		t.Fatal(err)
	}
}

func serveRequirement(t *testing.T, ctx context.Context, st store.Store, taskID, id string) {
	t.Helper()
	if err := st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: "requirement.serves_confirmed", Payload: core.JSONPayload(map[string]any{"requirement_id": id})}); err != nil {
		t.Fatal(err)
	}
}

func governRequirements(ids ...string) func(*core.Decision) {
	return func(d *core.Decision) { d.RequirementIDs = ids }
}

// requirePromptRequirements checks which requirements, at which versions, the
// role prompt lists.
func requirePromptRequirements(t *testing.T, result Context, present, absent []string) {
	t.Helper()
	for _, line := range present {
		if strings.Count(result.RolePrompt, "\n- "+line+" ") != 1 {
			t.Fatalf("the prompt does not list %q once:\n%s", line, result.RolePrompt)
		}
	}
	for _, line := range absent {
		if strings.Contains(result.RolePrompt, "\n- "+line+" ") {
			t.Fatalf("the prompt lists %q", line)
		}
	}
}

// Every stage that delivers requirements lists the parents of a served child
// and the decisions that govern them, with no citation in any text.
func TestDecisionScopeIncludesParentRequirements(t *testing.T) {
	for _, stage := range []core.Stage{core.StageSpec, core.StageImplement} {
		t.Run(string(stage), func(t *testing.T) {
			f := newCrateContextFixture(t, stage)
			human := store.WithActor(f.ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
			scopeTree(t, human, f.st, [2]string{"req-1", ""}, [2]string{"req-2", "req-1"}, [2]string{"req-3", "req-2"}, [2]string{"req-4", "req-2"}, [2]string{"req-5", ""})
			serveRequirement(t, f.ctx, f.st, f.task.ID, "req-3")
			byRoot := confirmScopeDecision(t, human, f.st, governRequirements("req-1"))
			confirmScopeDecision(t, human, f.st, governRequirements("req-4"))
			confirmScopeDecision(t, human, f.st, governRequirements("req-5"))
			result, _ := f.read()
			requireScope(t, result.Task.Context.DecisionScope, true, byRoot)
			if got := result.Task.Context.DecisionScope.OmittedDecisionCount; got != 2 {
				t.Fatalf("omitted %d decisions, want 2", got)
			}
			requirePromptRequirements(t, result, []string{"req-1 v1", "req-2 v1", "req-3 v1"}, []string{"req-4 v1", "req-5 v1"})
		})
	}
}

// A claimed review keeps the parents and decisions that its claim fixed after a
// confirmed move, while the implement order shows the new ones.
func TestParentRequirementsFollowTheOrdersAuthority(t *testing.T) {
	f := newDeltaFixture(t, "")
	f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		return scopeFileDiff("first/a.go", false), nil
	}
	human := store.WithActor(f.ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	scopeTree(t, human, f.st, [2]string{"req-1", ""}, [2]string{"req-2", "req-1"}, [2]string{"req-3", "req-2"}, [2]string{"req-5", ""})
	serveRequirement(t, f.ctx, f.st, f.task.ID, "req-3")
	byRoot := confirmScopeDecision(t, human, f.st, governRequirements("req-1"))
	everywhere := confirmScopeDecision(t, human, f.st, func(d *core.Decision) {
		governRequirements("req-2", "req-3", "req-5")(d)
		governPaths("app", "first/**")(d)
	})
	byOther := confirmScopeDecision(t, human, f.st, governRequirements("req-5"))
	f.mustSubmit(t)
	seat := f.round(t, 1)[0].ID
	read := func(id string) Context {
		t.Helper()
		result, err := f.service.GetVisible(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	reasons := func(result Context, want ...string) {
		t.Helper()
		for _, match := range result.Task.Context.DecisionScope.Matches {
			if match.ID == everywhere {
				if !reflect.DeepEqual(match.RequirementIDs, want) || !reflect.DeepEqual(match.GovernedPaths, []string{"first/**"}) {
					t.Fatalf("match=%+v, want requirements %v and its path", match, want)
				}
				return
			}
		}
		t.Fatalf("no match for %s", everywhere)
	}
	before := []string{"req-1 v1", "req-2 v1", "req-3 v1"}
	for _, id := range []string{seat, f.implement} {
		result := read(id)
		requireScope(t, result.Task.Context.DecisionScope, true, byRoot, everywhere)
		reasons(result, "req-2", "req-3")
		requirePromptRequirements(t, result, before, []string{"req-5 v1"})
	}

	const session = "parents-review"
	if _, err := f.service.Claim(f.ctx, seat, core.WorkOrderClaim{SessionID: session, ClientToken: "token", ClaimantID: "reviewer", OwnerUserID: "usr-reviewer", Agent: "codex", Model: "reviewer", Lease: time.Hour}); err != nil {
		t.Fatal(err)
	}
	pinned, err := f.st.GetWorkOrder(f.ctx, seat)
	if err != nil || len(pinned.ServedRequirementSnapshot) != 3 {
		t.Fatalf("the claim fixed %+v err=%v, want three requirements", pinned.ServedRequirementSnapshot, err)
	}
	moveScopeRequirement(t, human, f.st, "req-3", "req-5")
	replacement := confirmScopeDecision(t, human, f.st, func(d *core.Decision) {
		d.Supersedes = byRoot
		governRequirements("req-1")(d)
	})

	live := read(f.implement)
	requireScope(t, live.Task.Context.DecisionScope, true, everywhere, byOther)
	reasons(live, "req-3", "req-5")
	requirePromptRequirements(t, live, []string{"req-3 v2", "req-5 v1"}, []string{"req-1 v1", "req-2 v1"})
	if slices.Contains(scopeIDs(live.Task.Context.DecisionScope), replacement) {
		t.Fatal("a decision on the earlier root still applies")
	}

	fixed := read(seat)
	requireScope(t, fixed.Task.Context.DecisionScope, true, byRoot, everywhere)
	reasons(fixed, "req-2", "req-3")
	requirePromptRequirements(t, fixed, before, []string{"req-3 v2", "req-5 v1"})
	stored, err := f.st.GetWorkOrder(f.ctx, seat)
	if err != nil || !reflect.DeepEqual(stored.ServedRequirementSnapshot, pinned.ServedRequirementSnapshot) {
		t.Fatalf("the move changed the fixed requirements: %+v err=%v", stored.ServedRequirementSnapshot, err)
	}

	// A verdict cites a parent's statement at the fixed versions. The new
	// parent's statement is outside them.
	inapplicable, citable := false, true
	verdict := func(id string) error {
		_, err := f.service.SubmitVerdict(f.ctx, seat, session, pipeline.Review{Verdict: "approve", ReasonCode: "approved", Summary: "The change is ready.",
			RequirementCitations: &core.RequirementCitationAssessment{Applicable: true, CitedIDs: []string{id}, UnknownIDs: []string{}, UnservedIDs: []string{}, Conflicts: []string{}},
			GovernanceAssessment: &core.GovernanceAssessment{DesignApplicable: &inapplicable, DecisionCitable: &citable, CitedIDs: []string{byRoot}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{}}})
		return err
	}
	if err = verdict("REQ-5"); err == nil || !strings.Contains(err.Error(), "REQ-5") {
		t.Fatalf("a citation of the new parent gave %v", err)
	}
	if err = verdict("REQ-1"); err != nil {
		t.Fatal(err)
	}
}
