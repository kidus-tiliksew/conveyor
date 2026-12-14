package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// runVerificationPermissions proves start admission under a live verify claim
// with no server grant: every effective action fits the frozen contract's
// slots, and every external target or credential action is covered by
// local_actions (component-verification-service invariant 18; DEC-175(2),
// (3); req-verification-kits AC-7.3). Historical grant records stay readable
// (DEC-175(4)).
func runVerificationPermissions(t *testing.T, x Fixture) {
	t.Run("ClaimBoundStartAndLocalCoverage", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		obligation := store.VerificationObligation{ID: "network", Description: "read fixture API", Sources: []store.VerificationCitation{{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}}, Contract: verification.Exercise{ID: "network", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read-only fixture", Permissions: []verification.Permission{{Kind: "network", TargetBinding: "api"}}}}
		registered := v.apply(t, store.VerificationCommand{Kind: store.VerificationRegisterObligation, Obligation: &obligation})
		subject := core.VerificationSubject{Kind: "ordinary", ObligationID: obligation.ID, ContractDigest: registered.Digest}
		actions := []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://api.test:443"}}
		start := store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: "network-start", Attempt: &store.VerificationAttempt{Subject: subject, EffectiveActions: actions, LocalActions: actions, SafeInputs: map[string]json.RawMessage{}}}
		before := verificationPublicState(t, &v)
		for name, mutate := range map[string]func(*store.VerificationAttempt){
			"omitted local actions": func(a *store.VerificationAttempt) { a.LocalActions = nil },
			"other local origin": func(a *store.VerificationAttempt) {
				a.LocalActions = []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://other.test:443"}}
			},
			"other local binding": func(a *store.VerificationAttempt) {
				a.LocalActions = []core.VerificationPermission{{Kind: "network", Binding: "other", Target: "https://api.test:443"}}
			},
			"contract slot unfilled": func(a *store.VerificationAttempt) { a.EffectiveActions = []core.VerificationPermission{} },
			"undeclared action": func(a *store.VerificationAttempt) {
				extra := core.VerificationPermission{Kind: "credential", Binding: "key", Target: "CONVEYOR_KIT_SECRET_KEY"}
				a.EffectiveActions = append(append([]core.VerificationPermission{}, actions...), extra)
				a.LocalActions = append(append([]core.VerificationPermission{}, actions...), extra)
			},
		} {
			copy := *start.Attempt
			mutate(&copy)
			bad := start
			bad.Attempt = &copy
			_, err := x.Backend.ApplyVerification(v.ctx, v.command(bad))
			var refusal *store.VerificationRefusal
			if !errors.As(err, &refusal) || refusal.Code != store.VerificationCodeActionsUncovered || refusal.Field != "effective_actions" || !errors.Is(err, store.ErrVerificationAccess) {
				t.Fatalf("%s: %v, want %s", name, err, store.VerificationCodeActionsUncovered)
			}
			if strings.Contains(refusal.Remedy, "grant") {
				t.Fatalf("%s: remedy names a grant: %q", name, refusal.Remedy)
			}
			if !reflect.DeepEqual(before, verificationPublicState(t, &v)) {
				t.Fatalf("%s: refusal mutated aggregate", name)
			}
		}
		foreign := *start.Attempt
		foreign.Subject.ContractDigest = "foreign"
		if _, err := x.Backend.ApplyVerification(v.ctx, v.command(store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: "network-start", Attempt: &foreign})); err == nil {
			t.Fatal("unregistered subject started")
		}
		// A direct store caller cannot write grant fields into a new attempt.
		forged := *start.Attempt
		forged.GrantID = "forged-grant"
		forged.GrantSnapshot = &store.VerificationPermissionGrant{ID: "forged-grant", Actions: actions}
		first := v.apply(t, store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: start.Key, Attempt: &forged})
		second := v.apply(t, start)
		if first.ID != second.ID || !first.LaunchAuthorized || second.LaunchAuthorized {
			t.Fatal("start replay authorizes duplicate child")
		}
		changed := *start.Attempt
		changed.Environment.Target = "changed"
		if _, err := x.Backend.ApplyVerification(v.ctx, v.command(store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: start.Key, Attempt: &changed})); !errors.Is(err, store.ErrVerificationConflict) {
			t.Fatalf("changed start replay: %v", err)
		}
		var run store.VerificationAttempt
		for _, a := range v.snapshot(t).Attempts {
			if a.ID == first.ID {
				run = a
			}
		}
		if run.GrantID != "" || run.GrantSnapshot != nil || !reflect.DeepEqual(run.LocalActions, actions) || !reflect.DeepEqual(run.EffectiveActions, actions) {
			t.Fatalf("admitted attempt = %+v", run)
		}
	})
	// DEC-175(3): kit-relative filesystem actions, operator interaction, an
	// optional UI's interaction, and no action at all need no local record.
	t.Run("ActionFreeStartsNeedNoLocalBinding", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		if runs := v.snapshot(t).Attempts; len(runs) != 1 || len(runs[0].LocalActions) != 0 || len(runs[0].EffectiveActions) != 0 || runs[0].GrantID != "" || runs[0].GrantSnapshot != nil {
			t.Fatalf("zero-action attempt = %+v", runs)
		}
		obligation := store.VerificationObligation{ID: "local-only", Description: "write a kit-relative report", Sources: []store.VerificationCitation{{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}}, Contract: verification.Exercise{ID: "local-only", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "kit-relative output", Permissions: []verification.Permission{{Kind: "filesystem_read", Path: "input"}, {Kind: "filesystem_write", Path: "out"}}, Prerequisites: []verification.Prerequisite{{Kind: "operator_interaction"}}}}
		registered := v.apply(t, store.VerificationCommand{Kind: store.VerificationRegisterObligation, Obligation: &obligation})
		subject := core.VerificationSubject{Kind: "ordinary", ObligationID: obligation.ID, ContractDigest: registered.Digest}
		actions := []core.VerificationPermission{{Kind: "filesystem_read", Binding: "conveyor", Target: "/kits/fixture/input"}, {Kind: "filesystem_write", Binding: "conveyor", Target: "/kits/fixture/out"}, {Kind: "operator_interaction", Binding: "conveyor"}}
		admitted := v.apply(t, store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: "local-only", Attempt: &store.VerificationAttempt{Subject: subject, EffectiveActions: actions, SafeInputs: map[string]json.RawMessage{}}})
		if !admitted.LaunchAuthorized {
			t.Fatal("local-only start not admitted")
		}
		for _, a := range v.snapshot(t).Attempts {
			if a.ID == admitted.ID && (len(a.LocalActions) != 0 || len(a.EffectiveActions) != len(actions)) {
				t.Fatalf("local-only attempt = %+v", a)
			}
		}
		// An optional UI adds operator_interaction to a script contract.
		ui := store.VerificationObligation{ID: "optional-ui", Description: "script with an optional UI", Sources: obligation.Sources, Contract: verification.Exercise{ID: "optional-ui", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read-only observation"}}
		registered = v.apply(t, store.VerificationCommand{Kind: store.VerificationRegisterObligation, Obligation: &ui})
		uiSubject := core.VerificationSubject{Kind: "ordinary", ObligationID: ui.ID, ContractDigest: registered.Digest}
		if r := v.apply(t, store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: "optional-ui", Attempt: &store.VerificationAttempt{Subject: uiSubject, EffectiveActions: []core.VerificationPermission{{Kind: "operator_interaction", Binding: "conveyor"}}, SafeInputs: map[string]json.RawMessage{}}}); !r.LaunchAuthorized {
			t.Fatal("optional UI start not admitted")
		}
	})
	// BC-P1 to BC-P3 (component-verification-runner invariant 4): a bound
	// container's container_use and database actions are admitted together
	// when local_actions covers both, and a start missing one kind, naming
	// another target, or lacking a local binding is refused. Nothing here
	// starts a container or opens a database connection.
	t.Run("BoundContainerPairLocalCoverage", func(t *testing.T) {
		v := newVerificationFixture(t, x, true)
		obligation := store.VerificationObligation{ID: "bound-" + v.access.TaskID, Description: "use an existing container", Sources: []store.VerificationCitation{{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}}, Contract: verification.Exercise{ID: "bound", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "reconciliation_required", Permissions: []verification.Permission{{Kind: "container_use", TargetBinding: "db"}, {Kind: "database", TargetBinding: "db"}}, Operations: []verification.Operation{{ID: "seed", TargetBinding: "db", Reconciliation: &verification.Entrypoint{Argv: []string{"reconcile"}, TimeoutSeconds: 30}}}}}
		registered := v.apply(t, store.VerificationCommand{Kind: store.VerificationRegisterObligation, Obligation: &obligation})
		subject := core.VerificationSubject{Kind: "ordinary", ObligationID: obligation.ID, ContractDigest: registered.Digest}
		use := core.VerificationPermission{Kind: "container_use", Binding: "db", Target: "docker-id:" + strings.Repeat("b", 64)}
		database := core.VerificationPermission{Kind: "database", Binding: "db", Target: "mysql://[::1]:3306"}
		actions := []core.VerificationPermission{use, database}
		start := func(key string, effective, local []core.VerificationPermission) store.VerificationCommand {
			return store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: key, Attempt: &store.VerificationAttempt{Subject: subject, EffectiveActions: effective, LocalActions: local, SafeInputs: map[string]json.RawMessage{}}}
		}
		otherTarget := use
		otherTarget.Target = "docker-id:" + strings.Repeat("c", 64)
		for name, c := range map[string]store.VerificationCommand{
			"BC-P2 missing database":      start("refused", []core.VerificationPermission{use}, actions),
			"BC-P2 missing container_use": start("refused", []core.VerificationPermission{database}, actions),
			"BC-P3 unequal target":        start("refused", []core.VerificationPermission{otherTarget, database}, actions),
			"no local database binding":   start("refused", actions, []core.VerificationPermission{use}),
			"no local container binding":  start("refused", actions, []core.VerificationPermission{database}),
		} {
			before := verificationPublicState(t, &v)
			if _, err := x.Backend.ApplyVerification(v.ctx, v.command(c)); !errors.Is(err, store.ErrVerificationAccess) {
				t.Fatalf("%s: %v", name, err)
			}
			if !reflect.DeepEqual(before, verificationPublicState(t, &v)) {
				t.Fatalf("%s: refusal mutated aggregate", name)
			}
		}
		admitted := v.apply(t, start("bound-start", actions, actions))
		if !admitted.LaunchAuthorized {
			t.Fatal("bound pair start not admitted")
		}
		var run store.VerificationAttempt
		for _, a := range v.snapshot(t).Attempts {
			if a.ID == admitted.ID {
				run = a
			}
		}
		if !reflect.DeepEqual(run.EffectiveActions, actions) || !reflect.DeepEqual(run.LocalActions, actions) {
			t.Fatalf("bound attempt = %+v", run)
		}
	})
	t.Run("ExpiredClaimCannotStartOrReconcile", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		obligation := v.snapshot(t).Obligations[0]
		obligation.ID = "expiry-" + v.access.TaskID
		registered := v.apply(t, store.VerificationCommand{Kind: store.VerificationRegisterObligation, Obligation: &obligation})
		v.subject = core.VerificationSubject{Kind: "ordinary", ObligationID: obligation.ID, ContractDigest: registered.Digest}
		v.start(t, "expiry-run")
		op := v.apply(t, store.VerificationCommand{Kind: store.VerificationPrepareOperation, Key: "expiry-op", Operation: &store.VerificationOperation{StepID: "step", Target: "fixture", InputDigest: verificationSHA([]byte("{}"))}})
		order, err := x.Backend.GetWorkOrder(v.ctx, v.access.WorkOrderID)
		requireOK(t, err)
		order.LeaseExpiresAt = time.Now().Add(-time.Second)
		requireOK(t, UpdateWorkOrder(x.Context, x.Backend, order, core.WorkOrderCmdRenew))
		start := v.command(store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: "expired-start", Attempt: &store.VerificationAttempt{Subject: v.subject, SafeInputs: map[string]json.RawMessage{}}})
		if _, err = x.Backend.ApplyVerification(v.ctx, start); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("expired start: %v", err)
		}
		reconciliation := v.command(store.VerificationCommand{Kind: store.VerificationReconcileOperation, Operation: &store.VerificationOperation{ID: op.ID}, Observation: &store.VerificationOperationObservation{State: "unknown", Source: "worker", CapturedAt: time.Now().UTC()}})
		if _, err = x.Backend.ApplyVerification(v.ctx, reconciliation); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("expired reconciliation: %v", err)
		}
		// Internal claim-loss reconciliation still cancels abandoned attempts.
		internal := store.WithActor(x.Context, store.Actor{ID: "verification-reconciler", Role: core.ActorSystem})
		if _, err = x.Backend.ReconcileVerificationClaims(internal); err != nil {
			t.Fatal(err)
		}
	})
	// DEC-175(2), (4): the retired grant and revoke commands write no row and
	// no event, whoever sends them and whatever authority they claim.
	t.Run("RetiredGrantCommandsWriteNothing", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		operator, owner := bootstrapOwner(t, x)
		before := verificationPublicState(t, &v)
		for _, kind := range []string{"permissions.grant", "permissions.revoke"} {
			forged := v.command(store.VerificationCommand{Kind: kind, Key: "retired-" + kind})
			forged.Authority.OperateGates = true
			if _, err := x.Backend.ApplyVerification(v.ctx, forged); err == nil {
				t.Fatalf("worker %s accepted", kind)
			}
			if _, err := x.Backend.ApplyVerification(operator, store.VerificationCommand{Access: store.VerificationAccess{UserID: owner.ID, TaskID: v.access.TaskID, WorkOrderID: v.access.WorkOrderID}, Kind: kind, ContextID: v.contextID, Key: "retired-" + kind}); err == nil {
				t.Fatalf("operator %s accepted", kind)
			}
			if !reflect.DeepEqual(before, verificationPublicState(t, &v)) {
				t.Fatalf("retired %s mutated aggregate", kind)
			}
		}
	})
	t.Run("ReleasedAndSuccessorClaimsCannotStart", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		start := func(key string) store.VerificationCommand {
			return v.command(store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: key, Attempt: &store.VerificationAttempt{Subject: v.subject, SafeInputs: map[string]json.RawMessage{}}})
		}
		v.apply(t, store.VerificationCommand{Kind: store.VerificationTerminateAttempt, Attempt: &store.VerificationAttempt{State: "failed", Explanation: "fixture failure"}})
		released := start("after-release")
		requireOK(t, func() error {
			_, err := ReleaseWorkerClaim(x.Context, x.Backend, v.access.WorkOrderID, v.access.Claim.WorkerID, core.WorkOrderRelease{SessionID: v.access.Claim.SessionID, Reason: "fixture handoff"})
			return err
		}())
		if _, err := x.Backend.ApplyVerification(v.ctx, released); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("released claim started: %v", err)
		}
		if _, err := RecoverWorkOrder(x.Context, x.Backend, v.access.WorkOrderID, "start-recover", time.Hour); err != nil {
			t.Fatal(err)
		}
		claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "successor", ClientToken: "successor-token", Lease: time.Hour, ExecutionTimeout: time.Hour}
		claim.Requirements = []core.ServedRequirementContext{{ID: "req-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe the state", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Retain the observation"}}}}}}
		order, err := ClaimWorkOrder(x.Context, x.Backend, v.access.WorkOrderID, claim)
		requireOK(t, err)
		v.access = store.VerificationAccess{TaskID: order.TaskID, WorkOrderID: order.ID, WorkOrderAttemptID: order.AttemptID, ClientToken: claim.ClientToken, Claim: core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID}}
		if _, err = x.Backend.ApplyVerification(v.ctx, start("predecessor-context")); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("successor started on the predecessor context: %v", err)
		}
	})
	t.Run("HistoricalGrantAttempt", func(t *testing.T) { runVerificationHistoricalGrantAttempt(t, x) })
}

// seedHistoricalGrantAttempt writes the grant fields an attempt held when an
// earlier release started it under a server grant. The JSON is a literal of
// that release's shape, independent of current constants (DEC-175(4)).
func seedHistoricalGrantAttempt(t *testing.T, x Fixture, v *verificationFixture, runID string) (string, string) {
	t.Helper()
	if x.SeedHistoricalVerification == nil {
		t.Fatal("conformance fixture must provide SeedHistoricalVerification for the historical grant cases (DEC-175(4))")
	}
	grantID := v.contextID + ":grant-historical"
	subject, err := json.Marshal(v.subject)
	requireOK(t, err)
	revisions, err := json.Marshal(v.revisions)
	requireOK(t, err)
	snapshot := fmt.Sprintf(`{"ID":%q,"ContextID":%q,"WorkspaceID":%q,"TaskID":%q,"WorkOrderID":%q,"WorkOrderAttemptID":%q,"Key":"grant-historical","Actor":"user:historical-operator","ContractDigest":%q,"Subject":%s,"Revisions":%s,"Actions":[{"kind":"network","binding":"api","target":"https://historical.test:443"}],"CreatedAt":"2026-01-02T03:04:05Z"}`, grantID, v.contextID, v.x.Workspace, v.access.TaskID, v.access.WorkOrderID, v.access.WorkOrderAttemptID, strings.Repeat("d", 64), subject, revisions)
	x.SeedHistoricalVerification(t, x.Context, HistoricalVerificationSeed{Table: "verification_attempts", ID: runID, Set: []HistoricalVerificationValue{{Path: []string{"GrantID"}, Value: json.RawMessage(fmt.Sprintf("%q", grantID))}, {Path: []string{"GrantSnapshot"}, Value: json.RawMessage(snapshot)}}})
	return grantID, snapshot
}

// runVerificationHistoricalGrantAttempt proves that an attempt started under a
// server grant stays readable and usable with no grant row: its decode, start
// replay, evidence, outcome report, seal, and history page (DEC-175(4);
// component-verification-service invariants 17, 18, and 42).
func runVerificationHistoricalGrantAttempt(t *testing.T, x Fixture) {
	v := newVerificationFixture(t, x)
	runID := v.runID
	grantID, _ := seedHistoricalGrantAttempt(t, x, &v, runID)
	historical := func(snapshot store.VerificationSnapshot) store.VerificationAttempt {
		t.Helper()
		for _, a := range snapshot.Attempts {
			if a.ID == runID {
				g := a.GrantSnapshot
				if a.GrantID != grantID || g == nil || g.ID != grantID || g.ContextID != v.contextID || g.WorkspaceID != v.x.Workspace || g.TaskID != v.access.TaskID || g.WorkOrderID != v.access.WorkOrderID || g.WorkOrderAttemptID != v.access.WorkOrderAttemptID || g.Key != "grant-historical" || g.Actor != "user:historical-operator" || g.Subject != v.subject || !reflect.DeepEqual(g.Revisions, v.revisions) || !g.CreatedAt.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
					t.Fatalf("historical attempt = %+v grant %+v", a, g)
				}
				if !reflect.DeepEqual(g.Actions, []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://historical.test:443"}}) {
					t.Fatalf("historical grant targets = %+v", g.Actions)
				}
				return a
			}
		}
		t.Fatalf("historical attempt %s absent", runID)
		return store.VerificationAttempt{}
	}
	historical(v.snapshot(t))
	// The identical start replays the original receipt without a second
	// launch, though the stored row holds grant fields the request lacks.
	attempts := len(v.snapshot(t).Attempts)
	replay := v.apply(t, store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: "start-1", Attempt: &store.VerificationAttempt{Subject: v.subject, SafeInputs: map[string]json.RawMessage{}, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}}})
	if replay.ID != runID || replay.LaunchAuthorized || len(v.snapshot(t).Attempts) != attempts {
		t.Fatalf("historical start replay = %+v", replay)
	}
	e := v.envelope("historical-evidence", "historical-batch", "observed before the outcome")
	v.apply(t, store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: e.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(e)}})
	v.apply(t, store.VerificationCommand{Kind: store.VerificationTerminateAttempt, Attempt: &store.VerificationAttempt{State: "blocked", Explanation: "historical attempt blocked"}})
	if run := historical(v.snapshot(t)); run.State != "blocked" {
		t.Fatalf("historical outcome = %+v", run)
	}
	coverage := verificationFixtureCoverage(v.snapshot(t))
	receipt := v.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "operator_action_required", Coverage: coverage, Feedback: "The historical attempt is blocked.", RequiredAction: "Correct the fixture, then recover the verify order."}})
	if len(receipt.Grounds) != 1 || receipt.Grounds[0].Kind != store.VerificationGroundAttemptBlocked || receipt.Grounds[0].AttemptID != runID || len(receipt.Grounds[0].EvidenceIDs) != 1 {
		t.Fatalf("historical seal = %+v", receipt)
	}
	operator, owner := bootstrapOwner(t, x)
	operator = store.WithActor(operator, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	observer := v
	observer.ctx, observer.access.UserID = operator, owner.ID
	historical(observer.snapshot(t))
	// History pages carry bounded metadata, never the raw grant.
	page, err := x.Backend.(store.VerificationReader).ReadVerificationPage(operator, store.VerificationAccess{TaskID: v.access.TaskID, UserID: owner.ID}, store.VerificationPageRequest{Kind: "attempts", ContextID: v.contextID})
	requireOK(t, err)
	found := false
	for _, item := range page.Items {
		if item.ID == runID {
			found = item.State == "blocked"
		}
		if text := string(item.Metadata); strings.Contains(text, "historical.test") || strings.Contains(text, "GrantSnapshot") || strings.Contains(text, grantID) {
			t.Fatalf("attempt page exposes the grant: %s", text)
		}
	}
	if !found {
		t.Fatalf("attempt page lacks the historical attempt: %+v", page.Items)
	}
	// Another task's claim reads none of it.
	foreign := newVerificationFixture(t, x, true)
	if _, err = x.Backend.ReadVerification(foreign.ctx, foreign.access, v.contextID); err == nil {
		t.Fatal("foreign claim read the historical context")
	}
	if _, err = x.Backend.(store.VerificationReader).ReadVerificationPage(operator, store.VerificationAccess{TaskID: foreign.access.TaskID, UserID: owner.ID}, store.VerificationPageRequest{Kind: "attempts", ContextID: v.contextID}); err == nil {
		t.Fatal("foreign task page read the historical context")
	}
}
