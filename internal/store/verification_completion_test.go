package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// component-verification-service: the work-order ground reference
// is bounded and reports any omission.
func TestVerificationGroundReferenceBounds(t *testing.T) {
	limit := core.WorkOrderVerificationGroundListLimit
	g := VerificationCheckpointGround{Kind: VerificationGroundAttemptBlocked, AttemptID: "run", Explanation: "short", ServerVerified: true}
	for i := 0; i < limit; i++ {
		g.EvidenceIDs = append(g.EvidenceIDs, fmt.Sprintf("evidence-%d", i))
		g.Permissions = append(g.Permissions, verification.Permission{Kind: "network", TargetBinding: fmt.Sprintf("b%d", i)})
	}
	within := verificationGroundReference(g)
	if within.Truncated || len(within.EvidenceIDs) != limit || len(within.Permissions) != limit || within.Explanation != "short" || within.AttemptID != "run" || !within.ServerVerified {
		t.Fatalf("bounded ground = %+v", within)
	}
	for name, mutate := range map[string]func(*VerificationCheckpointGround){
		"evidence": func(g *VerificationCheckpointGround) { g.EvidenceIDs = append(g.EvidenceIDs, "extra") },
		"permissions": func(g *VerificationCheckpointGround) {
			g.Permissions = append(g.Permissions, verification.Permission{Kind: "network"})
		},
		"operations": func(g *VerificationCheckpointGround) {
			g.OperationIDs = make([]string, limit+1)
		},
		"explanation": func(g *VerificationCheckpointGround) {
			g.Explanation = strings.Repeat("é", core.WorkOrderVerificationGroundTextLimit+1)
		},
	} {
		over := g
		over.EvidenceIDs = append([]string{}, g.EvidenceIDs...)
		over.Permissions = append([]verification.Permission{}, g.Permissions...)
		mutate(&over)
		ref := verificationGroundReference(over)
		if !ref.Truncated || len(ref.EvidenceIDs) > limit || len(ref.Permissions) > limit || len(ref.OperationIDs) > limit || len([]rune(ref.Explanation)) > core.WorkOrderVerificationGroundTextLimit {
			t.Fatalf("%s: unbounded ground %+v", name, ref)
		}
	}
}

// historicalGrantAttemptBody is an attempt row an earlier release wrote while
// server grants existed, as literal JSON independent of current constants
// (DEC-175(4)).
const historicalGrantAttemptBody = `{"LocalActions":[{"kind":"network","binding":"api","target":"https://historical.test:443"}],"GrantID":"ctx-1:grant-1","GrantSnapshot":{"ID":"ctx-1:grant-1","ContextID":"ctx-1","WorkspaceID":"ws","TaskID":"task","WorkOrderID":"verify","WorkOrderAttemptID":"attempt-1","Key":"grant-1","Actor":"user:operator","ContractDigest":"digest","Subject":{"kind":"ordinary","obligation_id":"ordinary","contract_digest":"digest"},"Revisions":[{"repository":"conveyor","remote_identity":"https://example.test/conveyor","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],"Actions":[{"kind":"network","binding":"api","target":"https://historical.test:443"}],"CreatedAt":"2026-01-02T03:04:05Z"},"EffectiveActions":[{"kind":"network","binding":"api","target":"https://historical.test:443"}],"Recovery":null,"ReplayAuthorizationID":"","ID":"run-1","ContextID":"ctx-1","StartKey":"start-1","WorkOrderAttemptID":"attempt-1","CreatedBy":"user:worker","Subject":{"kind":"ordinary","obligation_id":"ordinary","contract_digest":"digest"},"Ordinal":1,"State":"running","Explanation":"","EffectivePermissions":null,"SafeInputs":{},"Environment":{"target":"fixture"},"StartedAt":"2026-01-02T03:05:00Z","EndedAt":null,"ExitCode":null}`

// TestVerificationHistoricalGrantDecode proves that a historical attempt keeps
// its GrantID and full GrantSnapshot through decode, snapshot assembly, and a
// JSON round trip, and that a historical grant or revocation row in a read
// reaches no snapshot (DEC-175(4)).
func TestVerificationHistoricalGrantDecode(t *testing.T) {
	rows := []VerificationRow{
		{Table: "verification_contexts", ID: "ctx-1", TaskID: "task", ContextID: "ctx-1", State: "open", Body: json.RawMessage(`{"ID":"ctx-1","TaskID":"task"}`)},
		{Table: "verification_attempts", ID: "run-1", TaskID: "task", ContextID: "ctx-1", RunID: "run-1", State: "running", Body: json.RawMessage(historicalGrantAttemptBody)},
		{Table: "verification_permission_grants", ID: "ctx-1:grant-1", TaskID: "task", ContextID: "ctx-1", State: "granted", Body: json.RawMessage(`{"ID":"ctx-1:grant-1"}`)},
		{Table: "verification_permission_revocations", ID: "ctx-1:revoke-1", TaskID: "task", ContextID: "ctx-1", State: "revoked", Body: json.RawMessage(`{"ID":"ctx-1:revoke-1","GrantID":"ctx-1:grant-1"}`)},
	}
	run := verificationDecode[VerificationAttempt](rows[1])
	want := VerificationPermissionGrant{ID: "ctx-1:grant-1", ContextID: "ctx-1", WorkspaceID: "ws", TaskID: "task", WorkOrderID: "verify", WorkOrderAttemptID: "attempt-1", Key: "grant-1", Actor: "user:operator", ContractDigest: "digest", Subject: core.VerificationSubject{Kind: "ordinary", ObligationID: "ordinary", ContractDigest: "digest"}, Revisions: []core.VerificationRevision{{Repository: "conveyor", RemoteIdentity: "https://example.test/conveyor", SHA: strings.Repeat("a", 40)}}, Actions: []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://historical.test:443"}}, CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	if run.GrantID != "ctx-1:grant-1" || run.GrantSnapshot == nil || !reflect.DeepEqual(*run.GrantSnapshot, want) {
		t.Fatalf("decoded historical attempt = %+v grant %+v", run, run.GrantSnapshot)
	}
	snapshot, err := VerificationSnapshotFromRows(rows, "ctx-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Attempts) != 1 || !reflect.DeepEqual(snapshot.Attempts[0], run) || len(snapshot.Contexts) != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var again VerificationSnapshot
	if err = json.Unmarshal(encoded, &again); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.Attempts, snapshot.Attempts) {
		t.Fatalf("round trip = %+v", again.Attempts)
	}
	if strings.Contains(string(encoded), "PermissionGrants") || strings.Contains(string(encoded), "PermissionRevocations") || strings.Contains(string(encoded), "ctx-1:revoke-1") {
		t.Fatalf("snapshot exposes grant rows: %s", encoded)
	}
}

// TestVerificationTablesExcludeGrantTables proves that no active command or
// read names the historical grant tables, which stay append-only storage
// (DEC-175(4); component-verification-service invariant on command reads).
func TestVerificationTablesExcludeGrantTables(t *testing.T) {
	kinds := []string{VerificationReconcileClaimLoss, VerificationFinalizeArtifact, VerificationAuthorizeRetry, VerificationCreateContext, VerificationRecordSelection, VerificationRegisterObligation, VerificationStartAttempt, VerificationTerminateAttempt, VerificationPrepareOperation, VerificationObserveOperation, VerificationReconcileOperation, VerificationWriteEvidence, VerificationStageChunk, VerificationExpireChunks, VerificationCreatePublication, VerificationSeal, "permissions.grant", "permissions.revoke"}
	sets := map[string][]string{"VerificationTables": VerificationTables, "VerificationSnapshotTables": VerificationSnapshotTables, "verificationOperationTables": verificationOperationTables, "VerificationClaimTables": VerificationClaimTables, "VerificationReplayTables": VerificationReplayTables, "VerificationDeliveryTables": VerificationDeliveryTables, "VerificationRepinTables": VerificationRepinTables, "VerificationRecoveryTables": VerificationRecoveryTables, "VerificationArtifactTables": VerificationArtifactTables}
	for _, kind := range kinds {
		sets["command "+kind] = VerificationCommandTables(VerificationCommand{Kind: kind})
	}
	for name, set := range sets {
		for _, table := range set {
			if table == "verification_permission_grants" || table == "verification_permission_revocations" {
				t.Fatalf("%s reads %s", name, table)
			}
		}
	}
}

// TestVerificationHistoricalGroundReference proves that a historical
// server-verified missing_grant ground keeps its kind, verification flag,
// subject, and declared permissions in the work-order reference and the
// summary, while a new unstarted subject's admission_refused ground is marked
// verifier-reported (DEC-175(4); component-verification-service invariant 40).
func TestVerificationHistoricalGroundReference(t *testing.T) {
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "network", ContractDigest: "digest"}
	var historical VerificationCheckpointGround
	if err := json.Unmarshal([]byte(`{"kind":"missing_grant","subject":{"kind":"ordinary","obligation_id":"network","contract_digest":"digest"},"permissions":[{"kind":"network","target_binding":"fixture"}],"server_verified":true}`), &historical); err != nil {
		t.Fatal(err)
	}
	ref := verificationGroundReference(historical)
	if ref.Kind != "missing_grant" || !ref.ServerVerified || ref.Subject != subject || !reflect.DeepEqual(ref.Permissions, []core.WorkOrderVerificationCheckpointPermission{{Kind: "network", TargetBinding: "fixture"}}) || ref.Truncated || ref.AttemptID != "" {
		t.Fatalf("historical reference = %+v", ref)
	}
	summary := verificationCheckpointSummary([]VerificationCheckpointGround{historical})
	if !strings.HasPrefix(summary, "missing_grant ordinary:") || !strings.Contains(summary, "(no attempt ran; evidence missing) requires network:fixture") || strings.Contains(summary, "[verifier-reported]") {
		t.Fatalf("historical summary = %q", summary)
	}
	fresh := historical
	fresh.Kind, fresh.ServerVerified, fresh.Explanation = VerificationGroundAdmissionRefused, false, "verifier-reported admission refusal before start"
	if ref = verificationGroundReference(fresh); ref.Kind != VerificationGroundAdmissionRefused || ref.ServerVerified || ref.Explanation != fresh.Explanation {
		t.Fatalf("new reference = %+v", ref)
	}
	if summary = verificationCheckpointSummary([]VerificationCheckpointGround{fresh}); !strings.HasPrefix(summary, "admission_refused ordinary:") || !strings.HasSuffix(summary, "[verifier-reported]") {
		t.Fatalf("new summary = %q", summary)
	}
}

func makeRefreshVerifyFixture(scope string, mergeApproval bool) (context.Context, core.Task, core.WorkOrder, core.Job, []VerificationRow, VerificationCommand, time.Time) {
	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)
	ctx := WithActor(WithWorkspace(context.Background(), "ws"), core.Actor{ID: "worker:verifier", Role: core.ActorAgent})
	headX2 := strings.Repeat("b", 40)
	headX1 := strings.Repeat("a", 40)
	task := core.Task{
		ID:                 "task-refresh-verify",
		Workspace:          "ws",
		Repo:               "app",
		State:              core.TaskRunning,
		NextStage:          core.StageVerify,
		MergeApproval:      mergeApproval,
		ReviewedHeadSHA:    headX2,
		ApprovedHeadSHA:    headX1,
		ApprovalStale:      true,
		RefreshBaselineSHA: headX1,
		RefreshHeadSHA:     headX2,
		RefreshReviewScope: scope,
		SetupContract:      config.PolicyContract{VerifyStage: true, RefreshReview: scope},
	}
	order := core.WorkOrder{
		ID:        "wo-verify-1",
		JobID:     "job-verify-1",
		TaskID:    task.ID,
		Stage:     core.StageVerify,
		State:     core.WorkOrderClaimed,
		HeadSHA:   headX2,
		AttemptID: "attempt-1",
		SessionID: "session-1",
	}
	job := core.Job{
		ID:     order.JobID,
		TaskID: task.ID,
		Stage:  core.StageVerify,
		State:  core.JobRunning,
	}
	vc := VerificationContext{
		ID:                 "ctx-verify-1",
		WorkspaceID:        "ws",
		TaskID:             task.ID,
		WorkOrderID:        order.ID,
		WorkOrderAttemptID: order.AttemptID,
		Revisions:          []core.VerificationRevision{{Repository: task.Repo, SHA: headX2}},
		CreatedAt:          now.Add(-time.Minute),
	}
	vcBody, _ := json.Marshal(vc)
	rows := []VerificationRow{
		{Table: "verification_contexts", ID: vc.ID, TaskID: task.ID, ContextID: vc.ID, State: "open", Body: vcBody},
	}
	cmd := VerificationCommand{
		Kind:      VerificationSeal,
		ContextID: vc.ID,
		Submission: &VerificationSubmission{
			Outcome: "succeeded",
		},
	}
	return ctx, task, order, job, rows, cmd, now
}

func TestPrepareVerificationCompletionRefreshReviewNoneSkipsReview(t *testing.T) {
	t.Run("merge_approval_off_restores_approved", func(t *testing.T) {
		ctx, task, order, job, rows, cmd, now := makeRefreshVerifyFixture(config.RefreshReviewNone, false)
		out, err := PrepareVerificationCompletion(ctx, task, order, job, rows, nil, cmd, now)
		if err != nil {
			t.Fatalf("PrepareVerificationCompletion error = %v", err)
		}
		if out.Task.State != core.TaskApproved {
			t.Fatalf("Task.State = %q, want %q", out.Task.State, core.TaskApproved)
		}
		if out.Task.NextStage != "" || out.Task.RecoveryStage != "" || out.Task.GateKind != "" {
			t.Fatalf("stages/gate = (%q, %q, %q), want empty", out.Task.NextStage, out.Task.RecoveryStage, out.Task.GateKind)
		}
		if out.Task.ApprovalStale || out.Task.ApprovedHeadSHA != order.HeadSHA || out.Task.ReviewedHeadSHA != order.HeadSHA {
			t.Fatalf("approval state = stale:%v approved:%q reviewed:%q, want false and %q", out.Task.ApprovalStale, out.Task.ApprovedHeadSHA, out.Task.ReviewedHeadSHA, order.HeadSHA)
		}
		if out.Task.RefreshBaselineSHA != "" || out.Task.RefreshHeadSHA != "" || out.Task.RefreshReviewScope != "" {
			t.Fatalf("refresh fields not cleared: %q %q %q", out.Task.RefreshBaselineSHA, out.Task.RefreshHeadSHA, out.Task.RefreshReviewScope)
		}
		foundSkipped := false
		for _, e := range out.Events {
			if e.Kind == "review.refresh_skipped" {
				foundSkipped = true
			}
		}
		if !foundSkipped {
			t.Fatalf("expected review.refresh_skipped event, got %+v", out.Events)
		}
	})

	t.Run("merge_approval_on_restores_merge_gate", func(t *testing.T) {
		ctx, task, order, job, rows, cmd, now := makeRefreshVerifyFixture(config.RefreshReviewNone, true)
		out, err := PrepareVerificationCompletion(ctx, task, order, job, rows, nil, cmd, now)
		if err != nil {
			t.Fatalf("PrepareVerificationCompletion error = %v", err)
		}
		if out.Task.State != core.TaskAwaiting || out.Task.GateKind != core.GateKindMergeApproval {
			t.Fatalf("Task.State=%q GateKind=%q, want awaiting/merge_approval", out.Task.State, out.Task.GateKind)
		}
		if out.Task.NextStage != "" || out.Task.RecoveryStage != core.StageImplement {
			t.Fatalf("NextStage=%q RecoveryStage=%q, want empty/implement", out.Task.NextStage, out.Task.RecoveryStage)
		}
		if out.Task.ApprovalStale || out.Task.ApprovedHeadSHA != order.HeadSHA || out.Task.ReviewedHeadSHA != order.HeadSHA {
			t.Fatalf("approval state = stale:%v approved:%q reviewed:%q, want false and %q", out.Task.ApprovalStale, out.Task.ApprovedHeadSHA, out.Task.ReviewedHeadSHA, order.HeadSHA)
		}
	})
}

func TestPrepareVerificationCompletionRefreshReviewDeltaAndFullEnterReview(t *testing.T) {
	for _, scope := range []string{config.RefreshReviewDelta, config.RefreshReviewFull} {
		t.Run(scope, func(t *testing.T) {
			ctx, task, order, job, rows, cmd, now := makeRefreshVerifyFixture(scope, false)
			out, err := PrepareVerificationCompletion(ctx, task, order, job, rows, nil, cmd, now)
			if err != nil {
				t.Fatalf("PrepareVerificationCompletion error = %v", err)
			}
			if out.Task.State != core.TaskQueued || out.Task.NextStage != core.StageReview {
				t.Fatalf("Task.State=%q NextStage=%q, want queued/review", out.Task.State, out.Task.NextStage)
			}
			if !out.Task.ApprovalStale || out.Task.ApprovedHeadSHA != task.ApprovedHeadSHA {
				t.Fatalf("expected approval to remain stale at %q, got stale:%v approved:%q", task.ApprovedHeadSHA, out.Task.ApprovalStale, out.Task.ApprovedHeadSHA)
			}
		})
	}
}
