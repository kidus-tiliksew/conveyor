package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// nextRound opens another context with its own running attempt under the same
// claim, so the rows of v become an earlier round of the same task.
func (v verificationFixture) nextRound(t *testing.T, key string) verificationFixture {
	t.Helper()
	v.contextID, v.runID = "", ""
	v.contextID = v.apply(t, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: key, Context: &store.VerificationContext{Revisions: v.revisions, GoverningPins: v.pins}}).ID
	// Its own obligation lets both rounds' attempts run at the same time.
	id := "ordinary-" + key
	v.subject = recoveryFixtureRegister(t, &v, store.VerificationObligation{ID: id, Description: "Observe the test state", Sources: []store.VerificationCitation{{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}}, Contract: verification.Exercise{ID: id, Kind: "script", Argv: []string{"true"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read-only observation", Operations: []verification.Operation{{ID: "step", TargetBinding: "fixture"}}}})
	v.start(t, key+"-start")
	return v
}

func (v *verificationFixture) evidenceCommand(items ...core.VerificationEvidence) store.VerificationCommand {
	c := store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: items[0].SubmissionKey}
	for _, e := range items {
		c.Evidence = append(c.Evidence, verificationBytes(e))
	}
	return v.command(c)
}

func (v *verificationFixture) save(t *testing.T, id, value string) store.VerificationReceipt {
	t.Helper()
	return v.apply(t, v.evidenceCommand(v.envelope(id, id, value)))
}

func (v *verificationFixture) openPullRequest(t *testing.T, repository string, number int) {
	t.Helper()
	requireOK(t, v.x.Backend.RecordVerificationPullRequest(v.ctx, core.Event{TaskID: v.access.TaskID, JobID: v.access.WorkOrderID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": repository, "number": number, "head_sha": strings.Repeat("a", 40)})}))
}

// finalize uploads data and returns the reference evidence may name.
func (v *verificationFixture) finalize(t *testing.T, upload, sanitation string, data []byte) core.VerificationArtifactReference {
	t.Helper()
	v.apply(t, store.VerificationCommand{Kind: store.VerificationStageChunk, Chunk: &store.VerificationUploadChunk{UploadID: upload, Content: data}})
	id := v.apply(t, store.VerificationCommand{Kind: store.VerificationFinalizeArtifact, Key: upload, Artifacts: []store.VerificationArtifactInput{{UploadID: upload, Name: upload + ".txt", ContentType: "text/plain", SizeBytes: int64(len(data)), SHA256: verificationSHA(data), SanitationRecord: sanitation}}}).ArtifactIDs[0]
	return core.VerificationArtifactReference{ArtifactID: id, SHA256: id, MediaType: "text/plain"}
}

// refuseSave requires the refusal and proves it left the task unchanged.
func (v *verificationFixture) refuseSave(t *testing.T, name string, c store.VerificationCommand, want error) {
	t.Helper()
	before := v.snapshot(t)
	events, err := v.x.Backend.ListEvents(v.ctx, v.access.TaskID)
	requireOK(t, err)
	if _, err = v.x.Backend.ApplyVerification(v.ctx, c); !errors.Is(err, want) {
		t.Fatalf("%s: %v, want %v", name, err, want)
	}
	after, err := v.x.Backend.ListEvents(v.ctx, v.access.TaskID)
	requireOK(t, err)
	if len(after) != len(events) || !reflect.DeepEqual(before, v.snapshot(t)) {
		t.Fatalf("%s: the refused save changed the task", name)
	}
}

// runVerificationNarrowSave proves a save decides the same from the earlier
// rows it needs, whether or not the backend reads every body.
func runVerificationNarrowSave(t *testing.T, x Fixture) {
	t.Run("EarlierRoundArtifact", func(t *testing.T) {
		first := newVerificationFixture(t, x)
		data := []byte("shared capture bytes")
		// The two uploads hold equal bytes. The lower upload ID decides the
		// stored policy, although it was finalized last.
		first.finalize(t, "upload-b", "attested by b", data)
		ref := first.finalize(t, "upload-a", "attested by a", data)
		e := first.envelope("artifact-first", "artifact-first", "capture")
		e.Artifacts = []core.VerificationArtifactReference{ref}
		first.apply(t, first.evidenceCommand(e))
		first.save(t, "artifact-plain", "no artifact")
		second := first.nextRound(t, "artifact-second-round")
		e = second.envelope("artifact-second", "artifact-second", "capture")
		e.Artifacts = []core.VerificationArtifactReference{ref}
		second.apply(t, second.evidenceCommand(e))
		for _, round := range []verificationFixture{first, second} {
			found := false
			for _, record := range round.snapshot(t).Evidence {
				if len(record.Envelope.Artifacts) == 0 {
					continue
				}
				found = true
				if len(record.ArtifactPolicies) != 1 || record.ArtifactPolicies[0].SanitationRecord != "attested by a" {
					t.Fatalf("%s policy = %+v", record.Envelope.ID, record.ArtifactPolicies)
				}
			}
			if !found {
				t.Fatal("the round kept no evidence with the artifact")
			}
		}
		unknown := second.envelope("artifact-unknown", "artifact-unknown", "capture")
		unknown.Artifacts = []core.VerificationArtifactReference{{ArtifactID: verificationSHA([]byte("never saved")), SHA256: verificationSHA([]byte("never saved")), MediaType: "text/plain"}}
		second.refuseSave(t, "unknown artifact", second.evidenceCommand(unknown), store.ErrVerificationAccess)
	})
	t.Run("EarlierRoundIdentities", func(t *testing.T) {
		first := newVerificationFixture(t, x)
		first.save(t, "identity-first", "observed")
		second := first.nextRound(t, "identity-second-round")
		linked := second.evidenceCommand(second.envelope("identity-second", "identity-second", "observed"))
		linked.Links = []store.VerificationEvidenceLink{{From: "identity-second", To: "identity-first"}}
		second.apply(t, linked)
		if links := second.snapshot(t).Links; len(links) != 1 || links[0].To != "identity-first" {
			t.Fatalf("links = %+v", links)
		}
		second.refuseSave(t, "duplicate evidence ID", second.evidenceCommand(second.envelope("identity-first", "identity-again", "observed")), store.ErrVerificationConflict)
		missing := second.evidenceCommand(second.envelope("identity-third", "identity-third", "observed"))
		missing.Links = []store.VerificationEvidenceLink{{From: "identity-third", To: "identity-missing"}}
		second.refuseSave(t, "link to missing evidence", missing, store.ErrVerificationAccess)
	})
	t.Run("OtherOwnerEvidence", func(t *testing.T) {
		elsewhere := x
		elsewhere.Workspace = "verification-other-" + core.NewTaskID()
		elsewhere.Context = store.WithWorkspace(x.Context, elsewhere.Workspace)
		_, err := x.Backend.BootstrapWorkspaceConfig(elsewhere.Context, &config.Config{Workspace: elsewhere.Workspace, Repos: x.Config.Repos, Routing: x.Config.Routing})
		requireOK(t, err)
		for name, owner := range map[string]Fixture{"another task": x, "another workspace": elsewhere} {
			other := newVerificationFixture(t, owner)
			ref := other.finalize(t, "other-upload", "attested", []byte("bytes of "+name))
			e := other.envelope("other-evidence-"+other.access.TaskID, "other-evidence", "capture")
			e.Artifacts = []core.VerificationArtifactReference{ref}
			other.apply(t, other.evidenceCommand(e))

			v := newVerificationFixture(t, x)
			v.save(t, "own-evidence-"+v.access.TaskID, "observed")
			reuse := v.envelope("own-reuse-"+v.access.TaskID, "own-reuse", "capture")
			reuse.Artifacts = []core.VerificationArtifactReference{ref}
			v.refuseSave(t, name+" artifact", v.evidenceCommand(reuse), store.ErrVerificationAccess)
			from := "own-link-" + v.access.TaskID
			link := v.evidenceCommand(v.envelope(from, "own-link", "observed"))
			link.Links = []store.VerificationEvidenceLink{{From: from, To: e.ID}}
			v.refuseSave(t, name+" link", link, store.ErrVerificationAccess)
		}
	})
	t.Run("RefusalOrder", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		unknown := v.command(store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: "malformed", Evidence: []json.RawMessage{json.RawMessage(`[]`)}})
		v.refuseSave(t, "malformed item", unknown, store.ErrVerificationInvalid)
		unknown.RunID = "unknown-run"
		v.refuseSave(t, "unknown run with a malformed item", unknown, store.ErrVerificationAccess)
		var refusal *store.VerificationRefusal
		if _, err := x.Backend.ApplyVerification(v.ctx, unknown); !errors.As(err, &refusal) || refusal.Code != store.VerificationCodeEvidenceRunUnknown {
			t.Fatalf("unknown run with a malformed item: %v", err)
		}
		v.refuseSave(t, "finalization with no artifact", v.command(store.VerificationCommand{Kind: store.VerificationFinalizeArtifact, Key: "none"}), store.ErrVerificationInvalid)
		v.refuseSave(t, "evidence write with no item", v.command(store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: "none"}), store.ErrVerificationInvalid)
	})
	t.Run("RedactedOversizedRetry", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		at := time.Date(2026, 12, 16, 14, 16, 0, 0, time.UTC)
		item := func(receivedAt time.Time, value string) core.VerificationEvidence {
			// The redactor replaces this ID before the save looks it up.
			e := v.envelope("sk-abcdefghijklmnopqrstuvwxyz012345", "redacted-batch", value)
			e.CapturedAt = at.Format(time.RFC3339Nano)
			e.ReceivedAt = receivedAt.Format(time.RFC3339Nano)
			e.Payload = core.JSONPayload(core.StateObservationPayload{Target: "fixture", Method: "read", CapturedAt: e.CapturedAt, Value: core.JSONPayload(value)})
			return e
		}
		pad := core.MaxVerificationEvidenceBytes - len(verificationBytes(item(at, "")))
		save := func(receivedAt time.Time, value string) (store.VerificationReceipt, error) {
			return x.Backend.ApplyVerification(store.WithVerificationClockForTest(v.ctx, func() time.Time { return receivedAt }), v.evidenceCommand(item(receivedAt, value)))
		}
		first, err := save(at, strings.Repeat("x", pad))
		requireOK(t, err)
		later := at.Add(123456789 * time.Nanosecond)
		again, err := save(later, strings.Repeat("x", pad))
		requireOK(t, err)
		if !reflect.DeepEqual(first, again) {
			t.Fatalf("retry receipt = %+v, want %+v", again, first)
		}
		if _, err = save(later, "y"+strings.Repeat("x", pad-1)); !errors.Is(err, store.ErrVerificationConflict) {
			t.Fatalf("changed retry: %v", err)
		}
	})
	t.Run("RequestRead", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		v.finalize(t, "request-upload", "", []byte("request capture"))
		v.save(t, "request-evidence", "observed")
		op := v.apply(t, store.VerificationCommand{Kind: store.VerificationPrepareOperation, Key: "request-" + v.runID, Operation: &store.VerificationOperation{StepID: "step", Target: "fixture", InputDigest: verificationSHA([]byte("{}"))}})
		// An unresolved operation would block the workspace's other cases.
		for _, state := range []string{"dispatching", "completed"} {
			v.apply(t, store.VerificationCommand{Kind: store.VerificationObserveOperation, Operation: &store.VerificationOperation{ID: op.ID}, Observation: &store.VerificationOperationObservation{State: state, Source: "fixture", CapturedAt: time.Now().UTC()}})
		}
		direct := v.snapshot(t)
		if len(direct.Evidence) != 1 || len(direct.Operations) != 1 || len(direct.Obligations) != 1 || len(direct.Attempts) != 1 || len(direct.Selections) != 1 {
			t.Fatalf("fixture context is not populated: %+v", direct)
		}
		if got := v.snapshotFor(t, "request:prepare"); !reflect.DeepEqual(got, direct) {
			t.Fatalf("request read = %+v, want %+v", got, direct)
		}
		if _, err := x.Backend.ReadVerification(v.ctx, v.access, "request:missing"); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("unknown request read: %v", err)
		}
		ctx, owner := bootstrapOwner(t, x)
		if _, err := x.Backend.ReadVerification(ctx, store.VerificationAccess{TaskID: v.access.TaskID, UserID: owner.ID}, "request:prepare"); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("member request read: %v", err)
		}
		sealed := newVerificationFixture(t, x, true)
		reviewer := reviewVerificationAccess(t, &sealed)
		if _, err := x.Backend.ReadVerification(reviewer.ctx, reviewer.access, sealed.contextID); err != nil {
			t.Fatalf("reviewer direct read: %v", err)
		}
		if _, err := x.Backend.ReadVerification(reviewer.ctx, reviewer.access, "request:prepare"); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("reviewer request read: %v", err)
		}
	})
	t.Run("DeliveryHistory", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		const number = 4711
		v.openPullRequest(t, "fixture/narrow", number)
		// The newest event names no pull request, so the valid older one decides.
		requireOK(t, x.Backend.AppendEvent(v.ctx, core.Event{TaskID: v.access.TaskID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": "none"})}))
		for i := range 4 {
			v.save(t, fmt.Sprintf("narrow-history-%d", i), "observed")
		}
		generations := map[int]string{}
		for _, p := range v.snapshot(t).Publications {
			if p.Delivery == nil || p.Delivery.PullRequestNumber != number || generations[p.Delivery.Generation] != "" {
				t.Fatalf("delivery = %+v", p.Delivery)
			}
			generations[p.Delivery.Generation] = p.Delivery.State
		}
		if want := map[int]string{1: "superseded", 2: "superseded", 3: "superseded", 4: "pending"}; !reflect.DeepEqual(generations, want) {
			t.Fatalf("generations = %v, want %v", generations, want)
		}
		other := newVerificationFixture(t, x)
		other.openPullRequest(t, "fixture/narrow", number)
		before := v.snapshot(t)
		other.refuseSave(t, "second task on the pull request", other.evidenceCommand(other.envelope("narrow-history-other", "narrow-history-other", "observed")), store.ErrVerificationAccess)
		if !reflect.DeepEqual(before, v.snapshot(t)) {
			t.Fatal("the second task changed the first task's deliveries")
		}
	})
}

// reviewVerificationAccess seals an empty context and claims a review of it.
func reviewVerificationAccess(t *testing.T, v *verificationFixture) verificationFixture {
	t.Helper()
	x := v.x
	coverage := verificationFixtureCoverage(v.snapshot(t))
	v.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "succeeded", Coverage: coverage}})
	verify, err := x.Backend.GetWorkOrder(v.ctx, v.access.WorkOrderID)
	requireOK(t, err)
	job := core.Job{ID: verify.TaskID + "-review-1", TaskID: verify.TaskID, Stage: core.StageReview, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: job.TaskID, Stage: core.StageReview, State: core.WorkOrderQueued, HeadSHA: verify.HeadSHA, ReviewRound: 1, ReviewSeat: 1, CreatedAt: time.Now().UTC()}
	requireOK(t, CreateReviewRound(x.Context, x.Backend, order.TaskID, []core.Job{job}, []core.WorkOrder{order}))
	claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "reviewer", ClientToken: "review-token", Lease: time.Hour, ExecutionTimeout: time.Hour, Requirements: verify.ServedRequirementSnapshot}
	order, err = ClaimWorkOrder(x.Context, x.Backend, order.ID, claim)
	requireOK(t, err)
	reviewer := *v
	reviewer.ctx = store.WithActor(x.Context, store.Actor{ID: store.UserActorID("reviewer"), Role: core.ActorUser})
	reviewer.access = store.VerificationAccess{TaskID: order.TaskID, WorkOrderID: order.ID, WorkOrderAttemptID: order.AttemptID, ClientToken: claim.ClientToken, Claim: core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID}}
	return reviewer
}

// RunVerificationReadGrowth proves that the bytes one save or one context read
// receives do not grow by the bodies of history it does not use. x must report
// socket bytes without compression.
func RunVerificationReadGrowth(t *testing.T, x Fixture) {
	const added = 6
	large := strings.Repeat("retained history ", 2048) // 34 KiB
	measured := func(t *testing.T, label string, run func()) uint64 {
		t.Helper()
		x.DrainReadBytes()
		run()
		bytes := x.DrainReadBytes()[label]
		if bytes == 0 {
			t.Fatalf("%s reported no bytes", label)
		}
		return bytes
	}
	bounded := func(t *testing.T, before, after, perRow uint64) {
		t.Helper()
		t.Logf("bytes before %d, after %d", before, after)
		if after > before+added*perRow {
			t.Fatalf("%d history rows added %d bytes, want at most %d for each row", added, after-before, perRow)
		}
	}
	const number = 4712
	for _, tc := range []struct {
		name   string
		perRow uint64
		grow   func(t *testing.T, earlier, v *verificationFixture, i int)
	}{
		// A delivery body here holds a summary of over 2 KiB.
		{"SupersededDeliveries", 1536, func(t *testing.T, _, v *verificationFixture, i int) {
			head := fmt.Sprintf("%040d", i+1)
			v.apply(t, store.VerificationCommand{Kind: store.VerificationCreatePublication, Publication: &store.VerificationPublication{PullRequestNumber: number, HeadSHA: head, BodyDigest: verificationSHA([]byte(head))}})
		}},
		{"UnrelatedEvents", 1536, func(t *testing.T, _, v *verificationFixture, i int) {
			requireOK(t, x.Backend.AppendEvent(v.ctx, core.Event{TaskID: v.access.TaskID, Kind: "fixture.history", Payload: core.JSONPayload(map[string]any{"index": i, "text": large})}))
		}},
		{"EarlierRoundEvidence", 4096, func(t *testing.T, earlier, _ *verificationFixture, i int) {
			earlier.save(t, fmt.Sprintf("growth-earlier-%d", i), large)
		}},
		{"OtherUploads", 4096, func(t *testing.T, _, v *verificationFixture, i int) {
			v.apply(t, store.VerificationCommand{Kind: store.VerificationStageChunk, Chunk: &store.VerificationUploadChunk{UploadID: fmt.Sprintf("growth-upload-%d", i), Content: []byte(large)}})
		}},
	} {
		t.Run("Save/"+tc.name, func(t *testing.T) {
			earlier := newVerificationFixture(t, x)
			v := earlier.nextRound(t, "growth-round")
			var seed []core.VerificationEvidence
			for i := range 45 {
				seed = append(seed, v.envelope(fmt.Sprintf("growth-seed-%s-%02d", strings.Repeat("s", 30), i), "growth-seed", "observed"))
			}
			v.apply(t, v.evidenceCommand(seed...))
			// Each case has its own repository, so the tasks share no delivery.
			v.openPullRequest(t, "fixture/growth-"+v.access.TaskID, number)
			v.save(t, "growth-warm", "observed")
			before := measured(t, "ApplyVerification", func() { v.save(t, "growth-before", "observed") })
			for i := range added {
				tc.grow(t, &earlier, &v, i)
			}
			after := measured(t, "ApplyVerification", func() { v.save(t, "growth-after", "observed") })
			bounded(t, before, after, tc.perRow)
		})
	}
	t.Run("Read/OtherContextEvidence", func(t *testing.T) {
		earlier := newVerificationFixture(t, x)
		v := earlier.nextRound(t, "growth-round")
		v.save(t, "growth-own", "observed")
		before := measured(t, "ReadVerification", func() { v.snapshot(t) })
		for i := range added {
			earlier.save(t, fmt.Sprintf("growth-other-%d", i), large)
		}
		after := measured(t, "ReadVerification", func() { v.snapshot(t) })
		bounded(t, before, after, 512)
	})
}
