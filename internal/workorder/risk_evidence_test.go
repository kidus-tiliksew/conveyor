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
	approvals    []store.VerificationKitProposal
}

func (s riskEvidenceStore) ApprovedVerificationKitBaseline(context.Context, string) ([]store.VerificationKitProposal, error) {
	return s.approvals, nil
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
	manifest   *verification.Manifest
	trees      map[string][]verification.TreeEntry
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
			if f.manifest != nil {
				return github.VerificationDiscovery{Revision: revision, State: "present", Manifest: f.manifest, Trees: f.trees}
			}
			return github.VerificationDiscovery{Revision: revision, State: f.kitState}
		},
	}
	return f
}

func (f *riskEvidenceFixture) head() core.RiskOrder {
	return core.RiskOrder{Order: core.WorkOrder{ID: "risk-evidence-risk-2"}, Subject: core.RiskOrderSubject{HeadSHA: strings.Repeat("h", 40), BaseSHA: strings.Repeat("b", 40)}, CreatedAt: f.orderAt,
		Evidence: &core.RiskOrderEvidence{SelectionPins: []core.RiskEvidencePin{}, Criteria: []core.RiskEvidencePin{}, ChangedRequirements: []core.RiskChangedRequirement{}, ChangedDecisions: []core.RiskChangedDecision{}}}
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
	order := f.head()
	order.Evidence.ChangedRequirements = []core.RiskChangedRequirement{{ID: "req-new", Change: core.RiskRequirementVersionChanged, FromVersion: 2, ToVersion: 3}}
	order.Evidence.ChangedDecisions = []core.RiskChangedDecision{{Kind: "standard", Summary: "Queue jobs in one place", Statement: "One queue owns job order."}}
	// Live task records that the order did not record change nothing.
	f.store.decisions = []core.Decision{{ID: "DEC-10", Status: core.DecisionStatus("pending"), OriginTaskID: f.task.ID, CreatedAt: f.orderAt.Add(-time.Minute)}}
	f.store.context = []core.Event{{Kind: store.TaskContextRequirementAdded, At: f.orderAt.Add(-time.Minute), Payload: core.JSONPayload(map[string]any{"id": "req-live", "version": 9})}}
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
	if !reflect.DeepEqual(facts.ChangedRequirements, order.Evidence.ChangedRequirements) || !reflect.DeepEqual(facts.ChangedDecisions, order.Evidence.ChangedDecisions) {
		t.Fatalf("changed requirements=%+v decisions=%+v, want the recorded ones", facts.ChangedRequirements, facts.ChangedDecisions)
	}
	if facts.MatchingApprovedKits == nil || len(facts.MatchingApprovedKits) != 0 || len(facts.Diagnostics) != 0 {
		t.Fatalf("kits=%+v diagnostics=%+v, want a known empty list", facts.MatchingApprovedKits, facts.Diagnostics)
	}
	// After the decision takes effect and the requirements move on, a second
	// read of the same order gives the same facts.
	f.store.decisions = nil
	f.store.context = append(f.store.context, core.Event{Kind: store.TaskContextRequirementRemoved, At: f.orderAt.Add(time.Hour), Payload: core.JSONPayload(map[string]any{"id": "req-new", "version": 3})})
	again, againFacts := f.service.riskEvidence(f.ctx, f.task, order, nil)
	if again != guidance || !reflect.DeepEqual(againFacts, facts) {
		t.Fatalf("replay gave %+v %+v", again, againFacts)
	}
}

// An approved kit that pins both a requirement and a design matches through
// the pins that the order recorded, and a later change of live authority
// changes nothing.
func TestRiskEvidenceMixedPinKit(t *testing.T) {
	manifest, err := verification.Parse(strings.NewReader(`schema_version: 1
kits:
  - id: sample
    name: Sample kit
    version: "1.0"
    path: kits/sample
    governing_pins:
      requirements: [{document_id: req-example, version: 3}]
      system_designs: [{document_id: component-example, version: 2}]
    exercises:
      - id: observe
        stages: [verify]
        kind: script
        argv: ["./exercise.sh"]
        cwd: "."
        timeout_seconds: 120
        prerequisites: [{id: api, kind: service, environment_binding: api}]
        permissions: [{kind: network, target_binding: api}]
        inputs: [{name: case_id, type: string, required: true, sensitive: false}]
        required_assertions: [readable]
        retry_policy: reconciliation_required
        operations:
          - id: create
            target_binding: api
            reconciliation: {argv: ["./reconcile.sh"], timeout_seconds: 60}
        evidence_outputs: [{type: api_exchange, schema_version: 1, minimum_items: 1}]
        supports: [{document_id: req-example, version: 3, acceptance_criterion_id: AC-1.1}]
    ui: {argv: ["./ui.sh"], port: 8080, assets: [index.html]}
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	tree := []verification.TreeEntry{{Mode: "100755", Path: "exercise.sh", BlobOID: strings.Repeat("a", 40)}, {Mode: "100644", Path: "index.html", BlobOID: strings.Repeat("b", 40)}}
	digest, err := verification.ContentDigest(manifest.Kits[0], tree)
	if err != nil {
		t.Fatal(err)
	}
	f := newRiskEvidenceFixture(t)
	f.decl = riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}
	f.files = []riskpolicy.FileLines{}
	f.manifest, f.trees = manifest, map[string][]verification.TreeEntry{"sample": tree}
	decided := f.orderAt.Add(-time.Hour)
	f.store.approvals = []store.VerificationKitProposal{{ID: "kp-1", VerificationKitProposalInput: store.VerificationKitProposalInput{KitID: "sample", KitDigest: digest}, State: store.VerificationKitApproved, DecidedAt: &decided}}
	order := f.head()
	order.Evidence.SelectionPins = []core.RiskEvidencePin{{Kind: verification.PinRequirement, DocumentID: "req-example", Version: 3}, {Kind: verification.PinSystemDesign, DocumentID: "component-example", Version: 2}}
	_, facts := f.service.riskEvidence(f.ctx, f.task, order, nil)
	want := []RiskMatchingKit{{KitID: "sample", KitVersion: "1.0", Digest: digest, ApprovalID: "kp-1"}}
	if !reflect.DeepEqual(facts.MatchingApprovedKits, want) || len(facts.Diagnostics) != 0 {
		t.Fatalf("kits=%+v diagnostics=%+v, want %+v", facts.MatchingApprovedKits, facts.Diagnostics, want)
	}
	// Without the design pin the same kit is not selected, as verification
	// would not select it either.
	requirementOnly := f.head()
	requirementOnly.Evidence.SelectionPins = order.Evidence.SelectionPins[:1]
	if _, facts := f.service.riskEvidence(f.ctx, f.task, requirementOnly, nil); len(facts.MatchingApprovedKits) != 0 {
		t.Fatalf("a kit matched without its design pin: %+v", facts.MatchingApprovedKits)
	}
}

// A failed read or an unrecorded fact is stated as unknown, never as an
// empty or zero fact.
func TestRiskEvidenceUnreadFacts(t *testing.T) {
	recordedMissing := func(fact string) func(*core.RiskOrder) {
		return func(order *core.RiskOrder) {
			order.Evidence.Unavailable = []core.RiskFactDiagnostic{{Fact: fact, Message: "the store could not be read"}}
			switch fact {
			case "changed_decisions":
				order.Evidence.ChangedDecisions = nil
			case "selection_pins":
				order.Evidence.SelectionPins, order.Evidence.Criteria = nil, nil
			}
		}
	}
	for _, tc := range []struct {
		name         string
		decl         riskpolicy.DeclarationInput
		filesErr     error
		kitState     string
		adjust       func(*core.RiskOrder)
		availability string
		unread       []string
	}{
		{"unavailable declaration", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationUnavailable, Reason: "GitHub timed out"}, nil, "no_manifest", nil, GuidanceUnavailable, []string{"non_generated_lines"}},
		{"malformed declaration", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte("schema_version: 2\n")}, nil, "no_manifest", nil, GuidanceMalformed, []string{"non_generated_lines"}},
		{"unread files", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, errors.New("files count 300 reaches the limit"), "no_manifest", nil, GuidanceNoDeclaration, []string{"non_generated_lines"}},
		{"unrecorded decisions", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, nil, "no_manifest", recordedMissing("changed_decisions"), GuidanceNoDeclaration, []string{"changed_decisions"}},
		{"unrecorded kit pins", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, nil, "no_manifest", recordedMissing("selection_pins"), GuidanceNoDeclaration, []string{"selection_pins", "matching_approved_kits"}},
		{"unread kits", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, nil, "unavailable", nil, GuidanceNoDeclaration, []string{"matching_approved_kits"}},
		{"order before recorded facts", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, nil, "no_manifest", func(order *core.RiskOrder) { order.Evidence = nil }, GuidanceNoDeclaration, []string{"changed_requirements", "changed_decisions", "matching_approved_kits"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRiskEvidenceFixture(t)
			f.decl, f.filesErr, f.kitState = tc.decl, tc.filesErr, tc.kitState
			f.files = []riskpolicy.FileLines{}
			order := f.head()
			if tc.adjust != nil {
				tc.adjust(&order)
			}
			guidance, facts := f.service.riskEvidence(f.ctx, f.task, order, nil)
			if guidance.Availability != tc.availability || guidance.Text != "" {
				t.Fatalf("guidance=%+v, want %s", guidance, tc.availability)
			}
			unread := map[string]bool{}
			for _, diagnostic := range facts.Diagnostics {
				unread[diagnostic.Fact] = true
			}
			for _, fact := range []string{"non_generated_lines", "changed_requirements", "changed_decisions", "matching_approved_kits", "selection_pins"} {
				want := false
				for _, name := range tc.unread {
					want = want || name == fact
				}
				if unread[fact] != want {
					t.Fatalf("fact %s unread=%v, want %v (%+v)", fact, unread[fact], want, facts.Diagnostics)
				}
			}
			if unread["non_generated_lines"] != (facts.NonGeneratedLines == nil) || unread["changed_requirements"] != (facts.ChangedRequirements == nil) ||
				unread["changed_decisions"] != (facts.ChangedDecisions == nil) || unread["matching_approved_kits"] != (facts.MatchingApprovedKits == nil) {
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
