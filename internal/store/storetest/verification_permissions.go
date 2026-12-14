package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// GrantVerificationFixture creates real operator authority through the shared
// store boundary. It is setup for lifecycle tests, never a permission bypass.
func GrantVerificationFixture(t *testing.T, b store.Backend, ctx context.Context, taskID, orderID, contextID, key string, subject core.VerificationSubject, actions []core.VerificationPermission) string {
	t.Helper()
	ws, _ := store.WorkspaceFromContext(ctx)
	operator, owner := bootstrapOwner(t, Fixture{Backend: b, Context: ctx, Workspace: ws})
	if actions == nil {
		actions = []core.VerificationPermission{}
	}
	request := store.VerificationPermissionRequest{ContextID: contextID, RequestKey: key, Subject: subject, Actions: actions}
	receipt, err := b.ApplyVerification(operator, store.VerificationCommand{Access: store.VerificationAccess{UserID: owner.ID, TaskID: taskID, WorkOrderID: orderID}, Kind: store.VerificationGrantPermissions, ContextID: contextID, Key: key, Permissions: &request})
	requireOK(t, err)
	return receipt.ID
}

func runVerificationPermissions(t *testing.T, x Fixture) {
	t.Run("GrantBindingIntersectionAndLaunchReplay", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		obligation := store.VerificationObligation{ID: "network", Description: "read fixture API", Sources: []store.VerificationCitation{{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}}, Contract: verification.Exercise{ID: "network", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read-only fixture", Permissions: []verification.Permission{{Kind: "network", TargetBinding: "api"}}}}
		registered := v.apply(t, store.VerificationCommand{Kind: store.VerificationRegisterObligation, Obligation: &obligation})
		subject := core.VerificationSubject{Kind: "ordinary", ObligationID: obligation.ID, ContractDigest: registered.Digest}
		actions := []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://api.test:443"}}
		grant := GrantVerificationFixture(t, x.Backend, x.Context, v.access.TaskID, v.access.WorkOrderID, v.contextID, "network-grant", subject, actions)
		start := store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: "network-start", Attempt: &store.VerificationAttempt{Subject: subject, GrantID: grant, EffectiveActions: actions, LocalActions: actions, SafeInputs: map[string]json.RawMessage{}}}
		before := verificationPublicState(t, &v)
		for _, mutate := range []func(*store.VerificationAttempt){
			func(a *store.VerificationAttempt) { a.LocalActions = nil },
			func(a *store.VerificationAttempt) { a.EffectiveActions = []core.VerificationPermission{} },
			func(a *store.VerificationAttempt) { a.Subject.ContractDigest = "foreign" },
			func(a *store.VerificationAttempt) { a.GrantID = v.snapshot(t).Attempts[0].GrantID },
		} {
			copy := *start.Attempt
			mutate(&copy)
			bad := start
			bad.Attempt = &copy
			if _, err := x.Backend.ApplyVerification(v.ctx, v.command(bad)); err == nil {
				t.Fatal("invalid permission admission succeeded")
			}
			if !reflect.DeepEqual(before, verificationPublicState(t, &v)) {
				t.Fatal("permission refusal mutated aggregate")
			}
		}
		first := v.apply(t, start)
		second := v.apply(t, start)
		if first.ID != second.ID || !first.LaunchAuthorized || second.LaunchAuthorized {
			t.Fatal("start replay authorizes duplicate child")
		}
		var run store.VerificationAttempt
		for _, a := range v.snapshot(t).Attempts {
			if a.ID == first.ID {
				run = a
			}
		}
		if run.GrantSnapshot == nil || len(run.LocalActions) != 1 || !reflect.DeepEqual(run.EffectiveActions, actions) {
			t.Fatal("intersection snapshot absent")
		}
	})
	// BC-P1 to BC-P3 (component-verification-runner invariant 4): a bound
	// container's container_use and database actions are granted and admitted
	// together, and a start missing one kind or naming another target is
	// refused. Nothing here starts a container or opens a database connection.
	t.Run("BoundContainerPairGrantAndStart", func(t *testing.T) {
		v := newVerificationFixture(t, x, true)
		obligation := store.VerificationObligation{ID: "bound-" + v.access.TaskID, Description: "use an existing container", Sources: []store.VerificationCitation{{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}}, Contract: verification.Exercise{ID: "bound", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "reconciliation_required", Permissions: []verification.Permission{{Kind: "container_use", TargetBinding: "db"}, {Kind: "database", TargetBinding: "db"}}, Operations: []verification.Operation{{ID: "seed", TargetBinding: "db", Reconciliation: &verification.Entrypoint{Argv: []string{"reconcile"}, TimeoutSeconds: 30}}}}}
		registered := v.apply(t, store.VerificationCommand{Kind: store.VerificationRegisterObligation, Obligation: &obligation})
		subject := core.VerificationSubject{Kind: "ordinary", ObligationID: obligation.ID, ContractDigest: registered.Digest}
		use := core.VerificationPermission{Kind: "container_use", Binding: "db", Target: "docker-id:" + strings.Repeat("b", 64)}
		database := core.VerificationPermission{Kind: "database", Binding: "db", Target: "mysql://[::1]:3306"}
		actions := []core.VerificationPermission{use, database}
		grant := GrantVerificationFixture(t, x.Backend, x.Context, v.access.TaskID, v.access.WorkOrderID, v.contextID, "bound-grant", subject, actions)
		start := func(key string, effective []core.VerificationPermission) store.VerificationCommand {
			return store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: key, Attempt: &store.VerificationAttempt{Subject: subject, GrantID: grant, EffectiveActions: effective, LocalActions: effective, SafeInputs: map[string]json.RawMessage{}}}
		}
		otherTarget := use
		otherTarget.Target = "docker-id:" + strings.Repeat("c", 64)
		for name, effective := range map[string][]core.VerificationPermission{
			"BC-P2 missing database":      {use},
			"BC-P2 missing container_use": {database},
			"BC-P3 unequal target":        {otherTarget, database},
		} {
			before := verificationPublicState(t, &v)
			if _, err := x.Backend.ApplyVerification(v.ctx, v.command(start("refused", effective))); !errors.Is(err, store.ErrVerificationAccess) {
				t.Fatalf("%s: %v", name, err)
			}
			if !reflect.DeepEqual(before, verificationPublicState(t, &v)) {
				t.Fatalf("%s: refusal mutated aggregate", name)
			}
		}
		admitted := v.apply(t, start("bound-start", actions))
		if !admitted.LaunchAuthorized {
			t.Fatal("bound pair start not admitted")
		}
		var run store.VerificationAttempt
		for _, a := range v.snapshot(t).Attempts {
			if a.ID == admitted.ID {
				run = a
			}
		}
		if !reflect.DeepEqual(run.EffectiveActions, actions) {
			t.Fatalf("effective actions = %+v", run.EffectiveActions)
		}
	})
	t.Run("ExpiredClaimCannotGrantOrReconcile", func(t *testing.T) {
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
		operator, owner := bootstrapOwner(t, x)
		cmd := store.VerificationCommand{Access: store.VerificationAccess{UserID: owner.ID, TaskID: v.access.TaskID, WorkOrderID: v.access.WorkOrderID}, Kind: store.VerificationGrantPermissions, ContextID: v.contextID, Key: "expired", Permissions: &store.VerificationPermissionRequest{Subject: v.subject, Actions: []core.VerificationPermission{}}}
		if _, err = x.Backend.ApplyVerification(operator, cmd); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("expired grant: %v", err)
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

	t.Run("PermissionGrantAuthorityAndRevocation", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		snapshot := v.snapshot(t)
		run := snapshot.Attempts[0]
		if run.GrantSnapshot == nil || run.GrantID == "" || run.GrantSnapshot.WorkOrderAttemptID != v.access.WorkOrderAttemptID {
			t.Fatal("grant authority not frozen")
		}
		operator, owner := bootstrapOwner(t, x)
		request := store.VerificationPermissionRequest{ContextID: v.contextID, RequestKey: "revoke", RevokeGrantID: run.GrantID, Reason: "fixture revocation"}
		c := store.VerificationCommand{Access: store.VerificationAccess{TaskID: v.access.TaskID, WorkOrderID: v.access.WorkOrderID, UserID: owner.ID}, ContextID: v.contextID, Kind: store.VerificationRevokePermissions, Key: "revoke", Permissions: &request}
		forged := c
		forged.Access = v.access
		forged.Authority.OperateGates = true
		if _, err := x.Backend.ApplyVerification(v.ctx, forged); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("worker granted authority: %v", err)
		}
		r, err := x.Backend.ApplyVerification(operator, c)
		requireOK(t, err)
		again, err := x.Backend.ApplyVerification(operator, c)
		requireOK(t, err)
		if r.ID != again.ID {
			t.Fatal("revocation replay changed identity")
		}
		snapshot = v.snapshot(t)
		if snapshot.Attempts[0].State != "cancelled" || len(snapshot.PermissionRevocations) != 1 {
			t.Fatal("revocation did not atomically cancel")
		}
		e := v.envelope("after-revoke", "after-revoke", "no write")
		_, err = x.Backend.ApplyVerification(v.ctx, v.command(store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: e.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(e)}}))
		if !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("write after revocation: %v", err)
		}
		start := v.command(store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: "forged-start", Attempt: &store.VerificationAttempt{Subject: v.subject, GrantID: run.GrantID, EffectiveActions: []core.VerificationPermission{}, SafeInputs: map[string]json.RawMessage{}}})
		if _, err = x.Backend.ApplyVerification(v.ctx, start); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("revoked grant starts attempt: %v", err)
		}
		start.Attempt.GrantID = "absent"
		if _, err = x.Backend.ApplyVerification(v.ctx, start); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("missing grant starts attempt: %v", err)
		}
		grantID := GrantVerificationFixture(t, x.Backend, x.Context, v.access.TaskID, v.access.WorkOrderID, v.contextID, "replacement", v.subject, nil)
		start.Attempt.GrantID = grantID
		start.Attempt.EffectiveActions = []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://example.test"}}
		if _, err = x.Backend.ApplyVerification(v.ctx, start); !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("effective actions escalate grant: %v", err)
		}
	})
	// component-verification-runner: an authorized operator receives a stable reason for
	// every claim-window and request refusal, while the sentinel is unchanged.
	t.Run("GrantRefusalReasons", func(t *testing.T) {
		v := newVerificationFixture(t, x)
		operator, owner := bootstrapOwner(t, x)
		apply := func(contextID, key string, request store.VerificationPermissionRequest) (store.VerificationReceipt, string, error) {
			request.ContextID, request.RequestKey = contextID, key
			kind := store.VerificationGrantPermissions
			if request.RevokeGrantID != "" {
				kind = store.VerificationRevokePermissions
			}
			r, err := x.Backend.ApplyVerification(operator, store.VerificationCommand{Access: store.VerificationAccess{UserID: owner.ID, TaskID: v.access.TaskID, WorkOrderID: v.access.WorkOrderID}, Kind: kind, ContextID: contextID, Key: key, Permissions: &request})
			reason, _, _, _ := store.VerificationRefusalDetail(err)
			return r, reason, err
		}
		grant := store.VerificationPermissionRequest{Subject: v.subject, Actions: []core.VerificationPermission{}}
		unregistered := grant
		unregistered.Subject.ContractDigest = "unregistered"
		if _, reason, err := apply(v.contextID, "unregistered", unregistered); reason != store.VerificationRefusalSubjectUnregistered || err == nil {
			t.Fatalf("unregistered subject: %s %v", reason, err)
		}
		first, _, err := apply(v.contextID, "reasons", grant)
		requireOK(t, err)
		changed := grant
		changed.Actions = []core.VerificationPermission{{Kind: "operator_interaction", Binding: "conveyor"}}
		if _, reason, err := apply(v.contextID, "reasons", changed); reason != store.VerificationRefusalRequestConflict || !errors.Is(err, store.ErrVerificationConflict) {
			t.Fatalf("changed request: %s %v", reason, err)
		}
		if _, reason, err := apply(v.contextID, "revoke-unknown", store.VerificationPermissionRequest{RevokeGrantID: v.contextID + ":absent", Reason: "fixture"}); reason != store.VerificationRefusalGrantUnknown || !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("unknown revocation: %s %v", reason, err)
		}
		if _, _, err := apply(v.contextID, "revoke-blank", store.VerificationPermissionRequest{RevokeGrantID: first.ID}); !errors.Is(err, store.ErrVerificationInvalid) {
			t.Fatalf("blank revocation reason: %v", err)
		}
		_, _, err = apply(v.contextID, "revoke", store.VerificationPermissionRequest{RevokeGrantID: first.ID, Reason: "fixture"})
		requireOK(t, err)
		if _, reason, err := apply(v.contextID, "reasons", grant); reason != store.VerificationRefusalGrantRevoked || err == nil {
			t.Fatalf("revoked replay: %s %v", reason, err)
		}
		requireOK(t, func() error {
			_, err := ReleaseWorkerClaim(x.Context, x.Backend, v.access.WorkOrderID, v.access.Claim.WorkerID, core.WorkOrderRelease{SessionID: v.access.Claim.SessionID, Reason: "fixture handoff"})
			return err
		}())
		if _, reason, err := apply(v.contextID, "released", grant); reason != store.VerificationRefusalNotClaimed || !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("released claim: %s %v", reason, err)
		}
		if _, err = RecoverWorkOrder(x.Context, x.Backend, v.access.WorkOrderID, "reasons-recover", time.Hour); err != nil {
			t.Fatal(err)
		}
		claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "successor", ClientToken: "successor-token", Lease: time.Hour, ExecutionTimeout: time.Hour}
		claim.Requirements = []core.ServedRequirementContext{{ID: "req-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe the state", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Retain the observation"}}}}}}
		if _, err = ClaimWorkOrder(x.Context, x.Backend, v.access.WorkOrderID, claim); err != nil {
			t.Fatal(err)
		}
		if _, reason, err := apply(v.contextID, "successor", grant); reason != store.VerificationRefusalContextStale || !errors.Is(err, store.ErrVerificationAccess) {
			t.Fatalf("predecessor context: %s %v", reason, err)
		}
	})

	// req-verification-kits REQ-11 / component-verification-runner invariant 46:
	// prepare_verification writes an automatic grant for each configured kit
	// subject, once, in the context transaction; the grant covers the contract
	// but never an operator_interaction the contract does not declare.
	t.Run("AutomaticGrantCoversContractOnly", func(t *testing.T) {
		v := newVerificationFixture(t, x, true)
		exercise := verification.Exercise{ID: "unit", Kind: "script", Argv: []string{"true"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read-only fixture", Permissions: []verification.Permission{{Kind: "network", TargetBinding: "api"}}}
		granted := core.VerificationSubject{Kind: "kit", KitID: "smoke", KitVersion: "1", ContentDigest: strings.Repeat("d", 64), ExerciseID: "unit"}
		waiting := core.VerificationSubject{Kind: "kit", KitID: "other", KitVersion: "1", ContentDigest: strings.Repeat("e", 64), ExerciseID: "unit"}
		pins := []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}
		kits := []verification.KitReceipt{}
		for _, s := range []core.VerificationSubject{granted, waiting} {
			kits = append(kits, verification.KitReceipt{KitID: s.KitID, Digest: s.ContentDigest, Pins: pins, StageMatch: true, Eligibility: "eligible", Reasons: []verification.SelectionReason{}})
		}
		selection := store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, ManifestRevision: v.revisions[0].SHA, SourceRevision: v.revisions[0].SHA, ContextPins: pins, Stage: "verify", Kits: kits, Diagnostics: []verification.Diagnostic{}}, Subjects: []store.VerificationSubjectContract{{Subject: granted, Contract: exercise}, {Subject: waiting, Contract: exercise}}}
		create := func(key string, auto ...core.VerificationSubject) (store.VerificationReceipt, error) {
			return x.Backend.ApplyVerification(v.ctx, v.command(store.VerificationCommand{Kind: store.VerificationCreateContext, Key: key, Context: &store.VerificationContext{Revisions: v.revisions, GoverningPins: v.pins, Discovery: []json.RawMessage{}}, Selection: &selection, AutoGrantSubjects: auto}))
		}
		grantEvents := func() int {
			events, err := x.Backend.ListEvents(x.Context, v.access.TaskID)
			requireOK(t, err)
			n := 0
			for _, e := range events {
				if e.Kind == "verification.permissions.grant" && e.ActorID == store.VerificationAutoGrantActor && e.ActorRole == core.ActorSystem {
					n++
				}
			}
			return n
		}
		// A subject the command did not select, or an ordinary subject, is
		// refused and the whole context write rolls back.
		stranger := granted
		stranger.KitID = "unselected"
		for _, bad := range []core.VerificationSubject{stranger, {Kind: "ordinary", ObligationID: "ordinary", ContractDigest: strings.Repeat("f", 64)}} {
			if _, err := create("auto-refused", bad); !errors.Is(err, store.ErrVerificationInvalid) {
				t.Fatalf("unselected automatic grant %+v: %v", bad, err)
			}
		}
		if grantEvents() != 0 {
			t.Fatal("refused automatic grant left an event")
		}
		receipt, err := create("auto", granted, granted)
		requireOK(t, err)
		v.contextID = receipt.ID
		snapshot := v.snapshot(t)
		if len(snapshot.PermissionGrants) != 1 {
			t.Fatalf("grants = %d, want one for a subject listed twice", len(snapshot.PermissionGrants))
		}
		grant := snapshot.PermissionGrants[0]
		if grant.Source != store.VerificationGrantSourceAutomatic || grant.Actor != store.VerificationAutoGrantActor || !grant.CoversContract || grant.Subject != granted || len(grant.Actions) != 0 {
			t.Fatalf("automatic grant = %+v", grant)
		}
		if !reflect.DeepEqual(snapshot.AwaitingOperatorGrant, []core.VerificationSubject{waiting}) {
			t.Fatalf("awaiting = %+v", snapshot.AwaitingOperatorGrant)
		}
		if grantEvents() != 1 {
			t.Fatalf("grant events = %d", grantEvents())
		}
		replay, err := create("auto", granted, granted)
		requireOK(t, err)
		if replay.ID != receipt.ID || len(v.snapshot(t).PermissionGrants) != 1 || grantEvents() != 1 {
			t.Fatal("create-context replay wrote a second grant or event")
		}

		api := core.VerificationPermission{Kind: "network", Binding: "api", Target: "https://api.test:443"}
		start := func(key string, effective, local []core.VerificationPermission) (store.VerificationReceipt, error) {
			return x.Backend.ApplyVerification(v.ctx, v.command(store.VerificationCommand{Kind: store.VerificationStartAttempt, Key: key, Attempt: &store.VerificationAttempt{Subject: granted, GrantID: grant.ID, EffectiveActions: effective, LocalActions: local, SafeInputs: map[string]json.RawMessage{}}}))
		}
		interaction := core.VerificationPermission{Kind: "operator_interaction", Binding: v.revisions[0].Repository}
		other := core.VerificationPermission{Kind: "network", Binding: "other", Target: "https://other.test:443"}
		before := verificationPublicState(t, &v)
		for name, c := range map[string]struct{ effective, local []core.VerificationPermission }{
			"operator_interaction on a contract with no slot": {[]core.VerificationPermission{api, interaction}, []core.VerificationPermission{api, interaction}},
			"action outside the contract":                     {[]core.VerificationPermission{other}, []core.VerificationPermission{other}},
			"no local grant":                                  {[]core.VerificationPermission{api}, nil},
		} {
			if _, err := start("refused", c.effective, c.local); !errors.Is(err, store.ErrVerificationAccess) {
				t.Fatalf("%s: %v", name, err)
			}
			if !reflect.DeepEqual(before, verificationPublicState(t, &v)) {
				t.Fatalf("%s: refusal mutated aggregate", name)
			}
		}
		admitted, err := start("auto-start", []core.VerificationPermission{api}, []core.VerificationPermission{api})
		requireOK(t, err)
		if !admitted.LaunchAuthorized {
			t.Fatal("start under an automatic grant was not admitted")
		}
		var run store.VerificationAttempt
		for _, a := range v.snapshot(t).Attempts {
			if a.ID == admitted.ID {
				run = a
			}
		}
		if run.GrantSnapshot == nil || run.GrantSnapshot.Source != store.VerificationGrantSourceAutomatic || !reflect.DeepEqual(run.EffectiveActions, []core.VerificationPermission{api}) {
			t.Fatalf("attempt grant snapshot = %+v", run.GrantSnapshot)
		}

		// Revoking the automatic grant makes its subject wait for an operator again.
		operator, owner := bootstrapOwner(t, x)
		_, err = x.Backend.ApplyVerification(operator, store.VerificationCommand{Access: store.VerificationAccess{UserID: owner.ID, TaskID: v.access.TaskID, WorkOrderID: v.access.WorkOrderID}, Kind: store.VerificationRevokePermissions, ContextID: v.contextID, Key: "revoke-auto", Permissions: &store.VerificationPermissionRequest{ContextID: v.contextID, RequestKey: "revoke-auto", RevokeGrantID: grant.ID, Reason: "fixture"}})
		requireOK(t, err)
		if got := v.snapshot(t).AwaitingOperatorGrant; len(got) != 2 {
			t.Fatalf("awaiting after revocation = %+v", got)
		}
	})
}
