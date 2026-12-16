package storetest

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

var fallbackFixtureBaseline = strings.Repeat("c", 40)

func fallbackFixtureDeclaration() verification.Fallback {
	return verification.Fallback{Description: "Runs the changed packages' tests", Argv: []string{"./fallback.sh"}, Cwd: ".", TimeoutSeconds: 60}
}

// fallbackFixtureSubject is the frozen subject the service records for the
// declaration when no receipt kit is eligible
// (component-verification-service invariant 56).
func fallbackFixtureSubject(f verification.Fallback) store.VerificationSubjectContract {
	return store.VerificationSubjectContract{Subject: core.VerificationSubject{Kind: "fallback", ContractDigest: verification.FallbackDigest(f)}, Contract: f.Exercise(), Fallback: &f}
}

func selectFallback(f verification.Fallback, state string) func(*store.VerificationSelection) bool {
	return func(s *store.VerificationSelection) bool {
		s.Receipt.Fallback = &verification.FallbackReceipt{Digest: verification.FallbackDigest(f), State: state, Reasons: []verification.SelectionReason{}}
		if state == verification.FallbackSelected {
			s.Subjects = append(s.Subjects, fallbackFixtureSubject(f))
		}
		return true
	}
}

func newFallbackFixture(t *testing.T, x Fixture, baseline string, selecting func(*store.VerificationSelection) bool) verificationFixture {
	t.Helper()
	scope := []core.VerificationRevision{{Repository: "conveyor", RemoteIdentity: "https://example.test/conveyor", SHA: strings.Repeat("a", 40)}}
	reviewScope := ""
	if baseline != "" {
		reviewScope = store.ReviewScopeDelta
	}
	return newVerificationFixtureSelecting(t, x, scope, func(task *core.Task) { task.SetupContract.LaterRoundReview = config.LaterRoundReviewDelta }, 1, reviewScope, baseline, nil, selecting, true)
}

// fallbackRun starts the fallback attempt under coverage, or the fixture
// coverage when nil, and records its execution report and each result as a
// fallback_result observation.
func fallbackRun(t *testing.T, v *verificationFixture, prefix string, coverage *store.VerificationCoverage, exit int, timedOut, cancelled bool, results ...json.RawMessage) {
	t.Helper()
	v.subject = v.snapshot(t).Selections[0].Subjects[0].Subject
	r := v.apply(t, store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: prefix + "-start", Coverage: coverage, Attempt: &store.VerificationAttempt{Subject: v.subject, SafeInputs: map[string]json.RawMessage{}, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}}})
	v.runID = r.ID
	at := time.Now().UTC().Format(time.RFC3339Nano)
	report := v.envelope(prefix+"-report", prefix+"-report", "")
	report.Type = "execution_report"
	no := false
	report.Payload = core.JSONPayload(core.ExecutionReportPayload{Argv: []string{"./fallback.sh"}, Tool: "fallback.sh", ToolVersion: "1", Runtime: "fixture", StartedAt: at, EndedAt: at, ExitCode: &exit, TimedOut: &timedOut, Cancelled: &cancelled, StdoutSHA256: strings.Repeat("a", 64), StderrSHA256: strings.Repeat("b", 64), StdoutTruncated: &no, StderrTruncated: &no})
	v.apply(t, store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: report.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(report)}})
	for i, result := range results {
		e := v.envelope(prefix+"-result-"+string(rune('a'+i)), prefix+"-result-"+string(rune('a'+i)), "")
		e.Payload = core.JSONPayload(core.StateObservationPayload{Target: core.FallbackResultTarget, Method: core.FallbackResultMethod, CapturedAt: at, Value: result})
		v.apply(t, store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: e.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(e)}})
	}
}

func fallbackSucceeded(v *verificationFixture) store.VerificationCommand {
	zero := 0
	return v.command(store.VerificationCommand{Kind: store.VerificationTerminateAttempt, Attempt: &store.VerificationAttempt{State: "succeeded", ExitCode: &zero}})
}

const (
	fallbackPassing = `{"schema_version":1,"skip_reason":null,"items":[{"kind":"package","id":"./internal/core","status":"pass","summary":"ok"}]}`
	fallbackSkip    = `{"schema_version":1,"skip_reason":"no Go file changed","items":[]}`
)

// runVerificationFallback pins the fallback subject on every backend
// (component-verification-service invariants 56 to 59; req-verification-kits
// REQ-11).
func runVerificationFallback(t *testing.T, x Fixture) {
	f := fallbackFixtureDeclaration()
	t.Run("SelectionAdmission", func(t *testing.T) {
		eligible := func(s *store.VerificationSelection) {
			s.Receipt.Kits = append(s.Receipt.Kits, verification.KitReceipt{KitID: "kit", Eligibility: "eligible", Reasons: []verification.SelectionReason{}, Digest: strings.Repeat("d", 64), Pins: []verification.Pin{}, StageMatch: true})
		}
		cases := map[string]struct {
			baseline string
			mutate   func(*store.VerificationSelection)
		}{
			"beside an eligible kit": {fallbackFixtureBaseline, eligible},
			"without a baseline":     {"", func(*store.VerificationSelection) {}},
			"mismatched digest": {fallbackFixtureBaseline, func(s *store.VerificationSelection) {
				s.Subjects[0].Subject.ContractDigest = strings.Repeat("e", 64)
			}},
			"standby state": {fallbackFixtureBaseline, func(s *store.VerificationSelection) {
				s.Receipt.Fallback.State = verification.FallbackStandby
			}},
			"second fallback subject": {fallbackFixtureBaseline, func(s *store.VerificationSelection) {
				s.Subjects = append(s.Subjects, s.Subjects[0])
			}},
			"changed contract": {fallbackFixtureBaseline, func(s *store.VerificationSelection) {
				s.Subjects[0].Contract.RetryPolicy = "safe_to_replay"
			}},
			"unknown not-frozen reason": {fallbackFixtureBaseline, func(s *store.VerificationSelection) {
				s.FallbackNotFrozen = "other"
			}},
		}
		for name, tc := range cases {
			var refused store.VerificationSelection
			v := newFallbackFixture(t, x, tc.baseline, func(s *store.VerificationSelection) bool {
				selectFallback(f, verification.FallbackSelected)(s)
				tc.mutate(s)
				refused = *s
				return false
			})
			if _, err := x.Backend.ApplyVerification(v.ctx, v.command(store.VerificationCommand{Kind: store.VerificationRecordSelection, Selection: &refused})); !errors.Is(err, store.ErrVerificationInvalid) {
				t.Fatalf("%s: selection admitted: %v", name, err)
			}
		}
		// The no-baseline selection records its reason and no subject, and
		// seals no_selected_kits.
		v := newFallbackFixture(t, x, "", func(s *store.VerificationSelection) bool {
			selectFallback(f, verification.FallbackStandby)(s)
			s.Receipt.Fallback.State = verification.FallbackSelected
			s.FallbackNotFrozen = store.VerificationFallbackNoBaseline
			return true
		})
		snapshot := v.snapshot(t)
		if s := snapshot.Selections[0]; s.FallbackNotFrozen != store.VerificationFallbackNoBaseline || len(s.Subjects) != 0 || s.Receipt.Fallback == nil {
			t.Fatalf("no-baseline selection = %+v", s)
		}
		v.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "succeeded", Coverage: verificationFixtureCoverage(snapshot)}})
		if d := v.snapshot(t).Contexts[0].Result.Disposition; d != "no_selected_kits" {
			t.Fatalf("no-baseline disposition = %q", d)
		}
		if row := fallbackSelectionRow(t, x, &v); row["kind"] != "fallback" || row["fallback_not_frozen"] != store.VerificationFallbackNoBaseline {
			t.Fatalf("no-baseline selections page row = %v", row)
		}
	})

	t.Run("SuccessRule", func(t *testing.T) {
		failing := strings.Replace(fallbackPassing, `"status":"pass"`, `"status":"fail"`, 1)
		erroring := strings.Replace(fallbackPassing, `"status":"pass"`, `"status":"error"`, 1)
		cases := map[string]struct {
			exit                int
			timedOut, cancelled bool
			results             []string
		}{
			"missing observation": {0, false, false, nil},
			"two observations":    {0, false, false, []string{fallbackPassing, fallbackSkip}},
			"invalid value":       {0, false, false, []string{`{"schema_version":1,"skip_reason":null,"Items":[]}`}},
			"null summary":        {0, false, false, []string{strings.Replace(fallbackPassing, `"summary":"ok"`, `"summary":null`, 1)}},
			"fail item":           {0, false, false, []string{failing}},
			"error item":          {0, false, false, []string{erroring}},
			"nonzero exit":        {1, false, false, []string{fallbackPassing}},
			"timed out":           {0, true, false, []string{fallbackPassing}},
			"cancelled":           {0, false, true, []string{fallbackPassing}},
		}
		for name, tc := range cases {
			v := newFallbackFixture(t, x, fallbackFixtureBaseline, selectFallback(f, verification.FallbackSelected))
			results := []json.RawMessage{}
			for _, r := range tc.results {
				results = append(results, json.RawMessage(r))
			}
			fallbackRun(t, &v, "fallback-"+strings.ReplaceAll(name, " ", "-"), nil, tc.exit, tc.timedOut, tc.cancelled, results...)
			if _, err := x.Backend.ApplyVerification(v.ctx, fallbackSucceeded(&v)); err == nil {
				t.Fatalf("%s: succeeded admitted", name)
			}
		}
		// Without an execution report the attempt cannot succeed either.
		v := newFallbackFixture(t, x, fallbackFixtureBaseline, selectFallback(f, verification.FallbackSelected))
		v.subject = v.snapshot(t).Selections[0].Subjects[0].Subject
		v.start(t, "fallback-no-report-start")
		e := v.envelope("fallback-no-report-result", "fallback-no-report-result", "")
		e.Payload = core.JSONPayload(core.StateObservationPayload{Target: core.FallbackResultTarget, Method: core.FallbackResultMethod, CapturedAt: time.Now().UTC().Format(time.RFC3339Nano), Value: json.RawMessage(fallbackPassing)})
		v.apply(t, store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: e.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(e)}})
		if _, err := x.Backend.ApplyVerification(v.ctx, fallbackSucceeded(&v)); err == nil {
			t.Fatal("succeeded admitted without an execution report")
		}
	})

	for _, tc := range []struct{ name, result, disposition string }{
		{"Items", fallbackPassing, "fallback"},
		{"Skip", fallbackSkip, "fallback_skipped"},
	} {
		t.Run("Seal"+tc.name, func(t *testing.T) {
			v := newFallbackFixture(t, x, fallbackFixtureBaseline, selectFallback(f, verification.FallbackSelected))
			prefix := "fallback-seal-" + strings.ToLower(tc.name)
			// Explicit coverage that maps every pin but omits the fallback
			// starts, runs, and seals (component-verification-service
			// invariant 57).
			coverage := verificationFixtureCoverage(v.snapshot(t))
			for i := range coverage.Sources {
				coverage.Sources[i].Disposition, coverage.Sources[i].Explanation = "not_applicable", "The fallback is not mapped to this source"
				coverage.Sources[i].Subjects = []core.VerificationSubject{}
			}
			fallbackRun(t, &v, prefix, &coverage, 0, false, false, json.RawMessage(tc.result))
			_, err := x.Backend.ApplyVerification(v.ctx, fallbackSucceeded(&v))
			requireOK(t, err)
			v.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "succeeded", Coverage: coverage}})
			snapshot := v.snapshot(t)
			if d := snapshot.Contexts[0].Result.Disposition; d != tc.disposition {
				t.Fatalf("disposition = %q, want %q", d, tc.disposition)
			}
			if len(snapshot.Attempts) != 1 || snapshot.Attempts[0].Subject.Kind != "fallback" || snapshot.Attempts[0].State != "succeeded" {
				t.Fatalf("attempts = %+v", snapshot.Attempts)
			}
			s := snapshot.Selections[0]
			if s.Receipt.Fallback == nil || s.Receipt.Fallback.State != verification.FallbackSelected || len(s.Subjects) != 1 || s.Subjects[0].Fallback == nil || s.Subjects[0].Fallback.Description != f.Description {
				t.Fatalf("inspected selection = %+v", s)
			}
			found := false
			for _, record := range snapshot.Evidence {
				var p core.StateObservationPayload
				if record.Envelope.Type == "state_observation" && json.Unmarshal(record.Envelope.Payload, &p) == nil && p.Method == core.FallbackResultMethod {
					var got, want any
					found = json.Unmarshal(p.Value, &got) == nil && json.Unmarshal([]byte(tc.result), &want) == nil && reflect.DeepEqual(got, want)
				}
			}
			if !found {
				t.Fatal("observation value not inspectable")
			}
			row := fallbackSelectionRow(t, x, &v)
			if row["kind"] != "fallback" || row["eligibility"] != verification.FallbackSelected || row["digest"] != verification.FallbackDigest(f) || row["fallback_not_frozen"] != "" {
				t.Fatalf("selections page row = %v", row)
			}
			if tc.name == "Items" {
				fallbackReviewRunMissing(t, x, &v)
			}
		})
	}

	t.Run("CoveredMappingNamesFallback", func(t *testing.T) {
		v := newFallbackFixture(t, x, fallbackFixtureBaseline, selectFallback(f, verification.FallbackSelected))
		snapshot := v.snapshot(t)
		coverage := verificationFixtureCoverage(snapshot)
		for i := range coverage.Sources {
			coverage.Sources[i].Disposition = "covered"
			coverage.Sources[i].Subjects = []core.VerificationSubject{snapshot.Selections[0].Subjects[0].Subject}
		}
		fallbackRun(t, &v, "fallback-covered", &coverage, 0, false, false, json.RawMessage(fallbackPassing))
		_, err := x.Backend.ApplyVerification(v.ctx, fallbackSucceeded(&v))
		requireOK(t, err)
		v.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "succeeded", Coverage: coverage}})
	})

	t.Run("NoDeclaration", func(t *testing.T) {
		v := newFallbackFixture(t, x, fallbackFixtureBaseline, nil)
		v.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "succeeded", Coverage: verificationFixtureCoverage(v.snapshot(t))}})
		if d := v.snapshot(t).Contexts[0].Result.Disposition; d != "no_selected_kits" {
			t.Fatalf("disposition = %q", d)
		}
	})
}

// fallbackSelectionRow reads the operator's paged selections and returns the
// metadata of the fallback row, which follows every kit row.
func fallbackSelectionRow(t *testing.T, x Fixture, v *verificationFixture) map[string]string {
	t.Helper()
	operator, owner := bootstrapOwner(t, x)
	operator = store.WithActor(operator, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	page, err := x.Backend.(store.VerificationReader).ReadVerificationPage(operator, store.VerificationAccess{TaskID: v.access.TaskID, UserID: owner.ID}, store.VerificationPageRequest{Kind: "selections", ContextID: v.contextID, Limit: store.VerificationPageLimit})
	requireOK(t, err)
	if len(page.Items) == 0 {
		t.Fatal("selections page is empty")
	}
	row := map[string]string{}
	requireOK(t, json.Unmarshal(page.Items[len(page.Items)-1].Metadata, &row))
	return row
}

// fallbackReviewRunMissing refuses review acceptance that omits the
// fallback's latest attempt from run_ids and accepts the one that names it.
func fallbackReviewRunMissing(t *testing.T, x Fixture, v *verificationFixture) {
	t.Helper()
	verify, err := x.Backend.GetWorkOrder(v.ctx, v.access.WorkOrderID)
	requireOK(t, err)
	job := core.Job{ID: verify.TaskID + "-review-1", TaskID: verify.TaskID, Stage: core.StageReview, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: job.TaskID, Stage: core.StageReview, State: core.WorkOrderQueued, HeadSHA: verify.HeadSHA, ReviewScope: verify.ReviewScope, BaselineSHA: verify.BaselineSHA, ReviewRound: 1, ReviewSeat: 1, CreatedAt: time.Now().UTC()}
	requireOK(t, CreateReviewRound(x.Context, x.Backend, order.TaskID, []core.Job{job}, []core.WorkOrder{order}))
	order, err = ClaimWorkOrder(x.Context, x.Backend, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "fallback-reviewer", ClientToken: "fallback-review-token", Lease: time.Hour, ExecutionTimeout: time.Hour, Requirements: verify.ServedRequirementSnapshot})
	requireOK(t, err)
	ctx := store.WithActor(x.Context, store.Actor{ID: store.UserActorID("reviewer"), Role: core.ActorUser})
	decision := core.ReviewDecision{TaskID: order.TaskID, JobID: order.JobID, ReviewWorkOrderID: order.ID, ClaimSession: "fallback-reviewer", ReviewRound: 1, ReviewSeat: 1, Verdict: "approve", ReasonCode: "verified", Summary: "Fallback context assessed", ReviewedCommitSHA: verify.HeadSHA, HeadSHA: verify.HeadSHA, ReviewScope: order.ReviewScope, BaselineSHA: order.BaselineSHA, MaxBounces: 3,
		VerificationAssessment: &core.VerificationAssessment{ContextIDs: []string{v.contextID}, RunIDs: []string{}, EvidenceIDs: []string{}, Mappings: []core.VerificationAssessmentMapping{{DocumentID: "req-fixture", Version: 1, AcceptanceCriterionID: "AC-1.1", EvidenceIDs: []string{}, Assessment: "The fallback ran the changed packages' tests"}}}}
	var refusal *store.VerificationRefusal
	if err := taskops.New(x.Backend).AcceptReviewDecision(ctx, decision); !errors.As(err, &refusal) || refusal.Code != store.VerificationCodeReviewRunMissing {
		t.Fatalf("omitted fallback run: %v", err)
	}
	decision.VerificationAssessment.RunIDs = []string{v.runID}
	requireOK(t, taskops.New(x.Backend).AcceptReviewDecision(ctx, decision))
}
