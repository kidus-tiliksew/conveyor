package dispatch

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

const kitFixtureManifest = `schema_version: 1
kits:
  - id: checkout
    name: Checkout
    version: "1"
    path: kits/checkout
    governing_pins:
      requirements: [{document_id: req-checkout, version: 1}]
      system_designs: []
    exercises:
      - id: pay
        stages: [verify]
        kind: script
        argv: ["./pay.sh"]
        cwd: "."
        timeout_seconds: 30
        prerequisites: []
        permissions: []
        inputs: []
        required_assertions: [paid]
        retry_policy: safe_to_replay
        safety_basis: read-only
        operations: []
        evidence_outputs: []
        supports: []
`

func kitSHA(c string) string { return strings.Repeat(c, 40) }

// kitForgeFixture answers what each commit declares and counts the reads.
type kitForgeFixture struct {
	t         *testing.T
	revisions map[string]githubtrigger.VerificationDiscovery
	bases     map[string]string
	reads     []string
}

func (f *kitForgeFixture) discover(_ context.Context, _, sha string) githubtrigger.VerificationDiscovery {
	f.reads = append(f.reads, sha)
	if found, ok := f.revisions[sha]; ok {
		return found
	}
	return githubtrigger.VerificationDiscovery{Revision: sha, State: "unknown_revision"}
}

func (f *kitForgeFixture) mergeBase(_ context.Context, _, base, _ string) (string, error) {
	f.reads = append(f.reads, "compare "+base)
	if found, ok := f.bases[base]; ok {
		return found, nil
	}
	return "", errors.New("the comparison is not available")
}

// declare gives a commit a manifest and the kit's files by blob.
func (f *kitForgeFixture) declare(sha, manifest string, files map[string]string) string {
	f.t.Helper()
	inFolder := map[string]string{}
	for name, blob := range files {
		inFolder["kits/checkout/"+name] = blob
	}
	return f.commit(sha, manifest, inFolder)
}

// commit gives a commit a manifest, or none, and all its files by blob.
func (f *kitForgeFixture) commit(sha, manifest string, files map[string]string) string {
	f.t.Helper()
	if manifest == "" {
		f.revisions[sha] = githubtrigger.VerificationDiscovery{Revision: sha, State: "no_manifest"}
		return ""
	}
	m, err := verification.Parse(strings.NewReader(manifest), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	tree := []verification.TreeEntry{}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if name, inside := strings.CutPrefix(path, m.Kits[0].Path+"/"); inside {
			tree = append(tree, verification.TreeEntry{Mode: "100755", Path: name, BlobOID: files[path]})
		}
	}
	f.revisions[sha] = githubtrigger.VerificationDiscovery{Revision: sha, State: "present", ManifestHash: fmt.Sprintf("%x", sha256.Sum256([]byte(manifest))), Manifest: m, Trees: map[string][]verification.TreeEntry{"checkout": tree}}
	digest, err := verification.ContentDigest(m.Kits[0], tree)
	if err != nil {
		f.t.Fatal(err)
	}
	return digest
}

type kitApprovalFixture struct {
	store.VerificationKitProposalStore
	approved []store.VerificationKitProposal
	err      error
}

func (s *kitApprovalFixture) ApprovedVerificationKitBaseline(context.Context, string) ([]store.VerificationKitProposal, error) {
	return s.approved, s.err
}

func (s *kitApprovalFixture) approve(id, source, digest string) {
	at := time.Now()
	s.approved = append(s.approved, store.VerificationKitProposal{ID: id, State: store.VerificationKitApproved, DecidedAt: &at,
		VerificationKitProposalInput: store.VerificationKitProposalInput{Repository: "app", KitID: "checkout", SourceSHA: source, KitDigest: digest}})
}

type kitMergeFixture struct {
	ctx, person context.Context
	st          store.Store
	d           *Dispatcher
	task        core.Task
	kits        *kitForgeFixture
	approvals   *kitApprovalFixture
	pr          githubtrigger.PullRequest
	merges      int
}

const kitHead, kitTestMerge = "reviewed-head", "test-merge-"

var kitBase, kitBranchPoint = kitSHA("b"), kitSHA("c")

// newKitMergeFixture holds a task whose head weakens the approved script. At
// the gate a person merges it. Without the gate Conveyor does.
func newKitMergeFixture(t *testing.T, atGate bool) *kitMergeFixture {
	t.Helper()
	f := &kitMergeFixture{ctx: forgeReconcileCtx()}
	f.person = store.WithActor(f.ctx, gateOperator)
	memory := store.NewVolatileBackend()
	t.Cleanup(memory.Close)
	if _, err := memory.BootstrapWorkspaceConfig(f.ctx, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app", URL: "https://github.test/acme/app", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	f.st = mergeIdentityStore{memory}
	if atGate {
		f.task = enterMergeGate(t, f.st, f.person, "kit-gate", kitHead, "", true)
	} else {
		f.task = f.approvedTask(t, "kit-auto", kitHead)
	}
	f.submitted(t, f.task.ID, map[string]any{"number": 7, "base_sha": kitBase, "head_sha": kitHead})
	f.d = newForgeDispatcher(f.st)
	f.approvals = &kitApprovalFixture{VerificationKitProposalStore: memory}
	f.kits = &kitForgeFixture{t: t, revisions: map[string]githubtrigger.VerificationDiscovery{}, bases: map[string]string{kitBase: kitBranchPoint}}
	f.d.KitApprovals, f.d.DiscoverKits, f.d.MergeBase = f.approvals, f.kits.discover, f.kits.mergeBase
	// The base branch holds the same kits as the branch point, and the test
	// merge the same kits as the head, unless a test changes them.
	f.d.DiscoverKits = func(ctx context.Context, repo, sha string) githubtrigger.VerificationDiscovery {
		sha = strings.TrimPrefix(sha, kitTestMerge)
		if _, own := f.kits.revisions[sha]; !own && f.kits.bases[sha] != "" {
			sha = f.kits.bases[sha]
		}
		return f.kits.discover(ctx, repo, sha)
	}
	f.d.KitBaseHead = func(context.Context, string, string) (string, string) { return f.pr.BaseSHA, "present" }
	f.d.CommitParents = func(context.Context, string, string) ([]string, error) {
		return []string{f.pr.BaseSHA, f.pr.HeadSHA}, nil
	}
	f.d.ReadCommitChecks = NoChecksReportedForTest
	f.pr = githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", BaseSHA: kitBase, MergeCommitSHA: kitTestMerge, HeadSHA: kitHead, HeadRef: f.task.Branch, URL: "https://github.test/acme/app/pull/7"}
	f.d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		pr := f.pr
		if pr.MergeCommitSHA == kitTestMerge {
			// Each head has its own test merge.
			pr.MergeCommitSHA += pr.HeadSHA
		}
		return pr, nil
	}
	f.d.KitPullRequest = func(ctx context.Context, repo string, number int) (githubtrigger.PullRequest, error) {
		if number != f.pr.Number {
			t.Errorf("reads pull request %d, not %d", number, f.pr.Number)
		}
		return f.d.ViewPullRequest(ctx, repo, "")
	}
	f.d.RequestMerge = func(context.Context, string, int) error {
		f.merges++
		f.pr.Merged, f.pr.State, f.pr.MergeCommitSHA, f.pr.MergedBy = true, "closed", "landed", "conveyor-app"
		return nil
	}
	digest := f.kits.declare(kitBranchPoint, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("1")})
	f.approvals.approve("vkp_first", kitBranchPoint, digest)
	f.kits.declare(kitHead, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("2")})
	return f
}

func (f *kitMergeFixture) approvedTask(t *testing.T, id, head string) core.Task {
	t.Helper()
	task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskApproved, ReviewedHeadSHA: head, ApprovedHeadSHA: head, CreatedAt: time.Now().UTC()}
	if err := f.st.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	return task
}

func (f *kitMergeFixture) submitted(t *testing.T, id string, payload map[string]any) {
	t.Helper()
	if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: id, Kind: store.SubmissionComparisonEventKind, Payload: core.JSONPayload(payload)}); err != nil {
		t.Fatal(err)
	}
}

func (f *kitMergeFixture) merge() error {
	if f.task.State == core.TaskAwaiting {
		_, err := f.d.MergeAtGate(f.person, f.task, gateOperator)
		return err
	}
	return f.d.MergeApprovedTaskAutomatically(f.ctx, f.task)
}

func (f *kitMergeFixture) read(t *testing.T) VerificationKitChanges {
	t.Helper()
	changes, err := f.d.ReadVerificationKitChanges(f.ctx, f.task)
	if err != nil {
		t.Fatal(err)
	}
	return changes
}

func (f *kitMergeFixture) decision(c VerificationKitChanges) VerificationKitChangeDecision {
	return VerificationKitChangeDecision{BaseSHA: c.BaseSHA, HeadSHA: c.HeadSHA, ChangeDigest: c.ChangeDigest, Reason: "The new script is stricter."}
}

// untouched requires that nothing reached GitHub and no approval was recorded.
func (f *kitMergeFixture) untouched(t *testing.T, step string) {
	t.Helper()
	current, err := f.st.GetTask(f.ctx, f.task.ID)
	if err != nil || current.State != f.task.State || f.merges != 0 {
		t.Fatalf("%s: state %s, %d merges, %v", step, current.State, f.merges, err)
	}
	kinds := eventKinds(t, f.st, f.ctx, f.task.ID)
	for _, kind := range []string{"merge.requested", "merge.confirmed", "intervention.approve", store.VerificationKitChangeApprovedEvent} {
		if slices.Contains(kinds, kind) {
			t.Fatalf("%s wrote %s", step, kind)
		}
	}
}

func refusalCode(err error) string {
	var refusal *core.Refusal
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}

// No setting lets a weakened check merge: a person's merge, an approval at the
// gate, an operator's merge and the automatic merge all stop, and each goes on
// once a person approves the exact change.
//
// case: req-verification-kits AC-12.1
func TestKitChangeHoldsEveryMergePath(t *testing.T) {
	for _, atGate := range []bool{true, false} {
		f := newKitMergeFixture(t, atGate)
		err := f.merge()
		code := refusalCode(err)
		var notReady *ErrGateMergeNotReady
		if errors.As(err, &notReady) {
			code = GateNotReadyRefusal(notReady, f.task.ID, MergeActMerge).Code
		} else if !errors.Is(err, ErrKitChangeHeld) || retryableMergeError(err) {
			t.Fatalf("automatic merge: %v", err)
		}
		if code != MergeKitChangeCode {
			t.Fatalf("at the gate %t: %v", atGate, err)
		}
		f.untouched(t, "merge")
		if atGate {
			if err := f.d.refuseApproveOnMovedHeadLocked(f.person, f.task); !errors.As(err, &notReady) || notReady.State != MergeReadinessKitChanges {
				t.Fatalf("approval at the gate: %v", err)
			}
		} else if err := f.d.MergeApprovedTask(f.person, f.task, gateOperator); refusalCode(err) != MergeKitChangeCode {
			t.Fatalf("operator merge: %v", err)
		}
		f.untouched(t, "second act")
		readiness, err := f.d.ReadMergeReadiness(f.ctx, f.task)
		if err != nil || readiness.State != MergeReadinessKitChanges || readiness.KitChanges.State != KitChangesApprovalRequired {
			t.Fatalf("readiness %+v, %v", readiness, err)
		}

		changes := f.read(t)
		if changes.State != KitChangesApprovalRequired || changes.BaseSHA != kitBase || changes.MergeBaseSHA != kitBranchPoint || !slices.Equal(changes.ApprovalIDs, []string{"vkp_first"}) ||
			len(changes.Kits) != 1 || !slices.Equal(changes.Kits[0].Paths, []string{"pay.sh"}) || changes.NextStep == nil {
			t.Fatalf("comparison %+v", changes)
		}
		if held := countKind(eventKinds(t, f.st, f.ctx, f.task.ID), store.VerificationKitChangeHeldEvent); held > 1 || !atGate && held != 1 {
			t.Fatalf("%d hold events", held)
		}
		approved, err := f.d.ApproveVerificationKitChanges(f.person, f.task, f.decision(changes))
		if err != nil || approved.State != KitChangesApproved || approved.Approval.ApprovedBy != gateOperator.ID || approved.Approval.Reason == "" {
			t.Fatalf("approval %+v, %v", approved, err)
		}
		if atGate {
			// The kit approval is not a merge approval.
			if f.merges != 0 {
				t.Fatal("the kit approval merged a gated task")
			}
			if err := f.merge(); err != nil {
				t.Fatal(err)
			}
		}
		if current, _ := f.st.GetTask(f.ctx, f.task.ID); current.State != core.TaskMerged || f.merges != 1 {
			t.Fatalf("after the approval: %s, %d merges", current.State, f.merges)
		}
	}
}

func TestKitChangeLetsUnprotectedWorkMerge(t *testing.T) {
	for name, change := range map[string]func(*kitMergeFixture){
		"unchanged kit": func(f *kitMergeFixture) {
			f.kits.declare(kitHead, "# note\n"+kitFixtureManifest, map[string]string{"pay.sh": kitSHA("1")})
		},
		"new file": func(f *kitMergeFixture) {
			f.kits.declare(kitHead, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("1"), "refund.sh": kitSHA("3")})
		},
		"no approved kit": func(f *kitMergeFixture) { f.approvals.approved = nil },
		"kit absent from the base": func(f *kitMergeFixture) {
			f.kits.revisions[kitBranchPoint] = githubtrigger.VerificationDiscovery{State: "no_manifest"}
		},
	} {
		f := newKitMergeFixture(t, false)
		change(f)
		if err := f.merge(); err != nil || f.merges != 1 {
			t.Errorf("%s: %d merges, %v", name, f.merges, err)
		}
		if f.approvals.approved == nil && len(f.kits.reads) != 0 {
			t.Errorf("a repository without approved kits read %v", f.kits.reads)
		}
	}
}

func TestKitChangeApprovalRefusals(t *testing.T) {
	f := newKitMergeFixture(t, false)
	changes := f.read(t)
	good := f.decision(changes)
	refused := func(name string, ctx context.Context, decision VerificationKitChangeDecision, code string) {
		t.Helper()
		if _, err := f.d.ApproveVerificationKitChanges(ctx, f.task, decision); err == nil || refusalCode(err) != code {
			t.Errorf("%s: %v, want %q", name, err, code)
		}
		f.untouched(t, name)
	}
	for name, change := range map[string]func(*VerificationKitChangeDecision){
		"other digest": func(d *VerificationKitChangeDecision) { d.ChangeDigest = strings.Repeat("0", 64) },
		"other head":   func(d *VerificationKitChangeDecision) { d.HeadSHA = kitSHA("0") },
		"other base":   func(d *VerificationKitChangeDecision) { d.BaseSHA = kitSHA("0") },
	} {
		stale := good
		change(&stale)
		refused(name, f.person, stale, KitChangeStaleCode)
	}
	refused("system actor", f.ctx, good, "")
	refused("agent actor", store.WithActor(f.ctx, core.Actor{ID: "run:agent", Role: core.ActorAgent}), good, "")
	long := good
	long.Reason = strings.Repeat("r", store.VerificationKitReasonMax+1)
	refused("long reason", f.person, long, "")

	// Another scenario approval of the same content changes what is at stake.
	f.approvals.approve("vkp_second", kitBranchPoint, f.approvals.approved[0].KitDigest)
	refused("new scenario approval", f.person, good, KitChangeStaleCode)
	f.approvals.approved = f.approvals.approved[:1]

	// A new head needs its own decision.
	moved := kitSHA("d")
	f.kits.declare(moved, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("4")})
	f.pr.HeadSHA = moved
	refused("moved head", f.person, good, KitChangeStaleCode)
	f.pr.HeadSHA = kitHead

	// An event that Conveyor did not write for a person counts for nothing.
	event, err := store.VerificationKitChangeApprovalEvent(f.person, changes.change, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.AppendEvent(f.ctx, event); err != nil {
		t.Fatal(err)
	}
	if again := f.read(t); again.State != KitChangesApprovalRequired {
		t.Fatalf("an event of the system approved the change: %+v", again)
	}

	f.d.Store = failingKitEventStore{f.st}
	if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, good); err == nil {
		t.Fatal("a failed write approved the change")
	}
	f.d.Store = f.st
	if again := f.read(t); again.State != KitChangesApprovalRequired || f.merges != 0 {
		t.Fatalf("after a failed write: %+v, %d merges", again, f.merges)
	}
}

type failingKitEventStore struct{ store.Store }

func (s failingKitEventStore) AppendEvent(ctx context.Context, event core.Event) error {
	if event.Kind == store.VerificationKitChangeApprovedEvent {
		return errors.New("the event store is down")
	}
	return s.Store.AppendEvent(ctx, event)
}

// One decision answers every retry, and it stays with the exact change.
func TestKitChangeApprovalIsRecordedOnce(t *testing.T) {
	f := newKitMergeFixture(t, true)
	decision := f.decision(f.read(t))
	for range 2 {
		if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, decision); err != nil {
			t.Fatal(err)
		}
	}
	if n := countKind(eventKinds(t, f.st, f.ctx, f.task.ID), store.VerificationKitChangeApprovedEvent); n != 1 {
		t.Fatalf("%d decisions", n)
	}
	f.kits.declare(kitHead+"-2", kitFixtureManifest, map[string]string{"pay.sh": kitSHA("2")})
	f.pr.HeadSHA = kitHead + "-2"
	if changes := f.read(t); changes.State != KitChangesApprovalRequired {
		t.Fatalf("the decision covers another head: %+v", changes)
	}
}

// Missing evidence holds the merge, and the next read compares again.
func TestKitChangeHoldsWithoutEvidence(t *testing.T) {
	for name, breakIt := range map[string]func(*kitMergeFixture) (reason string, repair func()){
		"head unread": func(f *kitMergeFixture) (string, func()) {
			f.kits.revisions[kitHead] = githubtrigger.VerificationDiscovery{State: "rate_limited"}
			return "rate_limited", func() {
				f.kits.declare(kitHead, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("1")})
			}
		},
		"partial tree": func(f *kitMergeFixture) (string, func()) {
			f.kits.revisions[kitBranchPoint] = githubtrigger.VerificationDiscovery{State: "truncated"}
			return "truncated", func() {
				f.kits.declare(kitBranchPoint, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("2")})
			}
		},
		"no comparison": func(f *kitMergeFixture) (string, func()) {
			f.kits.bases = map[string]string{}
			return "comparison_unread", func() { f.kits.bases[kitBase] = kitHead }
		},
	} {
		f := newKitMergeFixture(t, false)
		reason, repair := breakIt(f)
		if err := f.merge(); refusalCode(err) != MergeKitChangesUnreadCode || !retryableMergeError(err) {
			t.Errorf("%s: %v", name, err)
		}
		f.untouched(t, name)
		changes := f.read(t)
		if changes.State != KitChangesUnavailable || changes.Reason != reason {
			t.Errorf("%s reads as %+v", name, changes)
		}
		if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, f.decision(changes)); refusalCode(err) != MergeKitChangesUnreadCode {
			t.Errorf("%s took an approval: %v", name, err)
		}
		repair()
		if err := f.merge(); err != nil || f.merges != 1 {
			t.Errorf("%s after the repair: %d merges, %v", name, f.merges, err)
		}
	}
	f := newKitMergeFixture(t, false)
	f.approvals.err = errors.New("the store is down")
	if err := f.merge(); !errors.Is(err, f.approvals.err) {
		t.Errorf("a failed store read: %v", err)
	}
	f.untouched(t, "failed store read")
}

// The comparison covers the whole pull request, whatever a review round read.
func TestKitChangeComparesTheWholeChange(t *testing.T) {
	f := newKitMergeFixture(t, false)
	judged := kitSHA("e")
	f.kits.declare(judged, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("2")})
	f.submitted(t, f.task.ID, map[string]any{"number": 7, "base_sha": kitBase, "head_sha": kitHead, "review_scope": store.ReviewScopeDelta, "review_baseline_sha": judged})
	if changes := f.read(t); changes.State != KitChangesApprovalRequired || changes.MergeBaseSHA != kitBranchPoint {
		t.Fatalf("a delta round hides the change: %+v", changes)
	}
	// The base branch moved on, and the change is still the same.
	later := kitSHA("f")
	f.kits.bases[later] = kitBranchPoint
	f.pr.BaseSHA = later
	if changes := f.read(t); changes.BaseSHA != kitBase {
		t.Fatalf("a moved base branch changed the pair: %+v", changes)
	}
	// The same edit reached the base branch, so the merge changes nothing.
	f.d.kitSnapshots = kitSnapshotCache{}
	f.kits.declare(later, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("2")})
	if changes := f.read(t); changes.State != KitChangesUnchanged {
		t.Fatalf("an old base branch was used: %+v", changes)
	}
	delete(f.kits.revisions, later)
	f.d.kitSnapshots = kitSnapshotCache{}
	// A refreshed head has no submission record of its own.
	f.kits.bases[later] = kitBranchPoint
	refreshed := kitSHA("a")
	f.kits.declare(refreshed, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("2")})
	f.pr.HeadSHA = refreshed
	if changes := f.read(t); changes.BaseSHA != kitBranchPoint || changes.HeadSHA != refreshed || changes.State != KitChangesApprovalRequired {
		t.Fatalf("refreshed head: %+v", changes)
	}
}

// kitGit builds the commits of a test with Git itself, so a merge gives what
// Git gives and not what the test expects of it.
type kitGit struct {
	t   *testing.T
	dir string
}

func newKitGit(t *testing.T) kitGit {
	g := kitGit{t, t.TempDir()}
	g.run("init", "--quiet", "--initial-branch=main")
	return g
}

func (g kitGit) run(args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Kit", "-c", "user.email=kit@example.test", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = g.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit replaces the whole tree on a branch, which starts at from when it is
// new. An empty manifest leaves the manifest out.
func (g kitGit) commit(branch, from, manifest string, files map[string]string) string {
	g.t.Helper()
	if from != "" {
		g.run("checkout", "--quiet", "-B", branch, from)
	}
	g.run("rm", "-r", "--quiet", "--ignore-unmatch", ".")
	files = maps.Clone(files)
	if manifest != "" {
		files[".conveyor/kits/manifest.yaml"] = manifest
	}
	for name, body := range files {
		path := filepath.Join(g.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			g.t.Fatal(err)
		}
	}
	g.run("add", "--all")
	g.run("commit", "--quiet", "--allow-empty", "--message", "tree")
	return g.run("rev-parse", "HEAD")
}

// merge makes the merge commit of head into base.
func (g kitGit) merge(base, head string) string {
	g.t.Helper()
	g.run("checkout", "--quiet", "--detach", base)
	g.run("merge", "--quiet", "--no-ff", "--no-edit", head)
	return g.run("rev-parse", "HEAD")
}

// discover reads one commit the way the GitHub discovery does.
func (g kitGit) discover(sha string) githubtrigger.VerificationDiscovery {
	g.t.Helper()
	found := githubtrigger.VerificationDiscovery{Revision: sha, State: "no_manifest", Trees: map[string][]verification.TreeEntry{}}
	entries := []verification.TreeEntry{}
	for _, line := range strings.Split(g.run("ls-tree", "-r", sha), "\n") {
		meta, path, _ := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		entries = append(entries, verification.TreeEntry{Mode: fields[0], Path: path, BlobOID: fields[2]})
		if path == ".conveyor/kits/manifest.yaml" {
			body := g.run("cat-file", "blob", fields[2])
			found.State, found.ManifestHash = "present", fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
			var err error
			if found.Manifest, err = verification.Parse(strings.NewReader(body), nil); err != nil {
				found.State = "malformed"
			}
		}
	}
	if found.Manifest == nil {
		return found
	}
	for _, kit := range found.Manifest.Kits {
		tree := []verification.TreeEntry{}
		for _, entry := range entries {
			if name, inside := strings.CutPrefix(entry.Path, kit.Path+"/"); inside {
				entry.Path = name
				tree = append(tree, entry)
			}
		}
		found.Trees[kit.ID] = tree
	}
	return found
}

// use serves the repository to the guard, with base as the current base branch
// and head as the pull request's head.
func (g kitGit) use(f *kitMergeFixture, number int, base, head string) {
	g.t.Helper()
	f.d.kitSnapshots = kitSnapshotCache{}
	f.d.DiscoverKits = func(_ context.Context, _, sha string) githubtrigger.VerificationDiscovery { return g.discover(sha) }
	f.d.MergeBase = func(_ context.Context, _, base, head string) (string, error) {
		return g.run("merge-base", base, head), nil
	}
	f.d.KitBaseHead = func(context.Context, string, string) (string, string) { return base, "present" }
	f.d.CommitParents = func(_ context.Context, _, sha string) ([]string, error) {
		return strings.Fields(g.run("show", "--no-patch", "--format=%P", sha)), nil
	}
	f.pr = githubtrigger.PullRequest{Number: number, State: "open", Mergeable: "MERGEABLE", BaseSHA: base, HeadSHA: head, MergeCommitSHA: g.merge(base, head), URL: "https://github.test/acme/app/pull/1"}
	f.merges = 0
}

const (
	kitScript = "#!/bin/sh\nset -e\necho start\npay --amount 10\ncheck receipt\ncheck ledger\necho done\n"
	kitNotes  = "Notes about the shop.\nThey have\nseveral lines\nof text.\n"
)

// Git decides what a merge gives. It carries an edit of a file to the place
// where the other side moved it, and it joins edits of both sides. The guard
// judges that result on both merge paths. An approved result stays protected
// after it merges.
//
// case: req-verification-kits AC-12.1
func TestKitChangeJudgesTheMergeThatGitMakes(t *testing.T) {
	const here, there = "kits/checkout/pay.sh", "kits/old/pay.sh"
	oldFolder := strings.Replace(kitFixtureManifest, "path: kits/checkout", "path: kits/old", 1)
	weak := strings.Replace(kitScript, "check receipt\n", "", 1)
	longer := strings.Replace(kitScript, "echo start", "echo begin", 1)
	slower := strings.Replace(kitFixtureManifest, "timeout_seconds: 30", "timeout_seconds: 31", 1)
	type tree struct {
		manifest string
		files    map[string]string
	}
	for name, c := range map[string]struct {
		fork, base, head tree
		// paths and exercises are the protected parts that the merge changes.
		paths, exercises []string
	}{
		"base renamed the script, head edits the old path": {
			tree{oldFolder, map[string]string{there: kitScript}}, tree{kitFixtureManifest, map[string]string{here: kitScript}}, tree{oldFolder, map[string]string{there: weak}}, []string{"pay.sh"}, nil},
		"base renamed and edited the script, head edits the old path": {
			tree{oldFolder, map[string]string{there: kitScript}}, tree{kitFixtureManifest, map[string]string{here: longer}}, tree{oldFolder, map[string]string{there: weak}}, []string{"pay.sh"}, nil},
		"base moved the script from outside every kit": {
			tree{"", map[string]string{"scripts/pay.sh": kitScript}}, tree{kitFixtureManifest, map[string]string{here: kitScript}}, tree{"", map[string]string{"scripts/pay.sh": weak}}, []string{"pay.sh"}, nil},
		"base renamed the script inside the kit": {
			tree{kitFixtureManifest, map[string]string{"kits/checkout/run.sh": kitScript}}, tree{kitFixtureManifest, map[string]string{here: kitScript}}, tree{kitFixtureManifest, map[string]string{"kits/checkout/run.sh": weak}}, []string{"pay.sh"}, nil},
		"both folders exist, base switched between them": {
			tree{oldFolder, map[string]string{there: kitScript, here: kitScript}}, tree{kitFixtureManifest, map[string]string{there: kitScript, here: kitScript}}, tree{oldFolder, map[string]string{there: kitScript, here: weak}}, []string{"pay.sh"}, nil},
		"base declared the kit later": {
			tree{"", map[string]string{here: kitScript}}, tree{kitFixtureManifest, map[string]string{here: kitScript}}, tree{"", map[string]string{here: weak}}, []string{"pay.sh"}, nil},
		"both sides edit the script": {
			tree{kitFixtureManifest, map[string]string{here: kitScript}}, tree{kitFixtureManifest, map[string]string{here: longer}}, tree{kitFixtureManifest, map[string]string{here: weak}}, []string{"pay.sh"}, nil},
		"both sides edit the manifest": {
			tree{kitFixtureManifest, map[string]string{here: kitScript}}, tree{strings.Replace(kitFixtureManifest, "name: Checkout", "name: Buying", 1), map[string]string{here: kitScript}}, tree{slower, map[string]string{here: kitScript}}, nil, []string{"pay"}},
		"head only edits another renamed file": {
			tree{oldFolder, map[string]string{there: kitScript, "docs/a.md": kitNotes}}, tree{kitFixtureManifest, map[string]string{here: kitScript, "docs/b.md": kitNotes}}, tree{oldFolder, map[string]string{there: kitScript, "docs/a.md": kitNotes + "More.\n"}}, nil, nil},
		"head only edits the folder that the kit left": {
			tree{oldFolder, map[string]string{there: kitScript, here: kitScript}}, tree{kitFixtureManifest, map[string]string{there: kitScript, here: kitScript}}, tree{oldFolder, map[string]string{there: weak, here: kitScript}}, nil, nil},
		"base renamed the script, head adds a file": {
			tree{oldFolder, map[string]string{there: kitScript}}, tree{kitFixtureManifest, map[string]string{here: kitScript}}, tree{oldFolder, map[string]string{there: kitScript, "README.md": kitNotes}}, nil, nil},
	} {
		for _, atGate := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/gate %t", name, atGate), func(t *testing.T) {
				f, g := newKitMergeFixture(t, atGate), newKitGit(t)
				for _, side := range []tree{c.fork, c.base, c.head} {
					side.files["app/main.txt"] = "app\n"
				}
				fork := g.commit("main", "", c.fork.manifest, c.fork.files)
				head := g.commit("change", fork, c.head.manifest, c.head.files)
				base := g.commit("main", fork, c.base.manifest, c.base.files)
				g.use(f, 7, base, head)
				// The task's reviewed head is a fixture name, so the pull request
				// keeps it and only the merge comes from Git.
				merged := f.pr.MergeCommitSHA
				f.pr.HeadSHA = kitHead
				f.d.MergeBase = func(context.Context, string, string, string) (string, error) { return fork, nil }
				f.d.CommitParents = func(context.Context, string, string) ([]string, error) { return []string{base, kitHead}, nil }
				f.d.RequestMerge = func(context.Context, string, int) error {
					f.merges++
					f.pr.Merged, f.pr.State = true, "closed"
					return nil
				}
				approved := g.discover(base)
				digest, err := verification.ContentDigest(approved.Manifest.Kits[0], approved.Trees["checkout"])
				if err != nil {
					t.Fatal(err)
				}
				f.approvals.approved = nil
				f.approvals.approve("vkp_current", base, digest)

				if len(c.paths)+len(c.exercises) == 0 {
					if changes := f.read(t); changes.State != KitChangesUnchanged {
						t.Fatalf("held: %+v", changes)
					}
					if err := f.merge(); err != nil || f.merges != 1 {
						t.Fatalf("%d merges, %v", f.merges, err)
					}
					return
				}
				if err := f.merge(); err == nil {
					t.Fatal("the change merged without a person")
				}
				f.untouched(t, name)
				changes := f.read(t)
				if changes.State != KitChangesApprovalRequired || !slices.Equal(changes.ApprovalIDs, []string{"vkp_current"}) ||
					!slices.Equal(changes.Kits[0].Paths, append([]string{}, c.paths...)) || !slices.Equal(changes.Kits[0].Exercises, append([]string{}, c.exercises...)) {
					t.Fatalf("comparison %+v", changes)
				}
				if len(c.paths) == 1 {
					if want := g.run("rev-parse", merged+":"+here); changes.Kits[0].Changes[0].After != "100755 "+want {
						t.Fatalf("records %q, and the merge gives %s", changes.Kits[0].Changes[0].After, want)
					}
				}
				if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, f.decision(changes)); err != nil {
					t.Fatal(err)
				}
				if atGate {
					if err := f.merge(); err != nil {
						t.Fatal(err)
					}
				}
				if f.merges != 1 {
					t.Fatalf("%d merges after the approval", f.merges)
				}

				// The next pull request starts from what merged and changes the
				// same part again.
				next := g.commit("next", merged, strings.Replace(g.run("show", merged+":.conveyor/kits/manifest.yaml")+"\n", "timeout_seconds: 31", "timeout_seconds: 32", 1),
					map[string]string{here: g.run("show", merged+":"+here) + "\nexit 0\n"})
				f.task = f.approvedTask(t, "kit-next", next)
				f.submitted(t, f.task.ID, map[string]any{"number": 8, "base_sha": merged, "head_sha": next})
				g.use(f, 8, merged, next)
				if err := f.merge(); !errors.Is(err, ErrKitChangeHeld) {
					t.Fatalf("the approved result is not protected: %v", err)
				}
				f.untouched(t, "second pull request")
				again := f.read(t)
				if len(c.paths) == 1 && !slices.Contains(again.Kits[0].Paths, "pay.sh") || len(c.exercises) == 1 && !slices.Contains(again.Kits[0].Exercises, "pay") {
					t.Fatalf("second comparison %+v", again)
				}
			})
		}
	}
}

// Only a test merge of the current base branch and this head is evidence.
// Until GitHub has one, the merge waits with a retry and takes no approval.
func TestKitChangeWaitsForTheCurrentTestMerge(t *testing.T) {
	for name, c := range map[string]struct {
		breakIt func(*kitMergeFixture)
		reason  string
	}{
		"old base": {func(f *kitMergeFixture) {
			f.d.KitBaseHead = func(_ context.Context, _, branch string) (string, string) {
				if branch != "main" {
					t.Errorf("reads branch %q", branch)
				}
				return kitSHA("f"), "present"
			}
		}, kitMergePending},
		"other head": {func(f *kitMergeFixture) {
			f.d.CommitParents = func(context.Context, string, string) ([]string, error) { return []string{kitBase, kitSHA("0")}, nil }
		}, kitMergePending},
		"no test merge": {func(f *kitMergeFixture) { f.pr.MergeCommitSHA = "" }, kitMergePending},
		"unread parents": {func(f *kitMergeFixture) {
			f.d.CommitParents = func(context.Context, string, string) ([]string, error) { return nil, errors.New("down") }
		}, "comparison_unread"},
		"unread base branch": {func(f *kitMergeFixture) {
			f.d.KitBaseHead = func(context.Context, string, string) (string, string) { return "", "rate_limited" }
		}, "rate_limited"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newKitMergeFixture(t, false)
			c.breakIt(f)
			err := f.merge()
			if refusalCode(err) != MergeKitChangesUnreadCode || !errors.Is(err, ErrCheckStatusUnread) {
				t.Fatal(err)
			}
			f.untouched(t, name)
			if current, err := f.st.GetTask(f.ctx, f.task.ID); err != nil || current.CheckStatusDeadline == nil {
				t.Fatalf("the merge waits without a deadline: %+v, %v", current.CheckStatusDeadline, err)
			}
			changes := f.read(t)
			if changes.State != KitChangesUnavailable || changes.Reason != c.reason || changes.NextStep == nil {
				t.Fatalf("%+v", changes)
			}
			if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, f.decision(changes)); refusalCode(err) != MergeKitChangesUnreadCode {
				t.Fatalf("approval: %v", err)
			}
		})
	}
	// GitHub makes the test merge again when a reader asks for the pull request.
	f := newKitMergeFixture(t, false)
	reads := 0
	f.d.CommitParents = func(context.Context, string, string) ([]string, error) {
		if reads++; reads == 1 {
			return []string{kitSHA("0"), kitHead}, nil
		}
		return []string{kitBase, kitHead}, nil
	}
	if changes := f.read(t); changes.State != KitChangesApprovalRequired || reads != 2 {
		t.Fatalf("after %d reads: %+v", reads, changes)
	}
	f.pr.Mergeable = "CONFLICTING"
	if changes := f.read(t); changes.State != KitChangesUnavailable || changes.Reason != kitMergeConflict {
		t.Fatalf("a conflict: %+v", changes)
	}
}

// A branch can have several pull requests, and the merge asks GitHub for one
// number. The guard judges that one on both merge paths, also when the lookup by
// branch starts to answer with another one of the same head.
//
// case: req-verification-kits AC-12.1
func TestKitChangeKeepsToThePullRequestThatMerges(t *testing.T) {
	const otherTip, otherMerge = "other-tip", "other-merge"
	for name, c := range map[string]struct {
		// again answers the second read of pull request 7.
		again  func(githubtrigger.PullRequest) githubtrigger.PullRequest
		state  string
		reason string
	}{
		"the original stays stale": {func(pr githubtrigger.PullRequest) githubtrigger.PullRequest { return pr }, KitChangesUnavailable, kitMergePending},
		"the original gets a current test merge": {func(pr githubtrigger.PullRequest) githubtrigger.PullRequest {
			pr.MergeCommitSHA = kitTestMerge + kitHead
			return pr
		}, KitChangesApprovalRequired, ""},
		"the original goes to the other branch": {func(pr githubtrigger.PullRequest) githubtrigger.PullRequest {
			pr.BaseRef, pr.MergeCommitSHA = "release", otherMerge
			return pr
		}, KitChangesUnavailable, kitBaseChanged},
		"another number answers": {func(pr githubtrigger.PullRequest) githubtrigger.PullRequest {
			pr.Number, pr.MergeCommitSHA = 8, otherMerge
			return pr
		}, KitChangesUnavailable, "pull_request_changed"},
	} {
		for _, atGate := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/gate %t", name, atGate), func(t *testing.T) {
				t.Parallel()
				f := newKitMergeFixture(t, atGate)
				original := f.pr
				original.BaseRef, original.MergeCommitSHA = "main", "stale-merge"
				other := original
				other.Number, other.BaseRef, other.MergeCommitSHA = 8, "release", otherMerge
				f.kits.revisions[otherTip] = githubtrigger.VerificationDiscovery{State: "no_manifest"}
				f.kits.revisions[otherMerge] = githubtrigger.VerificationDiscovery{State: "no_manifest"}
				f.kits.bases[otherTip] = otherTip
				lookups := 0
				f.d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
					// The other pull request opens right after the first read.
					if lookups++; lookups%2 == 1 {
						return original, nil
					}
					return other, nil
				}
				f.d.KitPullRequest = func(_ context.Context, _ string, number int) (githubtrigger.PullRequest, error) {
					if number != original.Number {
						t.Errorf("reads pull request %d", number)
					}
					return c.again(original), nil
				}
				f.d.KitBaseHead = func(_ context.Context, _, branch string) (string, string) {
					return map[string]string{"main": kitBase, "release": otherTip}[branch], "present"
				}
				f.d.CommitParents = func(_ context.Context, _, sha string) ([]string, error) {
					return map[string][]string{"stale-merge": {kitSHA("0"), kitHead}, otherMerge: {otherTip, kitHead}, kitTestMerge + kitHead: {kitBase, kitHead}}[sha], nil
				}
				if err := f.merge(); err == nil {
					t.Fatal("the change merged")
				}
				f.untouched(t, name)
				if !atGate {
					lookups = 0
					if err := f.d.MergeApprovedTask(f.person, f.task, gateOperator); err == nil {
						t.Fatal("the operator merged the change")
					}
					f.untouched(t, name+", operator")
				}
				lookups = 0
				changes := f.read(t)
				if changes.State != c.state || changes.Reason != c.reason || changes.PullRequest != original.Number {
					t.Fatalf("%+v", changes)
				}
			})
		}
	}
	// The first read can already name another branch.
	for _, atGate := range []bool{true, false} {
		f := newKitMergeFixture(t, atGate)
		f.pr.BaseRef = "release"
		if err := f.merge(); err == nil {
			t.Fatal("a pull request to another branch merged")
		}
		f.untouched(t, "another branch")
		if changes := f.read(t); changes.Reason != kitBaseChanged || changes.NextStep == nil {
			t.Fatalf("%+v", changes)
		}
	}
}

// The base can hold more than a person approved. The approved commit shows
// which part stays protected.
func TestKitChangeProtectsTheApprovedPartOfAGrownKit(t *testing.T) {
	f := newKitMergeFixture(t, false)
	source := kitSHA("9")
	f.approvals.approved = nil
	f.approvals.approve("vkp_first", source, f.kits.declare(source, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("1")}))
	f.kits.declare(kitBranchPoint, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("1"), "refund.sh": kitSHA("3")})
	if changes := f.read(t); changes.State != KitChangesApprovalRequired || !slices.Equal(changes.Kits[0].Paths, []string{"pay.sh"}) {
		t.Fatalf("the grown kit lost its protection: %+v", changes)
	}
	// Nobody can tell what was approved when the commit is gone or no longer
	// matches its digest.
	f.d.kitSnapshots = kitSnapshotCache{}
	delete(f.kits.revisions, source)
	if changes := f.read(t); !slices.Equal(changes.Kits[0].Paths, []string{"pay.sh", "refund.sh"}) {
		t.Fatalf("a missing source commit narrowed the protection: %+v", changes)
	}
	f.kits.revisions[source] = githubtrigger.VerificationDiscovery{State: "transport"}
	if changes := f.read(t); changes.State != KitChangesUnavailable {
		t.Fatalf("an unread source commit: %+v", changes)
	}
}

// A replacement that a person approved is protected after it merges.
func TestKitChangeKeepsProtectingAnApprovedReplacement(t *testing.T) {
	f := newKitMergeFixture(t, false)
	if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, f.decision(f.read(t))); err != nil || f.merges != 1 {
		t.Fatalf("%d merges, %v", f.merges, err)
	}
	next := kitSHA("5")
	f.task = f.approvedTask(t, "kit-next", next)
	f.submitted(t, f.task.ID, map[string]any{"number": 8, "base_sha": kitSHA("6"), "head_sha": next})
	f.kits.bases[kitSHA("6")] = kitHead
	f.kits.declare(next, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("7")})
	f.pr = githubtrigger.PullRequest{Number: 8, State: "open", Mergeable: "MERGEABLE", BaseSHA: kitSHA("6"), MergeCommitSHA: kitTestMerge, HeadSHA: next}
	f.merges = 0
	changes := f.read(t)
	if changes.State != KitChangesApprovalRequired || !slices.Equal(changes.Kits[0].Paths, []string{"pay.sh"}) {
		t.Fatalf("the replacement is not protected: %+v", changes)
	}
	if err := f.merge(); !errors.Is(err, ErrKitChangeHeld) {
		t.Fatal(err)
	}
	f.untouched(t, "second pull request")
}

func TestSubmittedKitChangesReportsAHoldOnce(t *testing.T) {
	f := newKitMergeFixture(t, false)
	for range 2 {
		if held := f.d.SubmittedKitChanges(f.ctx, f.task.ID); held == nil || held.State != KitChangesApprovalRequired {
			t.Fatalf("held %+v", held)
		}
	}
	if n := countKind(eventKinds(t, f.st, f.ctx, f.task.ID), store.VerificationKitChangeHeldEvent); n != 1 {
		t.Fatalf("%d hold events", n)
	}
	f.kits.declare(kitHead, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("1")})
	f.d.kitSnapshots = kitSnapshotCache{}
	if held := f.d.SubmittedKitChanges(f.ctx, f.task.ID); held != nil {
		t.Fatalf("an unchanged kit is held: %+v", held)
	}
}
