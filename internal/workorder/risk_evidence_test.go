package workorder

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// riskEvidenceStore serves fixed task records so each head fact can be
// checked against the window of one risk order.
type riskEvidenceStore struct {
	store.Backend
	decisions    []core.Decision
	decisionsErr error
	context      []core.Event
}

func (s riskEvidenceStore) ListTaskPendingDecisions(context.Context, string) ([]core.Decision, error) {
	return s.decisions, s.decisionsErr
}

func (s riskEvidenceStore) ListTaskContextEvents(context.Context, string) ([]core.Event, error) {
	return s.context, nil
}

type riskEvidenceFixture struct {
	ctx        context.Context
	service    *Service
	task       core.Task
	declReads  []string
	fileReads  []string
	kitReads   []string
	decl       riskpolicy.DeclarationInput
	files      []riskpolicy.FileLines
	filesErr   error
	kitState   string
	orderAt    time.Time
	store      *riskEvidenceStore
	riskPolicy riskpolicy.Policy
}

func newRiskEvidenceFixture(t *testing.T) *riskEvidenceFixture {
	t.Helper()
	backend := store.NewVolatileBackend()
	t.Cleanup(backend.Close)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	created := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	f := &riskEvidenceFixture{ctx: ctx, orderAt: created.Add(2 * time.Hour), kitState: "no_manifest",
		riskPolicy: riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}
	f.task = core.Task{ID: "risk-evidence", Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/risk-evidence", State: core.TaskRunning, CreatedAt: created}
	f.task.SetupContract.Risk = &f.riskPolicy
	if err := backend.CreateTask(ctx, f.task); err != nil {
		t.Fatal(err)
	}
	f.store = &riskEvidenceStore{Backend: backend}
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}}
	f.service = &Service{
		Store:          f.store,
		ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		DiscoverRiskDeclaration: func(_ context.Context, _, revision string) riskpolicy.DeclarationInput {
			f.declReads = append(f.declReads, revision)
			return f.decl
		},
		SubmissionChangedFiles: func(_ context.Context, _ *config.Config, comparison core.Task) ([]riskpolicy.FileLines, error) {
			f.fileReads = append(f.fileReads, comparison.BaseBranch+"..."+comparison.ReviewedHeadSHA)
			return f.files, f.filesErr
		},
		DiscoverVerificationKits: func(_ context.Context, _, revision string) github.VerificationDiscovery {
			f.kitReads = append(f.kitReads, revision)
			return github.VerificationDiscovery{Revision: revision, State: f.kitState}
		},
	}
	return f
}

func (f *riskEvidenceFixture) head() core.RiskOrder {
	return core.RiskOrder{Order: core.WorkOrder{ID: "risk-evidence-risk-2"}, Subject: core.RiskOrderSubject{HeadSHA: strings.Repeat("h", 40), BaseSHA: strings.Repeat("b", 40)}, CreatedAt: f.orderAt}
}

func TestRiskEvidencePlanGuidance(t *testing.T) {
	f := newRiskEvidenceFixture(t)
	f.decl = riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte("schema_version: 1\nrules: []\nguidance: Billing changes need a second look.\n")}
	planBase := strings.Repeat("p", 40)
	plan := core.SpecVersion{TaskID: f.task.ID, Version: 1, BaseCommit: &planBase}
	order := core.RiskOrder{Order: core.WorkOrder{ID: "risk-evidence-risk-1"}, Subject: core.RiskOrderSubject{PlanVersion: 1}, CreatedAt: f.orderAt}
	guidance, facts := f.service.riskEvidence(f.ctx, f.task, order, &plan)
	want := RepositoryGuidance{Label: "Operator policy", SourceBaseSHA: planBase, Availability: GuidancePresent, Text: "Billing changes need a second look."}
	if guidance != want || facts != nil {
		t.Fatalf("guidance=%+v facts=%+v, want %+v and no head facts", guidance, facts, want)
	}
	if !reflect.DeepEqual(f.declReads, []string{planBase}) {
		t.Fatalf("declaration reads=%v, want only the plan base", f.declReads)
	}
	// A plan with no recorded base commit reads nothing and says so.
	f.declReads = nil
	guidance, _ = f.service.riskEvidence(f.ctx, f.task, order, &core.SpecVersion{TaskID: f.task.ID, Version: 1})
	if guidance.Availability != GuidanceNoBaseCommit || guidance.Label != RepositoryGuidanceLabel || guidance.Text != "" || len(f.declReads) != 0 {
		t.Fatalf("no-base guidance=%+v reads=%v", guidance, f.declReads)
	}
}

func TestRiskEvidenceHeadFacts(t *testing.T) {
	lines := func(n int) *int { return &n }
	f := newRiskEvidenceFixture(t)
	f.decl = riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte("schema_version: 1\nrules: []\ngenerated_paths: [gen/**]\nguidance: Keep schema changes small.\n")}
	f.files = []riskpolicy.FileLines{
		{Path: "gen/api.go", Additions: lines(500), Deletions: lines(20)},
		{Path: "internal/a.go", Additions: lines(7), Deletions: lines(3)},
		{Path: "src/b.go", PreviousPath: "gen/b.go", Additions: lines(2), Deletions: lines(40)},
	}
	inWindow, before, after := f.task.CreatedAt.Add(time.Hour), f.task.CreatedAt.Add(-time.Minute), f.orderAt.Add(time.Minute)
	f.store.decisions = []core.Decision{
		{ID: "DEC-9", Kind: core.DecisionKind("standard"), Status: core.DecisionStatus("pending"), Summary: "Queue jobs in one place", OriginTaskID: f.task.ID, CreatedAt: inWindow},
		{ID: "DEC-10", Status: core.DecisionStatus("pending"), OriginTaskID: f.task.ID, CreatedAt: after},
		{ID: "DEC-11", Status: core.DecisionStatus("pending"), OriginTaskID: "other-task", CreatedAt: inWindow},
	}
	f.store.context = []core.Event{
		{Kind: store.TaskContextRequirementAdded, At: before, Payload: core.JSONPayload(map[string]any{"id": "req-old", "version": 1})},
		{Kind: store.TaskContextRequirementAdded, At: inWindow, Payload: core.JSONPayload(map[string]any{"id": "req-new", "version": 3})},
		{Kind: store.TaskContextRequirementRemoved, At: inWindow.Add(time.Second), Payload: core.JSONPayload(map[string]any{"id": "req-old", "version": 1})},
		{Kind: store.TaskContextRequirementAdded, At: after, Payload: core.JSONPayload(map[string]any{"id": "req-later", "version": 1})},
		{Kind: store.TaskContextDesignAdded, At: inWindow, Payload: core.JSONPayload(map[string]any{"id": "component-x", "version": 2})},
	}
	order := f.head()
	guidance, facts := f.service.riskEvidence(f.ctx, f.task, order, nil)
	if guidance.Availability != GuidancePresent || guidance.Text != "Keep schema changes small." || guidance.SourceBaseSHA != order.Subject.BaseSHA || guidance.Label != RepositoryGuidanceLabel {
		t.Fatalf("guidance=%+v", guidance)
	}
	if !reflect.DeepEqual(f.declReads, []string{order.Subject.BaseSHA}) || !reflect.DeepEqual(f.fileReads, []string{order.Subject.BaseSHA + "..." + order.Subject.HeadSHA}) {
		t.Fatalf("declaration reads=%v file reads=%v, want the head's base and comparison only", f.declReads, f.fileReads)
	}
	if facts == nil || facts.NonGeneratedLines == nil || *facts.NonGeneratedLines != 12 {
		t.Fatalf("facts=%+v, want 12 non-generated lines", facts)
	}
	wantRequirements := []RiskChangedRequirement{{ID: "req-new", Version: 3, Change: "added", At: inWindow}, {ID: "req-old", Version: 1, Change: "removed", At: inWindow.Add(time.Second)}}
	if !reflect.DeepEqual(facts.ChangedRequirements, wantRequirements) {
		t.Fatalf("changed requirements=%+v, want %+v", facts.ChangedRequirements, wantRequirements)
	}
	if len(facts.ChangedDecisions) != 1 || facts.ChangedDecisions[0].ID != "DEC-9" || facts.ChangedDecisions[0].Summary != "Queue jobs in one place" {
		t.Fatalf("changed decisions=%+v, want only the task's decision before the order", facts.ChangedDecisions)
	}
	if facts.MatchingApprovedKits == nil || len(facts.MatchingApprovedKits) != 0 || len(facts.Diagnostics) != 0 {
		t.Fatalf("kits=%+v diagnostics=%+v, want a known empty list", facts.MatchingApprovedKits, facts.Diagnostics)
	}
	// A second read of the same order gives the same facts.
	again, againFacts := f.service.riskEvidence(f.ctx, f.task, order, nil)
	if again != guidance || !reflect.DeepEqual(againFacts, facts) {
		t.Fatalf("replay gave %+v %+v", again, againFacts)
	}
}

// A failed read is stated as unknown, never as an empty or zero fact.
func TestRiskEvidenceUnreadFacts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		decl         riskpolicy.DeclarationInput
		filesErr     error
		decisionsErr error
		kitState     string
		availability string
		unread       []string
	}{
		{"unavailable declaration", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationUnavailable, Reason: "GitHub timed out"}, nil, nil, "no_manifest", GuidanceUnavailable, []string{"non_generated_lines"}},
		{"malformed declaration", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte("schema_version: 2\n")}, nil, nil, "no_manifest", GuidanceMalformed, []string{"non_generated_lines"}},
		{"unread files", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, errors.New("files count 300 reaches the limit"), nil, "no_manifest", GuidanceNoDeclaration, []string{"non_generated_lines"}},
		{"unread decisions", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, nil, errors.New("store offline"), "no_manifest", GuidanceNoDeclaration, []string{"changed_decisions"}},
		{"unread kits", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, nil, nil, "unavailable", GuidanceNoDeclaration, []string{"matching_approved_kits"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRiskEvidenceFixture(t)
			f.decl, f.filesErr, f.store.decisionsErr, f.kitState = tc.decl, tc.filesErr, tc.decisionsErr, tc.kitState
			f.files = []riskpolicy.FileLines{}
			guidance, facts := f.service.riskEvidence(f.ctx, f.task, f.head(), nil)
			if guidance.Availability != tc.availability || guidance.Text != "" {
				t.Fatalf("guidance=%+v, want %s", guidance, tc.availability)
			}
			unread := map[string]bool{}
			for _, diagnostic := range facts.Diagnostics {
				unread[diagnostic.Fact] = true
			}
			for _, fact := range []string{"non_generated_lines", "changed_decisions", "matching_approved_kits"} {
				want := false
				for _, name := range tc.unread {
					want = want || name == fact
				}
				if unread[fact] != want {
					t.Fatalf("fact %s unread=%v, want %v (%+v)", fact, unread[fact], want, facts.Diagnostics)
				}
			}
			if unread["non_generated_lines"] != (facts.NonGeneratedLines == nil) || unread["changed_decisions"] != (facts.ChangedDecisions == nil) || unread["matching_approved_kits"] != (facts.MatchingApprovedKits == nil) {
				t.Fatalf("an unread fact reads as known, or a known fact as unread: %+v", facts)
			}
			if !unread["non_generated_lines"] && *facts.NonGeneratedLines != 0 {
				t.Fatalf("empty change counted %d lines", *facts.NonGeneratedLines)
			}
		})
	}
}

func TestMatchApprovedKits(t *testing.T) {
	decided := func(at time.Time) *time.Time { return &at }
	order := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	head := verification.SelectionReceipt{Kits: []verification.KitReceipt{
		{KitID: "checkout", Digest: "d-checkout", Eligibility: "eligible"},
		{KitID: "billing", Digest: "d-billing-new", Eligibility: "eligible"},
		{KitID: "pending", Digest: "d-pending", Eligibility: "eligible"},
		{KitID: "late", Digest: "d-late", Eligibility: "eligible"},
		{KitID: "edited", Digest: "d-edited-head", Eligibility: "eligible"},
		{KitID: "added", Digest: "d-added", Eligibility: "eligible"},
		{KitID: "skipped", Digest: "d-skipped", Eligibility: "ineligible"},
	}}
	base := verification.SelectionReceipt{Kits: []verification.KitReceipt{
		{KitID: "checkout", Digest: "d-checkout"}, {KitID: "billing", Digest: "d-billing-new"}, {KitID: "pending", Digest: "d-pending"},
		{KitID: "late", Digest: "d-late"}, {KitID: "edited", Digest: "d-edited-base"}, {KitID: "skipped", Digest: "d-skipped"},
	}}
	manifest := &verification.Manifest{Kits: []verification.Kit{{ID: "checkout", Version: "3"}}}
	baseline := []store.VerificationKitProposal{
		{ID: "kp-1", VerificationKitProposalInput: store.VerificationKitProposalInput{KitID: "checkout", KitDigest: "d-checkout"}, State: store.VerificationKitApproved, DecidedAt: decided(order.Add(-time.Hour))},
		{ID: "kp-2", VerificationKitProposalInput: store.VerificationKitProposalInput{KitID: "billing", KitDigest: "d-billing-old"}, State: store.VerificationKitApproved, DecidedAt: decided(order.Add(-time.Hour))},
		{ID: "kp-3", VerificationKitProposalInput: store.VerificationKitProposalInput{KitID: "pending", KitDigest: "d-pending"}, State: store.VerificationKitPending},
		{ID: "kp-4", VerificationKitProposalInput: store.VerificationKitProposalInput{KitID: "late", KitDigest: "d-late"}, State: store.VerificationKitApproved, DecidedAt: decided(order.Add(time.Hour))},
		{ID: "kp-5", VerificationKitProposalInput: store.VerificationKitProposalInput{KitID: "edited", KitDigest: "d-edited-head"}, State: store.VerificationKitApproved, DecidedAt: decided(order.Add(-time.Hour))},
		{ID: "kp-6", VerificationKitProposalInput: store.VerificationKitProposalInput{KitID: "added", KitDigest: "d-added"}, State: store.VerificationKitApproved, DecidedAt: decided(order.Add(-time.Hour))},
		{ID: "kp-7", VerificationKitProposalInput: store.VerificationKitProposalInput{KitID: "skipped", KitDigest: "d-skipped"}, State: store.VerificationKitApproved, DecidedAt: decided(order.Add(-time.Hour))},
	}
	got := matchApprovedKits(head, base, manifest, baseline, order)
	want := []RiskMatchingKit{{KitID: "checkout", KitVersion: "3", Digest: "d-checkout", ApprovalID: "kp-1"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matching kits=%+v, want %+v", got, want)
	}
	if got := matchApprovedKits(verification.SelectionReceipt{}, base, nil, baseline, order); got == nil || len(got) != 0 {
		t.Fatalf("no eligible kit gave %+v, want an empty list", got)
	}
}
