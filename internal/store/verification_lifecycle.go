package store

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// verificationFilterJSON returns the sanitized form and what it removed. A
// credential-named field, a credential-named URL query parameter, and URL user
// info match by name, so they count as pattern removals beside the redactor's
// own classes (req-security-boundaries AC-3.1; component-verification-service
// invariant 30). A value this filter already replaced doesn't count again.
func verificationFilterJSON(r *redact.Redactor, b []byte) ([]byte, core.RedactionStats, error) {
	var value any
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	if err := d.Decode(&value); err != nil {
		return nil, core.RedactionStats{}, err
	}
	var named int64
	const fieldPlaceholder = "[REDACTED:field]"
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				lower := strings.ToLower(k)
				switch lower {
				case "authorization", "proxy-authorization", "cookie", "set-cookie", "password", "secret", "access_token", "refresh_token", "api_key", "apikey":
					if child != nil && child != "" && child != fieldPlaceholder {
						named++
					}
					x[k] = fieldPlaceholder
					continue
				}
				if lower == "url" {
					if raw, ok := child.(string); ok {
						if u, err := url.Parse(raw); err == nil {
							if u.User != nil {
								named++
							}
							u.User = nil
							q := u.Query()
							for key := range q {
								lk := strings.ToLower(key)
								if strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "password") || lk == "key" || lk == "api_key" {
									if q.Get(key) != fieldPlaceholder {
										named++
									}
									q.Set(key, fieldPlaceholder)
								}
							}
							u.RawQuery = q.Encode()
							child = u.String()
						}
					}
				}
				x[k] = walk(child)
			}
			return x
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
			return x
		default:
			return v
		}
	}
	filtered, err := json.Marshal(walk(value))
	if err != nil {
		return nil, core.RedactionStats{}, err
	}
	clean, stats, err := r.RedactJSON(filtered)
	if err != nil {
		return nil, core.RedactionStats{}, err
	}
	stats.Pattern += named
	return clean, stats, nil
}

func verificationContract(rows []VerificationRow, contextID string, subject core.VerificationSubject) (verification.Exercise, error) {
	if subject.Kind == "ordinary" {
		r, ok := verificationFind(rows, "verification_obligations", contextID+":"+subject.ObligationID)
		if !ok {
			return verification.Exercise{}, ErrVerificationAccess
		}
		v := verificationDecode[VerificationObligation](r)
		if v.Digest != subject.ContractDigest {
			return verification.Exercise{}, ErrVerificationInvalid
		}
		return v.Contract, nil
	}
	for _, r := range rows {
		if r.Table == "verification_selections" && r.ContextID == contextID {
			for _, s := range verificationDecode[VerificationSelection](r).Subjects {
				if verificationEqual(s.Subject, subject) {
					return s.Contract, nil
				}
			}
		}
	}
	return verification.Exercise{}, ErrVerificationInvalid
}
func verificationSubjectKey(s core.VerificationSubject) string {
	// Content versions intentionally do not clear unresolved external operations.
	if s.Kind == "kit" {
		return core.VerificationOperationSubject(s)
	}
	return core.VerificationOperationSubject(s)
}
func verificationWritableRun(c VerificationCommand, rows []VerificationRow) (VerificationAttempt, error) {
	r, ok := verificationFind(rows, "verification_attempts", c.RunID)
	if !ok || r.ContextID != c.ContextID || r.TaskID != c.Access.TaskID {
		return VerificationAttempt{}, ErrVerificationAccess
	}
	v := verificationDecode[VerificationAttempt](r)
	if _, ok := verificationFind(rows, "verification_contexts", c.ContextID); !ok {
		return v, ErrVerificationAccess
	}
	// The live claim the caller authenticated is the server authority; no
	// grant row takes part (DEC-175(2)).
	if v.WorkOrderAttemptID != c.Access.WorkOrderAttemptID {
		return VerificationAttempt{}, ErrVerificationAccess
	}
	if v.State != "running" && v.State != "pending" {
		return VerificationAttempt{}, ErrVerificationState
	}
	return v, nil
}
func verificationAttemptMutation(c VerificationCommand, rows []VerificationRow, actor string, now time.Time, r *redact.Redactor, out *VerificationMutation) error {
	if c.Attempt == nil {
		return ErrVerificationInvalid
	}

	if c.Kind == VerificationAuthorizeRetry {
		// Retry authority is issued only by the typed work-order recovery
		// command, which binds original authority and one successor claim.
		return ErrVerificationAccess
	}
	if c.Kind == VerificationStartAttempt {
		v := *c.Attempt
		v.CoverageDigest = verificationHash(verificationJSON(c.Coverage))
		v.ID = ""
		v.ContextID = c.ContextID
		v.StartKey = c.Key
		v.WorkOrderAttemptID = c.Access.WorkOrderAttemptID
		v.CreatedBy = actor
		v.State = "running"
		v.StartedAt = time.Time{}
		v.EndedAt = nil
		v.ExitCode = nil
		v.Explanation = ""
		v.Ordinal = 0
		v.Recovery = nil
		// component-verification-service invariant 19: the server selects the
		// authorization a gated start consumes. The attempt records only the
		// ID that the server selects below (DEC-133(3)).
		v.ReplayAuthorizationID = ""
		if c.Key == "" {
			return verificationRefusal(ErrVerificationInvalid, VerificationCodeFieldRequired, "start_key", verificationRemedyList, "start_key is required.")
		}
		if !verificationIdentifier(c.Key) {
			return verificationRefusal(ErrVerificationInvalid, VerificationCodeRequestShape, "start_key", verificationRemedyShape, "start_key must be at most 128 bytes of UTF-8 without NUL characters.")
		}
		if v.SafeInputs == nil {
			return verificationRefusal(ErrVerificationInvalid, VerificationCodeFieldRequired, "safe_inputs", verificationRemedyList, "safe_inputs is required; send {} when the subject takes no input.")
		}
		contract, err := verificationContract(rows, c.ContextID, v.Subject)
		if err != nil {
			return verificationRefusal(ErrVerificationState, VerificationCodeSubjectUnregistered, "subject", verificationRemedySubject, "the subject matches no selected kit subject or registered obligation of this context, including its digest.")
		}
		v.EffectivePermissions = contract.Permissions // A manifest declaration is not execution authority.
		// component-verification-service invariant 18: the live claim is the
		// server authority. Every effective action must fit the frozen
		// contract's slots, and every external target or credential action
		// must be covered by local_actions. A start records no grant, even when
		// a direct store caller supplies grant fields (DEC-175(2), (4)).
		v.GrantID = ""
		v.GrantSnapshot = nil
		if v.LocalActions == nil {
			v.LocalActions = []core.VerificationPermission{}
		}
		effective, err := verification.RequireVerificationPermissions(v.EffectiveActions, v.LocalActions)
		if err != nil {
			return verificationRefusal(ErrVerificationAccess, VerificationCodeActionsUncovered, "effective_actions", verificationRemedyAction, "%v", err)
		}
		if err := verification.ValidateRequestedActions(contract, effective); err != nil {
			return verificationRefusal(ErrVerificationAccess, VerificationCodeActionsUncovered, "effective_actions", verificationRemedyAction, "%v", err)
		}
		v.LocalActions, err = verification.NormalizeVerificationPermissions(v.LocalActions)
		if err != nil {
			return ErrVerificationInvalid
		}
		v.EffectiveActions = effective
		if len(v.EffectiveActions) == 0 {
			v.EffectiveActions = nil
		}
		b, stats, err := verificationSanitizeJSON(r, verificationJSON(v))
		if err != nil {
			return err
		}
		if err = json.Unmarshal(b, &v); err != nil {
			return err
		}
		out.Redactions.Add(stats)
		ordinal := 1
		// component-verification-service "Attempts and outcome evaluation":
		// the operator_action_required retry gate reads the latest attempt of
		// the subject within the starting verify order, across every context
		// that order owns. Recovery binds its one-use authorization to the
		// recovered order, so an earlier order's attempt never gates a later
		// order (req-verification-kits AC-3.4). The attempt's context row
		// supplies its order because the attempt records none.
		orderContexts := map[string]bool{}
		for _, row := range rows {
			if row.Table == "verification_contexts" && row.TaskID == c.Access.TaskID && verificationDecode[VerificationContext](row).WorkOrderID == c.Access.WorkOrderID {
				orderContexts[row.ID] = true
			}
		}
		var latest, gated *VerificationAttempt
		var successorAuthorization int = -1
		for _, row := range rows {
			if row.Table == "verification_attempts" && row.TaskID == c.Access.TaskID {
				prior := verificationDecode[VerificationAttempt](row)
				if verificationSubjectKey(prior.Subject) != verificationSubjectKey(v.Subject) {
					continue
				}
				if latest == nil || prior.StartedAt.After(latest.StartedAt) {
					copy := prior
					latest = &copy
				}
				if orderContexts[row.ContextID] && (gated == nil || prior.StartedAt.After(gated.StartedAt)) {
					copy := prior
					gated = &copy
				}
			}
		}
		for _, row := range rows {
			if row.Table == "verification_attempts" && row.ContextID == c.ContextID {
				old := verificationDecode[VerificationAttempt](row)
				if old.StartKey == c.Key {
					original := old
					// The server derives the recorded authorization, and a row
					// written before the server selected it may hold a caller's
					// incidental ID. It takes no part in the replay comparison,
					// and a replayed key consumes nothing
					// (component-verification-service invariant 19).
					old.ReplayAuthorizationID = ""
					// An attempt started before grants were removed holds
					// its grant fields as history. They take no part in the
					// replay comparison, and the stored row keeps them
					// (DEC-175(4)).
					old.GrantID = ""
					old.GrantSnapshot = nil
					old.ID = ""
					old.State = "running"
					old.StartedAt = time.Time{}
					old.EndedAt = nil
					old.ExitCode = nil
					old.Explanation = ""
					old.Ordinal = 0
					old.Recovery = nil
					if !verificationEqual(old, v) {
						return ErrVerificationConflict
					}
					out.Receipt.ID = original.ID
					out.Receipt.State = original.State
					return nil
				}
				if verificationEqual(old.Subject, v.Subject) {
					if old.State == "running" || old.State == "pending" {
						return verificationRefusal(ErrVerificationState, VerificationCodeAttemptRunning, "subject", verificationRemedyAttempt, "attempt %s of %s is still %s.", old.ID, verificationSubjectName(v.Subject), old.State)
					}

					if old.Ordinal >= ordinal {
						ordinal = old.Ordinal + 1
					}
				}
			}
		}

		if latest != nil && latest.EndedAt == nil {
			return verificationRefusal(ErrVerificationState, VerificationCodeAttemptRunning, "subject", verificationRemedyAttempt, "attempt %s of %s is still %s.", latest.ID, verificationSubjectName(v.Subject), latest.State)
		}
		if gated != nil && contract.RetryPolicy == "operator_action_required" {
			// component-verification-service invariant 19: the start consumes
			// an unused operator authorization on the subject's latest attempt
			// in this order. The server selects the earliest qualifying one by
			// time, and record order breaks a tie. An ungated start consumes
			// none and records none (DEC-133(3)).
			inputDigest := verificationHash(verificationJSON(v.SafeInputs))
			for i, authorization := range gated.Recovery {
				if !strings.HasPrefix(authorization.Actor, "user:") || authorization.Original.ContextID == "" || authorization.Successor != nil {
					continue
				}
				if authorization.Original.WorkOrderID != c.Access.WorkOrderID || authorization.InputDigest != inputDigest {
					continue
				}
				if authorization.Disposition != "not_applied" && authorization.Disposition != "applied" {
					continue
				}
				binding, e := verificationBinding(c, rows)
				if e != nil {
					return e
				}
				if !sameVerificationAuthority(authorization.Original, binding) {
					continue
				}
				if successorAuthorization < 0 || authorization.At.Before(gated.Recovery[successorAuthorization].At) {
					successorAuthorization = i
				}
			}
			if successorAuthorization < 0 {
				// The verifier's checkpoint comes before a person can
				// authorize a retry, so the caller takes the next step
				// (req-refusal-next-step AC-1.1).
				return withVerificationStep(verificationRefusal(ErrVerificationState, VerificationCodeRetryAuthorizationRequired, "subject", verificationRemedyRetry, "the latest attempt %s of %s has retry policy operator_action_required and no unused operator authorization matches.", gated.ID, verificationSubjectName(v.Subject)),
					core.RefusalThisAgent, "Submit operator_action_required, so that the operator can authorize one retry.")
			}
			// The Successor binding below keeps the authorization single-use.
			// One recovery records its ID on every attempt it names, so the ID
			// alone identifies no authorization (invariant 45).
			v.ReplayAuthorizationID = gated.Recovery[successorAuthorization].ID
		}
		for _, row := range rows {
			if row.Table == "verification_operations" {
				op := verificationDecode[VerificationOperation](row)
				if op.SubjectKey == verificationSubjectKey(v.Subject) && !verificationOperationResolved(row.State) {
					return verificationRefusal(ErrVerificationState, VerificationCodeOperationUnresolved, "subject", verificationRemedyOperation, "operation %s for this subject is %s.", row.ID, row.State)
				}
			}
		}
		if contract.RetryPolicy == "safe_to_replay" && contract.SafetyBasis == "" {
			return ErrVerificationInvalid
		}
		v.ID = verificationID()
		if successorAuthorization >= 0 {
			binding, e := verificationBinding(c, rows)
			if e != nil {
				return e
			}
			binding.RunID = v.ID
			gated.Recovery[successorAuthorization].Successor = &binding
			row, ok := verificationFind(rows, "verification_attempts", gated.ID)
			if !ok {
				return ErrVerificationAccess
			}
			row.Body = verificationJSON(gated)
			out.Rows = append(out.Rows, row)
		}
		out.Receipt.LaunchAuthorized = true
		v.Ordinal = ordinal
		v.StartedAt = now
		out.Rows = append(out.Rows, verificationRow("verification_attempts", v.ID, c.Access.TaskID, c.ContextID, v.ID, c.ContextID+":"+c.Key, v.State, v))
		out.Receipt.ID = v.ID
		out.Receipt.State = v.State
		return nil
	}
	row, ok := verificationFind(rows, "verification_attempts", c.RunID)
	if !ok || row.ContextID != c.ContextID {
		return ErrVerificationAccess
	}
	v := verificationDecode[VerificationAttempt](row)
	if v.WorkOrderAttemptID != c.Access.WorkOrderAttemptID {
		return ErrVerificationAccess
	}
	next := c.Attempt.State
	switch next {
	case "succeeded", "failed", "timed_out", "cancelled", "blocked", "waiting":
	default:
		return ErrVerificationInvalid
	}
	explanation, explanationStats := r.Redact(c.Attempt.Explanation)
	if (next == "blocked" || next == "waiting") && explanation == "" {
		return ErrVerificationInvalid
	}
	if v.EndedAt != nil {
		if v.State != next || v.Explanation != explanation || !verificationEqual(v.ExitCode, c.Attempt.ExitCode) {
			return ErrVerificationConflict
		}
		out.Receipt.ID = v.ID
		out.Receipt.State = v.State
		return nil
	}
	if next == "succeeded" {
		snapshot, err := VerificationSnapshotFromRows(rows, c.ContextID)
		if err != nil {
			return err
		}
		if err := ValidateVerificationSuccess(snapshot, v.ID, c.Attempt.ExitCode); err != nil {
			return err
		}

		for _, other := range rows {
			if other.Table == "verification_operations" && verificationOperationRun(other) == v.ID && !verificationOperationResolved(other.State) {
				return ErrVerificationState
			}
		}
	}
	v.State = next
	v.Explanation = explanation
	v.ExitCode = c.Attempt.ExitCode
	v.EndedAt = &now
	row.State = next
	row.Body = verificationJSON(v)
	out.Rows = append(out.Rows, row)
	out.Redactions.Add(explanationStats)
	out.Receipt.ID = v.ID
	out.Receipt.State = v.State
	// A terminated process without completion acknowledgement leaves uncertain
	// operations unresolved, including a registered but unacknowledged dispatch.
	for _, other := range rows {
		if other.Table == "verification_operations" && verificationOperationRun(other) == v.ID && (other.State == "registered" || other.State == "dispatching") {
			op := verificationDecode[VerificationOperation](other)
			op.History = append(op.History, VerificationOperationObservation{State: "outcome_unknown", Actor: actor, Source: "attempt.terminate", CapturedAt: now, ContextID: c.ContextID, RunID: v.ID, WorkOrderAttemptID: c.Access.WorkOrderAttemptID})
			other.State = "outcome_unknown"
			other.Body = verificationJSON(op)
			out.Rows = append(out.Rows, other)
		}
	}
	return nil
}
func verificationOperationResolved(state string) bool {
	return state == "applied" || state == "not_applied" || state == "completed"
}

func verificationPublicationMutation(c VerificationCommand, v VerificationPublication, rows []VerificationRow, now time.Time, out *VerificationMutation) error {
	if v.Delivery != nil || v.PullRequestNumber <= 0 || v.HeadSHA == "" || v.BodyDigest == "" {
		return ErrVerificationInvalid
	}
	v.ID = verificationID()
	v.ContextID = c.ContextID
	v.TaskID = c.Access.TaskID
	v.State = "pending"
	v.CreatedAt = now
	v.Generation = 1
	for _, row := range rows {
		if row.Table == "verification_publications" && row.TaskID == c.Access.TaskID {
			old := verificationDecode[VerificationPublication](row)
			if old.ContextID == v.ContextID && old.HeadSHA == v.HeadSHA && old.BodyDigest == v.BodyDigest && old.PullRequestNumber == v.PullRequestNumber {
				out.Receipt.PublicationID = old.ID
				return nil
			}
			if old.Generation >= v.Generation {
				v.Generation = old.Generation + 1
			}
		}
	}
	out.Rows = append(out.Rows, verificationRow("verification_publications", v.ID, c.Access.TaskID, c.ContextID, "", string(verificationJSON([]any{v.TaskID, v.ContextID, v.HeadSHA, v.PullRequestNumber, v.BodyDigest})), "pending", v))
	out.Publication = &v
	out.Receipt.PublicationID = v.ID
	return nil
}

func verificationSortChunks(chunks []VerificationUploadChunk) {
	sort.Slice(chunks, func(i, j int) bool { return chunks[i].Index < chunks[j].Index })
}

func validateVerificationObligation(v VerificationObligation) error {
	c := v.Contract
	switch c.Kind {
	case "script", "hybrid":
		if len(c.Argv) == 0 || strings.TrimSpace(c.Argv[0]) == "" {
			return ErrVerificationInvalid
		}
	case "interactive":
		if len(c.Argv) == 0 && strings.TrimSpace(v.ObservationProcedure) == "" {
			return ErrVerificationInvalid
		}
	case "observation":
		if strings.TrimSpace(v.ObservationProcedure) == "" || len(c.EvidenceOutputs) == 0 {
			return ErrVerificationInvalid
		}
	default:
		return ErrVerificationInvalid
	}
	switch c.RetryPolicy {
	case "safe_to_replay":
		if strings.TrimSpace(c.SafetyBasis) == "" {
			return ErrVerificationInvalid
		}
	case "", "operator_action_required", "reconciliation_required":
	default:
		return ErrVerificationInvalid
	}
	seen := map[string]bool{}
	for _, a := range c.RequiredAssertions {
		if !verificationIdentifier(a.ID) || seen[a.ID] || utf8.RuneCountInString(strings.TrimSpace(a.Description)) > verification.MaxAssertionDescription {
			return ErrVerificationInvalid
		}
		seen[a.ID] = true
	}
	types := map[string]bool{"api_exchange": true, "state_observation": true, "assertion_result": true, "execution_report": true, "visual_capture": true, "operator_observation": true}
	seen = map[string]bool{}
	for _, output := range c.EvidenceOutputs {
		if !types[output.Type] || output.SchemaVersion != 1 || output.MinimumItems < 1 || seen[output.Type] {
			return ErrVerificationInvalid
		}
		seen[output.Type] = true
	}
	return nil
}
