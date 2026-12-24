package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

const (
	b9GovRepo   = "acme/app"
	b9GovBase   = "base-sha"
	b9GovA      = "design-a-internal"
	b9GovB      = "design-b-docs"
	b9GovReason = "Examples only; no runtime behavior changes"
)

// b9GovComparison names one pull request comparison.
type b9GovComparison struct{ base, head string }

// b9GovPathRead is one read of the changed paths, with what it returned.
type b9GovPathRead struct {
	b9GovComparison
	paths []string
}

// b9GovPullRequest is the pull request double. It holds one diff for each base
// and head, and both the review diff and the changed paths come from it.
type b9GovPullRequest struct {
	head  string
	diffs map[b9GovComparison]string
	reads []b9GovPathRead
}

func (p *b9GovPullRequest) push(head string, paths ...string) {
	var diff strings.Builder
	for _, path := range paths {
		fmt.Fprintf(&diff, "diff --git a/%[1]s b/%[1]s\nindex 1111111..2222222 100644\n--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1 @@\n-old\n+new\n", path)
	}
	p.head = head
	p.diffs[b9GovComparison{b9GovBase, head}] = diff.String()
}

func (p *b9GovPullRequest) diff(_ context.Context, repo, base, head string) (string, error) {
	diff, ok := p.diffs[b9GovComparison{base, head}]
	if repo != b9GovRepo || !ok {
		return "", fmt.Errorf("the double holds no comparison %s %s...%s", repo, base, head)
	}
	return diff, nil
}

func (p *b9GovPullRequest) changedPaths(ctx context.Context, cfg *config.Config, task core.Task) ([]string, error) {
	repo, ok := cfg.Repo(task.Repo)
	if !ok {
		return nil, fmt.Errorf("repository %q is not configured", task.Repo)
	}
	diff, err := p.diff(ctx, repo.GitHub, task.BaseBranch, task.ReviewedHeadSHA)
	if err != nil {
		return nil, err
	}
	paths := core.DiffChangedPaths(diff)
	p.reads = append(p.reads, b9GovPathRead{b9GovComparison{task.BaseBranch, task.ReviewedHeadSHA}, slices.Clone(paths)})
	return paths, nil
}

type b9GovFixture struct {
	t          *testing.T
	ctx        context.Context
	st         store.Store
	task       core.Task
	order      string
	session    string
	pr         *b9GovPullRequest
	dispatcher *dispatch.Dispatcher
	service    *Service
}

// newB9GovFixture confirms one design for each path glob and claims the first
// implementation order of a task that has no design attached.
func newB9GovFixture(t *testing.T, designs map[string]string) *b9GovFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	for id, glob := range designs {
		design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: "Title of " + id, Category: "Architecture"}, core.SystemDesignVersion{
			Content: "# " + id + "\n\n```conveyor:governs\n- repo: app\n  paths:\n    - " + glob + "\n```", Origin: core.SystemDesignOriginOperator,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	task := core.Task{ID: "b9-gov", Workspace: "test", Repo: "app", Title: "Change", Branch: "conveyor/b9-gov", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, StartedAt: time.Now()}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer-1", ClientToken: "implementer-token-1", ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", Agent: "codex", Model: "implementer", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", MaxBounces: 2, Repos: []config.Repo{{Name: "app", Base: "main", GitHub: b9GovRepo}}, Routing: config.Routing{Stages: map[string]config.StageRoute{
		"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		"review":    {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
	}}}
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	pr := &b9GovPullRequest{diffs: map[b9GovComparison]string{}}
	service := &Service{
		Store: st, Dispatcher: dispatcher, Pack: bundle,
		ConfigProvider:         func(context.Context) (*config.Config, error) { return cfg, nil },
		SubmissionChangedPaths: pr.changedPaths,
		ReviewDiffBetween:      pr.diff,
		ReviewPRDescription:    func(context.Context, string, string) (string, error) { return "description", nil },
		SubmissionPR: func(_ context.Context, repo, branch string) (githubtrigger.SubmissionPullRequest, error) {
			if repo != b9GovRepo || pr.head == "" {
				return githubtrigger.SubmissionPullRequest{}, errors.New("the double holds no pull request")
			}
			target := githubtrigger.SubmissionPullRequest{Number: 7, URL: "https://github.com/acme/app/pull/7"}
			target.Head.Ref, target.Head.SHA, target.Base.Ref, target.Base.SHA = branch, pr.head, "main", b9GovBase
			return target, nil
		},
	}
	prepareSubmissionTest(service)
	return &b9GovFixture{t: t, ctx: ctx, st: st, task: task, order: job.ID, session: "implementer-1", pr: pr, dispatcher: dispatcher, service: service}
}

// submit submits the pushed head and returns the governance receipt. The
// submission must read the changed paths of exactly that head.
func (f *b9GovFixture) submit(opts SubmissionOptions, paths ...string) core.SubmissionGovernanceResult {
	f.t.Helper()
	before := len(f.pr.reads)
	result, err := f.service.SubmitForReviewWithOptions(f.ctx, f.order, f.session, f.pr.head, opts)
	if err != nil {
		f.t.Fatalf("submission of %s: %v", f.pr.head, err)
	}
	reads := f.pr.reads[before:]
	if len(reads) == 0 {
		f.t.Fatalf("submission of %s read no changed paths", f.pr.head)
	}
	for _, read := range reads {
		if want := (b9GovComparison{b9GovBase, f.pr.head}); read.b9GovComparison != want || !slices.Equal(read.paths, paths) {
			f.t.Fatalf("submission read %+v, want %+v with paths %q", read, want, paths)
		}
	}
	governance, ok := result["governance"].(core.SubmissionGovernanceResult)
	if !ok {
		f.t.Fatalf("submission receipt=%#v", result["governance"])
	}
	return governance
}

// attached lists the designs of the task context in their order.
func (f *b9GovFixture) attached() []string {
	f.t.Helper()
	context, err := store.TaskContextForTask(f.ctx, f.st, f.task.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	ids := []string{}
	for _, design := range context.Designs {
		ids = append(ids, design.ID)
	}
	return ids
}

// b9GovEvent is one design context event without its matching paths and
// reason, which the tests compare on their own.
type b9GovEvent struct {
	Kind        string
	ID          string `json:"id"`
	Version     int    `json:"version"`
	Source      string `json:"source"`
	WorkOrderID string `json:"work_order_id"`
	SessionID   string `json:"session_id"`
}

type b9GovRecord struct {
	b9GovEvent
	MatchingPaths []string `json:"matching_paths"`
	Reason        string   `json:"reason"`
}

// records decodes every stored design context event of the task, in order.
func (f *b9GovFixture) records() []b9GovRecord {
	f.t.Helper()
	events, err := f.st.ListEvents(f.ctx, f.task.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	records := []b9GovRecord{}
	for _, event := range events {
		if event.Kind != store.TaskContextDesignAdded && event.Kind != store.TaskContextDesignSkipped && event.Kind != store.TaskContextDesignRemoved {
			continue
		}
		record := b9GovRecord{}
		if err := json.Unmarshal(event.Payload, &record); err != nil {
			f.t.Fatalf("%s payload %s: %v", event.Kind, event.Payload, err)
		}
		record.Kind = event.Kind
		records = append(records, record)
	}
	return records
}

func b9GovEvents(records []b9GovRecord) []b9GovEvent {
	events := []b9GovEvent{}
	for _, record := range records {
		events = append(events, record.b9GovEvent)
	}
	return events
}

// event is the record this submission must store for a design.
func (f *b9GovFixture) event(kind, id string) b9GovEvent {
	return b9GovEvent{Kind: kind, ID: id, Version: 1, Source: store.TaskContextSourceSubmissionDiff, WorkOrderID: f.order, SessionID: f.session}
}

// queued dispatches the task and returns its one queued order at a stage.
func (f *b9GovFixture) queued(stage core.Stage) core.WorkOrder {
	f.t.Helper()
	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		f.t.Fatal(err)
	}
	orders, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	found := []core.WorkOrder{}
	for _, order := range orders {
		if order.Stage == stage && order.State == core.WorkOrderQueued {
			found = append(found, order)
		}
	}
	if len(found) != 1 {
		f.t.Fatalf("queued %s orders=%+v, want one", stage, found)
	}
	return found[0]
}

// claimReview claims the queued review order as another person's session.
func (f *b9GovFixture) claimReview() core.WorkOrder {
	f.t.Helper()
	claimed, err := f.service.Claim(f.ctx, f.queued(core.StageReview).ID, core.WorkOrderClaim{SessionID: "reviewer", ClientToken: "reviewer-token", ClaimantID: "reviewer", OwnerUserID: "reviewer", Agent: "codex", Model: "reviewer", Lease: time.Minute})
	if err != nil {
		f.t.Fatal(err)
	}
	return claimed
}

// A submission after a bounce looks for governing designs again and keeps the
// ones it found before (req-task-centric-delivery REQ-6).
func TestB9GovBounce(t *testing.T) {
	t.Parallel()
	f := newB9GovFixture(t, map[string]string{b9GovA: "internal/**", b9GovB: "docs/**"})
	f.pr.push("head-1", "internal/a.go")
	f.submit(SubmissionOptions{}, "internal/a.go")
	if got := f.attached(); !slices.Equal(got, []string{b9GovA}) {
		t.Fatalf("first head attached %q, want A alone", got)
	}
	first := f.event(store.TaskContextDesignAdded, b9GovA)
	checkFirst := func(when string, records []b9GovRecord) {
		t.Helper()
		if len(records) == 0 || records[0].b9GovEvent != first || !slices.Equal(records[0].MatchingPaths, []string{"internal/a.go"}) {
			t.Errorf("%s: A event wants internal/a.go: records=%+v", when, records)
		}
	}

	review := f.claimReview()
	designApplicable, decisionCitable := true, false
	if _, err := f.service.SubmitVerdict(f.ctx, review.ID, "reviewer", pipeline.Review{
		Verdict: "changes_requested", ReasonCode: "tests", Summary: "Document the change.", Feedback: "Add the document.",
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP2, Problem: "The document is missing.", RequestedFix: "Add the document."}},
		GovernanceAssessment: &core.GovernanceAssessment{
			DesignApplicable: &designApplicable, DecisionCitable: &decisionCitable, CitedIDs: []string{b9GovA}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{},
		},
	}); err != nil {
		t.Fatal(err)
	}
	successor := f.queued(core.StageImplement)
	if successor.ID == f.order {
		t.Fatalf("the bounce requeued the submitted order %s", successor.ID)
	}
	if _, err := f.service.Claim(f.ctx, successor.ID, core.WorkOrderClaim{SessionID: "implementer-2", ClientToken: "implementer-token-2", ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", Agent: "codex", Model: "implementer", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	f.order, f.session = successor.ID, "implementer-2"
	findings, err := f.st.ListTaskFindings(f.ctx, f.task.ID)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings=%+v err=%v, want one", findings, err)
	}

	// Neither the verdict nor the next claim changes what is attached.
	if got := f.attached(); !slices.Equal(got, []string{b9GovA}) {
		t.Fatalf("before the second head attached %q, want A alone", got)
	}
	records := f.records()
	if got := b9GovEvents(records); !slices.Equal(got, []b9GovEvent{first}) {
		t.Fatalf("before the second head events=%+v, want %+v alone", got, first)
	}
	checkFirst("before the second head", records)

	f.pr.push("head-2", "internal/a.go", "docs/b.md")
	f.submit(SubmissionOptions{FindingDispositions: []core.FindingDisposition{{
		FindingID: findings[0].FindingID, Status: core.FindingDispositionFixed, CommitSHA: "head-2", Evidence: "docs/b.md", Rationale: "Added the document.",
	}}}, "docs/b.md", "internal/a.go")
	if got := f.attached(); !slices.Equal(got, []string{b9GovA, b9GovB}) {
		t.Fatalf("second head missing B: attached %q, want %q", got, []string{b9GovA, b9GovB})
	}
	records = f.records()
	if got, want := b9GovEvents(records), []b9GovEvent{first, f.event(store.TaskContextDesignAdded, b9GovB)}; !slices.Equal(got, want) {
		t.Fatalf("after the second head events=%+v, want %+v", got, want)
	}
	checkFirst("after the second head", records)
	if got := records[1].MatchingPaths; !slices.Equal(got, []string{"docs/b.md"}) {
		t.Errorf("B event wants docs/b.md, got %q", got)
	}
}

// An attachment event records exactly the changed paths that the design
// governs (req-task-centric-delivery REQ-6).
func TestB9GovMatchedEvent(t *testing.T) {
	t.Parallel()
	f := newB9GovFixture(t, map[string]string{b9GovA: "internal/**"})
	f.pr.push("head-1", "internal/b.go", "misc/free.txt", "internal/a.go")
	f.submit(SubmissionOptions{}, "internal/a.go", "internal/b.go", "misc/free.txt")
	if got := f.attached(); !slices.Equal(got, []string{b9GovA}) {
		t.Fatalf("attached %q, want A alone", got)
	}
	records := f.records()
	if got, want := b9GovEvents(records), []b9GovEvent{f.event(store.TaskContextDesignAdded, b9GovA)}; !slices.Equal(got, want) {
		t.Fatalf("events=%+v, want %+v", got, want)
	}
	if got := records[0].MatchingPaths; !slices.Equal(got, []string{"internal/a.go", "internal/b.go"}) {
		t.Errorf("A event wants only internal/a.go, internal/b.go, got %q", got)
	}
}

// submitB9GovSkip attaches A and skips B on one head.
func submitB9GovSkip(t *testing.T) (*b9GovFixture, core.SubmissionGovernanceResult) {
	t.Helper()
	f := newB9GovFixture(t, map[string]string{b9GovA: "internal/**", b9GovB: "docs/**"})
	f.pr.push("head-1", "internal/a.go", "docs/b.md", "docs/c.md")
	receipt := f.submit(SubmissionOptions{Dispositions: []core.SubmissionGovernanceDisposition{{
		DesignID: b9GovB, Disposition: core.SubmissionGovernanceSkip, Reason: b9GovReason,
	}}}, "docs/b.md", "docs/c.md", "internal/a.go")
	return f, receipt
}

// A skip attaches nothing and stores one event with the matching paths and the
// reason (req-task-centric-delivery REQ-6).
func TestB9GovSkipEvent(t *testing.T) {
	t.Parallel()
	f, receipt := submitB9GovSkip(t)
	docs := []string{"docs/b.md", "docs/c.md"}
	if len(receipt.Attached) != 1 || receipt.Attached[0].ID != b9GovA || !slices.Equal(receipt.Attached[0].MatchingPaths, []string{"internal/a.go"}) || receipt.Attached[0].Reason != "" {
		t.Errorf("receipt attached=%+v, want A with internal/a.go", receipt.Attached)
	}
	if len(receipt.Skipped) != 1 || receipt.Skipped[0].ID != b9GovB || !slices.Equal(receipt.Skipped[0].MatchingPaths, docs) || receipt.Skipped[0].Reason != b9GovReason {
		t.Errorf("receipt skipped=%+v, want B with %q and %q", receipt.Skipped, docs, b9GovReason)
	}

	if got := f.attached(); !slices.Equal(got, []string{b9GovA}) {
		t.Fatalf("attached %q, want A alone", got)
	}
	records := f.records()
	if got, want := b9GovEvents(records), []b9GovEvent{f.event(store.TaskContextDesignAdded, b9GovA), f.event(store.TaskContextDesignSkipped, b9GovB)}; !slices.Equal(got, want) {
		t.Fatalf("want one B skip after one A attachment: events=%+v, want %+v", got, want)
	}
	if got := records[0]; !slices.Equal(got.MatchingPaths, []string{"internal/a.go"}) || got.Reason != "" {
		t.Errorf("A event=%+v, want internal/a.go and no reason", got)
	}
	if got := records[1].MatchingPaths; !slices.Equal(got, docs) {
		t.Errorf("B skip wants both docs paths %q, got %q", docs, got)
	}
	if got := records[1].Reason; got != b9GovReason {
		t.Errorf("B skip reason differs: got %q, want %q", got, b9GovReason)
	}
}

// b9GovListed is one design as a review order lists it.
type b9GovListed struct {
	id     string
	paths  []string
	reason string
}

// b9GovSection reads the designs under one heading of a role prompt. The
// heading must stand on its own line once. An absent heading lists nothing.
func b9GovSection(t *testing.T, role, heading string) []b9GovListed {
	t.Helper()
	listed := []b9GovListed{}
	parts := strings.Split("\n"+role, "\n## "+heading+"\n")
	if len(parts) > 2 {
		t.Fatalf("role prompt holds %d %q sections", len(parts)-1, heading)
	}
	if len(parts) == 1 {
		return listed
	}
	for _, line := range strings.Split(parts[1], "\n") {
		if strings.HasPrefix(line, "#") {
			break
		}
		if item, ok := strings.CutPrefix(line, "- "); ok {
			id, rest, _ := strings.Cut(item, " v1")
			entry := b9GovListed{id: id}
			if paths, covering := strings.CutPrefix(rest, " covering "); covering {
				entry.paths = strings.Split(paths, ", ")
			}
			listed = append(listed, entry)
		} else if paths, ok := strings.CutPrefix(line, "  matching paths: "); ok && len(listed) > 0 {
			listed[len(listed)-1].paths = strings.Split(paths, ", ")
		} else if reason, ok := strings.CutPrefix(line, "  reason: "); ok && len(listed) > 0 {
			if err := json.Unmarshal([]byte(reason), &listed[len(listed)-1].reason); err != nil {
				t.Fatalf("skip reason line %q: %v", line, err)
			}
		}
	}
	return listed
}

func b9GovIDs(listed []b9GovListed) []string {
	ids := []string{}
	for _, item := range listed {
		ids = append(ids, item.id)
	}
	return ids
}

// The claimed review order lists the attached design with the diff and the
// skipped design with its paths and reason, in the claim's references and in
// the role prompt (req-task-centric-delivery REQ-6; component-work-orders).
func TestB9GovReviewClaim(t *testing.T) {
	t.Parallel()
	f, _ := submitB9GovSkip(t)
	claimed := f.claimReview()
	delivered := f.service.DeliverOrder(f.ctx, claimed, DeliverClaim)
	if delivered.GovernanceReferences == nil || delivered.GovernanceReferencesError != "" {
		t.Fatalf("claim references=%+v error=%q", delivered.GovernanceReferences, delivered.GovernanceReferencesError)
	}
	contract, err := f.service.Get(f.ctx, claimed.ID, "reviewer")
	if err != nil {
		t.Fatal(err)
	}

	type view struct{ attached, diff, repository, skipped []b9GovListed }
	claim := view{}
	for _, design := range delivered.GovernanceReferences.Designs {
		item := b9GovListed{id: design.ID, paths: design.MatchingPaths}
		switch design.Group {
		case core.GovernanceDesignAttached:
			claim.attached = append(claim.attached, item)
		case core.GovernanceDesignDiffScoped:
			claim.diff = append(claim.diff, item)
		case core.GovernanceDesignRepository:
			claim.repository = append(claim.repository, item)
		default:
			t.Fatalf("claim design=%+v has no known group", design)
		}
	}
	for _, design := range delivered.GovernanceReferences.SkippedDesigns {
		claim.skipped = append(claim.skipped, b9GovListed{id: design.ID, paths: design.MatchingPaths, reason: design.Reason})
	}
	prompt := view{
		attached:   b9GovSection(t, contract.RolePrompt, "Attached to the task"),
		diff:       b9GovSection(t, contract.RolePrompt, "Covering the task's diff"),
		repository: b9GovSection(t, contract.RolePrompt, "Governing the repository"),
		skipped:    b9GovSection(t, contract.RolePrompt, "Skipped by the submitting agent"),
	}
	for _, source := range []struct {
		name string
		view view
	}{{"claim references", claim}, {"role prompt", prompt}} {
		got := source.view
		if len(got.attached) != 0 {
			t.Errorf("%s: attached group=%+v, want none", source.name, got.attached)
		}
		if ids := b9GovIDs(got.diff); !slices.Equal(ids, []string{b9GovA}) {
			t.Errorf("%s: review diff must list A only, got %q", source.name, ids)
		} else if !slices.Equal(got.diff[0].paths, []string{"internal/a.go"}) {
			t.Errorf("%s: review A missing internal/a.go, got %q", source.name, got.diff[0].paths)
		}
		if ids := b9GovIDs(got.repository); !slices.Equal(ids, []string{b9GovB}) {
			t.Errorf("%s: repository group must list B only, got %q", source.name, ids)
		}
		if ids := b9GovIDs(got.skipped); !slices.Equal(ids, []string{b9GovB}) {
			t.Errorf("%s: review skips must list B only, got %q", source.name, ids)
			continue
		}
		if skip := got.skipped[0]; !slices.Equal(skip.paths, []string{"docs/b.md", "docs/c.md"}) {
			t.Errorf("%s: review B missing docs paths, got %q", source.name, skip.paths)
		}
		if skip := got.skipped[0]; skip.reason != b9GovReason {
			t.Errorf("%s: review B missing skip reason, got %q, want %q", source.name, skip.reason, b9GovReason)
		}
	}
}
