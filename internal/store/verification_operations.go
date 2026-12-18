package store

import (
	"context"
	"encoding/hex"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// req-verification-kits REQ-3/REQ-7; component-verification-service (DEC-43).

func verificationBinding(c VerificationCommand, rows []VerificationRow) (core.VerificationBinding, error) {
	r, ok := verificationFind(rows, "verification_contexts", c.ContextID)
	if !ok || r.TaskID != c.Access.TaskID {
		return core.VerificationBinding{}, ErrVerificationAccess
	}
	v := verificationDecode[VerificationContext](r)
	if v.WorkOrderID != c.Access.WorkOrderID || v.WorkOrderAttemptID != c.Access.WorkOrderAttemptID || v.SealedAt != nil {
		return core.VerificationBinding{}, ErrVerificationAccess
	}
	return core.VerificationBinding{ReviewScope: v.ReviewScope, BaselineSHA: v.BaselineSHA, ContextID: v.ID, WorkOrderID: v.WorkOrderID, WorkOrderAttemptID: v.WorkOrderAttemptID, RunID: c.RunID, Revisions: v.Revisions, GoverningPins: v.GoverningPins}, nil
}

func sameVerificationAuthority(a, b core.VerificationBinding) bool {
	return a.ReviewScope == b.ReviewScope && a.BaselineSHA == b.BaselineSHA && verificationEqual(a.Revisions, b.Revisions) && verificationEqual(a.GoverningPins, b.GoverningPins)
}

func verificationOperationMutation(ctx context.Context, ops VerificationOperationScope, c VerificationCommand, rows []VerificationRow, actor string, now time.Time, redactor *redact.Redactor, out *VerificationMutation) error {
	if c.Operation == nil {
		return ErrVerificationInvalid
	}
	binding, err := verificationBinding(c, rows)
	if err != nil {
		return err
	}
	if c.Kind == VerificationReconcileOperation {
		return reconcileVerificationOperation(c, rows, binding, actor, now, redactor, out)
	}
	runRow, ok := verificationFind(rows, "verification_attempts", c.RunID)
	if !ok || runRow.ContextID != c.ContextID || runRow.TaskID != c.Access.TaskID {
		return ErrVerificationAccess
	}
	attempt := verificationDecode[VerificationAttempt](runRow)
	if attempt.WorkOrderAttemptID != c.Access.WorkOrderAttemptID {
		return ErrVerificationAccess
	}
	if c.Kind == VerificationPrepareOperation {
		if _, err := verificationWritableRun(c, rows); err != nil {
			return err
		}
		if c.Key == "" {
			return ErrVerificationInvalid
		}
		v := *c.Operation
		v.ID, v.ContextID, v.RunID, v.Key = "", c.ContextID, c.RunID, c.Key
		v.SubjectKey, v.CreatedBy = verificationSubjectKey(attempt.Subject), actor
		v.CreatedAt, v.History = time.Time{}, nil
		v.Original, v.Successors, v.Recovery = binding, nil, nil
		contract, err := verificationContract(rows, c.ContextID, attempt.Subject)
		if err != nil {
			return err
		}
		v.RetryPolicy = contract.RetryPolicy
		v.TargetResources = verificationTargetResources(attempt.LocalActions, v.Target)
		// An operation on a bound container belongs to one attempt, decided by
		// the frozen contract only, never by request fields
		// (component-verification-service invariant 23).
		attemptScoped := contract.BoundContainer(v.Target)
		if (v.IdempotencyScope == "") != v.IdempotencyValidUntil.IsZero() {
			return ErrVerificationInvalid
		}
		var scopeStats core.RedactionStats
		v.IdempotencyScope, scopeStats = redactor.Redact(v.IdempotencyScope)
		if v.InputDigest != verificationHash(verificationJSON(attempt.SafeInputs)) {
			return verificationRefusal(ErrVerificationConflict, VerificationCodeOperationAttemptInputMismatch, "input_digest",
				"Check the safe inputs recorded for this attempt.", "The input digest does not match the current attempt.")
		}
		declared := false
		for _, op := range contract.Operations {
			if op.ID == v.StepID && op.TargetBinding == v.Target {
				declared = true
			}
		}
		digest, err := hex.DecodeString(v.InputDigest)
		if !declared || !verificationIdentifier(v.StepID) || !verificationIdentifier(v.Target) || err != nil || len(digest) != 32 || strings.ToLower(v.InputDigest) != v.InputDigest {
			return ErrVerificationInvalid
		}
		for _, row := range rows {
			if row.Table != "verification_operations" {
				continue
			}
			old := verificationDecode[VerificationOperation](row)
			if old.Key == c.Key {
				if row.TaskID != c.Access.TaskID {
					return ErrVerificationAccess
				}
				sameRun := old.ContextID == c.ContextID && old.RunID == c.RunID
				if err := checkOperationReplay(old, v, row.State, sameRun || attemptScoped); err != nil {
					return err
				}
				out.Receipt = VerificationReceipt{ID: old.ID, State: row.State}
				if sameRun {
					return nil
				}
				// A later attempt resending an earlier attempt's key is a changed
				// request: it neither reuses nor extends the earlier record
				// (component-verification-service invariants 6 and 23).
				if attemptScoped {
					return ErrVerificationConflict
				}
				for _, b := range old.Successors {
					if verificationEqual(b, binding) {
						return nil
					}
				}
				if row.State == "not_applied" && len(old.TargetResources) != 0 && !slices.Equal(old.TargetResources, v.TargetResources) {
					return verificationRefusal(ErrVerificationConflict, VerificationCodeOperationResourcesChanged, "key", verificationRemedyOperationResources, "Subject %s, step %s, target %s resolves to different resources.", old.SubjectKey, old.StepID, old.Target)
				}
				if row.State == "not_applied" {
					if err := verificationForeignOperationConflicts(ctx, ops, c, old, out); err != nil {
						return err
					}
				}
				if old.RetryPolicy == "operator_action_required" && row.State == "not_applied" {
					if err := consumeOperationAuthorization(&old, binding); err != nil {
						return err
					}
				}
				old.Successors = append(old.Successors, binding)
				row.Body = verificationJSON(old)
				out.Rows = append(out.Rows, row)
				return nil
			}
		}
		// The key decides first, so the result never depends on row order.
		for _, row := range rows {
			if row.Table != "verification_operations" {
				continue
			}
			old := verificationDecode[VerificationOperation](row)
			if old.SubjectKey == v.SubjectKey && old.StepID == v.StepID && old.Target == v.Target {
				class := ErrVerificationState
				if old.InputDigest != v.InputDigest {
					class = ErrVerificationConflict
				}
				if !verificationOperationResolved(row.State) {
					return verificationRefusal(class, VerificationCodeOperationUnresolved, "step_id", verificationRemedyOperation, "Subject %s, step %s, target %s is held by operation %s in state %s.", v.SubjectKey, v.StepID, v.Target, old.ID, row.State)
				}
				if !attemptScoped && row.TaskID == c.Access.TaskID && sameVerificationAuthority(old.Original, binding) && old.InputDigest == v.InputDigest {
					return verificationRefusal(class, VerificationCodeOperationKeyChanged, "key", verificationRemedyOperationKey, "Subject %s, step %s, target %s already has resolved operation %s under another key.", v.SubjectKey, v.StepID, v.Target, old.ID)
				}
			}
		}
		if err := verificationForeignOperationConflicts(ctx, ops, c, v, out); err != nil {
			return err
		}
		v.ID, v.CreatedAt = verificationID(), now
		registered := VerificationOperationObservation{State: "registered", Actor: actor, Source: "operation.prepare", CapturedAt: now, ContextID: c.ContextID, RunID: c.RunID, WorkOrderAttemptID: c.Access.WorkOrderAttemptID}
		registered.PassedOverOperations = out.PassedOverOperations
		v.History = []VerificationOperationObservation{registered}
		out.Rows = append(out.Rows, verificationRow("verification_operations", v.ID, c.Access.TaskID, c.ContextID, c.RunID, c.Key, "registered", v))
		out.Redactions.Add(scopeStats)
		out.Receipt = VerificationReceipt{ID: v.ID, State: "registered"}
		return nil
	}
	if c.Observation == nil {
		return ErrVerificationInvalid
	}
	row, ok := verificationFind(rows, "verification_operations", c.Operation.ID)
	if !ok || row.TaskID != c.Access.TaskID {
		return ErrVerificationAccess
	}
	v := verificationDecode[VerificationOperation](row)
	bound := row.ContextID == c.ContextID && row.RunID == c.RunID
	if n := len(v.Successors); n > 0 {
		bound = verificationEqual(v.Successors[n-1], binding)
	}
	if !bound || v.SubjectKey != verificationSubjectKey(attempt.Subject) {
		return ErrVerificationAccess
	}
	obs := *c.Observation
	if obs.State != "dispatching" && obs.State != "completed" {
		return ErrVerificationInvalid
	}
	if obs.State == "dispatching" || obs.State == "completed" {
		if c.Access.UserID != "" {
			return ErrVerificationAccess
		}
		if _, err := verificationWritableRun(c, rows); err != nil {
			return err
		}
	}
	if obs.State == "dispatching" && !v.IdempotencyValidUntil.IsZero() && !v.IdempotencyValidUntil.After(now) {
		if row.State != "not_applied" || len(v.History) == 0 || v.History[len(v.History)-1].CapturedAt.Before(v.IdempotencyValidUntil) {
			return ErrVerificationState
		}
	}
	// The ordinary relay cannot replace the authenticated recovery boundary.
	if v.RetryPolicy == "operator_action_required" && obs.State == "dispatching" && row.State == "not_applied" {
		authorized := false
		for _, a := range v.Recovery {
			if a.Successor != nil && verificationEqual(*a.Successor, binding) {
				authorized = true
			}
		}
		if !authorized {
			return ErrVerificationState
		}
	}
	if row.State == "not_applied" && obs.State == "dispatching" {
		if err := verificationForeignOperationConflicts(ctx, ops, c, v, out); err != nil {
			return err
		}
	}
	return appendVerificationOperationObservation(c, row, v, obs, actor, now, redactor, out)
}

const unresolvedOperationRemedy = "Do not repeat the operation. Reconcile the outcome only under the original authority with a live verify claim and any required operator authorization. Otherwise ask an operator to investigate."

// operationOutcomeUnresolved refuses a repeat of an operation with no
// confirmed outcome. The check holds no live authorization state, so its one
// next step is the calling verifier's safe act: it stops and hands the
// investigation to a person (req-refusal-next-step AC-1.1;
// component-verification-service).
func operationOutcomeUnresolved() error {
	return withVerificationStep(verificationRefusal(ErrVerificationState, VerificationCodeOperationOutcomeUnresolved, "key",
		unresolvedOperationRemedy, "The earlier operation has no confirmed outcome."),
		core.RefusalThisAgent, "Do not repeat the operation. Submit operator_action_required, so that an operator can investigate the unknown outcome.")
}

// operationInvestigation is the person's act for an operation conflict whose
// earlier outcome is unresolved. A missing original context always needs it.
var operationInvestigation = map[string]string{
	VerificationCodeOperationInputsChanged:             "Investigate the unresolved operation, whose inputs changed.",
	VerificationCodeOperationIdentityMismatch:          "Investigate the identity of the unresolved operation.",
	VerificationCodeOperationPolicyMismatch:            "Investigate the original retry contract of the unresolved operation.",
	VerificationCodeOperationAuthorityAndInputsChanged: "Investigate the unresolved operation under its original authority and inputs.",
	VerificationCodeOperationAuthorityChanged:          "Investigate the unresolved operation under its original authority.",
	VerificationCodeOperationBindingMissing:            "Investigate the missing original verification context.",
}

func operationConflict(state, code, field, remedy, rule string) error {
	resolved := verificationOperationResolved(state)
	if !resolved {
		remedy += " The earlier outcome is unresolved. " + unresolvedOperationRemedy
	}
	err := verificationRefusal(ErrVerificationConflict, code, field, remedy, rule)
	if !resolved || code == VerificationCodeOperationBindingMissing {
		return withVerificationStep(err, core.RefusalOperator, operationInvestigation[code])
	}
	return err
}

func operationInputsChanged(state string) error {
	return operationConflict(state, VerificationCodeOperationInputsChanged, "input_digest",
		"Compare the safe inputs with the original attempt before proceeding.", "The inputs differ from the earlier operation.")
}

// A changed digest must not hide a change in the authority required for reuse.
func checkOperationReplay(old, next VerificationOperation, state string, attemptOnly bool) error {
	if old.SubjectKey != next.SubjectKey || old.StepID != next.StepID || old.Target != next.Target {
		return operationConflict(state, VerificationCodeOperationIdentityMismatch, "key",
			"Check the original subject, step and target.", "The key identifies a different operation.")
	}
	if old.RetryPolicy != next.RetryPolicy || old.IdempotencyScope != next.IdempotencyScope || !old.IdempotencyValidUntil.Equal(next.IdempotencyValidUntil) {
		return operationConflict(state, VerificationCodeOperationPolicyMismatch, "key",
			"Check the original operation contract.", "The retry policy, idempotency scope or expiry changed.")
	}
	inputsChanged := old.InputDigest != next.InputDigest
	if !attemptOnly {
		if old.Original.ContextID == "" {
			return operationConflict(state, VerificationCodeOperationBindingMissing, "context_id",
				"Stop and ask an operator to investigate the missing record.", "The original verification context is missing.")
		}
		if !sameVerificationAuthority(old.Original, next.Original) {
			if inputsChanged {
				return operationConflict(state, VerificationCodeOperationAuthorityAndInputsChanged, "context_id",
					"Stop and compare the governing context and safe inputs with the original attempt.", "Both verification authority and operation inputs changed.")
			}
			return operationConflict(state, VerificationCodeOperationAuthorityChanged, "context_id",
				"Stop and compare the review scope, baseline, revisions and governing pins with the original context.", "The verification authority changed.")
		}
	}
	if inputsChanged {
		return operationInputsChanged(state)
	}
	if !attemptOnly && !verificationOperationResolved(state) {
		return operationOutcomeUnresolved()
	}
	return nil
}

// consumeOperationAuthorization binds the operation's own earliest unused
// not_applied authorization to a re-preparation. The server selects it, and
// record order breaks a tie in time. Only re-preparation consumes an operation
// authorization (component-verification-service invariants 25 and 45;
// DEC-133(3)).
func consumeOperationAuthorization(op *VerificationOperation, binding core.VerificationBinding) error {
	selected := operationAuthorization(op, "not_applied", func(a VerificationOperationAuthorization) bool {
		return sameVerificationAuthority(a.Original, binding)
	})
	if selected < 0 {
		return ErrVerificationState
	}
	copy := binding
	op.Recovery[selected].Successor = &copy
	return nil
}

// operationAuthorization returns the index of the operation's earliest
// authorization that no re-preparation has consumed, whose disposition equals
// disposition, whose input digest matches the operation, and that passes
// accept. It returns -1 when none qualifies.
func operationAuthorization(op *VerificationOperation, disposition string, accept func(VerificationOperationAuthorization) bool) int {
	selected := -1
	for i, a := range op.Recovery {
		if a.Successor != nil || a.Disposition != disposition || a.InputDigest != op.InputDigest || !accept(a) {
			continue
		}
		if selected < 0 || a.At.Before(op.Recovery[selected].At) {
			selected = i
		}
	}
	return selected
}

func reconcileVerificationOperation(c VerificationCommand, rows []VerificationRow, binding core.VerificationBinding, actor string, now time.Time, redactor *redact.Redactor, out *VerificationMutation) error {
	if c.Observation == nil {
		return ErrVerificationInvalid
	}
	switch c.Observation.State {
	case "applied", "not_applied", "unknown":
	default:
		return ErrVerificationInvalid
	}
	row, ok := verificationFind(rows, "verification_operations", c.Operation.ID)
	if !ok || row.TaskID != c.Access.TaskID {
		return ErrVerificationAccess
	}
	op := verificationDecode[VerificationOperation](row)
	if op.Original.ContextID == "" || !sameVerificationAuthority(op.Original, binding) {
		return ErrVerificationConflict
	}
	// component-verification-service: claim-bound reconciliation runs under
	// the caller's live claim of this context, which the store authenticated
	// before this point. No grant row takes part (DEC-175(2)). Operator
	// recovery and the internal claim-loss reconciler do not pass here.
	if _, ok := verificationFind(rows, "verification_contexts", c.ContextID); !ok {
		return ErrVerificationAccess
	}
	if op.RetryPolicy == "operator_action_required" {
		// component-verification-service invariant 25: the server selects an
		// operation authorization that no re-preparation has consumed, with the
		// outcome as its disposition. The reconciliation leaves it for one
		// re-preparation, so it binds no Successor here.
		if operationAuthorization(&op, c.Observation.State, func(VerificationOperationAuthorization) bool { return true }) < 0 {
			return ErrVerificationState
		}
	}
	return appendVerificationOperationObservation(c, row, op, *c.Observation, actor, now, redactor, out)
}

func appendVerificationOperationObservation(c VerificationCommand, row VerificationRow, op VerificationOperation, obs VerificationOperationObservation, actor string, now time.Time, redactor *redact.Redactor, out *VerificationMutation) error {
	obs.PassedOverOperations = nil
	obs.Actor = actor
	obs.ContextID, obs.WorkOrderAttemptID, obs.RunID = c.ContextID, c.Access.WorkOrderAttemptID, c.RunID
	if obs.Source == "" || obs.CapturedAt.IsZero() || obs.CapturedAt.After(now.Add(time.Minute)) {
		return ErrVerificationInvalid
	}
	var referenceStats, sourceStats core.RedactionStats
	obs.ProviderReference, referenceStats = redactor.Redact(core.SanitizeVerificationProviderReference(obs.ProviderReference))
	obs.Source, sourceStats = redactor.Redact(obs.Source)
	out.Receipt = VerificationReceipt{ID: op.ID, State: row.State}
	if len(op.History) > 0 && verificationEqual(op.History[len(op.History)-1], obs) {
		return nil
	}
	if core.VerificationOperationTransition(row.State, obs.State) != nil {
		return ErrVerificationState
	}
	op.History = append(op.History, obs)
	row.State, row.Body = obs.State, verificationJSON(op)
	out.Rows = append(out.Rows, row)
	out.Redactions.Add(referenceStats)
	out.Redactions.Add(sourceStats)
	out.Receipt.State, out.Receipt.DispatchAuthorized = obs.State, obs.State == "dispatching"
	return nil
}

func verificationOperationRun(row VerificationRow) string {
	op := verificationDecode[VerificationOperation](row)
	if len(op.Successors) > 0 {
		return op.Successors[len(op.Successors)-1].RunID
	}
	return op.RunID
}

// verificationForeignOperationConflicts applies the two workspace-wide rules a
// registration keeps after a store reads only the task's own operation rows: a
// logical key another task owns is refused, and another task's unresolved
// operation for the same subject, step, and target blocks this registration
// (component-verification-service). An operation whose owning task is merged
// or closed is passed over instead: that task can never dispatch, reconcile,
// or recover it again, so it guards nothing. The passed-over operation stays
// unchanged, and out records it on this task's event. A live owner's operation
// still refuses, whatever its position among the rows.
func verificationForeignOperationConflicts(ctx context.Context, ops VerificationOperationScope, c VerificationCommand, v VerificationOperation, out *VerificationMutation) error {
	if ops == nil {
		return nil
	}
	if c.Key != "" {
		row, found, err := ops.VerificationOperationByKey(ctx, c.Key)
		if err != nil {
			return err
		}
		if found && row.TaskID != c.Access.TaskID {
			return ErrVerificationAccess
		}
	}
	foreign, err := ops.UnresolvedVerificationOperations(ctx, v.SubjectKey, v.StepID, v.Target)
	if err != nil {
		return err
	}
	noteVerificationReadTask(ctx, VerificationReadWorkspace, c.Access.TaskID, len(foreign))
	var passed []VerificationPassedOverOperation
	for _, f := range foreign {
		row := f.Row
		if row.TaskID == c.Access.TaskID || verificationOperationResolved(row.State) {
			continue
		}
		old := verificationDecode[VerificationOperation](row)
		if old.SubjectKey != v.SubjectKey || old.StepID != v.StepID || old.Target != v.Target || !verificationResourcesOverlap(old.TargetResources, v.TargetResources) {
			continue
		}
		if core.TaskTerminal(f.OwnerState) {
			passed = append(passed, VerificationPassedOverOperation{OperationID: row.ID, OwnerTaskID: row.TaskID, OwnerTaskState: f.OwnerState, OperationState: row.State})
			continue
		}
		class := ErrVerificationState
		if old.InputDigest != v.InputDigest {
			class = ErrVerificationConflict
		}
		// The holder's claim state is not read here, so the one next step is
		// the calling verifier's own act (req-refusal-next-step AC-1.1).
		return withVerificationStep(verificationRefusal(class, VerificationCodeOperationHeldByAnotherTask, "step_id", verificationRemedyForeignOperation, "Subject %s, step %s, target %s is held by task %s and verify order %s with retry policy %s.", v.SubjectKey, v.StepID, v.Target, row.TaskID, old.Original.WorkOrderID, old.RetryPolicy),
			core.RefusalThisAgent, "Report this attempt blocked and submit operator_action_required.")
	}
	if out != nil {
		out.PassedOverOperations = append(out.PassedOverOperations, passed...)
	}
	return nil
}

// verificationTargetResources scopes only wholly host-local bindings. Empty
// means the binding-wide guard must be retained, including for legacy rows.
func verificationTargetResources(actions []core.VerificationPermission, binding string) []string {
	var resources, containers []string
	for _, action := range actions {
		if action.Binding != binding {
			continue
		}
		resource, ok := verification.VerificationHostLocalResource(action.Kind, action.Target)
		if !ok {
			return nil
		}
		if action.Kind == "container_use" {
			containers = append(containers, resource)
		} else {
			resources = append(resources, resource)
		}
	}
	if len(containers) != 0 {
		resources = containers
	}
	slices.Sort(resources)
	return slices.Compact(resources)
}

func verificationResourcesOverlap(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	canonical := func(resources []string) ([]string, bool) {
		out := make([]string, 0, len(resources))
		for _, resource := range resources {
			if port, ok := strings.CutPrefix(resource, "tcp-loopback:"); ok {
				n, err := strconv.ParseUint(port, 10, 16)
				if err != nil || n == 0 {
					return nil, false
				}
				out = append(out, "tcp-loopback:"+strconv.FormatUint(n, 10))
				continue
			}
			kind := "container_use"
			if u, err := url.Parse(resource); err == nil {
				switch u.Scheme {
				case "http", "https":
					kind = "network"
				case "postgres", "mysql":
					kind = "database"
				}
			}
			value, ok := verification.VerificationHostLocalResource(kind, resource)
			if !ok {
				return nil, false
			}
			out = append(out, value)
		}
		return out, true
	}
	left, ok := canonical(a)
	if !ok {
		return true
	}
	right, ok := canonical(b)
	if !ok {
		return true
	}
	for _, resource := range left {
		if slices.Contains(right, resource) {
			return true
		}
	}
	return false
}
