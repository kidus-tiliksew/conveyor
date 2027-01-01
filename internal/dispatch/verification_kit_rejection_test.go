package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

func (f *kitMergeFixture) action(t *testing.T) nextaction.NextAction {
	t.Helper()
	action, err := store.ReadNextAction(f.ctx, f.st, f.task.ID, store.NextActionOptions{CompactOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	return action
}

// decides reports whether both forms of the next action ask about the change.
func (f *kitMergeFixture) decides(t *testing.T) bool {
	t.Helper()
	full, err := store.ReadNextAction(f.ctx, f.st, f.task.ID, store.NextActionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	compact := f.action(t)
	if full.Kind != compact.Kind {
		t.Fatalf("full read %s, compact read %s", full.Kind, compact.Kind)
	}
	return full.Kind == nextaction.KindKitChange
}

func (f *kitMergeFixture) weaken(blob string) {
	f.kits.declare(kitHead, kitFixtureManifest, map[string]string{"pay.sh": kitSHA(blob)})
	f.d.kitSnapshots = kitSnapshotCache{}
}

func (f *kitMergeFixture) observations(t *testing.T) []string {
	t.Helper()
	events, err := f.st.ListVerificationKitChangeEvents(f.ctx, []string{f.task.ID})
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, event := range events[f.task.ID] {
		out = append(out, strings.TrimPrefix(event.Kind, "verification_kit.change_"))
	}
	return out
}

// The record follows the latest comparison at one head. Missing evidence says
// nothing, and a change that returns after another one asks again.
func TestKitChangeRecordFollowsTheLatestComparison(t *testing.T) {
	f := newKitMergeFixture(t, false)
	step := func(name, kind string, want ...string) {
		t.Helper()
		f.d.SubmittedKitChanges(f.ctx, f.task.ID)
		if got := f.observations(t); !slices.Equal(got, want) {
			t.Fatalf("%s: records %v, want %v", name, got, want)
		}
		if got := f.action(t); got.Kind != kind {
			t.Fatalf("%s: next action %s, want %s", name, got.Kind, kind)
		}
	}
	step("first change", nextaction.KindKitChange, "held")
	first := f.action(t).Details.KitChange.ChangeDigest
	step("same change", nextaction.KindKitChange, "held")
	f.weaken("3")
	step("another change", nextaction.KindKitChange, "held", "held")
	if f.action(t).Details.KitChange.ChangeDigest == first {
		t.Fatal("the older change still waits")
	}
	f.weaken("2")
	step("the first change again", nextaction.KindKitChange, "held", "held", "held")
	if f.action(t).Details.KitChange.ChangeDigest != first {
		t.Fatal("the returned change does not wait")
	}
	pr := f.pr
	f.pr.Mergeable = "CONFLICTING"
	step("no evidence", nextaction.KindMerging, "held", "held", "held", "unread")
	step("still no evidence", nextaction.KindMerging, "held", "held", "held", "unread")
	f.untouched(t, "no evidence")
	f.pr = pr
	step("evidence again", nextaction.KindKitChange, "held", "held", "held", "unread", "held")
	if f.action(t).Details.KitChange.ChangeDigest != first {
		t.Fatal("the same change came back as another one")
	}
	f.weaken("1")
	step("restored", nextaction.KindMerging, "held", "held", "held", "unread", "held", "cleared")
	step("still restored", nextaction.KindMerging, "held", "held", "held", "unread", "held", "cleared")
}

// A comparison without evidence hides the question, which nobody could answer.
// The merge stays held, and Conveyor compares again by itself when it is the
// one that merges.
func TestKitChangeHidesTheQuestionWithoutEvidence(t *testing.T) {
	for _, mergeApproval := range []bool{false, true} {
		for name, compare := range map[string]func(*kitMergeFixture) error{
			"merge": func(f *kitMergeFixture) error {
				if f.task.MergeApproval {
					// The guard of a person's merge, without the approval record
					// that the whole act needs.
					pr, _ := f.d.ViewPullRequest(f.ctx, "acme/app", "")
					return f.d.refuseKitChangesLocked(f.person, f.task, mergeAct{operator: &gateOperator}, "acme/app", pr)
				}
				return f.merge()
			},
			"page read": func(f *kitMergeFixture) error {
				_, err := f.d.ReadMergeReadiness(f.person, f.task)
				return err
			},
		} {
			t.Run(fmt.Sprintf("%s/gate %t", name, mergeApproval), func(t *testing.T) {
				f := newKitMergeFixture(t, false)
				if mergeApproval {
					gated := f.task
					gated.ID, gated.Branch, gated.MergeApproval = "kit-approved", "conveyor/kit-approved", true
					if err := f.st.CreateTask(f.ctx, gated); err != nil {
						t.Fatal(err)
					}
					f.task = gated
					f.submitted(t, gated.ID, map[string]any{"number": 7, "base_sha": kitBase, "head_sha": kitHead})
				}
				f.d.SubmittedKitChanges(f.ctx, f.task.ID)
				if !f.decides(t) {
					t.Fatal("the change does not wait")
				}
				decision := f.decision(f.read(t))
				parents := f.d.CommitParents
				f.d.CommitParents = func(context.Context, string, string) ([]string, error) { return []string{kitSHA("0"), kitHead}, nil }
				if err := compare(f); name == "merge" && refusalCode(err) != MergeKitChangesUnreadCode || name != "merge" && err != nil {
					t.Fatal(err)
				}
				f.untouched(t, "no evidence")
				if f.decides(t) {
					t.Fatal("the question stays without evidence")
				}
				if _, err := f.d.RejectVerificationKitChanges(f.person, f.task, decision); refusalCode(err) != MergeKitChangesUnreadCode {
					t.Fatalf("rejection: %v", err)
				}
				current, err := f.st.GetTask(f.ctx, f.task.ID)
				if err != nil {
					t.Fatal(err)
				}
				if due, _, err := f.d.checkReadRetryDue(f.ctx, current); err != nil || due == mergeApproval {
					t.Fatalf("a retry is due: %t, %v", due, err)
				}

				f.d.CommitParents = parents
				if mergeApproval {
					_ = compare(f)
				} else if err := f.d.readAndMergeIfRetryDue(f.ctx, f.task.ID); !errors.Is(err, ErrKitChangeHeld) {
					t.Fatalf("the retry: %v", err)
				}
				f.untouched(t, "evidence again")
				if !f.decides(t) || f.action(t).Details.KitChange.ChangeDigest != decision.ChangeDigest {
					t.Fatal("the question did not come back")
				}
			})
		}
	}
}

type failingDeadlineStore struct {
	store.Store
	failures int
}

func (s *failingDeadlineStore) RecordCheckStatusDeadline(ctx context.Context, id, head string, deadline time.Time, event core.Event) (bool, error) {
	if s.failures > 0 {
		s.failures--
		return false, errors.New("the deadline write is down")
	}
	return s.Store.RecordCheckStatusDeadline(ctx, id, head, deadline, event)
}

// A read can hide the question and then fail to record the retry. The next
// read completes it, and further reads add nothing.
func TestKitChangeRetrySurvivesAFailedWrite(t *testing.T) {
	f := newKitMergeFixture(t, false)
	f.d.SubmittedKitChanges(f.ctx, f.task.ID)
	f.d.CommitParents = func(context.Context, string, string) ([]string, error) { return []string{kitSHA("0"), kitHead}, nil }
	f.d.Store = &failingDeadlineStore{Store: f.st, failures: 1}
	due := func() bool {
		t.Helper()
		current, err := f.st.GetTask(f.ctx, f.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		found, _, err := f.d.checkReadRetryDue(f.ctx, current)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if _, err := f.d.ReadMergeReadiness(f.person, f.task); err == nil || due() || f.decides(t) {
		t.Fatalf("the failed write: %v", err)
	}
	if _, err := f.d.ReadMergeReadiness(f.person, f.task); err != nil || !due() {
		t.Fatalf("the next read arranged no retry: %v", err)
	}
	written := eventKinds(t, f.st, f.ctx, f.task.ID)
	if _, err := f.d.ReadMergeReadiness(f.person, f.task); err != nil || !due() {
		t.Fatal(err)
	}
	if again := eventKinds(t, f.st, f.ctx, f.task.ID); !slices.Equal(written, again) {
		t.Fatalf("a repeated read wrote %v", again[len(written):])
	}
	// Retries that ended must not keep the question hidden for good.
	if err := f.d.recordCheckReadRetriesEnded(f.ctx, f.task.ID, 6); err != nil || due() {
		t.Fatalf("the retries did not end: %v", err)
	}
	if _, err := f.d.ReadMergeReadiness(f.person, f.task); err != nil || !due() {
		t.Fatalf("a read after the last retry arranged no new one: %v", err)
	}
}

// GitHub can finish a pull request before Conveyor hears of it. The task still
// reads as approved then, and a rejection must not start a correction.
func TestKitChangeRejectionAfterGitHubFinished(t *testing.T) {
	for name, finish := range map[string]func(*kitMergeFixture){
		"merged": func(f *kitMergeFixture) {
			f.pr.Merged, f.pr.State, f.pr.MergeCommitSHA = true, "closed", kitTestMerge
		},
		"closed": func(f *kitMergeFixture) { f.pr.State = "closed" },
		"merged between two reads": func(f *kitMergeFixture) {
			f.pr.MergeCommitSHA = ""
			f.d.KitPullRequest = func(ctx context.Context, repo string, _ int) (githubtrigger.PullRequest, error) {
				f.pr.Merged, f.pr.State, f.pr.MergeCommitSHA = true, "closed", kitTestMerge
				return f.d.ViewPullRequest(ctx, repo, "")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKitMergeFixture(t, false)
			f.d.Cfg.MaxBounces = 3
			f.d.SubmittedKitChanges(f.ctx, f.task.ID)
			decision := f.decision(f.read(t))
			finish(f)
			before := eventKinds(t, f.st, f.ctx, f.task.ID)
			if _, err := f.d.RejectVerificationKitChanges(f.person, f.task, decision); refusalCode(err) != KitChangePullRequestDoneCode {
				t.Fatal(err)
			}
			if after := eventKinds(t, f.st, f.ctx, f.task.ID); !slices.Equal(before, after) {
				t.Fatalf("wrote %v", after[len(before):])
			}
			current, err := f.st.GetTask(f.ctx, f.task.ID)
			if err != nil || current.State != core.TaskApproved || current.ApprovedHeadSHA != kitHead {
				t.Fatalf("task %+v, %v", current, err)
			}
			jobs, err := f.st.ListJobs(f.ctx, f.task.ID)
			if err != nil || len(jobs) != 0 {
				t.Fatalf("jobs %+v, %v", jobs, err)
			}
		})
	}
}

// One pull request can remove a whole kit, change an exercise, and change a
// file of another kit. The person gets one question that names every kit.
func TestKitChangeNamesEveryAffectedKit(t *testing.T) {
	f := newKitMergeFixture(t, false)
	second := kitFixtureManifest[strings.Index(kitFixtureManifest, "  - id: checkout"):]
	second = strings.ReplaceAll(strings.Replace(second, "id: checkout", "id: refund", 1), "kits/checkout", "kits/refund")
	refund := func(sha string) {
		found := f.kits.revisions[sha]
		found.Trees["refund"] = []verification.TreeEntry{{Mode: "100755", Path: "pay.sh", BlobOID: kitSHA("8")}}
		f.kits.revisions[sha] = found
	}
	f.approvals.approved = nil
	f.approvals.approve("vkp_checkout", kitBranchPoint, f.kits.declare(kitBranchPoint, kitFixtureManifest+second, map[string]string{"pay.sh": kitSHA("1")}))
	refund(kitBranchPoint)
	base := f.kits.revisions[kitBranchPoint]
	digest, err := verification.ContentDigest(base.Manifest.Kits[1], base.Trees["refund"])
	if err != nil {
		t.Fatal(err)
	}
	f.approvals.approve("vkp_refund", kitBranchPoint, digest)
	f.approvals.approved[1].KitID = "refund"
	f.kits.declare(kitHead, strings.Replace(kitFixtureManifest, "timeout_seconds: 30", "timeout_seconds: 31", 1), map[string]string{"pay.sh": kitSHA("2")})
	f.d.kitSnapshots = kitSnapshotCache{}

	f.d.SubmittedKitChanges(f.ctx, f.task.ID)
	got := f.action(t)
	if got.Kind != nextaction.KindKitChange || !slices.Equal(got.Details.KitChange.Kits, []string{"checkout", "refund"}) || !strings.Contains(got.Summary, "checkout, refund") || len(got.Choices) != 2 {
		t.Fatalf("next action %+v", got)
	}
	changes := f.read(t)
	if len(changes.Kits) != 2 || !slices.Equal(changes.Kits[0].Paths, []string{"pay.sh"}) || !slices.Equal(changes.Kits[0].Exercises, []string{"pay"}) {
		t.Fatalf("comparison %+v", changes.Kits)
	}
	if records := f.observations(t); !slices.Equal(records, []string{"held"}) {
		t.Fatalf("records %v", records)
	}
}

// A submission that could not compare leaves no record. A failed check must
// not hide the change from the person then, and the check hold itself stays.
func TestKitChangeIsSeenBehindAFailedCheck(t *testing.T) {
	f := newKitMergeFixture(t, false)
	f.d.ReadCommitChecks = func(context.Context, string, string) (githubtrigger.CheckStatus, error) {
		return githubtrigger.CheckStatus{Checks: []githubtrigger.Check{{Name: "e2e", State: githubtrigger.CheckFailed}}}, nil
	}
	if err := f.merge(); !errors.Is(err, ErrCheckStatusHeld) {
		t.Fatal(err)
	}
	f.untouched(t, "failed check")
	if got := f.action(t); got.Kind != nextaction.KindKitChange || len(got.Details.Secondary) == 0 || got.Details.Secondary[0].Kind != nextaction.KindCheckHold {
		t.Fatalf("next action %+v", got)
	}
}

// case: req-verification-kits AC-12.1
func TestKitChangeRejectionRefusals(t *testing.T) {
	f := newKitMergeFixture(t, false)
	good := f.decision(f.read(t))
	refused := func(name string, ctx context.Context, decision VerificationKitChangeDecision, code string) {
		t.Helper()
		before := eventKinds(t, f.st, f.ctx, f.task.ID)
		if _, err := f.d.RejectVerificationKitChanges(ctx, f.task, decision); err == nil || refusalCode(err) != code {
			t.Errorf("%s: %v, want %q", name, err, code)
		}
		if after := eventKinds(t, f.st, f.ctx, f.task.ID); !slices.Equal(before, after) {
			t.Errorf("%s wrote %v", name, after[len(before):])
		}
		if f.merges != 0 {
			t.Fatalf("%s merged", name)
		}
	}
	for name, edit := range map[string]func(*VerificationKitChangeDecision){
		"other digest": func(d *VerificationKitChangeDecision) { d.ChangeDigest = strings.Repeat("0", 64) },
		"other head":   func(d *VerificationKitChangeDecision) { d.HeadSHA = kitSHA("0") },
		"other base":   func(d *VerificationKitChangeDecision) { d.BaseSHA = kitSHA("0") },
	} {
		stale := good
		edit(&stale)
		refused(name, f.person, stale, KitChangeStaleCode)
	}
	blank := good
	blank.Reason = " "
	refused("no reason", f.person, blank, "")
	refused("system actor", f.ctx, good, "")
	refused("agent actor", store.WithActor(f.ctx, core.Actor{ID: "run:agent", Role: core.ActorAgent}), good, "")

	// The pull request moved after the approval of its review.
	moved := kitSHA("d")
	f.kits.declare(moved, kitFixtureManifest, map[string]string{"pay.sh": kitSHA("4")})
	f.pr.HeadSHA = moved
	refused("moved head", f.person, f.decision(f.read(t)), KitChangeStaleCode)
	f.pr.HeadSHA = kitHead
	f.pr.Mergeable = "CONFLICTING"
	refused("no evidence", f.person, good, MergeKitChangesUnreadCode)
	f.pr.Mergeable = "MERGEABLE"
	f.weaken("1")
	refused("restored kit", f.person, good, KitChangeNotRequiredCode)
	f.weaken("2")

	gated := newKitMergeFixture(t, true)
	if _, err := gated.d.RejectVerificationKitChanges(gated.person, gated.task, gated.decision(gated.read(t))); refusalCode(err) != KitChangeNotApprovedCode {
		t.Fatalf("before the merge approval: %v", err)
	}
	gated.untouched(t, "before the merge approval")

	// An approval that could not merge yet still decides the change.
	f.pr.MergeableState = ""
	f.d.RequestMerge = func(context.Context, string, int) error { return errors.New("GitHub is down") }
	if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, good); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.RejectVerificationKitChanges(f.person, f.task, good); refusalCode(err) != KitChangeDecidedCode {
		t.Fatalf("after an approval: %v", err)
	}
}

// A rejection is the last word until the agent submits again. The same content
// then waits for a person as a new question, and that person can accept it.
func TestKitChangeAsksAgainAfterANewSubmission(t *testing.T) {
	f := newKitMergeFixture(t, false)
	f.d.Cfg.MaxBounces = 3
	if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: f.task.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 1, "verdict": "approve", "approved_head_sha": kitHead})}); err != nil {
		t.Fatal(err)
	}
	decision := f.decision(f.read(t))
	rejected, err := f.d.RejectVerificationKitChanges(f.person, f.task, decision)
	if err != nil || rejected.State != core.TaskQueued {
		t.Fatalf("%s, %v", rejected.State, err)
	}
	if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, decision); refusalCode(err) != KitChangeRejectedCode {
		t.Fatalf("an approval after the rejection: %v", err)
	}
	if got, want := f.observations(t), []string{"held", "rejected"}; !slices.Equal(got, want) {
		t.Fatalf("records %v, want %v", got, want)
	}
	// Conveyor looks at the pull request again before the agent did any work.
	// The earlier review must not merge it, also when the base branch takes the
	// same edit and no kit change is left.
	if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: f.task.ID, Kind: store.VerificationKitChangeHeldEvent, Payload: core.JSONPayload(store.VerificationKitChangeObservation{
		Repository: "app", PullRequest: 7, BaseSHA: decision.BaseSHA, HeadSHA: decision.HeadSHA, ChangeDigest: decision.ChangeDigest, Kits: []string{"checkout"},
	})}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, decision); refusalCode(err) != KitChangeRejectedCode {
		t.Fatalf("an approval after another comparison: %v", err)
	}
	f.weaken("1")
	if _, err := f.d.ReconcileMergeReadiness(f.ctx); err != nil {
		t.Fatal(err)
	}
	// A page that loaded the approved task just before the rejection reads a
	// moved head. It must not start a review beside the agent's correction.
	f.pr.HeadSHA = kitSHA("d")
	before := eventKinds(t, f.st, f.ctx, f.task.ID)
	if _, err := f.d.ReadMergeReadiness(f.person, f.task); err != nil {
		t.Fatal(err)
	}
	if after := eventKinds(t, f.st, f.ctx, f.task.ID); !slices.Equal(before, after) {
		t.Fatalf("the late read wrote %v", after[len(before):])
	}
	f.pr.HeadSHA = kitHead
	if now, err := f.st.GetTask(f.ctx, f.task.ID); err != nil || now.State != core.TaskQueued || f.merges != 0 {
		t.Fatalf("the sweep: %s, %d merges, %v", now.State, f.merges, err)
	}
	f.weaken("2")
	f.submitted(t, f.task.ID, map[string]any{"number": 7, "base_sha": kitBase, "head_sha": kitHead})
	if held := f.d.SubmittedKitChanges(f.ctx, f.task.ID); held == nil || held.State != KitChangesApprovalRequired {
		t.Fatalf("held %+v", held)
	}
	if got, want := f.observations(t), []string{"held", "rejected", "held"}; !slices.Equal(got, want) {
		t.Fatalf("records %v, want %v", got, want)
	}
	if _, err := f.d.ApproveVerificationKitChanges(f.person, f.task, decision); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatal("an unreviewed resubmission merged")
	}
}

// Two people decide at the same time. One decision stands, the task leaves at
// most once, and a rejected change never merges.
func TestKitChangeCompetingDecisions(t *testing.T) {
	for range 10 {
		f := newKitMergeFixture(t, false)
		f.d.Cfg.MaxBounces = 3
		decision := f.decision(f.read(t))
		var approve, reject error
		var wait sync.WaitGroup
		wait.Add(2)
		go func() {
			defer wait.Done()
			_, approve = f.d.ApproveVerificationKitChanges(f.person, f.task, decision)
		}()
		go func() {
			defer wait.Done()
			_, reject = f.d.RejectVerificationKitChanges(f.person, f.task, decision)
		}()
		wait.Wait()
		task, err := f.st.GetTask(f.ctx, f.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		bounces := countKind(eventKinds(t, f.st, f.ctx, f.task.ID), "pipeline.bounced")
		switch {
		case reject == nil:
			if refusalCode(approve) != KitChangeRejectedCode || task.State != core.TaskQueued || task.NextStage != core.StageImplement || f.merges != 0 || bounces != 1 {
				t.Fatalf("rejected: %s, %d merges, %d bounces, approval %v", task.State, f.merges, bounces, approve)
			}
		case approve == nil:
			if task.State == core.TaskQueued || bounces != 0 {
				t.Fatalf("approved: %s, %d bounces, rejection %v", task.State, bounces, reject)
			}
		default:
			t.Fatalf("nobody decided: %v, %v", approve, reject)
		}
	}
}
